package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// mustCreateImage creates an image and fails the test on error.
func mustCreateImage(t *testing.T, s *Store, img core.Image) *core.Image {
	t.Helper()
	created, err := s.CreateImage(context.Background(), img)
	if err != nil {
		t.Fatalf("CreateImage(%q): %v", img.Name, err)
	}
	return created
}

func TestCreateImageDefaultsAndTags(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img, err := s.CreateImage(ctx, core.Image{
		Name:       "ubuntu-24.04",
		OCIRef:     "docker.io/library/ubuntu:24.04",
		KernelArgs: "quiet",
		Priority:   5,
		Enabled:    true,
		Tags: []core.ImageTag{
			{Tag: "gpu", Required: true},
			{Tag: "cuda"},
			{Tag: "gpu"}, // duplicate: skipped (first occurrence wins)
		},
	})
	if err != nil {
		t.Fatalf("CreateImage: %v", err)
	}
	if img.ID == "" {
		t.Error("image ID is empty")
	}
	if img.Arch != "x86_64" {
		t.Errorf("Arch = %q, want default x86_64", img.Arch)
	}
	if img.BuildStatus != core.BuildPending {
		t.Errorf("BuildStatus = %q, want default pending", img.BuildStatus)
	}
	if img.Source != core.SourceUI {
		t.Errorf("Source = %q, want default ui", img.Source)
	}
	if !img.Enabled || img.Priority != 5 || img.KernelArgs != "quiet" {
		t.Errorf("fields not persisted: %+v", img)
	}
	if img.UpdatedAt.IsZero() {
		t.Error("UpdatedAt is zero")
	}
	// Tags come back sorted by tag, duplicates dropped.
	wantTags := []core.ImageTag{
		{ImageID: img.ID, Tag: "cuda", Required: false},
		{ImageID: img.ID, Tag: "gpu", Required: true},
	}
	if !reflect.DeepEqual(img.Tags, wantTags) {
		t.Errorf("Tags = %+v, want %+v", img.Tags, wantTags)
	}

	byID, err := s.GetImageByID(ctx, img.ID)
	if err != nil || byID.Name != img.Name {
		t.Errorf("GetImageByID = %+v, %v", byID, err)
	}
	byName, err := s.GetImageByName(ctx, "ubuntu-24.04")
	if err != nil || byName.ID != img.ID {
		t.Errorf("GetImageByName = %+v, %v", byName, err)
	}

	// Duplicate name violates the UNIQUE constraint.
	if _, err := s.CreateImage(ctx, core.Image{Name: "ubuntu-24.04"}); err == nil {
		t.Error("duplicate image name succeeded, want UNIQUE violation")
	}

	// Unknown ids/names.
	if _, err := s.GetImageByID(ctx, "ghost"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetImageByID(missing) = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetImageByName(ctx, "ghost"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetImageByName(missing) = %v, want sql.ErrNoRows", err)
	}
}

func TestCreateImageExplicitFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img, err := s.CreateImage(ctx, core.Image{
		ID:            "fixed-id",
		Name:          "custom",
		Arch:          "arm64",
		BuildStatus:   core.BuildReady,
		Source:        core.SourceGit,
		GitRepoURL:    "https://example.com/repo.git",
		GitPath:       "images/custom",
		GitCommit:     "abc123",
		BuiltCommit:   "abc123",
		IsDiagnostics: true,
	})
	if err != nil {
		t.Fatalf("CreateImage: %v", err)
	}
	if img.ID != "fixed-id" || img.Arch != "arm64" || img.BuildStatus != core.BuildReady ||
		img.Source != core.SourceGit || img.GitRepoURL != "https://example.com/repo.git" ||
		img.GitPath != "images/custom" || img.GitCommit != "abc123" || img.BuiltCommit != "abc123" || !img.IsDiagnostics {
		t.Errorf("explicit fields not preserved: %+v", img)
	}
}

