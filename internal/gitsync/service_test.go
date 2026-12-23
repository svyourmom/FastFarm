package gitsync

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/store"
)

// waitTimeout bounds every "wait for an async effect" assertion; generous
// enough for slow CI, small enough to keep the suite fast.
const waitTimeout = 10 * time.Second

const gpuYAML = "name: gpu-cuda-ubuntu24\n" +
	"arch: x86_64\n" +
	"priority: 20\n" +
	"source:\n" +
	"  containerfile: ./Containerfile\n" +
	"tags:\n" +
	"  - \"#nvidia\"\n" +
	"  - \"#cuda\"\n" +
	"required_tags:\n" +
	"  - \"#nvidia\"\n" +
	"kernel_args: \"console=ttyS0 quiet\"\n"

const cpuYAML = "name: cpu-base\narch: arm64\nsource:\n  oci_ref: ghcr.io/example/cpu:1\n"

// createGitRepoRow registers url as a tracked repo and returns the row.
func createGitRepoRow(t *testing.T, st *store.Store, url string) *core.GitRepo {
	t.Helper()
	gr, err := st.CreateGitRepo(context.Background(), core.GitRepo{URL: url, Branch: "main", PollIntervalSec: 300})
	if err != nil {
		t.Fatalf("CreateGitRepo: %v", err)
	}
	return gr
}

func TestSyncFirstSyncCreatesImages(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("gpu-cuda/image.yaml", gpuYAML)
	repo.write("gpu-cuda/Containerfile", "FROM ubuntu:24.04\n")
	repo.write("cpu/image.yaml", cpuYAML)
	sha := repo.commitAll("initial")

	gr := createGitRepoRow(t, st, repo.bare)
	trigger := newRecordingTrigger(8)
	svc := New(st, WithWorkDir(t.TempDir()), WithBuildTrigger(trigger.Run))

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// GPU image: full containerfile-based definition.
	img, err := st.GetImageByName(ctx, "gpu-cuda-ubuntu24")
	if err != nil {
		t.Fatalf("GetImageByName gpu: %v", err)
	}
	if img.Arch != "x86_64" || img.Priority != 20 || img.KernelArgs != "console=ttyS0 quiet" {
		t.Errorf("gpu image fields = %+v", img)
	}
	if img.Source != core.SourceGit || !img.Enabled || img.BuildStatus != core.BuildPending {
		t.Errorf("gpu image source/enabled/status = %q/%v/%q", img.Source, img.Enabled, img.BuildStatus)
	}
	if img.GitRepoURL != repo.bare || img.GitPath != "gpu-cuda" || img.GitCommit != sha {
		t.Errorf("gpu image git fields = %q/%q/%q, want %q/gpu-cuda/%q", img.GitRepoURL, img.GitPath, img.GitCommit, repo.bare, sha)
	}
	if !strings.HasSuffix(img.ContainerfilePath, "gpu-cuda/Containerfile") || img.OCIRef != "" {
		t.Errorf("gpu image source paths = cf %q oci %q", img.ContainerfilePath, img.OCIRef)
	}
	wantTags := map[string]bool{"#nvidia": true, "#cuda": true}
	seen := map[string]bool{}
	for _, tag := range img.Tags {
		if tag.ImageID != img.ID {
			t.Errorf("tag %q has image id %q, want %q", tag.Tag, tag.ImageID, img.ID)
		}
		seen[tag.Tag] = tag.Required
	}
	if len(img.Tags) != 2 || !seen["#nvidia"] || seen["#cuda"] || len(wantTags) != len(img.Tags) {
		t.Errorf("gpu tags = %+v", img.Tags)
	}

	// CPU image: OCI-ref-based definition, defaults applied.
	cpu, err := st.GetImageByName(ctx, "cpu-base")
	if err != nil {
		t.Fatalf("GetImageByName cpu: %v", err)
	}
	if cpu.Arch != "arm64" || cpu.OCIRef != "ghcr.io/example/cpu:1" || cpu.ContainerfilePath != "" ||
		cpu.Priority != 0 || cpu.GitPath != "cpu" || cpu.GitCommit != sha {
		t.Errorf("cpu image = %+v", cpu)
	}

	// Repo bookkeeping.
	updated, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if updated.LastCommit != sha || updated.LastSyncedAt == nil || updated.LastError != "" {
		t.Errorf("repo bookkeeping = commit %q synced %v err %q", updated.LastCommit, updated.LastSyncedAt, updated.LastError)
	}

	// Lazy registration must not invoke the legacy build trigger at all.
	if got := trigger.names(); len(got) != 0 || !trigger.drainEmpty() {
		t.Errorf("Sync dispatched eager builds: %v", got)
	}
}

