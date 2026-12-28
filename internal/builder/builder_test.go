package builder

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/events"
)

// newTestBuilder wires a Builder over the fake store + runner rooted at a
// temp data dir.
func newTestBuilder(t *testing.T, store *fakeStore, runner *fakeRunner, opts ...Option) *Builder {
	t.Helper()
	base := []Option{
		WithDataDir(t.TempDir()),
		WithCommandRunner(runner),
	}
	return New(store, append(base, opts...)...)
}

// dataDirOf extracts the data dir a Builder was configured with (tests
// construct it via WithDataDir(t.TempDir()), so reflection-free access is
// fine here).
func dataDirOf(b *Builder) string { return b.dataDir }

func testImage() core.Image {
	return core.Image{
		ID:     "img1",
		Name:   "test-image",
		OCIRef: "alpine:latest",
		Arch:   "x86_64",
	}
}

func TestBuildRequiresID(t *testing.T) {
	b := newTestBuilder(t, &fakeStore{}, &fakeRunner{})
	err := b.Build(context.Background(), core.Image{Name: "no-id"}, nil)
	if err == nil || !strings.Contains(err.Error(), "image ID is required") {
		t.Fatalf("err = %v, want ID-required error", err)
	}
}

func TestBuildOCISuccess(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptOCIPull(t)}
	b := newTestBuilder(t, store, runner)
	dataDir := dataDirOf(b)

	var logLines []string
	var logMu sync.Mutex
	onLog := func(line string) {
		logMu.Lock()
		defer logMu.Unlock()
		logLines = append(logLines, line)
	}

	img := testImage()
	img.GitCommit = "abc123"
	if err := b.Build(context.Background(), img, onLog); err != nil {
		t.Fatalf("Build: %v", err)
	}

	// The three artifacts are published under <dataDir>/<id>/.
	finalDir := filepath.Join(dataDir, img.ID)
	if got := readFile(t, filepath.Join(finalDir, artifactKernel)); got != "KERNEL-CONTENT" {
		t.Errorf("vmlinuz = %q, want KERNEL-CONTENT", got)
	}
	if got := readFile(t, filepath.Join(finalDir, artifactInitrd)); got != "INITRD-CONTENT" {
		t.Errorf("initrd.img = %q, want INITRD-CONTENT", got)
	}
	if got := readFile(t, filepath.Join(finalDir, artifactRootfs)); got != "sqsh-fixture" {
		t.Errorf("rootfs.squashfs = %q, want sqsh-fixture", got)
	}
	// Only the three artifacts: the unpacked rootfs and OCI layout are gone.
	if entries := dataDirEntries(t, finalDir); len(entries) != 3 {
		t.Errorf("final dir entries = %v, want exactly the 3 artifacts", entries)
	}
	// No staging or backup leftovers in the data dir.
	for _, name := range dataDirEntries(t, dataDir) {
		if strings.Contains(name, ".tmp-") || strings.Contains(name, ".old-") {
			t.Errorf("leftover directory %q", name)
		}
	}

	// Store sequence: building → (log flushes) → ready with digest + paths.
	if got := store.statuses(); len(got) != 2 || got[0] != core.BuildBuilding || got[1] != core.BuildReady {
		t.Errorf("status sequence = %v, want [building ready]", got)
	}
	patch := store.lastPatch(t)
	if patch.ID != img.ID {
		t.Errorf("patch ID = %q, want %q", patch.ID, img.ID)
	}
	if patch.Patch.OCIDigest == nil || *patch.Patch.OCIDigest != "sha256:1111222233334444" {
		t.Errorf("OCIDigest = %v, want sha256:1111222233334444", patch.Patch.OCIDigest)
	}
	if patch.Patch.KernelPath == nil || *patch.Patch.KernelPath != filepath.Join(finalDir, artifactKernel) {
		t.Errorf("KernelPath = %v", patch.Patch.KernelPath)
	}
	if patch.Patch.InitrdPath == nil || *patch.Patch.InitrdPath != filepath.Join(finalDir, artifactInitrd) {
		t.Errorf("InitrdPath = %v", patch.Patch.InitrdPath)
	}
	if patch.Patch.RootfsPath == nil || *patch.Patch.RootfsPath != filepath.Join(finalDir, artifactRootfs) {
		t.Errorf("RootfsPath = %v", patch.Patch.RootfsPath)
	}
	if patch.Patch.BuildLog == nil || !strings.Contains(*patch.Patch.BuildLog, "build complete") {
		t.Error("BuildLog missing completion line")
	}
	if patch.Patch.BuiltCommit == nil || *patch.Patch.BuiltCommit != "abc123" {
		t.Errorf("BuiltCommit = %v, want abc123", patch.Patch.BuiltCommit)
	}

	// The runner saw the expected invocations.
	if !runner.hasCall("skopeo", "inspect", "docker://alpine:latest") {
		t.Error("missing skopeo inspect call")
	}
	if !runner.hasCall("skopeo", "copy", "--override-arch", "amd64", "--dest-decompress") {
		t.Error("missing skopeo copy --override-arch amd64 --dest-decompress call")
	}
	if !runner.hasCall("mksquashfs", "-comp", "zstd", "-e", "boot") {
		t.Error("missing mksquashfs invocation")
	}

	// The caller's onLog callback received the command transcript.
	logMu.Lock()
	defer logMu.Unlock()
	joined := strings.Join(logLines, "\n")
	// skopeo inspect is not run through runLogged (its failure is a
	// non-fatal warning), so the transcript carries the load-bearing calls.
	for _, want := range []string{"$ skopeo copy", "$ mksquashfs", "build complete"} {
		if !strings.Contains(joined, want) {
			t.Errorf("onLog transcript missing %q", want)
		}
	}
}

