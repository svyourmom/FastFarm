package gitsync

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestDiscoverImages(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "image.yaml"), "name: root-image\narch: x86_64\nsource:\n  oci_ref: x:1\n")
	writeFile(t, filepath.Join(root, "gpu", "image.yaml"), "name: gpu-image\narch: x86_64\nsource:\n  oci_ref: y:1\n")
	writeFile(t, filepath.Join(root, "gpu", "sub", "image.yaml"), "name: nested\narch: arm64\nsource:\n  oci_ref: z:1\n")
	writeFile(t, filepath.Join(root, ".git", "image.yaml"), "name: should-be-skipped\narch: x86_64\nsource:\n  oci_ref: w:1\n")
	writeFile(t, filepath.Join(root, "docs", "readme.txt"), "not a manifest")
	writeFile(t, filepath.Join(root, "gpu", "notyaml.yaml"), "name: wrong-filename\n")

	defs, err := DiscoverImages(root)
	if err != nil {
		t.Fatalf("DiscoverImages: %v", err)
	}
	var rels []string
	var names []string
	for _, d := range defs {
		rels = append(rels, d.RelDir)
		names = append(names, d.Manifest.Name)
	}
	wantRels := []string{".", "gpu", "gpu/sub"}
	wantNames := []string{"root-image", "gpu-image", "nested"}
	if !reflect.DeepEqual(rels, wantRels) {
		t.Errorf("RelDirs = %v, want %v (sorted, .git skipped)", rels, wantRels)
	}
	if !reflect.DeepEqual(names, wantNames) {
		t.Errorf("names = %v, want %v", names, wantNames)
	}
	for _, d := range defs {
		if d.Root != root {
			t.Errorf("def %s: Root = %q, want %q", d.RelDir, d.Root, root)
		}
		if want := filepath.Join(root, d.RelDir); d.Dir != want {
			t.Errorf("def %s: Dir = %q, want %q", d.RelDir, d.Dir, want)
		}
	}
}

func TestDiscoverImagesEmpty(t *testing.T) {
	defs, err := DiscoverImages(t.TempDir())
	if err != nil {
		t.Fatalf("DiscoverImages: %v", err)
	}
	if len(defs) != 0 {
		t.Errorf("expected no defs, got %d", len(defs))
	}
}

func TestDiscoverImagesParseError(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "broken", "image.yaml"), "arch: x86_64\nsource:\n  oci_ref: x:1\n") // no name
	_, err := DiscoverImages(root)
	if err == nil {
		t.Fatal("expected parse error")
	}
	if !strings.Contains(err.Error(), "broken/image.yaml") {
		t.Errorf("error %q should mention the offending path", err.Error())
	}
}

func TestResolveSourcePath(t *testing.T) {
	root := t.TempDir()
	imgDir := filepath.Join(root, "gpu")
	writeFile(t, filepath.Join(imgDir, "Containerfile"), "FROM scratch\n")

	tests := []struct {
		name     string
		imageDir string
		rel      string
		wantErr  string
	}{
		{name: "relative path resolves", imageDir: imgDir, rel: "./Containerfile"},
		{name: "plain filename", imageDir: imgDir, rel: "Containerfile"},
		{name: "missing file", imageDir: imgDir, rel: "./Nope", wantErr: "containerfile"},
		{name: "escapes repo", imageDir: imgDir, rel: "../../../etc/passwd", wantErr: "escapes the repository"},
		{name: "directory instead of file", imageDir: root, rel: ".", wantErr: "is a directory"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveSourcePath(root, tc.imageDir, tc.rel)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got %q", tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveSourcePath: %v", err)
			}
			if !strings.HasSuffix(got, "Containerfile") {
				t.Errorf("resolved path %q does not end in Containerfile", got)
			}
		})
	}
}