func TestSyncSecondSyncIsNoOpForBuilds(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("gpu/image.yaml", gpuYAML)
	repo.write("gpu/Containerfile", "FROM scratch\n")
	sha := repo.commitAll("initial")

	gr := createGitRepoRow(t, st, repo.bare)
	trigger := newRecordingTrigger(8)
	svc := New(st, WithWorkDir(t.TempDir()), WithBuildTrigger(trigger.Run))

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	img, err := st.GetImageByName(ctx, "gpu-cuda-ubuntu24")
	if err != nil {
		t.Fatalf("GetImageByName: %v", err)
	}

	// Simulate the build pipeline finishing, then re-sync with no new commit.
	built := core.BuildReady
	if _, err := st.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &built, BuiltCommit: &sha}); err != nil {
		t.Fatalf("UpdateImageBuild: %v", err)
	}
	before, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("second Sync: %v", err)
	}

	after, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if after.LastCommit != before.LastCommit || after.LastSyncedAt.Before(*before.LastSyncedAt) {
		t.Errorf("no-op sync changed bookkeeping: %+v → %+v", before, after)
	}
	got, err := st.GetImageByName(ctx, "gpu-cuda-ubuntu24")
	if err != nil {
		t.Fatalf("GetImageByName: %v", err)
	}
	if got.BuildStatus != core.BuildReady {
		t.Errorf("no-op sync reset build status to %q, want ready", got.BuildStatus)
	}
	if !trigger.drainEmpty() {
		t.Errorf("no-op sync queued builds: %v", trigger.names())
	}
}

func TestSyncCommitChangePreservesReadyImageAndCallsOnSyncComplete(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("gpu/image.yaml", gpuYAML)
	repo.write("gpu/Containerfile", "FROM scratch\n")
	sha1 := repo.commitAll("initial")

	gr := createGitRepoRow(t, st, repo.bare)
	trigger := newRecordingTrigger(8)
	var callback []core.Image
	svc := New(st,
		WithWorkDir(t.TempDir()),
		WithBuildTrigger(trigger.Run),
		WithOnSyncComplete(func(_ context.Context, synced []core.Image) {
			callback = append([]core.Image(nil), synced...)
		}),
	)

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	img, err := st.GetImageByName(ctx, "gpu-cuda-ubuntu24")
	if err != nil {
		t.Fatalf("GetImageByName: %v", err)
	}
	built := core.BuildReady
	if _, err := st.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &built, BuiltCommit: &sha1}); err != nil {
		t.Fatalf("mark image ready: %v", err)
	}
	callback = nil

	// Change the definition and push a new commit.
	repo.write("gpu/image.yaml", strings.Replace(gpuYAML, "priority: 20", "priority: 99", 1))
	sha2 := repo.commitAll("bump priority")

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("second Sync: %v", err)
	}

	img, err = st.GetImageByName(ctx, "gpu-cuda-ubuntu24")
	if err != nil {
		t.Fatalf("GetImageByName: %v", err)
	}
	if img.BuildStatus != core.BuildReady || img.BuiltCommit != sha1 {
		t.Errorf("ready image status/built commit = %q/%q, want ready/%q", img.BuildStatus, img.BuiltCommit, sha1)
	}
	if img.Priority != 99 {
		t.Errorf("priority = %d after update, want 99", img.Priority)
	}
	// Regression (Wave 3.5 item 7): the update path must carry the new
	// commit and definition directory, so git_commit tracks the repo instead
	// of staying frozen at the create-time value.
	if img.GitCommit == sha1 {
		t.Errorf("GitCommit still frozen at the create-time commit %q", sha1)
	}
	if img.GitCommit != sha2 {
		t.Errorf("GitCommit = %q after update, want %q", img.GitCommit, sha2)
	}
	if img.GitPath != "gpu" {
		t.Errorf("GitPath = %q after update, want %q", img.GitPath, "gpu")
	}
	updated, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if updated.LastCommit != sha2 {
		t.Errorf("repo LastCommit = %q, want %q", updated.LastCommit, sha2)
	}
	if got := trigger.names(); len(got) != 0 || !trigger.drainEmpty() {
		t.Errorf("commit sync dispatched an eager rebuild: %v", got)
	}
	if len(callback) != 1 || callback[0].ID != img.ID || callback[0].GitCommit != sha2 || callback[0].Priority != 99 {
		t.Errorf("OnSyncComplete synced = %+v, want updated image at %s", callback, sha2)
	}
}

