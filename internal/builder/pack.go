package builder

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// pack.go implements steps 2 and 3 of docs/DESIGN_SPEC.md §4
// "OCI-to-SquashFS Build Pipeline": extracting the boot artifacts from the
// acquired rootfs and compressing the rootfs into rootfs.squashfs with
// mksquashfs (zstd).

// artifactPaths returns the three frozen artifact paths under dir.
func artifactPaths(dir string) artifactSet {
	return artifactSet{
		kernel: filepath.Join(dir, artifactKernel),
		initrd: filepath.Join(dir, artifactInitrd),
		rootfs: filepath.Join(dir, artifactRootfs),
	}
}

// artifactSet holds the absolute paths of the netboot artifacts.
type artifactSet struct {
	kernel string
	initrd string
	rootfs string
}

// kernelPatterns are the /boot glob patterns for the kernel image, in
// preference order (docs/DESIGN_SPEC.md §4 step 2: "/boot/vmlinuz*").
var kernelPatterns = []string{"vmlinuz*"}

// initrdPatterns are the /boot glob patterns for the initial ramdisk, in
// preference order ("/boot/initrd*" or "initramfs*").
var initrdPatterns = []string{"initrd.img*", "initramfs*", "initrd-*", "initrd*"}

// extractBootArtifacts locates /boot/vmlinuz* and an initramfs inside
// rootfsDir and copies them into stagingDir under the frozen names
// vmlinuz / initrd.img.
func extractBootArtifacts(rootfsDir, stagingDir string, lg *buildLog) error {
	kernel, err := findBootFile(rootfsDir, kernelPatterns)
	if err != nil {
		return err
	}
	initrd, err := findBootFile(rootfsDir, initrdPatterns)
	if err != nil {
		return err
	}
	if err := copyFile(kernel, filepath.Join(stagingDir, artifactKernel)); err != nil {
		return fmt.Errorf("builder: copy kernel %s: %w", kernel, err)
	}
	lg.line("extracted kernel %s → %s", kernel, artifactKernel)
	if err := copyFile(initrd, filepath.Join(stagingDir, artifactInitrd)); err != nil {
		return fmt.Errorf("builder: copy initrd %s: %w", initrd, err)
	}
	lg.line("extracted initrd %s → %s", initrd, artifactInitrd)
	return nil
}

// findBootFile returns the first /boot entry under rootfsDir matching any
// of patterns (glob order, so the first pattern's first sorted match
// wins). Backup suffixes (.old/.bak/.disabled/.pcpwm/.save) are skipped so
// stale kernels are never booted.
func findBootFile(rootfsDir string, patterns []string) (string, error) {
	bootDir := filepath.Join(rootfsDir, "boot")
	for _, pattern := range patterns {
		matches, err := filepath.Glob(filepath.Join(bootDir, pattern))
		if err != nil {
			return "", fmt.Errorf("builder: search %s: %w", pattern, err)
		}
		for _, m := range matches {
			if isBackupFile(m) {
				continue
			}
			fi, err := os.Stat(m)
			if err != nil || fi.IsDir() {
				continue
			}
			return m, nil
		}
	}
	return "", fmt.Errorf("builder: no %s file found under %s", strings.Join(patterns, "/"), bootDir)
}

// backupSuffixes mark boot files that must never be selected as the active
// kernel/initrd.
var backupSuffixes = []string{".old", ".bak", ".disabled", ".save", ".pcpwm", ".sur"}

// isBackupFile reports whether path's base name ends in a backup suffix.
func isBackupFile(path string) bool {
	base := filepath.Base(path)
	for _, s := range backupSuffixes {
		if strings.HasSuffix(base, s) {
			return true
		}
	}
	return false
}

// packRootfs compresses rootfsDir into stagingDir/rootfs.squashfs with
// mksquashfs (zstd), excluding /boot, /tmp and package caches
// (docs/DESIGN_SPEC.md §4 step 3).
func (b *Builder) packRootfs(ctx context.Context, rootfsDir, stagingDir string, lg *buildLog) error {
	args := []string{
		rootfsDir,
		filepath.Join(stagingDir, artifactRootfs),
		"-comp", "zstd",
		"-noappend",
		"-no-progress",
		// Exclusions are relative to the source directory.
		"-e", "boot",
		"-e", "tmp",
		"-e", "var/cache/apt",
		"-e", "var/cache/dnf",
		"-e", "var/cache/yum",
		"-e", "var/cache/pacman/pkg",
		"-e", "var/cache/apk",
		// Keep an empty sticky /tmp mountpoint in the squashfs even though
		// build-time /tmp contents are excluded above.
		"-p", "tmp d 1777 0 0",
	}
	if _, err := runLogged(ctx, b.runner, "mksquashfs", args, lg); err != nil {
		return fmt.Errorf("builder: pack rootfs: %w", err)
	}
	return nil
}

// validateArtifacts verifies that the three netboot artifacts exist in dir
// and are non-empty, so the atomic swap never publishes a partial build.
func validateArtifacts(dir string) error {
	for _, name := range []string{artifactKernel, artifactInitrd, artifactRootfs} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("builder: artifact %s missing: %w", name, err)
		}
		if fi.Size() == 0 {
			return fmt.Errorf("builder: artifact %s is empty", name)
		}
	}
	return nil
}

// discardRootfs removes the unpacked rootfs tree after packing: the
// squashfs artifact supersedes it, and publishing the redundant tree would
// double the disk usage under the data dir. Best effort — a failure here
// only wastes space, it never breaks the published artifacts.
func discardRootfs(rootfsDir string, lg *buildLog) {
	if err := os.RemoveAll(rootfsDir); err != nil {
		lg.line("warning: remove unpacked rootfs %s: %v", rootfsDir, err)
		return
	}
	lg.line("removed unpacked rootfs %s", rootfsDir)
}

// copyFile copies src to dst (truncating), preserving the source's
// permission bits.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Chmod(mode)
}

// copyRootFS recursively copies the container rootfs at src into dst,
// preserving directories, regular files (with permission bits), and
// symlinks as symlinks — /usr-merge style links (/sbin → usr/sbin) must
// survive into the packed squashfs. Special files (devices, sockets,
// fifos) are skipped; a netboot rootfs does not need them.
func copyRootFS(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		s := filepath.Join(src, e.Name())
		d := filepath.Join(dst, e.Name())
		// DirEntry.Info is Lstat-based: symlinks must not be followed.
		info, err := e.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(s)
			if err != nil {
				return err
			}
			_ = os.Remove(d)
			if err := os.Symlink(target, d); err != nil {
				return err
			}
		case info.IsDir():
			if err := copyRootFS(s, d); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFile(s, d); err != nil {
				return err
			}
		default:
			// Devices, sockets, fifos: skipped (see doc comment).
		}
	}
	return nil
}
