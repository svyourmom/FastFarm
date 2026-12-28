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

func TestEnsureDefaultServerLogOutputMode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		always     bool
		wantOutput bool
	}{
		{name: "failure mode success", always: false, wantOutput: false},
		{name: "always mode success", always: true, wantOutput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureLog(t)
			b := newTestBuilder(t, &fakeStore{}, &fakeRunner{fn: scriptOCIPull(t)},
				WithDefaultSource("alpine:latest"), WithLogOutputAlways(tc.always))
			if _, err := b.EnsureDefault(context.Background()); err != nil {
				t.Fatalf("EnsureDefault: %v", err)
			}
			got := logBuf.String()
			if !strings.Contains(got, "default-image: $ skopeo copy") {
				t.Errorf("server log missing command line:\n%s", got)
			}
			if gotOutput := strings.Contains(got, "default-image:   Copying push 100%"); gotOutput != tc.wantOutput {
				t.Errorf("subprocess output logged = %t, want %t:\n%s", gotOutput, tc.wantOutput, got)
			}
		})
	}
}

func TestEnsureDefaultLogsPhaseMessages(t *testing.T) {
	cf := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cf, []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logBuf := captureLog(t)
	b := newTestBuilder(t, &fakeStore{}, &fakeRunner{fn: scriptBuildahPull(t)}, WithDefaultSource(cf))
	if _, err := b.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	got := logBuf.String()
	for _, want := range []string{
		"default-image: copying container rootfs from",
		"default-image: extracted kernel",
		"default-image: extracted initrd",
		"default-image: removed unpacked rootfs",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("server log missing phase message %q:\n%s", want, got)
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

// writeDefaultBundle writes a complete prebuilt default bundle for arch at
// <bundlesDir>/default/<arch>/ (three artifacts + optional .source-sha256,
// exactly as CI's bundles job ships them) and returns the bundle dir.
func writeDefaultBundle(t *testing.T, bundlesDir, arch, stamp string) string {
	t.Helper()
	dir := filepath.Join(bundlesDir, "default", arch)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		artifactKernel: "KERNEL-" + arch,
		artifactInitrd: "INITRD-" + arch,
		artifactRootfs: "ROOTFS-" + arch,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if stamp != "" {
		if err := os.WriteFile(filepath.Join(dir, defaultSourceStampFile), []byte(stamp+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// noBuildRunner fails any external command: bundle seeding must be a pure
// copy, so every fakeRunner call is a test failure.
func noBuildRunner(t *testing.T) *fakeRunner {
	t.Helper()
	return &fakeRunner{fn: func(_ context.Context, name string, _ []string) ([]byte, error) {
		t.Errorf("bundle seeding unexpectedly ran external command %s", name)
		return nil, fmt.Errorf("unexpected %s", name)
	}}
}

// TestEnsureDefaultsSeedsBothArchBundles verifies the mixed-arch Track B
// happy path: complete bundles for both supported arches seed one record
// each (copy-only, no buildah/skopeo/mksquashfs), in core.SupportedArches
// order, with per-arch IDs, kernel args, and artifacts on disk.
func TestEnsureDefaultsSeedsBothArchBundles(t *testing.T) {
	store := &fakeStore{}
	runner := noBuildRunner(t)
	bundlesDir := t.TempDir()
	writeDefaultBundle(t, bundlesDir, core.ArchX86_64, "ci:x86_64-v1")
	writeDefaultBundle(t, bundlesDir, core.ArchARM64, "ci:arm64-v1")

	b := newTestBuilder(t, store, runner, WithBundlesDir(bundlesDir))

	imgs, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefaults: %v", err)
	}
	if len(imgs) != len(core.SupportedArches) {
		t.Fatalf("got %d records, want %d", len(imgs), len(core.SupportedArches))
	}
	for i, arch := range core.SupportedArches {
		img := imgs[i]
		id := DefaultImageIDForArch(arch)
		if img.ID != id || img.Name != id {
			t.Errorf("record %d ID/Name = %q/%q, want %q/%q", i, img.ID, img.Name, id, id)
		}
		if img.Arch != arch {
			t.Errorf("record %d Arch = %q, want %q", i, img.Arch, arch)
		}
		if want := defaultKernelArgsForArch(arch); img.KernelArgs != want {
			t.Errorf("record %d KernelArgs = %q, want %q", i, img.KernelArgs, want)
		}
		if img.BuildStatus != core.BuildReady || !img.IsDefault || !img.Enabled || img.Source != core.SourceBuiltin {
			t.Errorf("record %d status/default/enabled/source = %q/%v/%v/%q", i, img.BuildStatus, img.IsDefault, img.Enabled, img.Source)
		}
		// Artifacts copied verbatim from the bundle, plus the bundle stamp.
		finalDir := filepath.Join(dataDirOf(b), id)
		if got := readFile(t, filepath.Join(finalDir, artifactKernel)); got != "KERNEL-"+arch {
			t.Errorf("%s vmlinuz = %q, want bundle content", id, got)
		}
		if got := readFile(t, filepath.Join(finalDir, defaultSourceStampFile)); strings.TrimSpace(got) != "ci:"+arch+"-v1" {
			t.Errorf("%s stamp = %q, want the bundle's shipped stamp", id, got)
		}
		assertDefaultArtifacts(t, img)
	}
	if len(store.patches) != 0 {
		t.Errorf("EnsureDefaults touched the store: %d patches", len(store.patches))
	}
	if runner.callCount("skopeo")+runner.callCount("buildah")+runner.callCount("mksquashfs") != 0 {
		t.Error("bundle seeding ran external build commands")
	}
}

// TestEnsureDefaultsFastPathZeroCopy verifies the bundle stamp short-circuit:
// a second launch with an unchanged bundle copies nothing (the published dir
// keeps its content even if the bundle files change under the same stamp).
func TestEnsureDefaultsFastPathZeroCopy(t *testing.T) {
	store := &fakeStore{}
	runner := noBuildRunner(t)
	bundlesDir := t.TempDir()
	writeDefaultBundle(t, bundlesDir, core.ArchARM64, "ci:arm64-v1")

	b := newTestBuilder(t, store, runner, WithBundlesDir(bundlesDir))
	imgs, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("first EnsureDefaults: %v", err)
	}
	finalDir := filepath.Join(dataDirOf(b), imgs[0].ID)

	// Mutate the bundle artifacts but keep the shipped stamp: the stamp
	// match must win and nothing be recopied.
	if err := os.WriteFile(filepath.Join(bundlesDir, "default", core.ArchARM64, artifactKernel),
		[]byte("MUTATED"), 0o644); err != nil {
		t.Fatal(err)
	}
	imgs2, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("second EnsureDefaults: %v", err)
	}
	if len(imgs2) != 1 || imgs2[0].ID != imgs[0].ID {
		t.Fatalf("second call records = %+v, want the same single record", imgs2)
	}
	if got := readFile(t, filepath.Join(finalDir, artifactKernel)); got != "KERNEL-"+core.ArchARM64 {
		t.Errorf("vmlinuz = %q, want the originally copied bundle content (zero-copy fast path)", got)
	}
}

// TestEnsureDefaultsStampChangeReseeds verifies that a changed bundle stamp
// (e.g. CI rebuilt the bundle with a new recipe input digest) invalidates
// the seeded dir and triggers a fresh copy.
func TestEnsureDefaultsStampChangeReseeds(t *testing.T) {
	store := &fakeStore{}
	runner := noBuildRunner(t)
	bundlesDir := t.TempDir()
	bundleDir := writeDefaultBundle(t, bundlesDir, core.ArchX86_64, "ci:x86_64-v1")

	b := newTestBuilder(t, store, runner, WithBundlesDir(bundlesDir))
	imgs, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("first EnsureDefaults: %v", err)
	}
	finalDir := filepath.Join(dataDirOf(b), imgs[0].ID)

	// CI ships an updated bundle: new stamp + new artifact content.
	if err := os.WriteFile(filepath.Join(bundleDir, defaultSourceStampFile), []byte("ci:x86_64-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, artifactKernel), []byte("KERNEL-V2"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := b.EnsureDefaults(context.Background()); err != nil {
		t.Fatalf("second EnsureDefaults: %v", err)
	}
	if got := readFile(t, filepath.Join(finalDir, artifactKernel)); got != "KERNEL-V2" {
		t.Errorf("vmlinuz = %q, want the re-seeded bundle content", got)
	}
	if got := readFile(t, filepath.Join(finalDir, defaultSourceStampFile)); strings.TrimSpace(got) != "ci:x86_64-v2" {
		t.Errorf("stamp = %q, want ci:x86_64-v2", got)
	}
}

// TestEnsureDefaultsBundleWithoutStamp verifies the digest fallback stamp:
// a bundle shipped without .source-sha256 is stamped "bundle:<sha256>" over
// its three artifacts.
func TestEnsureDefaultsBundleWithoutStamp(t *testing.T) {
	store := &fakeStore{}
	runner := noBuildRunner(t)
	bundlesDir := t.TempDir()
	writeDefaultBundle(t, bundlesDir, core.ArchX86_64, "") // no shipped stamp

	b := newTestBuilder(t, store, runner, WithBundlesDir(bundlesDir))
	imgs, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefaults: %v", err)
	}
	got := readFile(t, filepath.Join(dataDirOf(b), imgs[0].ID, defaultSourceStampFile))
	if !strings.HasPrefix(strings.TrimSpace(got), "bundle:") {
		t.Errorf("stamp = %q, want bundle:<sha256>", got)
	}
	// Second launch: digest unchanged → zero-copy fast path, no error.
	if _, err := b.EnsureDefaults(context.Background()); err != nil {
		t.Fatalf("second EnsureDefaults: %v", err)
	}
}

// TestEnsureDefaultsSkipsIncompleteBundle verifies that a partial bundle
// (e.g. an interrupted CI copy) is skipped without failing the other arch.
func TestEnsureDefaultsSkipsIncompleteBundle(t *testing.T) {
	store := &fakeStore{}
	runner := noBuildRunner(t)
	bundlesDir := t.TempDir()
	writeDefaultBundle(t, bundlesDir, core.ArchARM64, "ci:arm64-v1")
	// Partial x86_64 bundle: initrd missing.
	partial := filepath.Join(bundlesDir, "default", core.ArchX86_64)
	if err := os.MkdirAll(partial, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, artifactKernel), []byte("K"), 0o644); err != nil {
		t.Fatal(err)
	}

	b := newTestBuilder(t, store, runner, WithBundlesDir(bundlesDir))
	imgs, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefaults: %v", err)
	}
	if len(imgs) != 1 || imgs[0].ID != DefaultImageIDForArch(core.ArchARM64) {
		t.Fatalf("records = %+v, want only the arm64 record", imgs)
	}
	if _, err := os.Lstat(filepath.Join(dataDirOf(b), DefaultImageIDForArch(core.ArchX86_64))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("partial bundle published a default dir: %v", err)
	}
}

