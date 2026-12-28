package builder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// fakes_test.go holds the hermetic test doubles shared by the package
// tests: a scriptable CommandRunner, a recording Store, and helpers that
// build real OCI layouts / layer tars on disk so extraction is exercised
// against genuine fixtures (no network, no container tooling —
// docs/WORK_PLAN.md §4 Track 2A exit gate).

// --- CommandRunner double ---------------------------------------------------

// fakeCall is one recorded CommandRunner invocation.
type fakeCall struct {
	Name string
	Args []string
}

// fakeRunner is a scriptable CommandRunner: every call is recorded and
// delegated to fn, which may inspect or modify the filesystem (e.g. the
// skopeo fixture creates a real OCI layout) and may fail on demand.
type fakeRunner struct {
	mu    sync.Mutex
	calls []fakeCall
	fn    func(ctx context.Context, name string, args []string) ([]byte, error)
}

// Run implements CommandRunner by delegating to Output.
func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) error {
	_, err := f.Output(ctx, name, args...)
	return err
}

// Output implements CommandRunner with call recording + scripting.
func (f *fakeRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{Name: name, Args: append([]string(nil), args...)})
	f.mu.Unlock()
	if f.fn == nil {
		return nil, fmt.Errorf("fakeRunner: unexpected call %s %s", name, strings.Join(args, " "))
	}
	return f.fn(ctx, name, args)
}

// callCount returns how many times name was invoked.
func (f *fakeRunner) callCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Name == name {
			n++
		}
	}
	return n
}

// hasCall reports whether name was invoked with an argument list containing
// every string in want.
func (f *fakeRunner) hasCall(name string, want ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.Name != name {
			continue
		}
		if allArgsContain(c.Args, want) {
			return true
		}
	}
	return false
}

