package gitsync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/events"
)

// TestPollLoopStartStop verifies the supervisor/worker lifecycle: repos are
// synced immediately on Start and repeatedly afterwards, and Stop ends all
// git activity (no leaked goroutines keep syncing).
func TestPollLoopStartStop(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("gpu/image.yaml", cpuYAML)
	sha := repo.commitAll("initial")
	gr := createGitRepoRow(t, st, repo.bare)

	inner := &countingRunner{inner: CLIRunner{}}
	svc := New(st,
		WithWorkDir(t.TempDir()),
		WithGitRunner(inner),
		WithPollInterval(func(core.GitRepo) time.Duration { return 15 * time.Millisecond }),
		WithReconcileInterval(20*time.Millisecond),
	)
	t.Cleanup(svc.Stop)

	if err := svc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := svc.Start(ctx); err == nil {
		t.Error("second Start should fail")
	}

	// The worker syncs immediately, then every 15ms: wait until several
	// syncs have happened (each sync runs ≥2 git commands).
	waitFor(t, func() bool { return inner.calls() >= 6 }, "poll loop to sync repeatedly")

	// The image must have been created by the poller, not by a manual Sync.
	if _, err := st.GetImageByName(ctx, "cpu-base"); err != nil {
		t.Errorf("poll loop did not sync the repo into the store: %v", err)
	}
	updated, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if updated.LastCommit != sha {
		t.Errorf("poller did not record LastCommit: %q, want %q", updated.LastCommit, sha)
	}

	svc.Stop()
	// Stop is idempotent and terminal.
	svc.Stop()
	if err := svc.Start(ctx); err == nil {
		t.Error("Start after Stop should fail")
	}

	// No further git activity after Stop.
	after := inner.calls()
	time.Sleep(100 * time.Millisecond)
	if got := inner.calls(); got != after {
		t.Errorf("git activity continued after Stop: %d → %d", after, got)
	}
}

// TestPollLoopPicksUpNewRepo verifies the reconcile loop starts workers for
// repos added after Start.
func TestPollLoopPicksUpNewRepo(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("cpu/image.yaml", cpuYAML)
	repo.commitAll("initial")

	svc := New(st,
		WithWorkDir(t.TempDir()),
		WithPollInterval(func(core.GitRepo) time.Duration { return 15 * time.Millisecond }),
		WithReconcileInterval(15*time.Millisecond),
	)
	t.Cleanup(svc.Stop)
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Nothing to sync yet; add the repo while running.
	gr := createGitRepoRow(t, st, repo.bare)
	waitFor(t, func() bool {
		_, err := st.GetGitRepoByID(ctx, gr.ID)
		return err == nil
	}, "repo row")
	waitFor(t, func() bool {
		_, err := st.GetImageByName(ctx, "cpu-base")
		return err == nil
	}, "reconcile to pick up the new repo")
}

// TestPollLoopStopsDeletedRepo verifies the reconcile loop stops workers for
// deleted repos: git activity ceases after removal.
func TestPollLoopStopsDeletedRepo(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("cpu/image.yaml", cpuYAML)
	repo.commitAll("initial")
	gr := createGitRepoRow(t, st, repo.bare)

	inner := &countingRunner{inner: CLIRunner{}}
	svc := New(st,
		WithWorkDir(t.TempDir()),
		WithGitRunner(inner),
		WithPollInterval(func(core.GitRepo) time.Duration { return 15 * time.Millisecond }),
		WithReconcileInterval(15*time.Millisecond),
	)
	t.Cleanup(svc.Stop)
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, func() bool { return inner.calls() >= 4 }, "initial polling")

	if err := st.DeleteGitRepo(ctx, gr.ID); err != nil {
		t.Fatalf("DeleteGitRepo: %v", err)
	}
	// After the next reconcile the worker is gone: activity must settle.
	waitFor(t, func() bool {
		a := inner.calls()
		time.Sleep(120 * time.Millisecond)
		return inner.calls() == a
	}, "git activity to stop after repo deletion")
}

// TestSyncBuilderStreamsBuildLogEvents exercises WithBuilder: the adapter
// calls core.ImageBuilder.Build and streams log lines to the bus.
func TestSyncBuilderStreamsBuildLogEvents(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("cpu/image.yaml", cpuYAML)
	repo.commitAll("initial")
	gr := createGitRepoRow(t, st, repo.bare)

	bus := events.New()
	sub := bus.Subscribe()
	defer sub.Close()

	builder := newFakeBuilder(4)
	builder.log = "step 1/2: fetching rootfs"
	svc := New(st, WithWorkDir(t.TempDir()), WithEventBus(bus), WithBuilder(builder))

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	img := builder.recvImage(t)
	if img.Name != "cpu-base" {
		t.Errorf("built %q, want cpu-base", img.Name)
	}

	// Expect the queued event plus the builder's log line.
	var sawQueued, sawLog bool
	deadline := time.After(waitTimeout)
	for !sawQueued || !sawLog {
		select {
		case ev := <-sub.Events():
			if ev.Type != core.EventBuild {
				continue
			}
			switch {
			case strings.Contains(ev.Message, "build queued") && ev.Image == "cpu-base":
				sawQueued = true
			case strings.Contains(ev.Message, "fetching rootfs") && ev.Image == "cpu-base":
				sawLog = true
			}
		case <-deadline:
			t.Fatalf("missing events (queued=%v log=%v)", sawQueued, sawLog)
		}
	}
}

// TestSyncBuildFailureMarksImageFailed verifies trigger errors are recorded
// as BuildFailed and surfaced as EventError.
func TestSyncBuildFailureMarksImageFailed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("cpu/image.yaml", cpuYAML)
	repo.commitAll("initial")
	gr := createGitRepoRow(t, st, repo.bare)

	bus := events.New()
	sub := bus.Subscribe()
	defer sub.Close()

	trigger := newRecordingTrigger(4)
	trigger.err = errBuildBoom
	svc := New(st, WithWorkDir(t.TempDir()), WithEventBus(bus), WithBuildTrigger(trigger.Run))

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	img := trigger.recv(t, waitTimeout)

	waitFor(t, func() bool {
		got, err := st.GetImageByID(ctx, img.ID)
		return err == nil && got.BuildStatus == core.BuildFailed
	}, "build failure to be recorded")

	var sawError bool
	deadline := time.After(waitTimeout)
	for !sawError {
		select {
		case ev := <-sub.Events():
			if ev.Type == core.EventError && strings.Contains(ev.Message, "build of cpu-base failed") {
				sawError = true
			}
		case <-deadline:
			t.Fatal("missing EventError for failed build")
		}
	}
}

// TestSyncFailurePublishesEventError verifies sync failures reach the bus.
func TestSyncFailurePublishesEventError(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	gr := createGitRepoRow(t, st, "/nonexistent/repo.git")

	bus := events.New()
	sub := bus.Subscribe()
	defer sub.Close()

	svc := New(st, WithWorkDir(t.TempDir()), WithEventBus(bus))
	if err := svc.Sync(ctx, gr.ID); err == nil {
		t.Fatal("expected Sync error")
	}

	deadline := time.After(waitTimeout)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type == core.EventError && strings.Contains(ev.Message, "git sync failed") {
				return
			}
		case <-deadline:
			t.Fatal("missing EventError for sync failure")
		}
	}
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", waitTimeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// errBuildBoom is the injected build failure.
var errBuildBoom = &buildBoomError{}

type buildBoomError struct{}

func (e *buildBoomError) Error() string { return "build boom" }