// TestEnsureDefaultsFallbackNoSource verifies that with no usable bundles
// and no configured source, EnsureDefaults reports ErrNoDefaultSource (the
// pre-Track-B behavior for bare checkouts and dev runs).
func TestEnsureDefaultsFallbackNoSource(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{}
	b := newTestBuilder(t, store, runner, WithBundlesDir(t.TempDir())) // empty bundle tree

	_, err := b.EnsureDefaults(context.Background())
	if !errors.Is(err, ErrNoDefaultSource) {
		t.Fatalf("err = %v, want ErrNoDefaultSource", err)
	}
	if len(store.patches) != 0 {
		t.Errorf("failed EnsureDefaults touched the store: %d patches", len(store.patches))
	}
	if entries := dataDirEntries(t, dataDirOf(b)); len(entries) != 0 {
		t.Errorf("data dir not clean: %v", entries)
	}
}

// TestEnsureDefaultsFallbackBuildsHostArch verifies the bundle-less
// fallback: the host-arch default is built (never the legacy "default" ID)
// and stamped with the per-arch kernel args.
func TestEnsureDefaultsFallbackBuildsHostArch(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptOCIPull(t)}
	b := newTestBuilder(t, store, runner,
		WithDefaultSource("alpine:latest"),
		WithBundlesDir(t.TempDir()), // configured but empty
	)

	hostArch := core.HostArch()
	imgs, err := b.EnsureDefaults(context.Background())
	if err != nil {
		t.Fatalf("EnsureDefaults: %v", err)
	}
	if len(imgs) != 1 {
		t.Fatalf("got %d records, want 1", len(imgs))
	}
	img := imgs[0]
	id := DefaultImageIDForArch(hostArch)
	if img.ID != id || img.Name != id {
		t.Errorf("record ID/Name = %q/%q, want %q/%q", img.ID, img.Name, id, id)
	}
	if img.ID == DefaultImageID {
		t.Error("fallback built the legacy default ID; want default-<hostArch>")
	}
	if img.Arch != hostArch || img.KernelArgs != defaultKernelArgsForArch(hostArch) {
		t.Errorf("record arch/args = %q/%q, want %q/%q", img.Arch, img.KernelArgs, hostArch, defaultKernelArgsForArch(hostArch))
	}
	if got := readFile(t, img.KernelPath); got != "KERNEL-CONTENT" {
		t.Errorf("vmlinuz = %q, want the freshly built kernel", got)
	}
	assertDefaultArtifacts(t, img)
}