func TestBuildContainerfileSuccess(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptBuildahPull(t)}
	b := newTestBuilder(t, store, runner)
	dataDir := dataDirOf(b)

	cfPath := filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM alpine:latest\n"), 0o644); err != nil {
		t.Fatalf("write containerfile: %v", err)
	}

	img := core.Image{ID: "cf1", Name: "cf-image", ContainerfilePath: cfPath}
	if err := b.Build(context.Background(), img, nil); err != nil {
		t.Fatalf("Build: %v", err)
	}

	finalDir := filepath.Join(dataDir, img.ID)
	if got := readFile(t, filepath.Join(finalDir, artifactKernel)); got != "KERNEL-CONTENT" {
		t.Errorf("vmlinuz = %q", got)
	}
	if entries := dataDirEntries(t, finalDir); len(entries) != 3 {
		t.Errorf("final dir entries = %v, want 3 artifacts", entries)
	}
	// The working container was torn down even though the build succeeded.
	if !runner.hasCall("buildah", "umount") || !runner.hasCall("buildah", "rm") {
		t.Error("missing buildah umount/rm teardown calls")
	}
	// bud must carry the chroot-isolation + host-network flags (netavark is
	// installed in the runtime image now, but --network=host keeps builds off
	// any bridge setup; see buildah.go).
	if !runner.hasCall("buildah", "bud", "--isolation=chroot", "--network=host") {
		t.Error("buildah bud missing --isolation=chroot/--network=host flags")
	}
	if got := store.statuses(); len(got) != 2 || got[1] != core.BuildReady {
		t.Errorf("status sequence = %v", got)
	}
	// Containerfile builds record no OCI digest.
	if patch := store.lastPatch(t); patch.Patch.OCIDigest != nil && *patch.Patch.OCIDigest != "" {
		t.Errorf("OCIDigest = %q, want empty", *patch.Patch.OCIDigest)
	}
}

func TestBuildInspectFailureIsNonFatal(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: func(_ context.Context, name string, args []string) ([]byte, error) {
		if name == "skopeo" && len(args) > 0 && args[0] == "inspect" {
			return nil, errors.New("registry unreachable")
		}
		return scriptOCIPull(t)(context.Background(), name, args)
	}}
	b := newTestBuilder(t, store, runner)

	img := testImage()
	if err := b.Build(context.Background(), img, nil); err != nil {
		t.Fatalf("Build with failing inspect: %v", err)
	}
	// Digest metadata is optional: ready is recorded with an empty digest.
	patch := store.lastPatch(t)
	if patch.Patch.OCIDigest == nil || *patch.Patch.OCIDigest != "" {
		t.Errorf("OCIDigest = %v, want empty string pointer", patch.Patch.OCIDigest)
	}
}

