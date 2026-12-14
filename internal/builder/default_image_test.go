package builder

import (
	"context"
	"errors"
	"fmt"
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
		if !img.IsDefault || !img.Enabled || img.Source != core.SourceBuiltin {
			t.Errorf("call %d: IsDefault/Enabled/Source = %v/%v/%q, want true/true/builtin", i+1, img.IsDefault, img.Enabled, img.Source)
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

// TestEnsureDefaultTeesToServerLog covers docs/PLANS/logs-page.md Track B:
// every EnsureDefault buildLog line (command lines plus the failing tool's
// combined output) is teed to the server logger, so a failed default-image
// build — e.g. buildah exit 125 — is diagnosable from docker logs / the
// Logs page instead of dying with the error.
func TestEnsureDefaultTeesToServerLog(t *testing.T) {
	// The Containerfile branch needs an existing source file.
	cf := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cf, []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logBuf := captureLog(t)
	cause := errors.New("exit status 125")
	runner := &fakeRunner{fn: func(_ context.Context, name string, args []string) ([]byte, error) {
		if name == "buildah" && len(args) > 0 && args[0] == "bud" {
			return []byte("STEP 1/1: COMMIT\nerror: exit status 125\n"), cause
		}
		return nil, fmt.Errorf("fakeRunner: unexpected %s %v", name, args)
	}}
	b := newTestBuilder(t, &fakeStore{}, runner, WithDefaultSource(cf))

	if _, err := b.EnsureDefault(context.Background()); !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the wrapped exit-125 cause", err)
	}

	got := logBuf.String()
	for _, want := range []string{
		"default-image: $ buildah bud",
		"default-image:   STEP 1/1: COMMIT",
		"default-image:   error: exit status 125",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("server log missing %q:\n%s", want, got)
		}
	}
}

func TestEnsureDefaultRebuildsWhenContainerfileChanges(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptBuildahPull(t)}
	cfPath := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM alpine:3.20\nRUN echo v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newTestBuilder(t, store, runner, WithDefaultSource(cfPath))

	// 1st call builds and writes .source-sha256.
	img, err := b.EnsureDefault(context.Background())
	if err != nil {
		t.Fatalf("first EnsureDefault: %v", err)
	}
	if img.Source != core.SourceBuiltin {
		t.Errorf("Source = %q, want %q", img.Source, core.SourceBuiltin)
	}
	callsAfterFirst := runner.callCount("buildah")
	if callsAfterFirst == 0 || !runner.hasCall("buildah", "bud") {
		t.Fatalf("after 1st build: buildah calls = %d, want buildah bud to have run", callsAfterFirst)
	}
	stamp1 := readFile(t, filepath.Join(dataDirOf(b), DefaultImageID, defaultSourceStampFile))
	if !strings.HasPrefix(stamp1, "file:") {
		t.Fatalf("stamp1 = %q, want file:<sha256>", stamp1)
	}

	// 2nd call with unchanged Containerfile hits fast path (no new buildah calls).
	if _, err := b.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("second EnsureDefault: %v", err)
	}
	if got := runner.callCount("buildah"); got != callsAfterFirst {
		t.Fatalf("after 2nd call (unchanged): buildah calls = %d, want %d", got, callsAfterFirst)
	}

	// Updating Containerfile invalidates the stamp and triggers a rebuild.
	if err := os.WriteFile(cfPath, []byte("FROM alpine:3.20\nRUN echo v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := b.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("third EnsureDefault: %v", err)
	}
	if got := runner.callCount("buildah"); got != callsAfterFirst*2 {
		t.Fatalf("after Containerfile edit: buildah calls = %d, want %d", got, callsAfterFirst*2)
	}
	stamp2 := readFile(t, filepath.Join(dataDirOf(b), DefaultImageID, defaultSourceStampFile))
	if stamp2 == stamp1 {
		t.Errorf("stamp did not change after Containerfile update (%q)", stamp2)
	}
}

func TestEnsureDefaultRebuildsWhenStampMissing(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptBuildahPull(t)}
	cfPath := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM alpine:3.20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newTestBuilder(t, store, runner, WithDefaultSource(cfPath))

	// Simulate a pre-stamp /data/images/default/ directory from an older release.
	prepareDefaultArtifacts(t, dataDirOf(b))

	img, err := b.EnsureDefault(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	if !runner.hasCall("buildah", "bud") {
		t.Error("missing .source-sha256 did not trigger rebuild")
	}
	if got := readFile(t, img.KernelPath); got != "KERNEL-CONTENT" {
		t.Errorf("vmlinuz = %q, want freshly built kernel", got)
	}
}

func TestEnsureDefaultRebuildsWhenOCIRefChanges(t *testing.T) {
	store := &fakeStore{}
	dataDir := t.TempDir()

	r1 := &fakeRunner{fn: scriptOCIPull(t)}
	b1 := New(store, WithDataDir(dataDir), WithCommandRunner(r1), WithDefaultSource("ghcr.io/fastfarm/starter:v1"))
	if _, err := b1.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("v1 EnsureDefault: %v", err)
	}
	if !r1.hasCall("skopeo", "copy") {
		t.Fatal("v1 did not run skopeo copy")
	}

	// Same ref hits fast path.
	r2 := &fakeRunner{fn: scriptOCIPull(t)}
	b2 := New(store, WithDataDir(dataDir), WithCommandRunner(r2), WithDefaultSource("ghcr.io/fastfarm/starter:v1"))
	if _, err := b2.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("v1 repeat EnsureDefault: %v", err)
	}
	if r2.callCount("skopeo") != 0 {
		t.Errorf("unchanged OCI ref unexpectedly ran skopeo (%d calls)", r2.callCount("skopeo"))
	}

	// New ref triggers rebuild.
	r3 := &fakeRunner{fn: scriptOCIPull(t)}
	b3 := New(store, WithDataDir(dataDir), WithCommandRunner(r3), WithDefaultSource("ghcr.io/fastfarm/starter:v2"))
	if _, err := b3.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("v2 EnsureDefault: %v", err)
	}
	if !r3.hasCall("skopeo", "copy") {
		t.Error("updated OCI ref did not trigger rebuild")
	}
}
