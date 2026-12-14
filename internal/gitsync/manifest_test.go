package gitsync

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// TestParseManifestRepoExample is the contract test demanded by
// docs/WORK_PLAN.md §4 (Track 2B): the canonical example definition in the
// repo must parse into exactly the documented values.
func TestParseManifestRepoExample(t *testing.T) {
	path := filepath.Join("..", "..", "examples", "images", "gpu-cuda", "image.yaml")
	m, err := ParseManifestFile(path)
	if err != nil {
		t.Fatalf("ParseManifestFile(%s): %v", path, err)
	}
	// The example's Containerfile must sit next to the manifest, as the
	// DESIGN_SPEC layout promises.
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "Containerfile")); err != nil {
		t.Fatalf("example Containerfile missing: %v", err)
	}

	want := Manifest{
		Name:          "gpu-cuda-ubuntu24",
		Arch:          "x86_64",
		Priority:      20,
		Containerfile: "./Containerfile",
		Tags:          []string{"#nvidia", "#cuda"},
		RequiredTags:  []string{"#nvidia"},
		KernelArgs:    "console=ttyS0 quiet",
	}
	if !reflect.DeepEqual(*m, want) {
		t.Errorf("manifest mismatch:\n got: %+v\nwant: %+v", *m, want)
	}
}

// TestParseManifestExamples is the Track C exit gate
// (docs/PLANS/custom-images-e2e.md): gitsync.ParseManifestFile must succeed
// on every examples/images/*/image.yaml, and every Containerfile-sourced
// example must ship the file its manifest points at. This keeps the example
// recipes importable via Git sync as the repo evolves.
func TestParseManifestExamples(t *testing.T) {
	dir := filepath.Join("..", "..", "examples", "images")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	checked := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "image.yaml")
		m, err := ParseManifestFile(path)
		if err != nil {
			t.Errorf("examples/images/%s: %v", e.Name(), err)
			continue
		}
		if m.Containerfile != "" {
			cf := filepath.Join(dir, e.Name(), m.Containerfile)
			if _, err := os.Stat(cf); err != nil {
				t.Errorf("examples/images/%s: manifest points at missing Containerfile: %v", e.Name(), err)
			}
		}
		checked++
	}
	if checked == 0 {
		t.Errorf("no example image manifests found under %s", dir)
	}
}

func TestParseManifestValid(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want Manifest
	}{
		{
			name: "oci_ref alternative source, defaults applied",
			yaml: "name: cpu-compute\n" +
				"arch: arm64\n" +
				"source:\n" +
				"  oci_ref: ghcr.io/svyourmom/hpc-cuda:24.04\n",
			want: Manifest{
				Name:         "cpu-compute",
				Arch:         "arm64",
				OCIRef:       "ghcr.io/svyourmom/hpc-cuda:24.04",
				Tags:         []string{},
				RequiredTags: []string{},
			},
		},
		{
			name: "tag normalization: case, missing #, whitespace, dupes, empties",
			yaml: "name: mixed-tags\n" +
				"arch: x86_64\n" +
				"source:\n" +
				"  containerfile: ./Containerfile\n" +
				"tags:\n" +
				"  - NVIDIA\n" +
				"  - \"#cuda\"\n" +
				"  - \"  infiniband  \"\n" +
				"  - nvidia\n" +
				"  - \"\"\n" +
				"required_tags:\n" +
				"  - \"#NVIDIA\"\n",
			want: Manifest{
				Name:          "mixed-tags",
				Arch:          "x86_64",
				Containerfile: "./Containerfile",
				Tags:          []string{"#nvidia", "#cuda", "#infiniband"},
				RequiredTags:  []string{"#nvidia"},
			},
		},
		{
			name: "arch case-insensitive, trimmed",
			yaml: "name: arch-case\narch: \"  ARM64 \"\nsource:\n  oci_ref: example.com/img:1\n",
			want: Manifest{
				Name:         "arch-case",
				Arch:         "arm64",
				OCIRef:       "example.com/img:1",
				Tags:         []string{},
				RequiredTags: []string{},
			},
		},
		{
			name: "negative priority allowed",
			yaml: "name: low-prio\narch: x86_64\npriority: -5\nsource:\n  containerfile: Containerfile\n",
			want: Manifest{
				Name:          "low-prio",
				Arch:          "x86_64",
				Priority:      -5,
				Containerfile: "Containerfile",
				Tags:          []string{},
				RequiredTags:  []string{},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseManifest([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("ParseManifest: %v", err)
			}
			if !reflect.DeepEqual(*got, tc.want) {
				t.Errorf("manifest mismatch:\n got: %+v\nwant: %+v", *got, tc.want)
			}
		})
	}
}

func TestParseManifestInvalid(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "missing name", yaml: "arch: x86_64\nsource:\n  oci_ref: x:1\n", wantErr: "name is required"},
		{name: "empty name", yaml: "name: \"  \"\narch: x86_64\nsource:\n  oci_ref: x:1\n", wantErr: "name is required"},
		{name: "missing arch", yaml: "name: no-arch\nsource:\n  oci_ref: x:1\n", wantErr: "arch"},
		{name: "unknown arch", yaml: "name: bad-arch\narch: riscv64\nsource:\n  oci_ref: x:1\n", wantErr: `arch "riscv64" is invalid`},
		{name: "no source block", yaml: "name: no-source\narch: x86_64\n", wantErr: "source.containerfile or source.oci_ref is required"},
		{name: "empty source values", yaml: "name: empty-source\narch: x86_64\nsource:\n  containerfile: \"\"\n  oci_ref: \"\"\n", wantErr: "source.containerfile or source.oci_ref is required"},
		{name: "both sources", yaml: "name: both\narch: x86_64\nsource:\n  containerfile: ./Containerfile\n  oci_ref: x:1\n", wantErr: "mutually exclusive"},
		{name: "yaml syntax error", yaml: "name: [unclosed\n", wantErr: "parse image.yaml"},
		{name: "priority not an int", yaml: "name: bad-prio\narch: x86_64\npriority: high\nsource:\n  oci_ref: x:1\n", wantErr: "parse image.yaml"},
		{name: "tags not a list", yaml: "name: bad-tags\narch: x86_64\nsource:\n  oci_ref: x:1\ntags: nvidia\n", wantErr: "parse image.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseManifest([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("ParseManifest(%q): expected error, got nil", tc.yaml)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestParseManifestFileMissing(t *testing.T) {
	_, err := ParseManifestFile(filepath.Join(t.TempDir(), "nope", "image.yaml"))
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !errors.Is(err, os.ErrNotExist) && !strings.Contains(err.Error(), "no such file") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestManifestImageTags(t *testing.T) {
	m := &Manifest{
		Tags:         []string{"#nvidia", "#cuda", "#infiniband"},
		RequiredTags: []string{"#nvidia", "#required-only"},
	}
	got := m.ImageTags("img-1")
	want := []core.ImageTag{
		{ImageID: "img-1", Tag: "#nvidia", Required: true},
		{ImageID: "img-1", Tag: "#cuda", Required: false},
		{ImageID: "img-1", Tag: "#infiniband", Required: false},
		{ImageID: "img-1", Tag: "#required-only", Required: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ImageTags mismatch:\n got: %+v\nwant: %+v", got, want)
	}

	empty := &Manifest{}
	if tags := empty.ImageTags(""); tags == nil || len(tags) != 0 {
		t.Errorf("ImageTags on empty manifest = %#v, want empty non-nil", tags)
	}
}
