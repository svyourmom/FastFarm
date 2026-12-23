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

// TestSyncPublishesSummaryWithoutCallingBuilder verifies lazy registration:
// the deprecated builder injection is never invoked and the bus receives a
// concise on-demand sync summary instead of per-image build events.
func TestSyncPublishesSummaryWithoutCallingBuilder(t *testing.T) {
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
	svc := New(st, WithWorkDir(t.TempDir()), WithEventBus(bus), WithBuilder(builder))
	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got := builder.names(); len(got) != 0 {
		t.Errorf("Sync invoked builder for %v", got)
	}
	img, err := st.GetImageByName(ctx, "cpu-base")
	if err != nil || img.BuildStatus != core.BuildPending {
		t.Errorf("registered image = %+v, err = %v; want pending", img, err)
	}

	deadline := time.After(waitTimeout)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type == core.EventBuild && strings.Contains(ev.Message, "synced 1 image definitions") && strings.Contains(ev.Message, "on-demand builds") {
				return
			}
		case <-deadline:
			t.Fatal("missing lazy sync summary EventBuild")
		}
	}
}

// TestSyncPreservesFailedImageWithoutRetry verifies that a newer upstream
// commit does not clear a failed verdict or dispatch another eager build.
func TestSyncPreservesFailedImageWithoutRetry(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("cpu/image.yaml", cpuYAML)
	repo.commitAll("initial")
	gr := createGitRepoRow(t, st, repo.bare)
	trigger := newRecordingTrigger(4)
	trigger.err = errBuildBoom
	svc := New(st, WithWorkDir(t.TempDir()), WithBuildTrigger(trigger.Run))

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	img, err := st.GetImageByName(ctx, "cpu-base")
	if err != nil {
		t.Fatalf("GetImageByName: %v", err)
	}
	failed := core.BuildFailed
	if _, err := st.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &failed}); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	repo.write("cpu/image.yaml", strings.Replace(cpuYAML, ":1", ":2", 1))
	repo.commitAll("update OCI tag")
	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("second Sync: %v", err)
	}

	got, err := st.GetImageByID(ctx, img.ID)
	if err != nil {
		t.Fatalf("GetImageByID: %v", err)
	}
	if got.BuildStatus != core.BuildFailed {
		t.Errorf("BuildStatus = %q after commit sync, want failed", got.BuildStatus)
	}
	if built := trigger.names(); len(built) != 0 || !trigger.drainEmpty() {
		t.Errorf("failed image was automatically retried: %v", built)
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
