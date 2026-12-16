// Package store implements the core.Store persistence port
// (internal/core/ports.go) on top of SQLite using the pure-Go driver
// modernc.org/sqlite (Wave 0 decision: no CGO, so cross-arch static builds
// for linux/amd64 and linux/arm64 work unchanged).
//
// Design notes:
//
//   - Every pooled connection is opened with PRAGMA journal_mode=WAL,
//     PRAGMA foreign_keys=ON and PRAGMA busy_timeout=5000 via the driver's
//     per-connection _pragma DSN parameters. These pragmas are
//     connection-scoped, so they must be applied per connection, not once
//     per pool. _txlock=immediate makes transactions start as BEGIN
//     IMMEDIATE: a deferred transaction that reads first then upgrades to a
//     write lock can fail with SQLITE_BUSY without invoking the busy
//     handler (upgrade deadlock), whereas immediate transactions let
//     busy_timeout serialize writers cleanly.
//   - Migrations are embedded with embed.FS over migrations/*.sql, tracked
//     in a schema_migrations table (version + applied_at), and each
//     migration is applied inside a transaction. Opening is idempotent:
//     already-applied migrations are skipped.
//   - Timestamps are stored as fixed-width RFC 3339 UTC strings (always 9
//     fractional digits), so they sort chronologically as strings
//     (MarkOfflineBefore relies on string comparison) and round-trip
//     through time.Time without driver-specific parsing.
//   - IDs are opaque unique identifiers: 16 crypto/rand bytes, hex-encoded.
//   - MAC addresses are normalized to lowercase, colon-separated form on
//     every write and every lookup.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Compile-time proof that *Store satisfies the frozen persistence port.
var _ core.Store = (*Store)(nil)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	// dbFileName is the database file used when Open is given a directory.
	dbFileName = "fastfarm.db"

	// busyTimeoutMS is the PRAGMA busy_timeout applied to every connection.
	busyTimeoutMS = 5000

	// openPingAttempts bounds how many times Open retries the initial ping
	// while it fails with SQLITE_BUSY. On a fresh database several
	// concurrent openers race to convert the journal to WAL, and that
	// conversion can fail immediately with SQLITE_BUSY even though
	// busy_timeout is already set on the same connection (the busy handler
	// does not absorb the mode-conversion conflict). A short bounded
	// retry settles it; any other error fails fast.
	openPingAttempts = 12

	// openPingBaseDelay/openPingMaxDelay bound the exponential backoff
	// between open-ping retries (10ms, doubling, capped at 100ms).
	openPingBaseDelay = 10 * time.Millisecond
	openPingMaxDelay  = 100 * time.Millisecond

	// maxBuildLogBytes caps images.build_log; longer logs keep only the tail.
	maxBuildLogBytes = 64 * 1024

	// timeLayout is a fixed-width RFC 3339 layout (always nine fractional
	// digits, always UTC) so timestamps compare correctly as plain strings.
	timeLayout = "2006-01-02T15:04:05.000000000Z07:00"
)

// Store is the SQLite-backed implementation of core.Store. It is safe for
// concurrent use: the underlying *sql.DB is a connection pool, WAL journaling
// allows concurrent readers, and busy_timeout plus immediate transactions
// serialize writers.
type Store struct {
	db *sql.DB
}

// Open opens (creating if necessary) the FastFarm SQLite database at path and
// applies all embedded migrations.
//
// path may be a database file or a directory: when path is an existing
// directory or ends with a path separator, <path>/fastfarm.db is used;
// otherwise path is treated as a file path and its parent directories are
// created. The connection pool is configured with WAL journaling, foreign
// keys enabled, and a 5s busy timeout. The initial ping retries briefly on
// SQLITE_BUSY to absorb the fresh-database WAL-conversion race between
// concurrent openers (see pingBusyRetry).
func Open(path string) (*Store, error) {
	file, err := resolveDBPath(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsnFor(file))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", file, err)
	}
	s := &Store{db: db}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pingBusyRetry(ctx, s.db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping %s: %w", file, err)
	}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database connection pool.
func (s *Store) Close() error { return s.db.Close() }

// pingBusyRetry pings the pool, retrying while the failure is SQLITE_BUSY.
//
// Opening a fresh database concurrently is a known SQLITE_BUSY race: the
// driver applies PRAGMA journal_mode(WAL) during connection setup, and the
// journal-mode conversion returns SQLITE_BUSY immediately when another
// connection is mid-conversion — the busy handler (and the busy_timeout
// pragma, applied first on the same connection) does not absorb that
// conflict. Once one opener succeeds the database is in WAL and the race is
// gone, so a bounded retry with exponential backoff is the correct fix;
// duplicating the pragmas in the DSN would not help. Non-busy errors (and
// context expiry) fail immediately.
func pingBusyRetry(ctx context.Context, db *sql.DB) error {
	delay := openPingBaseDelay
	var err error
	for attempt := 1; attempt <= openPingAttempts; attempt++ {
		err = db.PingContext(ctx)
		if err == nil {
			return nil
		}
		var serr *sqlite.Error
		if !errors.As(err, &serr) || serr.Code() != sqlite3.SQLITE_BUSY {
			return err
		}
		if attempt == openPingAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		if delay *= 2; delay > openPingMaxDelay {
			delay = openPingMaxDelay
		}
	}
	return err
}

// resolveDBPath maps the Open argument to a concrete database file path,
// creating parent directories for file paths.
func resolveDBPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("store: empty database path")
	}
	if strings.HasSuffix(path, string(os.PathSeparator)) {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return "", fmt.Errorf("store: create data dir %s: %w", path, err)
		}
		return filepath.Join(path, dbFileName), nil
	}
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return filepath.Join(path, dbFileName), nil
		}
		return path, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("store: stat %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("store: create parent of %s: %w", path, err)
	}
	return path, nil
}

