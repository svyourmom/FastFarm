package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- shared test helpers ---------------------------------------------------

// newTestStore opens a fresh SQLite-backed Store in a per-test temporary
// directory using the package's own Open constructor (which applies the
// embedded migrations and configures WAL / foreign_keys pragmas).
func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(%q): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

// queryInt runs a single-row, single-int query against the raw pool.
func queryInt(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

// setNodeCreatedAt pins a node's created_at to a fixed timestamp so ordering
// assertions are deterministic (time.Now has nanosecond resolution but two
// calls can still land on the same value).
func setNodeCreatedAt(t *testing.T, s *Store, id, ts string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE nodes SET created_at = ? WHERE id = ?`, ts, id); err != nil {
		t.Fatalf("set created_at for %s: %v", id, err)
	}
}

// setGitRepoCreatedAt pins a git repo's created_at to a fixed timestamp.
func setGitRepoCreatedAt(t *testing.T, s *Store, id, ts string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE git_repos SET created_at = ? WHERE id = ?`, ts, id); err != nil {
		t.Fatalf("set created_at for %s: %v", id, err)
	}
}

// --- Open / pragmas ---------------------------------------------------------

func TestOpenAppliesPragmas(t *testing.T) {
	s := newTestStore(t)

	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}

	var fk int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}

	var busy int
	if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busy != busyTimeoutMS {
		t.Errorf("busy_timeout = %d, want %d", busy, busyTimeoutMS)
	}
}

func TestOpenEnforcesForeignKeys(t *testing.T) {
	s := newTestStore(t)

	// node_reports.node_id → nodes(id): a dangling reference must fail.
	_, err := s.db.Exec(`
		INSERT INTO node_reports (node_id, hardware_json, reported_at)
		VALUES ('does-not-exist', '{}', '2020-01-01T00:00:00.000000000Z')`)
	if err == nil {
		t.Fatal("insert with dangling node_id succeeded, want FK violation")
	}

	// nodes.pinned_image_id → images(id) must also be enforced.
	_, err = s.db.Exec(`
		INSERT INTO nodes (id, mac, arch, status, pinned_image_id, created_at)
		VALUES ('deadbeef', 'aa:bb:cc:dd:ee:01', 'x86_64', 'discovering', 'ghost',
			'2020-01-01T00:00:00.000000000Z')`)
	if err == nil {
		t.Fatal("insert with dangling pinned_image_id succeeded, want FK violation")
	}
}

// --- migrations ---------------------------------------------------------------