func TestBuildFailures(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(img *core.Image, runner *fakeRunner, cfPath *string)
		wantErr string
	}{
		{
			name: "no source",
			mutate: func(img *core.Image, _ *fakeRunner, _ *string) {
				img.OCIRef = ""
			},
			wantErr: "neither oci_ref nor containerfile_path",
		},
		{
			name: "skopeo copy fails",
			mutate: func(_ *core.Image, runner *fakeRunner, _ *string) {
				runner.fn = func(_ context.Context, name string, args []string) ([]byte, error) {
					if name == "skopeo" && len(args) > 0 && args[0] == "copy" {
						return []byte("Error: unauthorized"), errors.New("exit status 1")
					}
					return scriptOCIPull(t)(context.Background(), name, args)
				}
			},
			wantErr: "pull docker://alpine:latest",
		},
		{
			name: "mksquashfs fails",
			mutate: func(_ *core.Image, runner *fakeRunner, _ *string) {
				runner.fn = func(_ context.Context, name string, args []string) ([]byte, error) {
					if name == "mksquashfs" {
						return nil, errors.New("exit status 1")
					}
					return scriptOCIPull(t)(context.Background(), name, args)
				}
			},
			wantErr: "pack rootfs",
		},
		{
			name: "rootfs has no boot artifacts",
			mutate: func(_ *core.Image, runner *fakeRunner, _ *string) {
				// Replace the skopeo fixture with a layer lacking /boot.
				runner.fn = func(ctx context.Context, name string, args []string) ([]byte, error) {
					if name == "skopeo" && len(args) > 0 && args[0] == "copy" {
						target := args[len(args)-1]
						dir, _ := strings.CutPrefix(target, "oci:")
						layer := writeLayerTar(t, dir, true,
							tarEntry{Name: "etc/os-release", Body: "x", Mode: 0o644})
						writeSingleManifestLayout(t, dir, layer)
						return nil, nil
					}
					return scriptOCIPull(t)(ctx, name, args)
				}
			},
			wantErr: "file found under",
		},
		{
			name: "missing containerfile",
			mutate: func(img *core.Image, _ *fakeRunner, cfPath *string) {
				img.OCIRef = ""
				img.ContainerfilePath = filepath.Join(t.TempDir(), "does-not-exist")
				*cfPath = img.ContainerfilePath
			},
			wantErr: "containerfile",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			runner := &fakeRunner{}
			cfPath := ""
			b := newTestBuilder(t, store, runner)
			dataDir := dataDirOf(b)

			img := testImage()
			tt.mutate(&img, runner, &cfPath)

			err := b.Build(context.Background(), img, nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}

			// The row was marked failed with a log.
			patch := store.lastPatch(t)
			if patch.Patch.Status == nil || *patch.Patch.Status != core.BuildFailed {
				t.Errorf("final status = %v, want failed", patch.Patch.Status)
			}
			if patch.Patch.BuildLog == nil || !strings.Contains(*patch.Patch.BuildLog, "error:") {
				t.Error("failed patch carries no log")
			}
			// Nothing was published and no staging remains.
			if _, err := os.Lstat(filepath.Join(dataDir, img.ID)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("final dir exists after failure: %v", err)
			}
			for _, name := range dataDirEntries(t, dataDir) {
				t.Errorf("leftover in data dir: %q", name)
			}
		})
	}
}

func TestBuildMissingRowSurfacesErrNoRows(t *testing.T) {
	store := &fakeStore{updateErr: sql.ErrNoRows}
	b := newTestBuilder(t, store, &fakeRunner{})

	err := b.Build(context.Background(), testImage(), nil)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows", err)
	}
	// The row check happens before any filesystem work.
	if entries := dataDirEntries(t, dataDirOf(b)); len(entries) != 0 {
		t.Errorf("data dir not empty after missing-row failure: %v", entries)
	}
}

func TestBuildLogsFailureWhenInitialStatusUpdateFails(t *testing.T) {
	logBuf := captureLog(t)
	cause := errors.New("store unavailable")
	b := newTestBuilder(t, &fakeStore{updateErr: cause}, &fakeRunner{})
	err := b.Build(context.Background(), testImage(), nil)
	if !errors.Is(err, cause) {
		t.Fatalf("Build error = %v, want store cause", err)
	}
	if got := logBuf.String(); !strings.Contains(got, "build img1: failed") || !strings.Contains(got, cause.Error()) {
		t.Fatalf("failed lifecycle log missing store error: %q", got)
	}
}

