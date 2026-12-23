package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestMigration006BackfillsBuiltCommit(t *testing.T) {
	ctx := context.Background()
	dbFile := filepath.Join(t.TempDir(), "fastfarm.db")
	createV5Database(t, dbFile)

	s, err := Open(dbFile)
	if err != nil {
		t.Fatalf("Open(existing v5 database): %v", err)
	}
	defer s.Close()

	if n := queryInt(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version = 6 AND filename = '006_on_demand_builds.sql'`); n != 1 {
		t.Errorf("migration 006 records = %d, want 1", n)
	}
	images, err := s.ListImages(ctx)
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	if len(images) != 2 {
		t.Fatalf("ListImages returned %d images, want 2", len(images))
	}
	for _, img := range images {
		switch img.Name {
		case "ready-git":
			if img.BuiltCommit != "ready-sha" {
				t.Errorf("ready Git image BuiltCommit = %q, want ready-sha", img.BuiltCommit)
			}
		case "pending-git":
			if img.BuiltCommit != "" {
				t.Errorf("pending Git image BuiltCommit = %q, want empty", img.BuiltCommit)
			}
		default:
			t.Errorf("unexpected image %q", img.Name)
		}
	}
}

// createV5Database builds the schema and migration records produced by
// migrations 001-005, including Git images that predate built_commit.
func createV5Database(t *testing.T, dbFile string) {
	t.Helper()
	ctx := context.Background()
	createV4Database(t, dbFile)

	db, err := sql.Open("sqlite", dsnFor(dbFile))
	if err != nil {
		t.Fatalf("sql.Open(v5 fixture): %v", err)
	}
	body, err := migrationsFS.ReadFile("migrations/005_plugins.sql")
	if err != nil {
		db.Close()
		t.Fatalf("read v5 migration: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		db.Close()
		t.Fatalf("begin v5 fixture: %v", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, string(body)); err != nil {
		db.Close()
		t.Fatalf("apply v5 migration: %v", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, filename, applied_at) VALUES (5, '005_plugins.sql', ?)`,
		nowString()); err != nil {
		db.Close()
		t.Fatalf("record v5 migration: %v", err)
	}
	for _, img := range []struct {
		id, name, status, commit string
	}{
		{"ready-id", "ready-git", string(core.BuildReady), "ready-sha"},
		{"pending-id", "pending-git", string(core.BuildPending), "pending-sha"},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO images
			(id, name, build_status, source, git_commit, updated_at)
			VALUES (?, ?, ?, 'git', ?, ?)`,
			img.id, img.name, img.status, img.commit, nowString()); err != nil {
			db.Close()
			t.Fatalf("insert v5 image %s: %v", img.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		db.Close()
		t.Fatalf("commit v5 fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v5 fixture: %v", err)
	}
}
