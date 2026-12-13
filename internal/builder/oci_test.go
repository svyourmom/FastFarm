package builder

import (
	"archive/tar"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeOCIRef(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"alpine:latest", "docker://alpine:latest"},
		{"ghcr.io/svyourmom/hpc-cuda:24.04", "docker://ghcr.io/svyourmom/hpc-cuda:24.04"},
		{"docker://alpine:latest", "docker://alpine:latest"},
		{"oci:/data/layout:tag", "oci:/data/layout:tag"},
		{"", "docker://"},
	}
	for _, tt := range tests {
		if got := normalizeOCIRef(tt.in); got != tt.want {
			t.Errorf("normalizeOCIRef(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestOCIArch(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"x86_64", "amd64", true},
		{"amd64", "amd64", true},
		{"ARM64", "arm64", true},
		{"aarch64", "arm64", true},
		{"armv7l", "arm", true},
		{"i386", "386", true},
		{"riscv64", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := ociArch(tt.in)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("ociArch(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestParseInspectDigest(t *testing.T) {
	d, err := parseInspectDigest([]byte(`{"Name":"x","Digest":"sha256:abc123"}`))
	if err != nil || d != "sha256:abc123" {
		t.Errorf("parseInspectDigest = (%q, %v), want sha256:abc123", d, err)
	}
	if _, err := parseInspectDigest([]byte(`{}`)); err == nil {
		t.Error("parseInspectDigest({}) = nil error, want error")
	}
	if _, err := parseInspectDigest([]byte(`not json`)); err == nil {
		t.Error("parseInspectDigest(garbage) = nil error, want error")
	}
}

func TestExtractOCILayout(t *testing.T) {
	t.Run("single gzip manifest", func(t *testing.T) {
		layout := t.TempDir()
		dest := filepath.Join(t.TempDir(), "rootfs")
		layer := writeLayerTar(t, layout, true,
			tarEntry{Name: "boot/vmlinuz", Body: "K", Mode: 0o755},
			tarEntry{Name: "etc/os-release", Body: "NAME=t", Mode: 0o644},
		)
		writeSingleManifestLayout(t, layout, layer)

		if err := extractOCILayout(layout, dest, ""); err != nil {
			t.Fatalf("extractOCILayout: %v", err)
		}
		if got := readFile(t, filepath.Join(dest, "boot", "vmlinuz")); got != "K" {
			t.Errorf("vmlinuz = %q, want K", got)
		}
		if got := readFile(t, filepath.Join(dest, "etc", "os-release")); got != "NAME=t" {
			t.Errorf("os-release = %q", got)
		}
	})

	t.Run("uncompressed tar layer", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		layer := writeLayerTar(t, layout, false,
			tarEntry{Name: "plain.txt", Body: "plain"},
		)
		writeSingleManifestLayout(t, layout, layer)

		if err := extractOCILayout(layout, dest, ""); err != nil {
			t.Fatalf("extractOCILayout: %v", err)
		}
		if got := readFile(t, filepath.Join(dest, "plain.txt")); got != "plain" {
			t.Errorf("plain.txt = %q", got)
		}
	})

	t.Run("manifest list picks arch", func(t *testing.T) {
		for _, tc := range []struct{ arch, want string }{
			{"x86_64", "layer-for-amd64"},
			{"arm64", "layer-for-arm64"},
			{"", "layer-for-amd64"}, // unknown arch → first entry wins deterministically
		} {
			layout := t.TempDir()
			dest := t.TempDir()
			writeListLayout(t, layout,
				listEntry{Arch: "amd64"},
				listEntry{Arch: "arm64"},
			)
			if err := extractOCILayout(layout, dest, tc.arch); err != nil {
				t.Fatalf("arch %q: extractOCILayout: %v", tc.arch, err)
			}
			entries, err := os.ReadDir(dest)
			if err != nil {
				t.Fatalf("read dest: %v", err)
			}
			if len(entries) != 1 {
				t.Fatalf("arch %q: dest has %d entries, want 1", tc.arch, len(entries))
			}
			if got := readFile(t, filepath.Join(dest, entries[0].Name())); got != tc.want {
				t.Errorf("arch %q: layer content = %q, want %q", tc.arch, got, tc.want)
			}
		}
	})

	t.Run("whiteout removes file", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		l1 := writeLayerTar(t, layout, true,
			tarEntry{Name: "data/keep.txt", Body: "keep"},
			tarEntry{Name: "data/gone.txt", Body: "gone"},
		)
		l2 := writeLayerTar(t, layout, true,
			tarEntry{Name: "data/.wh.gone.txt", Body: ""},
		)
		writeSingleManifestLayout(t, layout, l1, l2)

		if err := extractOCILayout(layout, dest, ""); err != nil {
			t.Fatalf("extractOCILayout: %v", err)
		}
		if got := readFile(t, filepath.Join(dest, "data", "keep.txt")); got != "keep" {
			t.Errorf("keep.txt = %q, want keep", got)
		}
		if _, err := os.Lstat(filepath.Join(dest, "data", "gone.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("whiteouted gone.txt still present: %v", err)
		}
	})

	t.Run("opaque whiteout clears directory", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		l1 := writeLayerTar(t, layout, true,
			tarEntry{Name: "dir/a.txt", Body: "a"},
			tarEntry{Name: "dir/b.txt", Body: "b"},
		)
		l2 := writeLayerTar(t, layout, true,
			tarEntry{Name: "dir/.wh..wh..opq", Body: ""},
			tarEntry{Name: "dir/c.txt", Body: "c"},
		)
		writeSingleManifestLayout(t, layout, l1, l2)

		if err := extractOCILayout(layout, dest, ""); err != nil {
			t.Fatalf("extractOCILayout: %v", err)
		}
		entries, err := os.ReadDir(filepath.Join(dest, "dir"))
		if err != nil {
			t.Fatalf("read dir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "c.txt" {
			t.Errorf("dir entries = %v, want [c.txt]", entries)
		}
	})

	t.Run("symlinks and hardlinks preserved", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		layer := writeLayerTar(t, layout, true,
			tarEntry{Name: "usr/bin/tool", Body: "bin", Mode: 0o755},
			tarEntry{Name: "usr/bin/tool-hard", Typeflag: tar.TypeLink, Linkname: "usr/bin/tool"},
			tarEntry{Name: "bin", Typeflag: tar.TypeSymlink, Linkname: "usr/bin"},
		)
		writeSingleManifestLayout(t, layout, layer)

		if err := extractOCILayout(layout, dest, ""); err != nil {
			t.Fatalf("extractOCILayout: %v", err)
		}
		target, err := os.Readlink(filepath.Join(dest, "bin"))
		if err != nil || target != "usr/bin" {
			t.Errorf("readlink bin = (%q, %v), want usr/bin", target, err)
		}
		fi1, err := os.Stat(filepath.Join(dest, "usr", "bin", "tool"))
		if err != nil {
			t.Fatalf("stat tool: %v", err)
		}
		fi2, err := os.Stat(filepath.Join(dest, "usr", "bin", "tool-hard"))
		if err != nil {
			t.Fatalf("stat tool-hard: %v", err)
		}
		if !os.SameFile(fi1, fi2) {
			t.Error("hardlink entry did not share the same inode")
		}
	})

	t.Run("tar-slip rejected", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		layer := writeLayerTar(t, layout, true,
			tarEntry{Name: "../evil.txt", Body: "evil"},
		)
		writeSingleManifestLayout(t, layout, layer)

		err := extractOCILayout(layout, dest, "")
		if err == nil || !strings.Contains(err.Error(), "unsafe path") {
			t.Fatalf("err = %v, want unsafe-path error", err)
		}
	})

	t.Run("write through planted symlink rejected", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		l1 := writeLayerTar(t, layout, true,
			tarEntry{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
		)
		l2 := writeLayerTar(t, layout, true,
			tarEntry{Name: "link/passwd", Body: "pwned"},
		)
		writeSingleManifestLayout(t, layout, l1, l2)

		err := extractOCILayout(layout, dest, "")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v, want symlink-refusal error", err)
		}
	})

	t.Run("zstd layer rejected with explicit message", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		// Zstd magic number followed by junk: the sniff must reject it.
		zstd := append([]byte{0x28, 0xb5, 0x2f, 0xfd}, 0x00, 0x11, 0x22, 0x33)
		digest := writeBlob(t, layout, zstd)
		writeSingleManifestLayout(t, layout, digest)

		err := extractOCILayout(layout, dest, "")
		if err == nil || !strings.Contains(err.Error(), "zstd") {
			t.Fatalf("err = %v, want zstd-unsupported error", err)
		}
	})

	t.Run("malformed digest rejected", func(t *testing.T) {
		layout := t.TempDir()
		dest := t.TempDir()
		// A manifest whose layer digest lacks the algo:hex separator.
		bad := []byte(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[{"digest":"nocolon"}]}`)
		badDigest := writeBlob(t, layout, bad)
		writeIndex(t, layout, ociDescriptor{Digest: badDigest})

		err := extractOCILayout(layout, dest, "")
		if err == nil || !strings.Contains(err.Error(), "malformed digest") {
			t.Fatalf("err = %v, want malformed-digest error", err)
		}
	})

	t.Run("empty index rejected", func(t *testing.T) {
		layout := t.TempDir()
		writeIndex(t, layout)
		err := extractOCILayout(layout, t.TempDir(), "")
		if err == nil || !strings.Contains(err.Error(), "no manifests") {
			t.Fatalf("err = %v, want no-manifests error", err)
		}
	})

	t.Run("missing index rejected", func(t *testing.T) {
		err := extractOCILayout(t.TempDir(), t.TempDir(), "")
		if err == nil || !strings.Contains(err.Error(), "read OCI layout") {
			t.Fatalf("err = %v, want read-layout error", err)
		}
	})
}