func TestMigrationsIdempotentAcrossSequentialOpens(t *testing.T) {
	ctx := context.Background()
	dbFile := filepath.Join(t.TempDir(), "fastfarm.db")

	s1, err := Open(dbFile)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := s1.SetSetting(ctx, "marker", "first-open"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	// Second sequential open: migrations must be skipped without error.
	s2, err := Open(dbFile)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer s2.Close()

	if n := queryInt(t, s2, `SELECT COUNT(*) FROM schema_migrations`); n != 9 {
		t.Errorf("schema_migrations rows = %d, want 9", n)
	}
	for _, want := range []struct {
		version  int
		filename string
	}{{1, "001_init.sql"}, {2, "002_clusters.sql"}, {3, "003_time.sql"}, {4, "004_cluster_addons.sql"}, {5, "005_plugins.sql"}, {6, "006_on_demand_builds.sql"}, {7, "007_inventory_yaml.sql"}, {8, "008_reboot_requested.sql"}, {9, "009_nv_unlocker.sql"}} {
		var filename string
		if err := s2.db.QueryRow(`SELECT filename FROM schema_migrations WHERE version = ?`, want.version).Scan(&filename); err != nil {
			t.Fatalf("read schema_migrations version %d: %v", want.version, err)
		}
		if filename != want.filename {
			t.Errorf("schema_migrations filename for version %d = %q, want %q", want.version, filename, want.filename)
		}
	}
	// Data written before the close survives the reopen.
	v, err := s2.GetSetting(ctx, "marker")
	if err != nil {
		t.Fatalf("GetSetting after reopen: %v", err)
	}
	if v != "first-open" {
		t.Errorf("marker = %q, want first-open", v)
	}
}

func TestMigration008RebootRequestedFromV7(t *testing.T) {
	ctx := context.Background()
	dbFile := filepath.Join(t.TempDir(), "fastfarm.db")

	// Build a real v7 database using only migrations 001 through 007, including
	// an existing node row. Opening it with the current embedded migrations must
	// add reboot_requested without disturbing that row.
	func() {
		raw, err := sql.Open("sqlite", dsnFor(dbFile))
		if err != nil {
			t.Fatalf("sql.Open(v7): %v", err)
		}
		defer func() {
			if err := raw.Close(); err != nil {
				t.Errorf("close v7 database: %v", err)
			}
		}()
		if _, err := raw.ExecContext(ctx, `CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			filename TEXT NOT NULL UNIQUE,
			applied_at TEXT NOT NULL
		)`); err != nil {
			t.Fatalf("create v7 schema_migrations: %v", err)
		}
		names := []string{
			"001_init.sql", "002_clusters.sql", "003_time.sql", "004_cluster_addons.sql",
			"005_plugins.sql", "006_on_demand_builds.sql", "007_inventory_yaml.sql",
		}
		for i, name := range names {
			body, err := migrationsFS.ReadFile("migrations/" + name)
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			if _, err := raw.ExecContext(ctx, string(body)); err != nil {
				t.Fatalf("apply %s: %v", name, err)
			}
			if _, err := raw.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, filename, applied_at) VALUES (?, ?, ?)`,
				i+1, name, nowString()); err != nil {
				t.Fatalf("record %s: %v", name, err)
			}
		}
		if _, err := raw.ExecContext(ctx, `
			INSERT INTO nodes (id, mac, arch, status, created_at)
			VALUES (?, ?, ?, ?, ?)`,
			"node-v7", "aa:bb:cc:dd:ee:70", "x86_64", "online",
			"2026-01-01T00:00:00.000000000Z"); err != nil {
			t.Fatalf("insert v7 node: %v", err)
		}
	}()

	s, err := Open(dbFile)
	if err != nil {
		t.Fatalf("Open(v7 database): %v", err)
	}
	defer s.Close()
	n, err := s.GetNodeByID(ctx, "node-v7")
	if err != nil {
		t.Fatalf("GetNodeByID after migration 008: %v", err)
	}
	if n.RebootRequested {
		t.Error("existing v7 node reboot_requested = true, want default false")
	}
	if got := queryInt(t, s, `SELECT COUNT(*) FROM schema_migrations`); got != 9 {
		t.Errorf("schema_migrations rows = %d, want 9", got)
	}
}

func TestConcurrentOpensOnFreshDatabase(t *testing.T) {
	const openers = 4
	dbFile := filepath.Join(t.TempDir(), "fastfarm.db")

	stores := make([]*Store, openers)
	errs := make(chan error, openers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			s, err := Open(dbFile)
			if err == nil {
				stores[i] = s
			}
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Open: %v", err)
		}
	}
	defer func() {
		for _, s := range stores {
			if s != nil {
				s.Close()
			}
		}
	}()

	if n := queryInt(t, stores[0], `SELECT COUNT(*) FROM schema_migrations`); n != 9 {
		t.Errorf("schema_migrations rows = %d, want 9", n)
	}
}

func TestOpenEmptyPathFails(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open(\"\") succeeded, want error")
	}
}

func TestResolveDBPath(t *testing.T) {
	dir := t.TempDir()

	t.Run("existing directory", func(t *testing.T) {
		got, err := resolveDBPath(dir)
		if err != nil {
			t.Fatalf("resolveDBPath: %v", err)
		}
		if want := filepath.Join(dir, dbFileName); got != want {
			t.Errorf("resolveDBPath(%q) = %q, want %q", dir, got, want)
		}
	})

	t.Run("directory with trailing separator", func(t *testing.T) {
		got, err := resolveDBPath(dir + string(os.PathSeparator))
		if err != nil {
			t.Fatalf("resolveDBPath: %v", err)
		}
		if want := filepath.Join(dir, dbFileName); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("nonexistent file path creates parent dirs", func(t *testing.T) {
		target := filepath.Join(dir, "a", "b", "custom.db")
		got, err := resolveDBPath(target)
		if err != nil {
			t.Fatalf("resolveDBPath: %v", err)
		}
		if got != target {
			t.Errorf("resolveDBPath = %q, want %q", got, target)
		}
		if fi, err := os.Stat(filepath.Dir(target)); err != nil || !fi.IsDir() {
			t.Errorf("parent dir not created: %v", err)
		}
	})
}

// --- unit helpers --------------------------------------------------------------

func TestNormalizeMAC(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"already canonical", "aa:bb:cc:dd:ee:ff", "aa:bb:cc:dd:ee:ff"},
		{"uppercase", "AA:BB:CC:DD:EE:FF", "aa:bb:cc:dd:ee:ff"},
		{"dash separated", "aa-bb-cc-dd-ee-ff", "aa:bb:cc:dd:ee:ff"},
		{"mixed case dash", "Aa-Bb-Cc-Dd-Ee-Ff", "aa:bb:cc:dd:ee:ff"},
		{"cisco dot notation", "aabb.ccdd.eeff", "aa:bb:cc:dd:ee:ff"},
		{"no separators", "AABBCCDDEEFF", "aa:bb:cc:dd:ee:ff"},
		{"space separated", "aa bb cc dd ee ff", "aa:bb:cc:dd:ee:ff"},
		{"surrounding whitespace", "  aa:bb:cc:dd:ee:ff  ", "aa:bb:cc:dd:ee:ff"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeMAC(tc.in)
			if err != nil {
				t.Fatalf("normalizeMAC(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("normalizeMAC(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	invalid := []string{
		"",
		"aa:bb:cc:dd:ee",       // too short
		"aa:bb:cc:dd:ee:ff:00", // too long
		"gg:bb:cc:dd:ee:ff",    // non-hex letter
		"aa;bb;cc;dd;ee;ff",    // unsupported separator
		"zz",
	}
	for _, in := range invalid {
		t.Run("invalid "+in, func(t *testing.T) {
			if got, err := normalizeMAC(in); err == nil {
				t.Errorf("normalizeMAC(%q) = %q, want error", in, got)
			}
		})
	}
}

func TestEscapeURIPath(t *testing.T) {
	got := escapeURIPath("/tmp/fast farm#100%?db")
	want := "/tmp/fast%20farm%23100%25%3Fdb"
	if got != want {
		t.Errorf("escapeURIPath = %q, want %q", got, want)
	}
	// Unreserved characters and path punctuation pass through untouched.
	keep := "/a-b_c.d~e:f@g"
	if got := escapeURIPath(keep); got != keep {
		t.Errorf("escapeURIPath(%q) = %q, want unchanged", keep, got)
	}
}

func TestMigrationVersion(t *testing.T) {
	tests := []struct {
		filename string
		want     int
	}{
		{"001_init.sql", 1},
		{"002_add_foo.sql", 2},
		{"0003.sql", 3},
		{"10_x.sql", 10},
	}
	for _, tc := range tests {
		got, err := migrationVersion(tc.filename)
		if err != nil {
			t.Errorf("migrationVersion(%q): %v", tc.filename, err)
			continue
		}
		if got != tc.want {
			t.Errorf("migrationVersion(%q) = %d, want %d", tc.filename, got, tc.want)
		}
	}
	for _, bad := range []string{"", "abc.sql", "_01.sql"} {
		if _, err := migrationVersion(bad); err == nil {
			t.Errorf("migrationVersion(%q) succeeded, want error", bad)
		}
	}
}

func TestTimeFormatRoundTrip(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 22, 38, 0, 123456789, time.UTC)
	s := formatTime(t0)
	if len(s) != 30 || !strings.HasSuffix(s, "Z") {
		t.Errorf("formatTime = %q, want fixed-width 30-char UTC RFC 3339", s)
	}
	parsed, err := parseTime(s)
	if err != nil {
		t.Fatalf("parseTime(%q): %v", s, err)
	}
	if !parsed.Equal(t0) {
		t.Errorf("round trip = %v, want %v", parsed, t0)
	}

	// Non-UTC inputs are normalized to UTC.
	tz := time.FixedZone("UTC+2", 2*3600)
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, tz)
	fs := formatTime(t1)
	if !strings.HasSuffix(fs, "Z") {
		t.Errorf("formatTime(non-UTC) = %q, want UTC suffix", fs)
	}
	p1, err := parseTime(fs)
	if err != nil || !p1.Equal(t1) {
		t.Errorf("parseTime(%q) = %v, %v; want %v", fs, p1, err, t1)
	}

	// Fixed-width rendering sorts chronologically as plain strings.
	a := formatTime(t0)
	b := formatTime(t0.Add(time.Second))
	if !(a < b) {
		t.Errorf("string ordering broken: %q >= %q", a, b)
	}

	// SQLite CURRENT_TIMESTAMP fallback parses as UTC.
	p2, err := parseTime("2026-12-12 22:38:00")
	if err != nil {
		t.Fatalf("parseTime(SQLite format): %v", err)
	}
	if !p2.Equal(time.Date(2026, 12, 12, 22, 38, 0, 0, time.UTC)) {
		t.Errorf("parseTime(SQLite format) = %v", p2)
	}

	if _, err := parseTime("not-a-time"); err == nil {
		t.Error("parseTime(garbage) succeeded, want error")
	}
}

func TestCapBuildLog(t *testing.T) {
	if got := capBuildLog("hello"); got != "hello" {
		t.Errorf("short log modified: %q", got)
	}
	exact := strings.Repeat("x", maxBuildLogBytes)
	if got := capBuildLog(exact); got != exact {
		t.Error("log at exactly the cap was modified")
	}
	long := strings.Repeat("x", maxBuildLogBytes+4096) + "TAIL"
	got := capBuildLog(long)
	if len(got) != maxBuildLogBytes {
		t.Errorf("capped log length = %d, want %d", len(got), maxBuildLogBytes)
	}
	if !strings.HasSuffix(got, "TAIL") {
		t.Error("capped log does not keep the tail")
	}
	if got != long[len(long)-maxBuildLogBytes:] {
		t.Error("capped log is not the exact tail")
	}
}

func TestNullHelpers(t *testing.T) {
	if v := nullString(""); v != nil {
		t.Errorf(`nullString("") = %v, want nil`, v)
	}
	if v := nullString("x"); v != "x" {
		t.Errorf(`nullString("x") = %v`, v)
	}
	if v := nullTime(nil); v != nil {
		t.Errorf("nullTime(nil) = %v, want nil", v)
	}
	zero := time.Time{}
	if v := nullTime(&zero); v != nil {
		t.Errorf("nullTime(zero) = %v, want nil", v)
	}
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	if v := nullTime(&now); v != formatTime(now) {
		t.Errorf("nullTime(t) = %v, want %v", v, formatTime(now))
	}
	if boolInt(true) != 1 || boolInt(false) != 0 {
		t.Error("boolInt broken")
	}
}
