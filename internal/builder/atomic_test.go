package builder

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewStagingDir(t *testing.T) {
	dataDir := t.TempDir()

	dir, err := newStagingDir(dataDir, "img1")
	if err != nil {
		t.Fatalf("newStagingDir: %v", err)
	}
	if filepath.Dir(dir) != dataDir {
		t.Errorf("staging dir %q not under data dir %q", dir, dataDir)
	}
	if !strings.HasPrefix(filepath.Base(dir), "img1.tmp-") {
		t.Errorf("staging dir base %q lacks <id>.tmp- prefix", filepath.Base(dir))
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("staging dir not created: %v", err)
	}

	// Two stagings for the same ID must never collide.
	dir2, err := newStagingDir(dataDir, "img1")
	if err != nil {
		t.Fatalf("newStagingDir second: %v", err)
	}
	if dir == dir2 {
		t.Errorf("staging dirs collided: %q", dir)
	}
}

func TestSwapIntoPlace(t *testing.T) {
	write := func(t *testing.T, dir, name, body string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	t.Run("fresh publish", func(t *testing.T) {
		dataDir := t.TempDir()
		staging := filepath.Join(dataDir, "img1.tmp-aaa")
		final := filepath.Join(dataDir, "img1")
		write(t, staging, "vmlinuz", "NEW")

		if err := swapIntoPlace(staging, final); err != nil {
			t.Fatalf("swapIntoPlace: %v", err)
		}
		if got := readFile(t, filepath.Join(final, "vmlinuz")); got != "NEW" {
			t.Errorf("final vmlinuz = %q, want NEW", got)
		}
		if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("staging dir still exists after swap: %v", err)
		}
		if entries := dataDirEntries(t, dataDir); len(entries) != 1 || entries[0] != "img1" {
			t.Errorf("data dir entries = %v, want [img1]", entries)
		}
	})

	t.Run("rebuild replaces previous image", func(t *testing.T) {
		dataDir := t.TempDir()
		staging := filepath.Join(dataDir, "img1.tmp-bbb")
		final := filepath.Join(dataDir, "img1")
		write(t, final, "vmlinuz", "OLD")
		write(t, final, "stale.txt", "OLD")
		write(t, staging, "vmlinuz", "NEW")

		if err := swapIntoPlace(staging, final); err != nil {
			t.Fatalf("swapIntoPlace: %v", err)
		}
		if got := readFile(t, filepath.Join(final, "vmlinuz")); got != "NEW" {
			t.Errorf("final vmlinuz = %q, want NEW", got)
		}
		if _, err := os.Lstat(filepath.Join(final, "stale.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale file survived rebuild: %v", err)
		}
		// No backup or staging leftovers.
		for _, name := range dataDirEntries(t, dataDir) {
			if strings.Contains(name, ".old-") || strings.Contains(name, ".tmp-") {
				t.Errorf("leftover directory %q after swap", name)
			}
		}
	})

	t.Run("missing staging dir", func(t *testing.T) {
		dataDir := t.TempDir()
		err := swapIntoPlace(filepath.Join(dataDir, "nope.tmp-x"), filepath.Join(dataDir, "img1"))
		if err == nil || !strings.Contains(err.Error(), "staging dir") {
			t.Fatalf("err = %v, want staging-dir error", err)
		}
	})

	t.Run("first rename fails leaves final untouched", func(t *testing.T) {
		dataDir := t.TempDir()
		staging := filepath.Join(dataDir, "img1.tmp-ccc")
		final := filepath.Join(dataDir, "img1")
		write(t, final, "vmlinuz", "OLD")
		write(t, staging, "vmlinuz", "NEW")

		orig := renameDir
		renameDir = func(string, string) error { return errors.New("injected: rename denied") }
		t.Cleanup(func() { renameDir = orig })

		err := swapIntoPlace(staging, final)
		if err == nil || !strings.Contains(err.Error(), "aside") {
			t.Fatalf("err = %v, want move-aside error", err)
		}
		if got := readFile(t, filepath.Join(final, "vmlinuz")); got != "OLD" {
			t.Errorf("final vmlinuz = %q, want OLD (untouched)", got)
		}
	})

	t.Run("publish failure restores previous image", func(t *testing.T) {
		dataDir := t.TempDir()
		staging := filepath.Join(dataDir, "img1.tmp-ddd")
		final := filepath.Join(dataDir, "img1")
		write(t, final, "vmlinuz", "OLD")
		write(t, staging, "vmlinuz", "NEW")

		orig := renameDir
		var calls int
		renameDir = func(oldpath, newpath string) error {
			calls++
			if calls == 2 { // staging → final fails
				return errors.New("injected: disk full")
			}
			return orig(oldpath, newpath)
		}
		t.Cleanup(func() { renameDir = orig })

		err := swapIntoPlace(staging, final)
		if err == nil || !strings.Contains(err.Error(), "publish") {
			t.Fatalf("err = %v, want publish error", err)
		}
		// The previously published image must be back in place.
		if got := readFile(t, filepath.Join(final, "vmlinuz")); got != "OLD" {
			t.Errorf("final vmlinuz = %q, want OLD (restored)", got)
		}
		for _, name := range dataDirEntries(t, dataDir) {
			if strings.Contains(name, ".old-") {
				t.Errorf("backup directory %q left behind after restore", name)
			}
		}
	})
}

func TestUniqueSuffix(t *testing.T) {
	seen := make(map[string]bool, 64)
	for i := 0; i < 64; i++ {
		s := uniqueSuffix()
		if len(s) != 12 {
			t.Fatalf("uniqueSuffix() = %q, want 12 hex chars", s)
		}
		if seen[s] {
			t.Fatalf("uniqueSuffix() repeated %q", s)
		}
		seen[s] = true
	}
}