func TestUpdateImagePatchAndTags(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img := mustCreateImage(t, s, core.Image{
		Name:     "orig",
		OCIRef:   "ref:v1",
		Priority: 1,
		Enabled:  true,
		Tags: []core.ImageTag{
			{Tag: "aaa"},
			{Tag: "bbb", Required: true},
		},
	})

	// Nil fields leave everything else unchanged.
	prio := 9
	u, err := s.UpdateImage(ctx, img.ID, core.ImagePatch{Priority: &prio})
	if err != nil {
		t.Fatalf("UpdateImage(priority): %v", err)
	}
	if u.Priority != 9 {
		t.Errorf("Priority = %d, want 9", u.Priority)
	}
	if u.Name != "orig" || u.OCIRef != "ref:v1" || !u.Enabled {
		t.Errorf("nil patch fields clobbered: %+v", u)
	}
	if len(u.Tags) != 2 {
		t.Errorf("tags touched by field-only patch: %+v", u.Tags)
	}

	// Rename.
	name := "renamed"
	if _, err := s.UpdateImage(ctx, img.ID, core.ImagePatch{Name: &name}); err != nil {
		t.Fatalf("UpdateImage(name): %v", err)
	}
	if _, err := s.GetImageByName(ctx, "orig"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("old name still resolvable: %v", err)
	}
	if _, err := s.GetImageByName(ctx, "renamed"); err != nil {
		t.Errorf("new name not resolvable: %v", err)
	}

	// Non-nil Tags replaces the full tag set.
	u, err = s.UpdateImage(ctx, img.ID, core.ImagePatch{
		Tags: []core.ImageTag{{Tag: "zzz", Required: true}},
	})
	if err != nil {
		t.Fatalf("UpdateImage(tags): %v", err)
	}
	wantTags := []core.ImageTag{{ImageID: img.ID, Tag: "zzz", Required: true}}
	if !reflect.DeepEqual(u.Tags, wantTags) {
		t.Errorf("Tags = %+v, want %+v", u.Tags, wantTags)
	}

	// An empty (but non-nil) tag slice clears all tags.
	u, err = s.UpdateImage(ctx, img.ID, core.ImagePatch{Tags: []core.ImageTag{}})
	if err != nil {
		t.Fatalf("UpdateImage(empty tags): %v", err)
	}
	if len(u.Tags) != 0 {
		t.Errorf("Tags = %+v, want empty after clearing", u.Tags)
	}
	if got := queryInt(t, s, `SELECT COUNT(*) FROM image_tags WHERE image_id = ?`, img.ID); got != 0 {
		t.Errorf("image_tags rows = %d, want 0", got)
	}

	// Bool patches.
	enabled, def, diag := false, true, true
	u, err = s.UpdateImage(ctx, img.ID, core.ImagePatch{
		Enabled: &enabled, IsDefault: &def, IsDiagnostics: &diag,
	})
	if err != nil {
		t.Fatalf("UpdateImage(bools): %v", err)
	}
	if u.Enabled || !u.IsDefault || !u.IsDiagnostics {
		t.Errorf("bool patches not applied: %+v", u)
	}

	// Unknown image.
	if _, err := s.UpdateImage(ctx, "ghost", core.ImagePatch{}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateImage(missing) = %v, want sql.ErrNoRows", err)
	}
}

func TestUpdateImageGitFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img := mustCreateImage(t, s, core.Image{
		Name:      "git-tracked",
		Source:    core.SourceGit,
		GitPath:   "images/old",
		GitCommit: "aaa111",
	})

	// A patch without git fields leaves the stored values untouched.
	prio := 5
	u, err := s.UpdateImage(ctx, img.ID, core.ImagePatch{Priority: &prio})
	if err != nil {
		t.Fatalf("UpdateImage(priority): %v", err)
	}
	if u.GitPath != "images/old" || u.GitCommit != "aaa111" {
		t.Errorf("git fields clobbered by unrelated patch: %q/%q", u.GitPath, u.GitCommit)
	}

	// The update path can carry a new commit and directory (gitsync writes
	// both on every sync so the row never lags behind the repo).
	commit, path := "bbb222", "images/new"
	u, err = s.UpdateImage(ctx, img.ID, core.ImagePatch{GitCommit: &commit, GitPath: &path})
	if err != nil {
		t.Fatalf("UpdateImage(git): %v", err)
	}
	if u.GitCommit != "bbb222" || u.GitPath != "images/new" {
		t.Errorf("git fields = %q/%q, want bbb222/images/new", u.GitCommit, u.GitPath)
	}

	// Pointers to "" explicitly clear the columns (NULL on read-back, the
	// nullString convention used across the store).
	empty := ""
	u, err = s.UpdateImage(ctx, img.ID, core.ImagePatch{GitCommit: &empty, GitPath: &empty})
	if err != nil {
		t.Fatalf("UpdateImage(clear git): %v", err)
	}
	if u.GitCommit != "" || u.GitPath != "" {
		t.Errorf("git fields = %q/%q, want cleared", u.GitCommit, u.GitPath)
	}
}