func allArgsContain(args, want []string) bool {
	for _, w := range want {
		found := false
		for _, a := range args {
			if a == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// --- Store double -------------------------------------------------------------

// storePatch is one recorded UpdateImageBuild call.
type storePatch struct {
	ID    string
	Patch core.ImageBuildPatch
}

// fakeStore records build patches. Only UpdateImageBuild is exercised by
// the builder; the embedded nil core.Store makes any other store call
// panic loudly, which is how the tests assert that EnsureDefault never
// touches the database (builtin images are not rows — core.ImageSource).
type fakeStore struct {
	core.Store

	mu             sync.Mutex
	patches        []storePatch
	updateErr      error
	readyUpdateErr error
}

// UpdateImageBuild implements core.Store.
func (s *fakeStore) UpdateImageBuild(_ context.Context, id string, patch core.ImageBuildPatch) (*core.Image, error) {
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	if s.readyUpdateErr != nil && patch.Status != nil && *patch.Status == core.BuildReady {
		return nil, s.readyUpdateErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patches = append(s.patches, storePatch{ID: id, Patch: patch})
	return &core.Image{ID: id}, nil
}

// statuses returns the recorded non-nil Status values, in order.
func (s *fakeStore) statuses() []core.BuildStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.BuildStatus
	for _, p := range s.patches {
		if p.Patch.Status != nil {
			out = append(out, *p.Patch.Status)
		}
	}
	return out
}

// lastPatch returns the most recent recorded patch.
func (s *fakeStore) lastPatch(t *testing.T) storePatch {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.patches) == 0 {
		t.Fatal("fakeStore: no patches recorded")
	}
	return s.patches[len(s.patches)-1]
}

// --- OCI layout fixtures ------------------------------------------------------

// tarEntry is one entry of a fixture layer tar.
type tarEntry struct {
	Name     string
	Body     string
	Mode     int64
	Typeflag byte // tar.TypeReg / TypeSymlink / TypeLink / TypeDir; "" → regular
	Linkname string
}

// writeLayerTar builds a tar (optionally gzip-compressed) of entries,
// writes it as a blob under dir/blobs/sha256/, and returns its digest.
func writeLayerTar(t *testing.T, dir string, compress bool, entries ...tarEntry) string {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, e := range entries {
		tf := e.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.Name,
			Mode:     e.Mode,
			Size:     int64(len(e.Body)),
			Typeflag: tf,
			Linkname: e.Linkname,
		}
		if tf == tar.TypeReg && hdr.Mode == 0 {
			hdr.Mode = 0o644
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", e.Name, err)
		}
		if tf == tar.TypeReg {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				t.Fatalf("write tar body %s: %v", e.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	payload := raw.Bytes()
	if compress {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		if _, err := zw.Write(payload); err != nil {
			t.Fatalf("gzip: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		payload = gz.Bytes()
	}
	return writeBlob(t, dir, payload)
}

// writeBlob writes payload under dir/blobs/sha256/<hex> and returns its
// "sha256:<hex>" digest.
func writeBlob(t *testing.T, dir string, payload []byte) string {
	t.Helper()
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])
	blobDir := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blobDir, hexSum), payload, 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	return "sha256:" + hexSum
}

// writeJSONBlob marshals v into a blob and returns its digest.
func writeJSONBlob(t *testing.T, dir string, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal blob: %v", err)
	}
	return writeBlob(t, dir, raw)
}

// writeIndex writes index.json referencing desc.
func writeIndex(t *testing.T, dir string, descs ...ociDescriptor) {
	t.Helper()
	idx := ociIndex{Manifests: descs}
	raw, err := json.Marshal(idx)
	if err != nil {
		t.Fatalf("marshal index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), raw, 0o644); err != nil {
		t.Fatalf("write index.json: %v", err)
	}
}

// writeSingleManifestLayout writes an OCI layout at dir with one image
// manifest over the given layer digests; returns the manifest digest.
func writeSingleManifestLayout(t *testing.T, dir string, layerDigests ...string) string {
	t.Helper()
	var layers []ociLayerDescriptor
	for _, d := range layerDigests {
		layers = append(layers, ociLayerDescriptor{
			MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
			Digest:    d,
		})
	}
	mDigest := writeJSONBlob(t, dir, ociManifest{
		MediaType: "application/vnd.oci.image.manifest.v1+json",
		Layers:    layers,
	})
	writeIndex(t, dir, ociDescriptor{
		MediaType: "application/vnd.oci.image.manifest.v1+json",
		Digest:    mDigest,
	})
	return mDigest
}

// listEntry is one manifest-list entry of a fixture layout.
type listEntry struct {
	Arch   string // OCI architecture; "" omits the platform block
	Digest string // image manifest digest
}

// writeListLayout writes an OCI layout at dir whose index points at a
// manifest list with one entry per listEntry, each over a single tar layer
// whose only file holds "layer-for-<arch>".
func writeListLayout(t *testing.T, dir string, entries ...listEntry) {
	t.Helper()
	var descs []ociDescriptor
	for _, e := range entries {
		layer := writeLayerTar(t, dir, false,
			tarEntry{Name: "layer.txt", Body: "layer-for-" + e.Arch, Mode: 0o644})
		mDigest := writeSingleManifestLayout(t, dir, layer)
		d := ociDescriptor{
			MediaType: "application/vnd.oci.image.manifest.v1+json",
			Digest:    mDigest,
		}
		if e.Arch != "" {
			d.Platform = &ociPlatform{OS: "linux", Architecture: e.Arch}
		}
		descs = append(descs, d)
	}
	// Wrap the per-arch manifests in one manifest list.
	listDigest := writeJSONBlob(t, dir, ociIndex{Manifests: descs})
	writeIndex(t, dir, ociDescriptor{
		MediaType: "application/vnd.oci.image.index.v1+json",
		Digest:    listDigest,
	})
}

// --- pipeline fixture handlers --------------------------------------------------

// standardLayerEntries is the fixture rootfs used by the skopeo fake: a
// kernel, an initrd, and ordinary rootfs content.
func standardLayerEntries() []tarEntry {
	return []tarEntry{
		{Name: "boot/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "boot/vmlinuz", Body: "KERNEL-CONTENT", Mode: 0o755},
		{Name: "boot/initrd.img-6.6.0", Body: "INITRD-CONTENT", Mode: 0o644},
		{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "etc/os-release", Body: "NAME=fastfarm-test", Mode: 0o644},
	}
}

// makeOCILayout writes a standard fixture OCI layout at the oci: target of
// a skopeo copy invocation (last argument).
func makeOCILayout(t *testing.T, args []string) error {
	t.Helper()
	target := args[len(args)-1]
	dir, ok := strings.CutPrefix(target, "oci:")
	if !ok {
		return fmt.Errorf("skopeo copy: target %q is not an oci: layout", target)
	}
	layer := writeLayerTar(t, dir, true, standardLayerEntries()...)
	writeSingleManifestLayout(t, dir, layer)
	return nil
}

// makeSquashfsFile writes a non-empty placeholder at the mksquashfs
// destination (second argument).
func makeSquashfsFile(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("mksquashfs: expected <src> <dst>, got %v", args)
	}
	return os.WriteFile(args[1], []byte("sqsh-fixture"), 0o644)
}

// scriptOCIPull returns a fakeRunner fn scripting the skopeo + mksquashfs
// calls of a successful OCI build.
func scriptOCIPull(t *testing.T) func(ctx context.Context, name string, args []string) ([]byte, error) {
	t.Helper()
	return func(_ context.Context, name string, args []string) ([]byte, error) {
		switch name {
		case "skopeo":
			if len(args) > 0 && args[0] == "inspect" {
				return []byte(`{"Name":"test","Digest":"sha256:1111222233334444"}`), nil
			}
			if len(args) > 0 && args[0] == "copy" {
				return []byte("Copying push 100% |..."), makeOCILayout(t, args)
			}
		case "mksquashfs":
			return []byte("squashfs-tools: zstd compression\n"), makeSquashfsFile(args)
		}
		return nil, fmt.Errorf("fakeRunner: unexpected %s %v", name, args)
	}
}

// scriptBuildahPull returns a fakeRunner fn scripting a successful
// buildah Containerfile build: bud → from → mount (materialising a real
// rootfs fixture at a mountpoint) → umount/rm teardown.
func scriptBuildahPull(t *testing.T) func(ctx context.Context, name string, args []string) ([]byte, error) {
	t.Helper()
	return func(_ context.Context, name string, args []string) ([]byte, error) {
		if name == "mksquashfs" {
			return []byte("squashfs-tools: zstd compression\n"), makeSquashfsFile(args)
		}
		if name != "buildah" || len(args) == 0 {
			return nil, fmt.Errorf("fakeRunner: unexpected %s %v", name, args)
		}
		switch args[0] {
		case "bud":
			return []byte("STEP 1/1: FROM docker.io/library/alpine:latest\nCOMMIT test-image\n"), nil
		case "from":
			return []byte("Getting image source signatures\nCopying blob done\nworking-ctr-123\n"), nil
		case "mount":
			ctr := args[1]
			mp, err := os.MkdirTemp(t.TempDir(), "mount-"+ctr+"-")
			if err != nil {
				return nil, err
			}
			entries := standardLayerEntries()
			// A usr-merge symlink that must survive copyRootFS.
			entries = append(entries, tarEntry{Name: "sbin", Typeflag: tar.TypeSymlink, Linkname: "usr/sbin"})
			if err := applyEntriesForFixture(mp, entries); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Join(mp, "usr", "sbin"), 0o755); err != nil {
				return nil, err
			}
			return []byte(mp + "\n"), nil
		case "umount", "rm":
			return nil, nil
		}
		return nil, fmt.Errorf("fakeRunner: unexpected buildah %v", args)
	}
}

// applyEntriesForFixture materialises tarEntry values directly on disk
// (the fast path for fake mountpoints; extraction itself is covered by
// the oci tests against real tars).
func applyEntriesForFixture(root string, entries []tarEntry) error {
	for _, e := range entries {
		target := filepath.Join(root, e.Name)
		switch e.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeSymlink:
			_ = os.Remove(target)
			if err := os.Symlink(e.Linkname, target); err != nil {
				return err
			}
		default:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(e.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(target, []byte(e.Body), mode); err != nil {
				return err
			}
		}
	}
	return nil
}

// readFile helper for assertions.
func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

// dataDirEntries returns the sorted top-level names of dir.
func dataDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read data dir: %v", err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// --- Logger capture ---------------------------------------------------------------

// captureLog redirects the stdlib logger into a buffer and returns it
// (restored on cleanup), so tests can assert on teed server-log lines. The
// production tee target is the logring ring via cmd/fastfarm's
// log.SetOutput(io.MultiWriter(os.Stderr, ring)); these tests assert on the
// lines the builder tees before that fan-out. Package tests run sequentially,
// so the global redirect is safe.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetFlags(0) // captured lines stay exact (no date/time prefix)
	log.SetOutput(&buf)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
	})
	return &buf
}
