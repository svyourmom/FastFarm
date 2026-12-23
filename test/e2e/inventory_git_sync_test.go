package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func runInventoryGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

func TestInventoryGitSyncResolvesPendingPinBeforeDemand(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	workDir := t.TempDir()
	runInventoryGit(t, workDir, "init", "-b", "main", ".")
	runInventoryGit(t, workDir, "config", "user.email", "inventory-e2e@example.invalid")
	runInventoryGit(t, workDir, "config", "user.name", "Inventory E2E")
	for _, name := range []string{"synced-wanted", "synced-unused"} {
		dir := filepath.Join(workDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		definition := "name: " + name + "\narch: x86_64\nsource:\n  oci_ref: example.invalid/" + name + ":latest\n"
		if err := os.WriteFile(filepath.Join(dir, "image.yaml"), []byte(definition), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runInventoryGit(t, workDir, "add", ".")
	runInventoryGit(t, workDir, "commit", "-m", "inventory images")
	bareDir := filepath.Join(t.TempDir(), "images.git")
	runInventoryGit(t, "", "clone", "--bare", workDir, bareDir)

	const mac = "aa:bb:cc:dd:ee:80"
	if _, err := h.st.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{{MAC: mac, PendingPinnedImage: "synced-wanted"}}); err != nil {
		t.Fatal(err)
	}
	repo, err := h.st.CreateGitRepo(ctx, core.GitRepo{URL: bareDir, Branch: "main", PollIntervalSec: 3600})
	if err != nil {
		t.Fatal(err)
	}
	subscriber := h.bus.Subscribe()
	t.Cleanup(func() { _ = subscriber.Close() })

	if err := h.git.Sync(ctx, repo.ID); err != nil {
		t.Fatalf("Git sync: %v", err)
	}
	node, err := h.st.GetNodeByMAC(ctx, mac)
	if err != nil {
		t.Fatal(err)
	}
	wanted, err := h.st.GetImageByName(ctx, "synced-wanted")
	if err != nil {
		t.Fatal(err)
	}
	if node.PinnedImageID != wanted.ID || node.PendingPinnedImage != "" {
		t.Errorf("Git sync did not resolve pending pin: node=%+v image=%+v", node, wanted)
	}
	unused, err := h.st.GetImageByName(ctx, "synced-unused")
	if err != nil {
		t.Fatal(err)
	}
	if unused.BuildStatus != core.BuildPending {
		t.Errorf("unused synced image was built: %+v", unused)
	}

	wantedDemand := false
	unusedDemand := false
drain:
	for {
		select {
		case ev := <-subscriber.Events():
			if !strings.Contains(ev.Message, "on-demand build queued") {
				continue
			}
			wantedDemand = wantedDemand || strings.Contains(ev.Message, wanted.Name)
			unusedDemand = unusedDemand || strings.Contains(ev.Message, unused.Name)
		default:
			break drain
		}
	}
	if !wantedDemand {
		t.Error("pending pin resolution did not enqueue the synced image")
	}
	if unusedDemand {
		t.Error("unused synced image was enqueued")
	}
}