func TestSyncRecordsFailureAndRecovers(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Point the repo at a path that is not (yet) a git repository: clone
	// fails and the failure is recorded.
	missing := filepath.Join(t.TempDir(), "missing.git")
	gr := createGitRepoRow(t, st, missing)
	svc := New(st, WithWorkDir(t.TempDir()))

	err := svc.Sync(ctx, gr.ID)
	if err == nil {
		t.Fatal("expected Sync error for unreachable repo")
	}
	if !strings.Contains(err.Error(), "clone") {
		t.Errorf("error %q should mention the clone failure", err)
	}
	stored, gerr := st.GetGitRepoByID(ctx, gr.ID)
	if gerr != nil {
		t.Fatalf("GetGitRepoByID: %v", gerr)
	}
	if stored.LastError == "" || !strings.Contains(stored.LastError, "clone") {
		t.Errorf("LastError = %q, want the clone failure recorded", stored.LastError)
	}
	if stored.LastCommit != "" || stored.LastSyncedAt != nil {
		t.Errorf("failed sync must not record success: %+v", stored)
	}

	// Now create the bare repo at the same path (GitRepoPatch has no URL
	// field — repo URLs are immutable — so the path must appear, not change)
	// and sync again: LastError clears.
	gitCmd(t, t.TempDir(), "init", "--bare", "-b", "main", missing)
	seed := newTestRepo(t)
	seed.write("cpu/image.yaml", cpuYAML)
	sha := seed.commitAll("initial")
	gitCmd(t, seed.work, "remote", "set-url", "origin", missing)
	gitCmd(t, seed.work, "push", "origin", "main")

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("recovery Sync: %v", err)
	}
	stored, err = st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if stored.LastError != "" {
		t.Errorf("LastError = %q after successful sync, want cleared", stored.LastError)
	}
	if stored.LastCommit != sha || stored.LastSyncedAt == nil {
		t.Errorf("recovery bookkeeping = %+v", stored)
	}
}