// TestEnsureDefaultsConcurrent verifies defaultMu serialises EnsureDefaults:
// eight concurrent calls build the fallback image exactly once.
func TestEnsureDefaultsConcurrent(t *testing.T) {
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
	b := newTestBuilder(t, store, runner,
		WithDefaultSource("alpine:latest"),
		WithBundlesDir(t.TempDir()), // empty → fallback path
	)

	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			imgs, err := b.EnsureDefaults(context.Background())
			if err == nil && len(imgs) != 1 {
				err = fmt.Errorf("EnsureDefaults returned %d records, want 1", len(imgs))
			}
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent EnsureDefaults: %v", err)
		}
	}
	if buildCalls != 1 {
		t.Errorf("skopeo copy ran %d times, want exactly 1", buildCalls)
	}
}

// TestEnsureDefaultsBundleSeedErrorDoesNotFallbackToBuild verifies that when
// valid prebuilt bundles exist and every seed attempt fails (e.g. cancelled
// ctx), EnsureDefaults returns the seeding error instead of falling through
// to buildah/skopeo.
func TestEnsureDefaultsBundleSeedErrorDoesNotFallbackToBuild(t *testing.T) {
	store := &fakeStore{}
	runner := noBuildRunner(t)
	bundlesDir := t.TempDir()
	writeDefaultBundle(t, bundlesDir, core.ArchX86_64, "ci:x86_64-v1")
	writeDefaultBundle(t, bundlesDir, core.ArchARM64, "ci:arm64-v1")

	b := newTestBuilder(t, store, runner,
		WithBundlesDir(bundlesDir),
		WithDefaultSource("alpine:latest"),
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	imgs, err := b.EnsureDefaults(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureDefaults(cancelled) = (%v, %v), want context.Canceled", imgs, err)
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