func TestDeleteImageCascadesAndClearsNodeRefs(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img := mustCreateImage(t, s, core.Image{
		Name:    "pin-me",
		Enabled: true,
		Tags:    []core.ImageTag{{Tag: "gpu", Required: true}},
	})
	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:61")

	pin := img.ID
	booted := img.ID
	if _, err := s.UpdateNode(ctx, n.ID, core.NodePatch{
		PinnedImageID: &pin, LastBootedID: &booted,
	}); err != nil {
		t.Fatalf("UpdateNode(pin): %v", err)
	}

	if err := s.DeleteImage(ctx, img.ID); err != nil {
		t.Fatalf("DeleteImage: %v", err)
	}

	// image_tags cascade.
	if got := queryInt(t, s, `SELECT COUNT(*) FROM image_tags WHERE image_id = ?`, img.ID); got != 0 {
		t.Errorf("image_tags rows after delete = %d, want 0 (cascade)", got)
	}
	// Node references are cleared via ON DELETE SET NULL.
	node, err := s.GetNodeByID(ctx, n.ID)
	if err != nil {
		t.Fatalf("GetNodeByID after image delete: %v", err)
	}
	if node.PinnedImageID != "" {
		t.Errorf("PinnedImageID = %q, want cleared", node.PinnedImageID)
	}
	if node.LastBootedImageID != "" {
		t.Errorf("LastBootedImageID = %q, want cleared", node.LastBootedImageID)
	}
	if node.Status != core.StatusDiscovering {
		t.Errorf("node status changed unexpectedly: %q", node.Status)
	}

	if _, err := s.GetImageByID(ctx, img.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetImageByID after delete = %v, want sql.ErrNoRows", err)
	}
	if err := s.DeleteImage(ctx, img.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second DeleteImage = %v, want sql.ErrNoRows", err)
	}
}

func TestUpdateImageBuildPointerSemantics(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img := mustCreateImage(t, s, core.Image{
		Name:       "builder",
		Enabled:    true,
		OCIRef:     "ref:v1",
		OCIDigest:  "sha256:old",
		KernelPath: "/old/kernel",
	})

	// Empty patch: nothing changes.
	u, err := s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{})
	if err != nil {
		t.Fatalf("UpdateImageBuild(empty): %v", err)
	}
	if u.BuildStatus != core.BuildPending || u.OCIRef != "ref:v1" ||
		u.OCIDigest != "sha256:old" || u.KernelPath != "/old/kernel" || u.BuildLog != "" {
		t.Errorf("empty patch changed fields: %+v", u)
	}

	// Non-nil Status is written; nil string pointers leave columns unchanged.
	ready := core.BuildReady
	u, err = s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &ready})
	if err != nil {
		t.Fatalf("UpdateImageBuild(status): %v", err)
	}
	if u.BuildStatus != core.BuildReady {
		t.Errorf("BuildStatus = %q, want ready", u.BuildStatus)
	}
	if u.OCIDigest != "sha256:old" || u.KernelPath != "/old/kernel" {
		t.Errorf("nil patch fields clobbered: %+v", u)
	}

	// A pointer to "" explicitly clears the column.
	empty := ""
	u, err = s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{
		OCIDigest:  &empty,
		KernelPath: &empty,
	})
	if err != nil {
		t.Fatalf("UpdateImageBuild(clear): %v", err)
	}
	if u.OCIDigest != "" || u.KernelPath != "" {
		t.Errorf("explicit clear failed: digest=%q kernel=%q", u.OCIDigest, u.KernelPath)
	}

	// Oversized build logs keep only the tail.
	longLog := strings.Repeat("L", maxBuildLogBytes+4096) + "END"
	u, err = s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{BuildLog: &longLog})
	if err != nil {
		t.Fatalf("UpdateImageBuild(log): %v", err)
	}
	if len(u.BuildLog) != maxBuildLogBytes {
		t.Errorf("BuildLog length = %d, want %d", len(u.BuildLog), maxBuildLogBytes)
	}
	if !strings.HasSuffix(u.BuildLog, "END") {
		t.Error("BuildLog does not keep the tail")
	}

	if _, err := s.UpdateImageBuild(ctx, "ghost", core.ImageBuildPatch{Status: &ready}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateImageBuild(missing) = %v, want sql.ErrNoRows", err)
	}
}

func TestUpdateImageBuildBuiltCommit(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img := mustCreateImage(t, s, core.Image{
		Name:        "git-image",
		Source:      core.SourceGit,
		GitCommit:   "upstream-new",
		BuiltCommit: "upstream-old",
	})

	commit := "upstream-new"
	updated, err := s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{BuiltCommit: &commit})
	if err != nil {
		t.Fatalf("UpdateImageBuild(built commit): %v", err)
	}
	if updated.BuiltCommit != commit || updated.GitCommit != commit {
		t.Errorf("built/git commits = %q/%q, want %q/%q", updated.BuiltCommit, updated.GitCommit, commit, commit)
	}

	empty := ""
	updated, err = s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{BuiltCommit: &empty})
	if err != nil {
		t.Fatalf("UpdateImageBuild(clear built commit): %v", err)
	}
	if updated.BuiltCommit != "" {
		t.Errorf("BuiltCommit = %q after explicit clear, want empty", updated.BuiltCommit)
	}
}