// dsnFor builds the driver DSN for an absolute database file path. Pragmas
// are passed as _pragma query parameters so they are applied to every pooled
// connection (foreign_keys and busy_timeout are per-connection, journal_mode
// is per-database but re-asserted is harmless). _txlock=immediate starts all
// transactions as BEGIN IMMEDIATE to avoid deferred-write upgrade deadlocks.
func dsnFor(file string) string {
	return "file://" + escapeURIPath(filepath.ToSlash(file)) +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=busy_timeout(" + strconv.Itoa(busyTimeoutMS) + ")" +
		"&_txlock=immediate"
}

// escapeURIPath percent-encodes every byte except the unreserved characters
// and the path/authority punctuation SQLite's URI parser expects, so even
// exotic file names ('#', '%', '?', spaces) survive the file: DSN round-trip.
func escapeURIPath(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~',
			c == '/', c == ':', c == '@':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

var leadingDigits = regexp.MustCompile(`^[0-9]+`)

// migrate applies every embedded migration not yet recorded in
// schema_migrations. Each migration runs inside its own IMMEDIATE
// transaction and is re-checked for prior application inside the transaction
// so concurrent Open calls on the same fresh database cannot double-insert.
// Migrations are applied in filename order (numeric prefix).
func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		filename   TEXT NOT NULL UNIQUE,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: bootstrap schema_migrations: %w", err)
	}
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("store: list migrations: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		base := filepath.Base(name)
		version, err := migrationVersion(base)
		if err != nil {
			return err
		}
		applied, err := s.migrationApplied(ctx, s.db, version)
		if err != nil {
			return err
		}
		if applied {
			continue
		}
		body, err := fs.ReadFile(migrationsFS, name)
		if err != nil {
			return fmt.Errorf("store: read migration %s: %w", base, err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: begin migration %s: %w", base, err)
		}
		// Re-check inside the transaction: another opener may have applied
		// it between the check above and our write lock acquisition.
		applied, err = s.migrationApplied(ctx, tx, version)
		if err != nil {
			tx.Rollback()
			return err
		}
		if applied {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("store: commit migration %s: %w", base, err)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: apply migration %s: %w", base, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, filename, applied_at) VALUES (?, ?, ?)`,
			version, base, nowString()); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: record migration %s: %w", base, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %s: %w", base, err)
		}
	}
	return nil
}

// migrationApplied reports whether version is recorded in schema_migrations.
func (s *Store) migrationApplied(ctx context.Context, q queryable, version int) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: check migration %d: %w", version, err)
	}
	return n > 0, nil
}

// queryable is the read surface migrate needs (implemented by *sql.DB and
// *sql.Tx).
type queryable interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// migrationVersion parses the leading numeric prefix of a migration filename
// (e.g. "002_add_foo.sql" -> 2).
func migrationVersion(filename string) (int, error) {
	m := leadingDigits.FindString(filename)
	if m == "" {
		return 0, fmt.Errorf("store: migration %q: filename must start with a numeric version", filename)
	}
	v, err := strconv.Atoi(m)
	if err != nil {
		return 0, fmt.Errorf("store: migration %q: bad version prefix: %w", filename, err)
	}
	return v, nil
}

// formatTime renders t as a fixed-width UTC RFC 3339 string (see timeLayout).
func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

// nowString is formatTime(time.Now()).
func nowString() string { return formatTime(time.Now()) }

// parseTime parses timestamps written by this package. It also accepts
// SQLite's CURRENT_TIMESTAMP rendering ("2006-01-02 15:04:05") as a
// defensive fallback for rows written outside the store.
func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("store: cannot parse timestamp %q", s)
}

// newID returns an opaque unique identifier: 16 crypto/rand bytes,
// hex-encoded (32 chars).
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("store: generate id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// nullString maps the empty string to SQL NULL for nullable text columns
// (matching how NULLs scan back to "").
func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// nullTime maps a nil/zero timestamp to SQL NULL.
func nullTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return formatTime(*t)
}

// boolInt renders a Go bool for SQLite BOOLEAN (INTEGER 0/1) columns.
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// normalizeMAC converts a MAC address in any common notation (colon-,
// dash- or dot-separated, with or without separators, any case) to the
// canonical lowercase colon-separated form stored in the database.
func normalizeMAC(mac string) (string, error) {
	var digits strings.Builder
	for _, r := range strings.TrimSpace(mac) {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r >= 'a' && r <= 'f':
			digits.WriteRune(r)
		case r >= 'A' && r <= 'F':
			digits.WriteRune(r + ('a' - 'A'))
		case r == ':' || r == '-' || r == '.' || r == ' ':
			// separator: ignored, canonical colons are re-inserted below
		default:
			return "", fmt.Errorf("store: invalid MAC address %q", mac)
		}
	}
	hexDigits := digits.String()
	if len(hexDigits) != 12 {
		return "", fmt.Errorf("store: invalid MAC address %q", mac)
	}
	parts := make([]string, 6)
	for i := range parts {
		parts[i] = hexDigits[2*i : 2*i+2]
	}
	return strings.Join(parts, ":"), nil
}

// rowScanner is the Scan surface shared by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// requireNode returns sql.ErrNoRows when the node does not exist.
func (s *Store) requireNode(ctx context.Context, id string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM nodes WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	return err
}

// requireImage returns sql.ErrNoRows when the image does not exist.
func (s *Store) requireImage(ctx context.Context, id string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM images WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	return err
}

// requireCluster returns sql.ErrNoRows when the cluster does not exist.
func (s *Store) requireCluster(ctx context.Context, id string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM clusters WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	return err
}
