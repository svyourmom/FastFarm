package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestCreateGitRepoDefaults(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	repo, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/farm/images.git"})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}
	if repo.ID == "" {
		t.Error("repo ID is empty")
	}
	if repo.Branch != "main" {
		t.Errorf("Branch = %q, want default main", repo.Branch)
	}
	if repo.PollIntervalSec != 300 {
		t.Errorf("PollIntervalSec = %d, want default 300", repo.PollIntervalSec)
	}
	if repo.LastSyncedAt != nil {
		t.Errorf("LastSyncedAt = %v, want nil", repo.LastSyncedAt)
	}
	if repo.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero")
	}

	// Explicit values are preserved.
	repo2, err := s.CreateGitRepo(ctx, core.GitRepo{
		URL:             "https://example.com/other.git",
		Branch:          "dev",
		PollIntervalSec: 60,
	})
	if err != nil {
		t.Fatalf("CreateGitRepo explicit: %v", err)
	}
	if repo2.Branch != "dev" || repo2.PollIntervalSec != 60 {
		t.Errorf("explicit values not preserved: %+v", repo2)
	}

	// Duplicate URL violates the UNIQUE constraint.
	if _, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/farm/images.git"}); err == nil {
		t.Error("duplicate repo URL succeeded, want UNIQUE violation")
	}

	if _, err := s.GetGitRepoByID(ctx, "ghost"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetGitRepoByID(missing) = %v, want sql.ErrNoRows", err)
	}
}

func TestUpdateGitRepoPatchSemantics(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	repo, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/a.git"})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}

	synced := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	branch := "release"
	poll := 120
	commit := "deadbeef"
	lastErr := "first failure"
	u, err := s.UpdateGitRepo(ctx, repo.ID, core.GitRepoPatch{
		Branch:          &branch,
		PollIntervalSec: &poll,
		LastCommit:      &commit,
		LastSyncedAt:    &synced,
		LastError:       &lastErr,
	})
	if err != nil {
		t.Fatalf("UpdateGitRepo: %v", err)
	}
	if u.Branch != "release" || u.PollIntervalSec != 120 || u.LastCommit != "deadbeef" ||
		u.LastError != "first failure" || u.LastSyncedAt == nil || !u.LastSyncedAt.Equal(synced) {
		t.Errorf("patch not fully applied: %+v", u)
	}

	// Nil fields leave values unchanged.
	branch2 := "hotfix"
	u, err = s.UpdateGitRepo(ctx, repo.ID, core.GitRepoPatch{Branch: &branch2})
	if err != nil {
		t.Fatalf("UpdateGitRepo(branch only): %v", err)
	}
	if u.Branch != "hotfix" {
		t.Errorf("Branch = %q, want hotfix", u.Branch)
	}
	if u.PollIntervalSec != 120 || u.LastCommit != "deadbeef" || u.LastError != "first failure" ||
		u.LastSyncedAt == nil || !u.LastSyncedAt.Equal(synced) {
		t.Errorf("nil patch fields clobbered existing values: %+v", u)
	}

	// Pointer to "" clears last_error (NULL → "").
	empty := ""
	u, err = s.UpdateGitRepo(ctx, repo.ID, core.GitRepoPatch{LastError: &empty})
	if err != nil {
		t.Fatalf("UpdateGitRepo(clear error): %v", err)
	}
	if u.LastError != "" {
		t.Errorf("LastError = %q, want cleared", u.LastError)
	}

	// Unknown repo.
	if _, err := s.UpdateGitRepo(ctx, "ghost", core.GitRepoPatch{}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateGitRepo(missing) = %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteGitRepo(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	repo, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/del.git"})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}
	if err := s.DeleteGitRepo(ctx, repo.ID); err != nil {
		t.Fatalf("DeleteGitRepo: %v", err)
	}
	if _, err := s.GetGitRepoByID(ctx, repo.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetGitRepoByID after delete = %v, want sql.ErrNoRows", err)
	}
	if err := s.DeleteGitRepo(ctx, repo.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second DeleteGitRepo = %v, want sql.ErrNoRows", err)
	}
	// The freed URL can be reused.
	if _, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/del.git"}); err != nil {
		t.Errorf("recreate after delete: %v", err)
	}
}

func TestListGitReposOrdering(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	r1, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/1.git"})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}
	r2, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/2.git"})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}
	r3, err := s.CreateGitRepo(ctx, core.GitRepo{URL: "https://example.com/3.git"})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}

	// Pin created_at values so ordering is deterministic.
	setGitRepoCreatedAt(t, s, r3.ID, "2021-01-01T00:00:00.000000000Z")
	setGitRepoCreatedAt(t, s, r1.ID, "2022-01-01T00:00:00.000000000Z")
	setGitRepoCreatedAt(t, s, r2.ID, "2023-01-01T00:00:00.000000000Z")

	repos, err := s.ListGitRepos(ctx)
	if err != nil {
		t.Fatalf("ListGitRepos: %v", err)
	}
	if len(repos) != 3 {
		t.Fatalf("ListGitRepos = %d repos, want 3", len(repos))
	}
	wantOrder := []string{r3.ID, r1.ID, r2.ID}
	for i, want := range wantOrder {
		if repos[i].ID != want {
			t.Errorf("ListGitRepos[%d].ID = %q, want %q (created_at order)", i, repos[i].ID, want)
		}
	}
}
