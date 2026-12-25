package builder

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindBootFile(t *testing.T) {
	tests := []struct {
		name    string
		files   []string
		pattern []string
		want    string // base name of the expected match, "" → error
	}{
		{"plain kernel", []string{"boot/vmlinuz-6.6.0"}, kernelPatterns, "vmlinuz-6.6.0"},
		{"first sorted match wins", []string{"boot/vmlinuz-6.6.0", "boot/vmlinuz-6.8.0"}, kernelPatterns, "vmlinuz-6.6.0"},
		{"backup kernels skipped", []string{"boot/vmlinuz.old", "boot/vmlinuz-6.6.0"}, kernelPatterns, "vmlinuz-6.6.0"},
		{"all backups → error", []string{"boot/vmlinuz.bak", "boot/vmlinuz.save"}, kernelPatterns, ""},
		{"directory named vmlinuz skipped", []string{"boot/vmlinuz-6.6.0"}, kernelPatterns, "vmlinuz-6.6.0"},
		{"no match", []string{"etc/passwd"}, kernelPatterns, ""},
		{"initrd.img preferred over initramfs", []string{"boot/initramfs-6.6.0.img", "boot/initrd.img-6.6.0"}, initrdPatterns, "initrd.img-6.6.0"},
		{"initramfs fallback", []string{"boot/initramfs-6.6.0.img"}, initrdPatterns, "initramfs-6.6.0.img"},
		{"initrd- fallback", []string{"boot/initrd-6.6.0"}, initrdPatterns, "initrd-6.6.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for _, f := range tt.files {
				p := filepath.Join(root, f)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// The "directory named vmlinuz" case needs a real dir entry
			// shadowing the glob (sorted before the real kernel).
			if tt.name == "directory named vmlinuz skipped" {
				if err := os.MkdirAll(filepath.Join(root, "boot", "vmlinuz"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			got, err := findBootFile(root, tt.pattern)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("findBootFile = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("findBootFile: %v", err)
			}
			if filepath.Base(got) != tt.want {
				t.Errorf("findBootFile base = %q, want %q", filepath.Base(got), tt.want)
			}
		})
	}
}

func TestIsBackupFile(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/boot/vmlinuz.old", true},
		{"/boot/vmlinuz-6.6.0.bak", true},
		{"/boot/initrd.img.disabled", true},
		{"/boot/vmlinuz.pcpwm", true},
		{"/boot/vmlinuz-6.6.0", false},
		{"/boot/vmlinuz.oldish", false}, // suffix must be exact
	}
	for _, tt := range tests {
		if got := isBackupFile(tt.path); got != tt.want {
			t.Errorf("isBackupFile(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestExtractBootArtifacts(t *testing.T) {
	rootfs := t.TempDir()
	staging := t.TempDir()
	write := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(rootfs, "boot/vmlinuz-6.6.0", "KERNEL")
	write(rootfs, "boot/initrd.img-6.6.0", "INITRD")

	if err := extractBootArtifacts(rootfs, staging, newBuildLog(nil)); err != nil {
		t.Fatalf("extractBootArtifacts: %v", err)
	}
	if got := readFile(t, filepath.Join(staging, artifactKernel)); got != "KERNEL" {
		t.Errorf("vmlinuz = %q, want KERNEL", got)
	}
	if got := readFile(t, filepath.Join(staging, artifactInitrd)); got != "INITRD" {
		t.Errorf("initrd.img = %q, want INITRD", got)
	}
}

func TestExtractBootArtifactsMissing(t *testing.T) {
	rootfs := t.TempDir()
	if err := extractBootArtifacts(rootfs, t.TempDir(), newBuildLog(nil)); err == nil {
		t.Fatal("extractBootArtifacts on empty rootfs = nil, want error")
	}
}

func TestValidateArtifacts(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{artifactKernel, artifactInitrd, artifactRootfs} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := validateArtifacts(dir); err != nil {
			t.Errorf("validateArtifacts = %v, want nil", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		err := validateArtifacts(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), artifactKernel) {
			t.Errorf("err = %v, want kernel-missing error", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{artifactKernel, artifactInitrd} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, artifactRootfs), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		err := validateArtifacts(dir)
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("err = %v, want empty-artifact error", err)
		}
	})
}

func TestCopyFilePreservesMode(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	dst := filepath.Join(t.TempDir(), "nested", "dst")
	if err := os.WriteFile(src, []byte("payload"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, dst); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	if got := readFile(t, dst); got != "payload" {
		t.Errorf("content = %q", got)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", fi.Mode().Perm())
	}
}

func TestCopyRootFSPreservesSymlinksAndModes(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	mustMkdir := func(p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(p, body string, mode os.FileMode) {
		t.Helper()
		mustMkdir(filepath.Dir(p))
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(src, "usr", "bin", "tool"), "bin", 0o755)
	mustWrite(filepath.Join(src, "etc", "os-release"), "NAME=t", 0o644)
	mustMkdir(filepath.Join(src, "usr", "sbin"))
	if err := os.Symlink("usr/sbin", filepath.Join(src, "sbin")); err != nil {
		t.Fatal(err)
	}

	if err := copyRootFS(src, dst); err != nil {
		t.Fatalf("copyRootFS: %v", err)
	}
	if got := readFile(t, filepath.Join(dst, "usr", "bin", "tool")); got != "bin" {
		t.Errorf("tool = %q", got)
	}
	fi, err := os.Stat(filepath.Join(dst, "usr", "bin", "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("tool mode = %v, want 0755", fi.Mode().Perm())
	}
	target, err := os.Readlink(filepath.Join(dst, "sbin"))
	if err != nil || target != "usr/sbin" {
		t.Errorf("readlink sbin = (%q, %v), want usr/sbin", target, err)
	}
}

func TestPackRootfsArgs(t *testing.T) {
	b := newTestBuilder(t, &fakeStore{}, &fakeRunner{})
	rootfs := t.TempDir()
	staging := t.TempDir()

	// A runner that records args and creates the destination file.
	var got []string
	b.runner = &recordingRunner{fn: func(args []string) ([]byte, error) {
		got = args
		if err := os.WriteFile(args[1], []byte("sqsh"), 0o644); err != nil {
			return nil, err
		}
		return nil, nil
	}}
	if err := b.packRootfs(context.Background(), rootfs, staging, newBuildLog(nil)); err != nil {
		t.Fatalf("packRootfs: %v", err)
	}
	joined := strings.Join(got, " ")
	for _, want := range []string{"-comp zstd", "-noappend", "-e boot", "-e tmp", "-e var/cache/apt", "-p tmp d 1777 0 0"} {
		if !strings.Contains(joined, want) {
			t.Errorf("mksquashfs args %q missing %q", joined, want)
		}
	}
	if got[0] != rootfs || got[1] != filepath.Join(staging, artifactRootfs) {
		t.Errorf("mksquashfs src/dst = %v", got[:2])
	}
}

// recordingRunner is a minimal CommandRunner that delegates to fn with the
// invocation args (used where only the args matter).
type recordingRunner struct {
	fn func(args []string) ([]byte, error)
}

func (r *recordingRunner) Run(_ context.Context, _ string, args ...string) error {
	_, err := r.fn(args)
	return err
}

func (r *recordingRunner) Output(_ context.Context, _ string, args ...string) ([]byte, error) {
	return r.fn(args)
}

func TestDiscardRootfs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rootfs")
	if err := os.MkdirAll(filepath.Join(dir, "usr"), 0o755); err != nil {
		t.Fatal(err)
	}
	lg := newBuildLog(nil)
	discardRootfs(dir, lg)
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("rootfs dir still exists: %v", err)
	}
	if !strings.Contains(lg.text(), "removed unpacked rootfs") {
		t.Errorf("log = %q", lg.text())
	}
}

func TestLastNonEmptyLine(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"single\n", "single"},
		{"progress\nmore\nworking-ctr-123\n", "working-ctr-123"},
		{"a\n\n  \nb\n", "b"},
	}
	for _, tt := range tests {
		if got := lastNonEmptyLine(tt.in); got != tt.want {
			t.Errorf("lastNonEmptyLine(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
