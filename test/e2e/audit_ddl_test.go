package e2e

// audit_ddl_test.go — Wave 3B contract audit part 3: the authoritative
// migration (internal/store/migrations/001_init.sql, which internal/store
// applies verbatim) must match the documented data model in
// docs/DESIGN_SPEC.md §6 table-for-table and column-for-column. The spec
// claims the migration is normative and the migration claims the spec is the
// source of truth; this test makes that circular claim verifiable.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestMigrationMatchesDesignSpecSchema compares parsed CREATE TABLE bodies
// from both sources.
func TestMigrationMatchesDesignSpecSchema(t *testing.T) {
	root := repoRoot(t)

	specSQL := extractSpecDataModelBlock(t, filepath.Join(root, "docs/DESIGN_SPEC.md"))
	migSQL, err := os.ReadFile(filepath.Join(root, "internal/store/migrations/001_init.sql"))
	if err != nil {
		t.Fatalf("read 001_init.sql: %v", err)
	}

	spec := parseSQLTables(specSQL)
	mig := parseSQLTables(string(migSQL))

	// Sanity: both sides must parse to the documented seven tables; a silent
	// parser failure would make the audit vacuous.
	if len(spec) != 7 {
		t.Fatalf("DESIGN_SPEC §6 parsed %d tables, want 7 — spec block moved or parser drifted", len(spec))
	}
	if len(mig) != 7 {
		t.Fatalf("001_init.sql parsed %d tables, want 7 — migration changed; re-audit the spec", len(mig))
	}

	for name, specCols := range spec {
		migCols, ok := mig[name]
		if !ok {
			t.Errorf("table %q documented in DESIGN_SPEC §6 but missing from 001_init.sql", name)
			continue
		}
		if !sameStringSet(specCols, migCols) {
			t.Errorf("table %q columns drift:\n  spec: %v\n  migration: %v", name, sorted(specCols), sorted(migCols))
		}
	}
	for name := range mig {
		if _, ok := spec[name]; !ok {
			t.Errorf("table %q exists in 001_init.sql but is undocumented in DESIGN_SPEC §6", name)
		}
	}
}

// TestMigrationColumnCounts pins per-table column counts so a rename inside
// both files (which set-comparison would still catch via count) cannot slip
// through a vacuous parse.
func TestMigrationColumnCounts(t *testing.T) {
	migSQL, err := os.ReadFile(filepath.Join(repoRoot(t), "internal/store/migrations/001_init.sql"))
	if err != nil {
		t.Fatalf("read 001_init.sql: %v", err)
	}
	want := map[string]int{
		"nodes":        11,
		"node_reports": 5,
		"node_tags":    3,
		"images":       21,
		"image_tags":   3,
		"settings":     3,
		"git_repos":    8,
	}
	got := parseSQLTables(string(migSQL))
	for table, n := range want {
		if len(got[table]) != n {
			t.Errorf("table %s has %d columns, want %d", table, len(got[table]), n)
		}
	}
}

// --- SQL parsing helpers -------------------------------------------------------

var createTableRe = regexp.MustCompile(`^CREATE TABLE (?:IF NOT EXISTS )?([A-Za-z0-9_]+) \($`)

// constraintPrefixes are table-level constraint lines inside a CREATE TABLE
// body; they carry no column name.
var constraintPrefixes = []string{"PRIMARY KEY", "FOREIGN KEY", "UNIQUE", "CHECK", "CONSTRAINT"}

// parseSQLTables maps table name → column names for every CREATE TABLE in
// src. Inline `--` comments are stripped; constraint lines are skipped.
func parseSQLTables(src string) map[string][]string {
	out := map[string][]string{}
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		m := createTableRe.FindStringSubmatch(strings.TrimSpace(lines[i]))
		if m == nil {
			continue
		}
		var cols []string
		for j := i + 1; j < len(lines); j++ {
			ln := strings.TrimSpace(lines[j])
			if ln == ");" || ln == ")" {
				break
			}
			if idx := strings.Index(ln, "--"); idx >= 0 {
				ln = strings.TrimSpace(ln[:idx])
			}
			if ln == "" {
				continue
			}
			upper := strings.ToUpper(ln)
			skip := false
			for _, p := range constraintPrefixes {
				if strings.HasPrefix(upper, p) {
					skip = true
					break
				}
			}
			if skip {
				continue
			}
			cols = append(cols, strings.Fields(ln)[0])
		}
		out[m[1]] = cols
	}
	return out
}

// extractSpecDataModelBlock returns the first ```sql fenced block inside
// docs/DESIGN_SPEC.md §6 ("Data Model (SQLite)").
func extractSpecDataModelBlock(t *testing.T, path string) string {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	inSection := false
	inBlock := false
	var block []string
	for _, ln := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(ln)
		if !inSection {
			if strings.HasPrefix(trimmed, "## 6.") && strings.Contains(trimmed, "Data Model") {
				inSection = true
			}
			continue
		}
		if !inBlock {
			if trimmed == "```sql" {
				inBlock = true
			}
			continue
		}
		if trimmed == "```" {
			break
		}
		block = append(block, ln)
	}
	if len(block) == 0 {
		t.Fatal("docs/DESIGN_SPEC.md §6: no ```sql block found")
	}
	return strings.Join(block, "\n")
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[string]bool{}
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		if !set[s] {
			return false
		}
	}
	return true
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