func TestBuildFailureLogSanitizesMetadata(t *testing.T) {
	logBuf := captureLog(t)
	cause := errors.New("store unavailable\r\napi: forged")
	img := testImage()
	img.OCIRef = "alpine:latest\r\napi: forged-source"
	b := newTestBuilder(t, &fakeStore{updateErr: cause}, &fakeRunner{})
	if err := b.Build(context.Background(), img, nil); !errors.Is(err, cause) {
		t.Fatalf("Build error = %v, want store cause", err)
	}
	got := logBuf.String()
	for _, injected := range []string{"\napi: forged", "\r"} {
		if strings.Contains(got, injected) {
			t.Errorf("build log contains injected metadata %q: %q", injected, got)
		}
	}
	if !strings.Contains(got, "build img1: failed") || !strings.Contains(got, "store unavailableapi: forged") {
		t.Fatalf("failed lifecycle log missing sanitized error: %q", got)
	}
}

func TestBuildFinalReadyUpdateFailureUsesFailedTransition(t *testing.T) {
	cause := errors.New("ready bookkeeping unavailable")
	store := &fakeStore{readyUpdateErr: cause}
	var terminal []core.BuildStatus
	b := newTestBuilder(t, store, &fakeRunner{fn: scriptOCIPull(t)},
		WithOnBuildComplete(func(_ core.Image, status core.BuildStatus) {
			terminal = append(terminal, status)
		}),
	)
	if err := b.Build(context.Background(), testImage(), nil); !errors.Is(err, cause) {
		t.Fatalf("Build error = %v, want ready bookkeeping cause", err)
	}
	if got := store.statuses(); len(got) != 2 || got[0] != core.BuildBuilding || got[1] != core.BuildFailed {
		t.Fatalf("build statuses = %v, want [building failed]", got)
	}
	if len(terminal) != 1 || terminal[0] != core.BuildFailed {
		t.Fatalf("terminal callbacks = %v, want [failed]", terminal)
	}
}

func TestBuildCancellationBeforeSwap(t *testing.T) {
	store := &fakeStore{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runner := &fakeRunner{fn: func(ctx context.Context, name string, args []string) ([]byte, error) {
		if name == "skopeo" && len(args) > 0 && args[0] == "copy" {
			// Cancel mid-acquire: the pipeline must refuse to publish.
			cancel()
		}
		return scriptOCIPull(t)(ctx, name, args)
	}}
	b := newTestBuilder(t, store, runner)

	err := b.Build(ctx, testImage(), nil)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err = %v, want cancellation error", err)
	}
	if _, err := os.Lstat(filepath.Join(dataDirOf(b), "img1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cancelled build published an image: %v", err)
	}
	if entries := dataDirEntries(t, dataDirOf(b)); len(entries) != 0 {
		t.Errorf("staging left behind: %v", entries)
	}
	if got := store.statuses(); len(got) == 0 || got[len(got)-1] != core.BuildFailed {
		t.Errorf("status sequence = %v, want last failed", got)
	}
}

func TestBuildReplacesPreviousImage(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: scriptOCIPull(t)}
	b := newTestBuilder(t, store, runner)
	dataDir := dataDirOf(b)

	// A previous (stale) build is published.
	stale := filepath.Join(dataDir, "img1")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "vmlinuz"), []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := b.Build(context.Background(), testImage(), nil); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if got := readFile(t, filepath.Join(stale, "vmlinuz")); got != "KERNEL-CONTENT" {
		t.Errorf("vmlinuz = %q, want the freshly built kernel", got)
	}
	for _, name := range dataDirEntries(t, dataDir) {
		if strings.Contains(name, ".old-") {
			t.Errorf("backup directory %q left behind after rebuild", name)
		}
	}
}

func TestBuildPublishesEvents(t *testing.T) {
	bus := events.New()
	sub := bus.Subscribe()
	defer sub.Close()

	store := &fakeStore{}
	b := New(store,
		WithDataDir(t.TempDir()),
		WithCommandRunner(&fakeRunner{fn: scriptOCIPull(t)}),
		WithEventBus(bus),
	)

	img := testImage()
	if err := b.Build(context.Background(), img, nil); err != nil {
		t.Fatalf("Build: %v", err)
	}

	// The bus delivers synchronously under a mutex into buffered channels,
	// so by the time Build returns both events are queued.
	var msgs []string
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type != core.EventBuild {
				t.Errorf("event type = %q, want %q", ev.Type, core.EventBuild)
			}
			if ev.Image != img.Name {
				t.Errorf("event image = %q, want %q", ev.Image, img.Name)
			}
			msgs = append(msgs, ev.Message)
		default:
			goto done
		}
	}
done:
	if len(msgs) != 2 {
		t.Fatalf("events = %v, want started + ready", msgs)
	}
	if !strings.Contains(msgs[0], "build started") {
		t.Errorf("first event = %q, want build started", msgs[0])
	}
	if !strings.Contains(msgs[1], "build ready") {
		t.Errorf("second event = %q, want build ready", msgs[1])
	}
}

