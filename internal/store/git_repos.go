package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// gitRepoColumns is the explicit column list for every git_repos SELECT
// (order matters for scanGitRepo).
const gitRepoColumns = `id, url, branch, poll_interval_sec, last_commit,
	last_synced_at, last_error, created_at`

// CreateGitRepo inserts a new Git repo record. An empty ID is replaced with
// a generated one; empty Branch / non-positive PollIntervalSec fall back to
// the schema defaults ("main", 300). A duplicate URL fails with the SQLite
// UNIQUE constraint error.
func (s *Store) CreateGitRepo(ctx context.Context, repo core.GitRepo) (*core.GitRepo, error) {
	id := repo.ID
	if id == "" {
		var err error
		if id, err = newID(); err != nil {
			return nil, err
		}
	}
	branch := repo.Branch
	if branch == "" {
		branch = "main"
	}
	pollInterval := repo.PollIntervalSec
	if pollInterval <= 0 {
		pollInterval = 300
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO git_repos (id, url, branch, poll_interval_sec, last_commit,
			last_synced_at, last_error, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, repo.URL, branch, pollInterval,
		nullString(repo.LastCommit), nullTime(repo.LastSyncedAt),
		nullString(repo.LastError), nowString())
	if err != nil {
		return nil, fmt.Errorf("store: create git repo %q: %w", repo.URL, err)
	}
	return s.GetGitRepoByID(ctx, id)
}

// GetGitRepoByID returns the repo with the given id, or sql.ErrNoRows when
// unknown.
func (s *Store) GetGitRepoByID(ctx context.Context, id string) (*core.GitRepo, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+gitRepoColumns+` FROM git_repos WHERE id = ?`, id)
	repo, err := scanGitRepo(row)
	if err != nil {
		return nil, err
	}
	return repo, nil
}

// ListGitRepos returns all repos ordered by created_at (id breaks ties).
func (s *Store) ListGitRepos(ctx context.Context) ([]core.GitRepo, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+gitRepoColumns+` FROM git_repos ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list git repos: %w", err)
	}
	defer rows.Close()
	repos := make([]core.GitRepo, 0)
	for rows.Next() {
		repo, err := scanGitRepo(rows)
		if err != nil {
			return nil, err
		}
		repos = append(repos, *repo)
	}
	return repos, rows.Err()
}

// UpdateGitRepo applies the non-nil fields of patch to the repo and returns
// the updated row. Returns sql.ErrNoRows when the repo does not exist.
func (s *Store) UpdateGitRepo(ctx context.Context, id string, patch core.GitRepoPatch) (*core.GitRepo, error) {
	var sets []string
	var args []any
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if patch.Branch != nil {
		add("branch", *patch.Branch)
	}
	if patch.PollIntervalSec != nil {
		add("poll_interval_sec", *patch.PollIntervalSec)
	}
	if patch.LastCommit != nil {
		add("last_commit", nullString(*patch.LastCommit))
	}
	if patch.LastSyncedAt != nil {
		add("last_synced_at", nullTime(patch.LastSyncedAt))
	}
	if patch.LastError != nil {
		add("last_error", nullString(*patch.LastError))
	}
	if len(sets) > 0 {
		q := `UPDATE git_repos SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
		args = append(args, id)
		res, err := s.db.ExecContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("store: update git repo %s: %w", id, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, sql.ErrNoRows
		}
	}
	return s.GetGitRepoByID(ctx, id)
}

// DeleteGitRepo removes the repo record. Returns sql.ErrNoRows when the repo
// does not exist.
func (s *Store) DeleteGitRepo(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM git_repos WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete git repo %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// scanGitRepo scans one git_repos row (see gitRepoColumns) into a core.GitRepo.
func scanGitRepo(row rowScanner) (*core.GitRepo, error) {
	var (
		repo                                core.GitRepo
		lastCommit, lastSyncedAt, lastError sql.NullString
		created                             string
	)
	if err := row.Scan(&repo.ID, &repo.URL, &repo.Branch, &repo.PollIntervalSec,
		&lastCommit, &lastSyncedAt, &lastError, &created); err != nil {
		return nil, err
	}
	repo.LastCommit = lastCommit.String
	repo.LastError = lastError.String
	if lastSyncedAt.Valid {
		t, err := parseTime(lastSyncedAt.String)
		if err != nil {
			return nil, err
		}
		repo.LastSyncedAt = &t
	}
	createdAt, err := parseTime(created)
	if err != nil {
		return nil, err
	}
	repo.CreatedAt = createdAt
	return &repo, nil
}
