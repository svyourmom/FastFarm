package builder

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// atomic.go implements the staging + atomic-publish scheme required by
// docs/DESIGN_SPEC.md §4 step 4 ("Atomic Swap"): builds are assembled in a
// unique staging directory under the data dir and only renamed into their
// final /data/images/<id>/ location once every artifact is present, so a
// half-built image is never visible to booting nodes or to the health
// provider. Any failure before the rename leaves the final path untouched
// and the staging directory is removed by the caller.

// uniqueSuffix returns a short random hex suffix (6 bytes) used to make
// staging and backup directory names collision-free.
func uniqueSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is effectively fatal on any sane platform;
		// degrade to a fixed suffix rather than panicking inside a build.
		return "000000"
	}
	return hex.EncodeToString(b[:])
}

// newStagingDir creates and returns a unique staging directory under
// dataDir named "<id>.tmp-<rand>". Staging lives on the same filesystem as
// the final image directory so the publish rename is atomic (rename(2)
// never crosses filesystems).
func newStagingDir(dataDir, id string) (string, error) {
	dir := filepath.Join(dataDir, id+".tmp-"+uniqueSuffix())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("builder: create staging dir %s: %w", dir, err)
	}
	return dir, nil
}

// renameDir is the directory-move primitive used by swapIntoPlace. It is a
// variable so unit tests can inject failures and verify the rollback path
// (restore them with t.Cleanup).
var renameDir = os.Rename

// swapIntoPlace atomically publishes a completed staging directory as the
// final image directory:
//
//   - When finalDir does not exist yet, the staging directory is simply
//     renamed into place.
//   - When finalDir already exists (a rebuild or re-prep of the default
//     image), it is first renamed aside to a unique backup name, then the
//     staging directory is renamed into place, and finally the backup is
//     removed. If the second rename fails, the backup is restored so the
//     previously published image survives.
//
// Both renames are atomic directory moves within one filesystem; the only
// window in which finalDir is absent is the microsecond gap between the
// two renames of a rebuild. On success stagingDir no longer exists (it was
// renamed), so callers may still RemoveAll it defensively as a no-op.
func swapIntoPlace(stagingDir, finalDir string) error {
	if _, err := os.Stat(stagingDir); err != nil {
		return fmt.Errorf("builder: staging dir %s missing: %w", stagingDir, err)
	}

	_, err := os.Lstat(finalDir)
	existed := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("builder: inspect %s: %w", finalDir, err)
	}

	backup := finalDir + ".old-" + uniqueSuffix()
	if existed {
		if err := renameDir(finalDir, backup); err != nil {
			return fmt.Errorf("builder: move previous image %s aside: %w", finalDir, err)
		}
	}
	if err := renameDir(stagingDir, finalDir); err != nil {
		if existed {
			// Restore the previous image so a failed publish never takes
			// a working image offline.
			if rerr := renameDir(backup, finalDir); rerr != nil {
				return fmt.Errorf("builder: publish %s: %w (and restoring previous image %s failed: %v)",
					finalDir, err, backup, rerr)
			}
		}
		return fmt.Errorf("builder: publish %s: %w", finalDir, err)
	}
	if existed {
		// Best effort: the old image is no longer needed. A failure here
		// only leaves a stale backup directory behind, never a broken
		// published image.
		_ = os.RemoveAll(backup)
	}
	return nil
}