func TestBuildFailurePublishesEvent(t *testing.T) {
	bus := events.New()
	sub := bus.Subscribe()
	defer sub.Close()

	store := &fakeStore{}
	runner := &fakeRunner{fn: func(_ context.Context, name string, _ []string) ([]byte, error) {
		return nil, errors.New("exit status 1")
	}}
	b := New(store,
		WithDataDir(t.TempDir()),
		WithCommandRunner(runner),
		WithEventBus(bus),
	)

	err := b.Build(context.Background(), testImage(), nil)
	if err == nil {
		t.Fatal("Build = nil, want failure")
	}
	var found string
	for {
		select {
		case ev := <-sub.Events():
			found = ev.Message
		default:
			goto done
		}
	}
done:
	if !strings.Contains(found, "build failed") {
		t.Errorf("event = %q, want build failed", found)
	}
}

// TestBuildTeesFailureToServerLog covers docs/PLANS/logs-page.md Track B:
// user builds tee command lines to the server logger always and full
// subprocess output on failure, so a failed build is diagnosable from
// docker logs / the Logs page (the Web UI build monitor keeps using onLog).
func TestBuildTeesFailureToServerLog(t *testing.T) {
	logBuf := captureLog(t)
	store := &fakeStore{}
	runner := &fakeRunner{fn: func(ctx context.Context, name string, args []string) ([]byte, error) {
		if name == "skopeo" && len(args) > 0 && args[0] == "copy" {
			return []byte("Error: unauthorized\n"), errors.New("exit status 1")
		}
		return scriptOCIPull(t)(ctx, name, args)
	}}
	b := newTestBuilder(t, store, runner)

	err := b.Build(context.Background(), testImage(), nil)
	if err == nil || !strings.Contains(err.Error(), "pull docker://alpine:latest") {
		t.Fatalf("err = %v, want the skopeo copy failure", err)
	}

	got := logBuf.String()
	for _, want := range []string{
		"build img1: $ skopeo copy",
		"build img1:   Error: unauthorized",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("server log missing %q:\n%s", want, got)
		}
	}
}

func TestBuildCompleteCallbackReady(t *testing.T) {
	store := &fakeStore{}
	img := testImage()
	var callbacks []core.BuildStatus
	b := newTestBuilder(t, store, &fakeRunner{fn: scriptOCIPull(t)},
		WithOnBuildComplete(func(got core.Image, status core.BuildStatus) {
			if got.ID != img.ID || got.Name != img.Name {
				t.Errorf("callback image = %+v, want %+v", got, img)
			}
			// The terminal state is persisted before the callback runs, so a
			// plugin hook observer cannot see a ready event for a building row.
			statuses := store.statuses()
			if len(statuses) == 0 || statuses[len(statuses)-1] != status {
				t.Errorf("statuses at callback = %v, want terminal status %q", statuses, status)
			}
			callbacks = append(callbacks, status)
		}),
	)

	if err := b.Build(context.Background(), img, nil); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(callbacks) != 1 || callbacks[0] != core.BuildReady {
		t.Fatalf("callback statuses = %v, want [ready]", callbacks)
	}
}

func TestBuildCompleteCallbackFailed(t *testing.T) {
	store := &fakeStore{}
	runner := &fakeRunner{fn: func(_ context.Context, name string, args []string) ([]byte, error) {
		if name == "skopeo" && len(args) > 0 && args[0] == "copy" {
			return nil, errors.New("exit status 1")
		}
		return scriptOCIPull(t)(context.Background(), name, args)
	}}
	img := testImage()
	var callbacks []core.BuildStatus
	b := newTestBuilder(t, store, runner,
		WithOnBuildComplete(func(got core.Image, status core.BuildStatus) {
			if got.ID != img.ID || got.Name != img.Name {
				t.Errorf("callback image = %+v, want %+v", got, img)
			}
			statuses := store.statuses()
			if len(statuses) == 0 || statuses[len(statuses)-1] != status {
				t.Errorf("statuses at callback = %v, want terminal status %q", statuses, status)
			}
			callbacks = append(callbacks, status)
		}),
	)

	if err := b.Build(context.Background(), img, nil); err == nil {
		t.Fatal("Build = nil, want failure")
	}
	if len(callbacks) != 1 || callbacks[0] != core.BuildFailed {
		t.Fatalf("callback statuses = %v, want [failed]", callbacks)
	}
}
