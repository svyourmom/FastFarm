package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// imageColumns is the explicit column list for every images SELECT (order
// matters for scanImage).
const imageColumns = `id, name, arch, oci_ref, containerfile_path, oci_digest,
	build_status, build_log, kernel_path, initrd_path, rootfs_path, kernel_args,
	priority, is_default, is_diagnostics, enabled, source,
	git_repo_url, git_path, git_commit, built_commit, updated_at`

// CreateImage inserts a new image row together with its tags, in one
// transaction. An empty ID is replaced with a generated one; empty Arch,
// BuildStatus or Source fall back to the schema defaults (x86_64, pending,
// ui). A duplicate Name fails with the SQLite UNIQUE constraint error.
func (s *Store) CreateImage(ctx context.Context, img core.Image) (*core.Image, error) {
	id := img.ID
	if id == "" {
		var err error
		if id, err = newID(); err != nil {
			return nil, err
		}
	}
	arch := img.Arch
	if arch == "" {
		arch = "x86_64"
	}
	buildStatus := img.BuildStatus
	if buildStatus == "" {
		buildStatus = core.BuildPending
	}
	source := img.Source
	if source == "" {
		source = core.SourceUI
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: create image %q: %w", img.Name, err)
	}
	defer tx.Rollback() // no-op after Commit
	_, err = tx.ExecContext(ctx, `
		INSERT INTO images (id, name, arch, oci_ref, containerfile_path, oci_digest,
			build_status, build_log, kernel_path, initrd_path, rootfs_path, kernel_args,
			priority, is_default, is_diagnostics, enabled, source,
			git_repo_url, git_path, git_commit, built_commit, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, img.Name, arch,
		nullString(img.OCIRef), nullString(img.ContainerfilePath), nullString(img.OCIDigest),
		string(buildStatus), nullString(img.BuildLog),
		nullString(img.KernelPath), nullString(img.InitrdPath), nullString(img.RootfsPath),
		nullString(img.KernelArgs), img.Priority,
		boolInt(img.IsDefault), boolInt(img.IsDiagnostics), boolInt(img.Enabled),
		string(source),
		nullString(img.GitRepoURL), nullString(img.GitPath), nullString(img.GitCommit),
		nullString(img.BuiltCommit), nowString())
	if err != nil {
		return nil, fmt.Errorf("store: create image %q: %w", img.Name, err)
	}
	if err := insertImageTags(ctx, tx, id, img.Tags); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: create image %q: %w", img.Name, err)
	}
	return s.GetImageByID(ctx, id)
}

// GetImageByID returns the image with the given id (Tags populated), or
// sql.ErrNoRows when unknown.
func (s *Store) GetImageByID(ctx context.Context, id string) (*core.Image, error) {
	images, err := s.queryImages(ctx, `id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(images) == 0 {
		return nil, sql.ErrNoRows
	}
	return &images[0], nil
}

// GetImageByName returns the image with the given unique name (Tags
// populated), or sql.ErrNoRows when unknown.
func (s *Store) GetImageByName(ctx context.Context, name string) (*core.Image, error) {
	images, err := s.queryImages(ctx, `name = ?`, name)
	if err != nil {
		return nil, err
	}
	if len(images) == 0 {
		return nil, sql.ErrNoRows
	}
	return &images[0], nil
}

// ListImages returns all images ordered by name, Tags populated.
func (s *Store) ListImages(ctx context.Context) ([]core.Image, error) {
	return s.queryImages(ctx, "")
}

// ListReadyImages returns enabled images with build_status = ready ordered
// by name, Tags populated. Backs the selection engine and
// /api/v1/selection/preview.
func (s *Store) ListReadyImages(ctx context.Context) ([]core.Image, error) {
	return s.queryImages(ctx, `enabled = 1 AND build_status = ?`, string(core.BuildReady))
}

// queryImages selects images matching where ("" = all), ordered by name, and
// attaches their image_tags rows.
func (s *Store) queryImages(ctx context.Context, where string, args ...any) ([]core.Image, error) {
	q := `SELECT ` + imageColumns + ` FROM images`
	if where != "" {
		q += ` WHERE ` + where
	}
	q += ` ORDER BY name`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query images: %w", err)
	}
	defer rows.Close()
	images := make([]core.Image, 0)
	for rows.Next() {
		img, err := scanImage(rows)
		if err != nil {
			return nil, err
		}
		images = append(images, img)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tags, err := s.tagsByImageIDs(ctx, images)
	if err != nil {
		return nil, err
	}
	for i := range images {
		images[i].Tags = tags[images[i].ID]
	}
	return images, nil
}

// tagsByImageIDs batch-loads image_tags for the given images into a map
// keyed by image id (tags ordered by tag for determinism).
func (s *Store) tagsByImageIDs(ctx context.Context, images []core.Image) (map[string][]core.ImageTag, error) {
	out := make(map[string][]core.ImageTag, len(images))
	if len(images) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(images)), ",")
	args := make([]any, len(images))
	for i := range images {
		args[i] = images[i].ID
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT image_id, tag, required FROM image_tags WHERE image_id IN (`+placeholders+`) ORDER BY image_id, tag`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("store: query image tags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			imageID, tag string
			required     int64
		)
		if err := rows.Scan(&imageID, &tag, &required); err != nil {
			return nil, err
		}
		out[imageID] = append(out[imageID], core.ImageTag{
			ImageID:  imageID,
			Tag:      tag,
			Required: required != 0,
		})
	}
	return out, rows.Err()
}

// scanImage scans one images row (see imageColumns) into a core.Image. Tags
// are attached separately by queryImages.
func scanImage(row rowScanner) (core.Image, error) {
	var (
		img                                     core.Image
		ociRef, containerfile, digest, buildLog sql.NullString
		kernel, initrd, rootfs, kernelArgs      sql.NullString
		gitRepoURL, gitPath, gitCommit          sql.NullString
		builtCommit                             sql.NullString
		buildStatus, source, updatedAt          string
		isDefault, isDiagnostics, enabled       int64
	)
	if err := row.Scan(&img.ID, &img.Name, &img.Arch, &ociRef, &containerfile, &digest,
		&buildStatus, &buildLog, &kernel, &initrd, &rootfs, &kernelArgs,
		&img.Priority, &isDefault, &isDiagnostics, &enabled, &source,
		&gitRepoURL, &gitPath, &gitCommit, &builtCommit, &updatedAt); err != nil {
		return core.Image{}, err
	}
	img.OCIRef = ociRef.String
	img.ContainerfilePath = containerfile.String
	img.OCIDigest = digest.String
	img.BuildStatus = core.BuildStatus(buildStatus)
	img.BuildLog = buildLog.String
	img.KernelPath = kernel.String
	img.InitrdPath = initrd.String
	img.RootfsPath = rootfs.String
	img.KernelArgs = kernelArgs.String
	img.IsDefault = isDefault != 0
	img.IsDiagnostics = isDiagnostics != 0
	img.Enabled = enabled != 0
	img.Source = core.ImageSource(source)
	img.GitRepoURL = gitRepoURL.String
	img.GitPath = gitPath.String
	img.GitCommit = gitCommit.String
	img.BuiltCommit = builtCommit.String
	updated, err := parseTime(updatedAt)
	if err != nil {
		return core.Image{}, err
	}
	img.UpdatedAt = updated
	return img, nil
}

// txExecer is the Exec surface shared by *sql.Tx and *sql.DB.
type txExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertImageTags inserts the tag set for an image inside the caller's
// transaction. Empty tags and duplicates (PK image_id, tag) are skipped.
func insertImageTags(ctx context.Context, ex txExecer, imageID string, tags []core.ImageTag) error {
	seen := make(map[string]bool, len(tags))
	for _, t := range tags {
		if t.Tag == "" || seen[t.Tag] {
			continue
		}
		seen[t.Tag] = true
		if _, err := ex.ExecContext(ctx,
			`INSERT INTO image_tags (image_id, tag, required) VALUES (?, ?, ?)`,
			imageID, t.Tag, boolInt(t.Required)); err != nil {
			return fmt.Errorf("store: insert image tag %q: %w", t.Tag, err)
		}
	}
	return nil
}

// UpdateImage applies the non-nil fields of patch to the image, replaces the
// full tag set when patch.Tags is non-nil (even an empty slice clears all
// tags), and returns the updated row with Tags populated. Fields and tags
// are updated in one transaction. Returns sql.ErrNoRows when the image does
// not exist.
func (s *Store) UpdateImage(ctx context.Context, id string, patch core.ImagePatch) (*core.Image, error) {
	if err := s.requireImage(ctx, id); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: update image %s: %w", id, err)
	}
	defer tx.Rollback() // no-op after Commit

	var sets []string
	var args []any
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if patch.Name != nil {
		add("name", *patch.Name)
	}
	if patch.Arch != nil {
		add("arch", *patch.Arch)
	}
	if patch.OCIRef != nil {
		add("oci_ref", nullString(*patch.OCIRef))
	}
	if patch.ContainerfilePath != nil {
		add("containerfile_path", nullString(*patch.ContainerfilePath))
	}
	if patch.KernelArgs != nil {
		add("kernel_args", nullString(*patch.KernelArgs))
	}
	if patch.Priority != nil {
		add("priority", *patch.Priority)
	}
	if patch.IsDefault != nil {
		add("is_default", boolInt(*patch.IsDefault))
	}
	if patch.IsDiagnostics != nil {
		add("is_diagnostics", boolInt(*patch.IsDiagnostics))
	}
	if patch.Enabled != nil {
		add("enabled", boolInt(*patch.Enabled))
	}
	if patch.GitPath != nil {
		add("git_path", nullString(*patch.GitPath))
	}
	if patch.GitCommit != nil {
		add("git_commit", nullString(*patch.GitCommit))
	}
	if len(sets) > 0 {
		sets = append(sets, "updated_at = ?")
		args = append(args, nowString())
		q := `UPDATE images SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
		args = append(args, id)
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return nil, fmt.Errorf("store: update image %s: %w", id, err)
		}
	}
	if patch.Tags != nil {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM image_tags WHERE image_id = ?`, id); err != nil {
			return nil, fmt.Errorf("store: update image %s: %w", id, err)
		}
		if err := insertImageTags(ctx, tx, id, patch.Tags); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: update image %s: %w", id, err)
	}
	return s.GetImageByID(ctx, id)
}

// DeleteImage removes the image row. With foreign keys enforced, image_tags
// rows cascade (FK ON DELETE CASCADE) and nodes that pinned or last booted
// it have pinned_image_id / last_booted_image_id cleared (FK ON DELETE SET
// NULL). Returns sql.ErrNoRows when the image does not exist.
func (s *Store) DeleteImage(ctx context.Context, id string) error {
	if err := s.requireImage(ctx, id); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM images WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: delete image %s: %w", id, err)
	}
	return nil
}

// UpdateImageBuild records build pipeline changes. Pointer semantics: a nil
// field is left unchanged; a non-nil field is written as given, so a pointer
// to "" explicitly clears the column. BuildLog longer than the store cap
// (64 KiB) keeps only its tail. updated_at is bumped on every write.
func (s *Store) UpdateImageBuild(ctx context.Context, id string, patch core.ImageBuildPatch) (*core.Image, error) {
	if err := s.requireImage(ctx, id); err != nil {
		return nil, err
	}
	var sets []string
	var args []any
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if patch.Status != nil {
		add("build_status", string(*patch.Status))
	}
	if patch.BuildLog != nil {
		add("build_log", nullString(capBuildLog(*patch.BuildLog)))
	}
	if patch.OCIDigest != nil {
		add("oci_digest", nullString(*patch.OCIDigest))
	}
	if patch.KernelPath != nil {
		add("kernel_path", nullString(*patch.KernelPath))
	}
	if patch.InitrdPath != nil {
		add("initrd_path", nullString(*patch.InitrdPath))
	}
	if patch.RootfsPath != nil {
		add("rootfs_path", nullString(*patch.RootfsPath))
	}
	if patch.BuiltCommit != nil {
		add("built_commit", nullString(*patch.BuiltCommit))
	}
	if len(sets) > 0 {
		sets = append(sets, "updated_at = ?")
		args = append(args, nowString())
		q := `UPDATE images SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
		args = append(args, id)
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			return nil, fmt.Errorf("store: update image build %s: %w", id, err)
		}
	}
	return s.GetImageByID(ctx, id)
}

// ClaimImageBuild atomically marks an image as building. The UPDATE is
// conditional on the image not already building, so concurrent build requests
// cannot both win: exactly one caller gets (img, true, nil), the others
// (nil, false, nil). A vanished row surfaces sql.ErrNoRows from the
// follow-up read (the conditional UPDATE itself matches nothing).
func (s *Store) ClaimImageBuild(ctx context.Context, id string) (*core.Image, bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE images SET build_status = ?, updated_at = ? WHERE id = ? AND build_status <> ?`,
		string(core.BuildBuilding), nowString(), id, string(core.BuildBuilding))
	if err != nil {
		return nil, false, fmt.Errorf("store: claim image build %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("store: claim image build %s: %w", id, err)
	}
	if n == 0 {
		// Nothing claimed: either a concurrent claim won or the row is gone.
		// The read distinguishes the two (sql.ErrNoRows for the latter).
		if _, err := s.GetImageByID(ctx, id); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	img, err := s.GetImageByID(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return img, true, nil
}

// capBuildLog keeps only the tail of oversized build logs.
func capBuildLog(log string) string {
	if len(log) > maxBuildLogBytes {
		return log[len(log)-maxBuildLogBytes:]
	}
	return log
}