func TestSyncRejectsNameCollisionWithUIImage(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("gpu/image.yaml", gpuYAML)
	repo.write("gpu/Containerfile", "FROM scratch\n")
	repo.commitAll("initial")

	// A UI-created image already owns the name (names are globally unique).
	if _, err := st.CreateImage(ctx, core.Image{Name: "gpu-cuda-ubuntu24", Arch: "x86_64", Source: core.SourceUI}); err != nil {
		t.Fatalf("CreateImage: %v", err)
	}

	gr := createGitRepoRow(t, st, repo.bare)
	svc := New(st, WithWorkDir(t.TempDir()))
	err := svc.Sync(ctx, gr.ID)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("Sync err = %v, want name-collision error", err)
	}
	stored, gerr := st.GetGitRepoByID(ctx, gr.ID)
	if gerr != nil {
		t.Fatalf("GetGitRepoByID: %v", gerr)
	}
	if !strings.Contains(stored.LastError, "already exists") {
		t.Errorf("LastError = %q", stored.LastError)
	}
	// The UI image must be untouched.
	ui, err := st.GetImageByName(ctx, "gpu-cuda-ubuntu24")
	if err != nil {
		t.Fatalf("GetImageByName: %v", err)
	}
	if ui.Source != core.SourceUI || ui.GitCommit != "" {
		t.Errorf("UI image was mutated: %+v", ui)
	}
}

func TestSyncUnknownRepo(t *testing.T) {
	st := openTestStore(t)
	svc := New(st, WithWorkDir(t.TempDir()))
	err := svc.Sync(context.Background(), "no-such-repo")
	if err == nil {
		t.Fatal("expected error for unknown repo id")
	}
	if !strings.Contains(err.Error(), "load repo") {
		t.Errorf("error %q should report the repo load failure", err)
	}
}

func TestSyncCorruptManifestRecordsFailure(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("bad/image.yaml", "arch: x86_64\nsource:\n  oci_ref: x:1\n") // no name
	repo.commitAll("broken def")

	gr := createGitRepoRow(t, st, repo.bare)
	svc := New(st, WithWorkDir(t.TempDir()))
	if err := svc.Sync(ctx, gr.ID); err == nil {
		t.Fatal("expected Sync error for invalid manifest")
	}
	stored, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if !strings.Contains(stored.LastError, "bad/image.yaml") {
		t.Errorf("LastError = %q, want the offending path", stored.LastError)
	}
	if stored.LastCommit != "" {
		t.Errorf("failed sync recorded LastCommit %q", stored.LastCommit)
	}
}

func TestSyncRegistersMixedArchRecipesWithoutBuilding(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := newTestRepo(t)
	// Native Containerfile (x86_64), foreign Containerfile (arm64), and foreign
	// oci_ref (arm64) in the same mixed-arch repository.
	repo.write("x86_64/alpine/image.yaml", "name: alpine-x86_64\narch: x86_64\nsource:\n  containerfile: ./Containerfile\n")
	repo.write("x86_64/alpine/Containerfile", "FROM alpine:3.20\n")
	repo.write("arm64/alpine/image.yaml", "name: alpine-arm64\narch: arm64\nsource:\n  containerfile: ./Containerfile\n")
	repo.write("arm64/alpine/Containerfile", "FROM alpine:3.20\n")
	repo.write("arm64/oci/image.yaml", "name: oci-arm64\narch: arm64\nsource:\n  oci_ref: ghcr.io/example/arm:1\n")
	repo.commitAll("mixed-arch recipes")

	gr := createGitRepoRow(t, st, repo.bare)
	trigger := newRecordingTrigger(8)
	svc := New(st,
		WithWorkDir(t.TempDir()),
		WithHostArch(core.ArchX86_64),
		WithBuildTrigger(trigger.Run),
	)

	if err := svc.Sync(ctx, gr.ID); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// All 3 images are registered in SQLite.
	for _, name := range []string{"alpine-x86_64", "alpine-arm64", "oci-arm64"} {
		img, err := st.GetImageByName(ctx, name)
		if err != nil {
			t.Fatalf("GetImageByName(%s): %v", name, err)
		}
		if img.BuildStatus != core.BuildPending {
			t.Errorf("%s status = %q, want pending", name, img.BuildStatus)
		}
	}

	// Metadata registration is architecture-neutral; the build queue applies
	// the host-architecture guard only when a node actually demands an image.
	if built := trigger.names(); len(built) != 0 || !trigger.drainEmpty() {
		t.Errorf("mixed-arch sync dispatched builds: %v", built)
	}
}
