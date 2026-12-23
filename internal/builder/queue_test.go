package builder

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	storepkg "github.com/svyourmom/fastfarm/internal/store"
)

type queueTestBuilder struct {
	st        core.Store
	started   chan string
	release   map[string]chan struct{}
	active    int32
	maxActive int32

	mu    sync.Mutex
	order []string
}

func (b *queueTestBuilder) Build(ctx context.Context, img core.Image, onLog func(string)) error {
	current := atomic.AddInt32(&b.active, 1)
	for {
		maximum := atomic.LoadInt32(&b.maxActive)
		if current <= maximum || atomic.CompareAndSwapInt32(&b.maxActive, maximum, current) {
			break
		}
	}
	b.mu.Lock()
	b.order = append(b.order, img.ID)
	b.mu.Unlock()
	if onLog != nil {
		onLog("building " + img.Name)
	}
	b.started <- img.ID

	var err error
	if release := b.release[img.ID]; release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	status := core.BuildReady
	if err != nil {
		status = core.BuildFailed
	}
	_, updateErr := b.st.UpdateImageBuild(context.WithoutCancel(ctx), img.ID, core.ImageBuildPatch{Status: &status})
	atomic.AddInt32(&b.active, -1)
	if updateErr != nil {
		return updateErr
	}
	return err
}

func (b *queueTestBuilder) EnsureDefault(context.Context) (*core.Image, error) {
	return nil, nil
}

func (b *queueTestBuilder) builds() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.order...)
}