func TestClaimImageBuild(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img := mustCreateImage(t, s, core.Image{Name: "claimable", Enabled: true})

	// First claim on a pending image wins and flips it to building.
	claimed, won, err := s.ClaimImageBuild(ctx, img.ID)
	if err != nil {
		t.Fatalf("ClaimImageBuild: %v", err)
	}
	if !won || claimed == nil || claimed.BuildStatus != core.BuildBuilding {
		t.Fatalf("first claim = (won=%v, img=%+v), want a building image", won, claimed)
	}

	// A second claim while building loses without touching the row.
	claimed, won, err = s.ClaimImageBuild(ctx, img.ID)
	if err != nil {
		t.Fatalf("ClaimImageBuild(again): %v", err)
	}
	if won || claimed != nil {
		t.Errorf("second claim = (won=%v, img=%+v), want (false, nil)", won, claimed)
	}

	// Claiming an unknown image surfaces sql.ErrNoRows.
	if _, _, err := s.ClaimImageBuild(ctx, "ghost"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("ClaimImageBuild(missing) = %v, want sql.ErrNoRows", err)
	}

	// After the build finishes, the image is claimable again.
	failed := core.BuildFailed
	if _, err := s.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &failed}); err != nil {
		t.Fatalf("UpdateImageBuild: %v", err)
	}
	if _, won, err = s.ClaimImageBuild(ctx, img.ID); err != nil || !won {
		t.Errorf("claim after failure = (won=%v, err=%v), want (true, nil)", won, err)
	}

	// The point of the conditional UPDATE: racing claims admit exactly one
	// winner (an unconditional write would let every goroutine through).
	racer := mustCreateImage(t, s, core.Image{Name: "raced", Enabled: true})
	const racers = 8
	var wg sync.WaitGroup
	results := make([]bool, racers)
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		go func(i int) {
			defer wg.Done()
			_, won, err := s.ClaimImageBuild(ctx, racer.ID)
			if err != nil {
				t.Errorf("raced claim %d: %v", i, err)
				return
			}
			results[i] = won
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, won := range results {
		if won {
			wins++
		}
	}
	if wins != 1 {
		t.Errorf("raced claims: %d winners, want exactly 1", wins)
	}
}

func TestListImagesAndReadyImages(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	mustCreateImage(t, s, core.Image{
		Name: "ready-on", Enabled: true, BuildStatus: core.BuildReady,
		Tags: []core.ImageTag{{Tag: "gpu", Required: true}},
	})
	mustCreateImage(t, s, core.Image{
		Name: "ready-off", Enabled: false, BuildStatus: core.BuildReady,
	})
	mustCreateImage(t, s, core.Image{
		Name: "building", Enabled: true, BuildStatus: core.BuildBuilding,
	})
	mustCreateImage(t, s, core.Image{
		Name: "pending", Enabled: true, BuildStatus: core.BuildPending,
	})
	mustCreateImage(t, s, core.Image{
		Name: "failed", Enabled: true, BuildStatus: core.BuildFailed,
	})

	all, err := s.ListImages(ctx)
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("ListImages = %d images, want 5", len(all))
	}
	// Ordered by name.
	for i := 1; i < len(all); i++ {
		if all[i-1].Name > all[i].Name {
			t.Errorf("ListImages not sorted by name: %q before %q", all[i-1].Name, all[i].Name)
		}
	}

	ready, err := s.ListReadyImages(ctx)
	if err != nil {
		t.Fatalf("ListReadyImages: %v", err)
	}
	if len(ready) != 1 {
		t.Fatalf("ListReadyImages = %d images, want 1 (ready-on)", len(ready))
	}
	if ready[0].Name != "ready-on" {
		t.Errorf("ListReadyImages[0] = %q, want ready-on", ready[0].Name)
	}
	// Tags are populated by ListReadyImages too.
	wantTags := []core.ImageTag{{ImageID: ready[0].ID, Tag: "gpu", Required: true}}
	if !reflect.DeepEqual(ready[0].Tags, wantTags) {
		t.Errorf("ready image Tags = %+v, want %+v", ready[0].Tags, wantTags)
	}
}
