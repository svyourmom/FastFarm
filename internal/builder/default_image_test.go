package builder

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// prepareDefaultArtifacts writes a valid set of default-image artifacts
// under dataDir/default so the EnsureDefault fast path applies.
func prepareDefaultArtifacts(t *testing.T, dataDir string) string {
	t.Helper()
	dir := filepath.Join(dataDir, DefaultImageID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		artifactKernel: "K",
		artifactInitrd: "I",
		artifactRootfs: "R",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestEnsureDefaultNoSource(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{}
	b := newTestBuilder(t, store, runner)

	_, err := b.EnsureDefault(context.Background())
	if !errors.Is(err, ErrNoDefaultSource) {
		t.Fatalf("err = %v, want ErrNoDefaultSource", err)
	}
	// Builtin images are not store rows: the database must stay untouched.
	if len(store.patches) != 0 {
		t.Errorf("EnsureDefault touched the store: %d patches", len(store.patches))
	}
	if runner.callCount("skopeo")+runner.callCount("buildah")+runner.callCount("mksquashfs") != 0 {
		t.Error("EnsureDefault ran external commands without a source")
	}
	if entries := dataDirEntries(t, dataDirOf(b)); len(entries) != 0 {
		t.Errorf("data dir not clean: %v", entries)
	}
}

func TestEnsureDefaultFastPathIdempotent(t *testing.T) {
	store := &fakeStore{}
	// Any runner call fails the test implicitly: the fast path must not
	// invoke external binaries at all.
	runner := &fakeRunner{fn: func(_ context.Context, name string, _ []string) ([]byte, error) {
		t.Errorf("unexpected external command %s during fast path", name)
		return nil, nil
	}}
	b := newTestBuilder(t, store, runner)
	finalDir := prepareDefaultArtifacts(t, dataDirOf(b))

	for i := 0; i < 2; i++ {
		img, err := b.EnsureDefault(context.Background())
		if err != nil {
			t.Fatalf("call %d: EnsureDefault: %v", i+1, err)
		}
		if img.ID != DefaultImageID || img.Name != DefaultImageName {
			t.Errorf("call %d: record ID/Name = %q/%q", i+1, img.ID, img.Name)
		}
		if img.BuildStatus != core.BuildReady {
			t.Errorf("call %d: BuildStatus = %q, want ready", i+1, img.BuildStatus)
		}
		if !img.IsDefault || !img.Enabled {
			t.Errorf("call %d: IsDefault/Enabled = %v/%v, want true/true", i+1, img.IsDefault, img.Enabled)
		}
		if img.KernelPath != filepath.Join(finalDir, artifactKernel) ||
			img.InitrdPath != filepath.Join(finalDir, artifactInitrd) ||
			img.RootfsPath != filepath.Join(finalDir, artifactRootfs) {
			t.Errorf("call %d: artifact paths = %q/%q/%q", i+1, img.KernelPath, img.InitrdPath, img.RootfsPath)
		}
	}
	if len(store.patches) != 0 {
		t.Errorf("fast path touched the store: %d patches", len(store.patches))
	}
}

func TestEnsureDefaultPartialArtifactsTriggerRebuild(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptOCIPull(t)}
	b := newTestBuilder(t, store, runner, WithDefaultSource("alpine:latest"))
	dataDir := dataDirOf(b)

	// A half-prepared default dir (e.g. interrupted previous launch) must
	// be rebuilt, not treated as ready.
	dir := filepath.Join(dataDir, DefaultImageID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, artifactKernel), []byte("STALE"), 0o644); err != nil {
		t.Fatal(err)
	}

	img, err := b.EnsureDefault(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	if img.BuildStatus != core.BuildReady {
		t.Errorf("BuildStatus = %q, want ready", img.BuildStatus)
	}
	if got := readFile(t, img.KernelPath); got != "KERNEL-CONTENT" {
		t.Errorf("vmlinuz = %q, want the freshly built kernel", got)
	}
	for _, name := range dataDirEntries(t, dataDir) {
		if name != DefaultImageID {
			t.Errorf("leftover directory %q", name)
		}
	}
}

func TestEnsureDefaultOCI(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptOCIPull(t)}
	b := newTestBuilder(t, store, runner, WithDefaultSource("ghcr.io/fastfarm/starter:latest"))

	img, err := b.EnsureDefault(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	if !runner.hasCall("skopeo", "copy") {
		t.Error("OCI source did not invoke skopeo copy")
	}
	if runner.callCount("buildah") != 0 {
		t.Error("OCI source unexpectedly invoked buildah")
	}
	assertDefaultArtifacts(t, img)
	// Synthetic record: never a store row.
	if len(store.patches) != 0 {
		t.Errorf("EnsureDefault touched the store: %d patches", len(store.patches))
	}
}

func TestEnsureDefaultContainerfile(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptBuildahPull(t)}
	cfPath := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM alpine:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newTestBuilder(t, store, runner, WithDefaultSource(cfPath))

	img, err := b.EnsureDefault(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	if !runner.hasCall("buildah", "bud") {
		t.Error("Containerfile source did not invoke buildah bud")
	}
	if runner.callCount("skopeo") != 0 {
		t.Error("Containerfile source unexpectedly invoked skopeo")
	}
	assertDefaultArtifacts(t, img)
	if len(store.patches) != 0 {
		t.Errorf("EnsureDefault touched the store: %d patches", len(store.patches))
	}
}

func TestEnsureDefaultFailureLeavesNothing(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: func(_ context.Context, name string, _ []string) ([]byte, error) {
		return nil, errors.New("exit status 1")
	}}
	b := newTestBuilder(t, store, runner, WithDefaultSource("alpine:latest"))

	_, err := b.EnsureDefault(context.Background())
	if err == nil {
		t.Fatal("EnsureDefault = nil, want failure")
	}
	if _, err := os.Lstat(filepath.Join(dataDirOf(b), DefaultImageID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed prepare published a default dir: %v", err)
	}
	for _, name := range dataDirEntries(t, dataDirOf(b)) {
		if strings.Contains(name, ".tmp-") {
			t.Errorf("staging left behind: %q", name)
		}
	}
	if len(store.patches) != 0 {
		t.Errorf("failed prepare touched the store: %d patches", len(store.patches))
	}
}

func TestEnsureDefaultConcurrent(t *testing.T) {
	store := &fakeStore{}
	var buildCalls int
	runner := &fakeRunner{fn: func(ctx context.Context, name string, args []string) ([]byte, error) {
		if name == "skopeo" && len(args) > 0 && args[0] == "copy" {
			// Only reached while the defaultMu serialisation holds, so this
			// counter needs no extra lock.
			buildCalls++
		}
		return scriptOCIPull(t)(ctx, name, args)
	}}
	b := newTestBuilder(t, store, runner, WithDefaultSource("alpine:latest"))

	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			_, err := b.EnsureDefault(context.Background())
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent EnsureDefault: %v", err)
		}
	}
	// The mutex serialization must have built the image exactly once.
	if buildCalls != 1 {
		t.Errorf("skopeo copy ran %d times, want exactly 1", buildCalls)
	}
}

// assertDefaultArtifacts verifies the record's paths point at real,
// non-empty files.
func assertDefaultArtifacts(t *testing.T, img *core.Image) {
	t.Helper()
	for _, p := range []string{img.KernelPath, img.InitrdPath, img.RootfsPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if fi.Size() == 0 {
			t.Errorf("%s is empty", p)
		}
	}
}