func newQueueTestStore(t *testing.T) *storepkg.Store {
	t.Helper()
	st, err := storepkg.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// queueClaimLostStore simulates another claimant winning the atomic
// ClaimImageBuild race after EnsurePending has read a pending image.
type queueClaimLostStore struct {
	core.Store
}

func (queueClaimLostStore) ClaimImageBuild(context.Context, string) (*core.Image, bool, error) {
	return nil, false, nil
}

func createQueueImage(t *testing.T, st core.Store, img core.Image) core.Image {
	t.Helper()
	if img.OCIRef == "" && img.ContainerfilePath == "" {
		img.OCIRef = "example.invalid/" + img.Name + ":latest"
	}
	created, err := st.CreateImage(context.Background(), img)
	if err != nil {
		t.Fatalf("CreateImage(%s): %v", img.Name, err)
	}
	return *created
}

func waitQueue(t *testing.T, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func receiveQueueBuild(t *testing.T, started <-chan string) string {
	t.Helper()
	select {
	case id := <-started:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for build to start")
		return ""
	}
}

func TestQueueStrictFIFOSerializationAndDuplicateRejection(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	a := createQueueImage(t, st, core.Image{Name: "a", Enabled: true})
	b := createQueueImage(t, st, core.Image{Name: "b", Enabled: true})
	c := createQueueImage(t, st, core.Image{Name: "c", Enabled: true})

	builder := &queueTestBuilder{
		st:      st,
		started: make(chan string, 3),
		release: map[string]chan struct{}{
			a.ID: make(chan struct{}),
			b.ID: make(chan struct{}),
			c.ID: make(chan struct{}),
		},
	}
	queue := NewQueue(st, builder)
	if err := queue.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(queue.Close)

	claimed, queued, err := queue.EnqueueManual(ctx, a.ID)
	if err != nil || queued || claimed == nil || claimed.BuildStatus != core.BuildBuilding {
		t.Fatalf("first EnqueueManual = (%v, %v, %v), want building immediately", claimed, queued, err)
	}
	if _, queued, err = queue.EnqueueManual(ctx, b.ID); err != nil || !queued {
		t.Fatalf("second EnqueueManual queued = %v, err = %v", queued, err)
	}
	if _, queued, err = queue.EnqueueManual(ctx, c.ID); err != nil || !queued {
		t.Fatalf("third EnqueueManual queued = %v, err = %v", queued, err)
	}
	if _, _, err = queue.EnqueueManual(ctx, a.ID); !errors.Is(err, ErrAlreadyBuilding) {
		t.Errorf("duplicate active build error = %v, want ErrAlreadyBuilding", err)
	}
	if _, _, err = queue.EnqueueManual(ctx, b.ID); !errors.Is(err, ErrAlreadyBuilding) {
		t.Errorf("duplicate queued build error = %v, want ErrAlreadyBuilding", err)
	}
	if got := receiveQueueBuild(t, builder.started); got != a.ID {
		t.Fatalf("first build = %s, want %s", got, a.ID)
	}
	waiting := queue.QueuedIDs()
	if !waiting[b.ID] || !waiting[c.ID] || waiting[a.ID] {
		t.Errorf("QueuedIDs = %v, want only b and c", waiting)
	}
	for _, img := range []core.Image{b, c} {
		stored, err := st.GetImageByID(ctx, img.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.BuildStatus != core.BuildPending {
			t.Errorf("waiting image %s status = %q, want pending", img.Name, stored.BuildStatus)
		}
	}

	close(builder.release[a.ID])
	if got := receiveQueueBuild(t, builder.started); got != b.ID {
		t.Fatalf("second build = %s, want %s", got, b.ID)
	}
	if queue.IsQueued(b.ID) || !queue.IsQueued(c.ID) {
		t.Errorf("queue state after dequeuing b is incorrect")
	}
	close(builder.release[b.ID])
	if got := receiveQueueBuild(t, builder.started); got != c.ID {
		t.Fatalf("third build = %s, want %s", got, c.ID)
	}
	close(builder.release[c.ID])

	waitQueue(t, func() bool {
		for _, img := range []core.Image{a, b, c} {
			stored, err := st.GetImageByID(ctx, img.ID)
			if err != nil || stored.BuildStatus != core.BuildReady {
				return false
			}
		}
		queue.mu.Lock()
		idle := queue.active == nil
		queue.mu.Unlock()
		return idle
	}, "all FIFO builds to finish")
	if got := builder.builds(); len(got) != 3 || got[0] != a.ID || got[1] != b.ID || got[2] != c.ID {
		t.Errorf("build order = %v, want [%s %s %s]", got, a.ID, b.ID, c.ID)
	}
	if maximum := atomic.LoadInt32(&builder.maxActive); maximum != 1 {
		t.Errorf("maximum concurrent Build calls = %d, want 1", maximum)
	}
}

func TestQueueEnsurePendingEligibilityAndArchitectureGuard(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	native := createQueueImage(t, st, core.Image{Name: "native", Enabled: true})
	ready := createQueueImage(t, st, core.Image{Name: "ready", Enabled: true, BuildStatus: core.BuildReady})
	building := createQueueImage(t, st, core.Image{Name: "building", Enabled: true, BuildStatus: core.BuildBuilding})
	failed := createQueueImage(t, st, core.Image{Name: "failed", Enabled: true, BuildStatus: core.BuildFailed})
	builtin := createQueueImage(t, st, core.Image{Name: "builtin", Enabled: true, Source: core.SourceBuiltin})
	foreignCF := createQueueImage(t, st, core.Image{
		Name: "foreign-cf", Arch: core.ArchARM64, Enabled: true,
		OCIRef: "", ContainerfilePath: "/repo/Containerfile",
	})
	foreignOCI := createQueueImage(t, st, core.Image{Name: "foreign-oci", Arch: core.ArchARM64, Enabled: true})

	builder := &queueTestBuilder{st: st, started: make(chan string, 4)}
	queue := NewQueue(st, builder, WithQueueHostArch(core.ArchX86_64))
	if err := queue.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(queue.Close)

	if enqueued, skipped, err := queue.EnsurePending(ctx, native.ID, "test"); err != nil || !enqueued || skipped {
		t.Fatalf("EnsurePending(native) = (%v, %v, %v)", enqueued, skipped, err)
	}
	if got := receiveQueueBuild(t, builder.started); got != native.ID {
		t.Errorf("native build = %s, want %s", got, native.ID)
	}
	for _, img := range []core.Image{ready, building} {
		if enqueued, skipped, err := queue.EnsurePending(ctx, img.ID, "test"); err != nil || enqueued || skipped {
			t.Errorf("EnsurePending(%s) = (%v, %v, %v), want no-op", img.Name, enqueued, skipped, err)
		}
	}
	for _, img := range []core.Image{failed, builtin} {
		if enqueued, skipped, err := queue.EnsurePending(ctx, img.ID, "test"); err != nil || enqueued || !skipped {
			t.Errorf("EnsurePending(%s) = (%v, %v, %v), want skipped", img.Name, enqueued, skipped, err)
		}
	}
	if enqueued, skipped, err := queue.EnsurePending(ctx, foreignCF.ID, "test"); err != nil || enqueued || !skipped {
		t.Errorf("EnsurePending(foreign Containerfile) = (%v, %v, %v), want skipped", enqueued, skipped, err)
	}
	if enqueued, skipped, err := queue.EnsurePending(ctx, foreignOCI.ID, "test"); err != nil || !enqueued || skipped {
		t.Errorf("EnsurePending(foreign OCI) = (%v, %v, %v), want enqueued", enqueued, skipped, err)
	}
	if got := receiveQueueBuild(t, builder.started); got != foreignOCI.ID {
		t.Errorf("foreign OCI build = %s, want %s", got, foreignOCI.ID)
	}
	waitQueue(t, func() bool {
		img, err := st.GetImageByID(ctx, foreignOCI.ID)
		return err == nil && img.BuildStatus == core.BuildReady
	}, "foreign OCI build to finish")
	if got := builder.builds(); len(got) != 2 || got[0] != native.ID || got[1] != foreignOCI.ID {
		t.Errorf("builds = %v, want native and foreign OCI only", got)
	}
}

func TestQueueEnsurePendingClaimRaceIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	img := createQueueImage(t, st, core.Image{Name: "claim-race", Enabled: true})
	builder := &queueTestBuilder{st: st, started: make(chan string, 1)}
	queue := NewQueue(queueClaimLostStore{Store: st}, builder)
	if err := queue.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(queue.Close)

	enqueued, skipped, err := queue.EnsurePending(ctx, img.ID, "concurrent claim")
	if err != nil || enqueued || skipped {
		t.Fatalf("EnsurePending after lost claim = (%v, %v, %v), want (false, false, nil)", enqueued, skipped, err)
	}
	select {
	case id := <-builder.started:
		t.Fatalf("lost claim unexpectedly started build %s", id)
	default:
	}
}

func TestQueueEnsurePendingDeduplicatesQueuedImage(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	active := createQueueImage(t, st, core.Image{Name: "active", Enabled: true})
	waiting := createQueueImage(t, st, core.Image{Name: "waiting", Enabled: true})
	builder := &queueTestBuilder{
		st:      st,
		started: make(chan string, 2),
		release: map[string]chan struct{}{active.ID: make(chan struct{})},
	}
	queue := NewQueue(st, builder)
	if err := queue.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	releaseActive := func() { releaseOnce.Do(func() { close(builder.release[active.ID]) }) }
	t.Cleanup(func() {
		releaseActive()
		queue.Close()
	})

	if enqueued, _, err := queue.EnsurePending(ctx, active.ID, "first demand"); err != nil || !enqueued {
		t.Fatalf("EnsurePending(active) = (%v, %v)", enqueued, err)
	}
	<-builder.started
	if enqueued, _, err := queue.EnsurePending(ctx, waiting.ID, "first demand"); err != nil || !enqueued {
		t.Fatalf("EnsurePending(waiting) = (%v, %v)", enqueued, err)
	}
	if enqueued, skipped, err := queue.EnsurePending(ctx, waiting.ID, "duplicate demand"); err != nil || enqueued || skipped {
		t.Errorf("duplicate EnsurePending(waiting) = (%v, %v, %v), want deduplicated", enqueued, skipped, err)
	}
	releaseActive()
	if got := receiveQueueBuild(t, builder.started); got != waiting.ID {
		t.Errorf("queued build = %s, want %s", got, waiting.ID)
	}
}

func TestQueueManualRebuildsReadyAndFailed(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	ready := createQueueImage(t, st, core.Image{Name: "ready", Enabled: true, BuildStatus: core.BuildReady})
	failed := createQueueImage(t, st, core.Image{Name: "failed", Enabled: true, BuildStatus: core.BuildFailed})
	builder := &queueTestBuilder{st: st, started: make(chan string, 2)}
	queue := NewQueue(st, builder)
	if err := queue.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(queue.Close)

	for _, img := range []core.Image{ready, failed} {
		claimed, queued, err := queue.EnqueueManual(ctx, img.ID)
		if err != nil || queued || claimed == nil {
			t.Fatalf("EnqueueManual(%s) = (%v, %v, %v)", img.Name, claimed, queued, err)
		}
		if got := receiveQueueBuild(t, builder.started); got != img.ID {
			t.Errorf("build = %s, want %s", got, img.ID)
		}
		waitQueue(t, func() bool {
			stored, err := st.GetImageByID(ctx, img.ID)
			queue.mu.Lock()
			idle := queue.active == nil
			queue.mu.Unlock()
			return err == nil && stored.BuildStatus == core.BuildReady && idle
		}, img.Name+" rebuild")
	}
}

func TestQueueManualRebuildImmediatelyAfterBuilderPersistsReady(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	img := createQueueImage(t, st, core.Image{Name: "immediate-rebuild", Enabled: true})
	builder := &queueTestBuilder{st: st, started: make(chan string, 2)}
	queue := NewQueue(st, builder)
	if err := queue.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(queue.Close)

	for i := 0; i < 2; i++ {
		if _, _, err := queue.EnqueueManual(ctx, img.ID); err != nil {
			t.Fatalf("build %d EnqueueManual: %v", i+1, err)
		}
		if got := receiveQueueBuild(t, builder.started); got != img.ID {
			t.Fatalf("build %d = %s, want %s", i+1, got, img.ID)
		}
		// Deliberately wait only for the builder's terminal write, not for the
		// worker to clear active state. A real Builder persists ready just
		// before returning, so the next request can arrive in that window.
		waitQueue(t, func() bool {
			stored, err := st.GetImageByID(ctx, img.ID)
			return err == nil && stored.BuildStatus == core.BuildReady
		}, "builder to persist ready")
	}
	waitQueue(t, func() bool {
		queue.mu.Lock()
		idle := queue.active == nil
		queue.mu.Unlock()
		return idle
	}, "worker to retire final build")
}

func TestQueueManualRejectsBuiltinAndCloseCancelsActiveBuild(t *testing.T) {
	ctx := context.Background()
	st := newQueueTestStore(t)
	builtin := createQueueImage(t, st, core.Image{Name: "builtin", Enabled: true, Source: core.SourceBuiltin})
	builder := &queueTestBuilder{
		st:      st,
		started: make(chan string, 1),
		release: map[string]chan struct{}{builtin.ID: make(chan struct{})},
	}
	queue := NewQueue(st, builder)
	if err := queue.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := queue.EnqueueManual(ctx, builtin.ID); !errors.Is(err, ErrBuiltinImage) {
		t.Errorf("builtin EnqueueManual error = %v, want ErrBuiltinImage", err)
	}

	// Use a separate non-builtin row for the shutdown test because builtin
	// images are intentionally rejected before they can become active.
	active := createQueueImage(t, st, core.Image{Name: "active", Enabled: true})
	builder.release[active.ID] = make(chan struct{})
	if _, _, err := queue.EnqueueManual(ctx, active.ID); err != nil {
		t.Fatalf("EnqueueManual(active): %v", err)
	}
	if got := receiveQueueBuild(t, builder.started); got != active.ID {
		t.Fatalf("active build = %s, want %s", got, active.ID)
	}
	closed := make(chan struct{})
	go func() {
		queue.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Queue.Close did not cancel and drain the active build")
	}
	queue.Close() // idempotent
	if _, _, err := queue.EnqueueManual(ctx, active.ID); !errors.Is(err, ErrQueueClosed) {
		t.Errorf("EnqueueManual after Close error = %v, want ErrQueueClosed", err)
	}
}

// queueStatusLessBuilder deliberately leaves build_status untouched. Queue is
// responsible for preserving the ImageBuilder port's terminal-status contract
// even for simple implementations and for cancelled builds.
type queueStatusLessBuilder struct {
	started chan string
	block   bool
}

func (b *queueStatusLessBuilder) Build(ctx context.Context, img core.Image, _ func(string)) error {
	b.started <- img.ID
	if b.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (b *queueStatusLessBuilder) EnsureDefault(context.Context) (*core.Image, error) {
	return nil, nil
}

func TestQueueFinishBuildPersistsTerminalStatusWithoutBuilderWrites(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		ctx := context.Background()
		st := newQueueTestStore(t)
		img := createQueueImage(t, st, core.Image{Name: "success", Enabled: true, GitCommit: "commit-123"})
		b := &queueStatusLessBuilder{started: make(chan string, 1)}
		queue := NewQueue(st, b)
		if err := queue.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(queue.Close)
		if _, _, err := queue.EnqueueManual(ctx, img.ID); err != nil {
			t.Fatalf("EnqueueManual: %v", err)
		}
		if got := receiveQueueBuild(t, b.started); got != img.ID {
			t.Fatalf("build = %s, want %s", got, img.ID)
		}
		waitQueue(t, func() bool {
			stored, err := st.GetImageByID(ctx, img.ID)
			queue.mu.Lock()
			idle := queue.active == nil
			queue.mu.Unlock()
			return err == nil && stored.BuildStatus == core.BuildReady && idle
		}, "queue to persist successful build")
		stored, err := st.GetImageByID(ctx, img.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.BuildStatus != core.BuildReady || stored.BuiltCommit != img.GitCommit {
			t.Errorf("successful build = status %q built_commit %q, want ready and %q", stored.BuildStatus, stored.BuiltCommit, img.GitCommit)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ctx := context.Background()
		st := newQueueTestStore(t)
		img := createQueueImage(t, st, core.Image{Name: "cancelled", Enabled: true})
		b := &queueStatusLessBuilder{started: make(chan string, 1), block: true}
		queue := NewQueue(st, b)
		if err := queue.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if _, _, err := queue.EnqueueManual(ctx, img.ID); err != nil {
			t.Fatalf("EnqueueManual: %v", err)
		}
		if got := receiveQueueBuild(t, b.started); got != img.ID {
			t.Fatalf("build = %s, want %s", got, img.ID)
		}
		queue.Close()
		stored, err := st.GetImageByID(context.WithoutCancel(ctx), img.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.BuildStatus != core.BuildFailed {
			t.Errorf("cancelled build status = %q, want failed", stored.BuildStatus)
		}
	})
}
