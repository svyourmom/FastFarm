package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestInventoryImportPreseedDiscoveryPreservesOperatorFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img, err := s.CreateImage(ctx, core.Image{Name: "ready-image", BuildStatus: core.BuildReady})
	if err != nil {
		t.Fatal(err)
	}
	entries := []core.InventoryNodeUpsert{{
		MAC: "AA-BB-CC-DD-EE-90", Hostname: "rack-01", ManualTags: []string{"Rack-A", "#k8s", "rack-a"},
		PinnedImageID: img.ID, BMCIP: "192.0.2.10", BMCUser: "root", BMCPassword: "secret", UpdateBMCPassword: true,
	}}
	created, err := s.ApplyInventoryImport(ctx, entries)
	if err != nil {
		t.Fatalf("ApplyInventoryImport: %v", err)
	}
	if len(created) != 1 {
		t.Fatalf("created rows = %d, want 1", len(created))
	}
	n := created[0]
	if n.MAC != "aa:bb:cc:dd:ee:90" || n.Arch != "" || n.LastSeenAt != nil || n.Status != core.StatusDiscovering {
		t.Errorf("not a pre-seeded row: %+v", n)
	}
	if n.Hostname != "rack-01" || n.BMCIP != "192.0.2.10" || n.BMCUser != "root" || n.BMCPassword != "secret" || n.PinnedImageID != img.ID {
		t.Errorf("operator fields not applied: %+v", n)
	}
	if got := queryInt(t, s, `SELECT COUNT(*) FROM node_reports WHERE node_id = ?`, n.ID); got != 0 {
		t.Errorf("pre-seeded node reports = %d, want 0", got)
	}

	discovered, err := s.UpsertDiscoveredNode(ctx, n.MAC, "system-uuid", core.ArchX86_64)
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode: %v", err)
	}
	if discovered.ID != n.ID || discovered.Arch != core.ArchX86_64 || discovered.SystemUUID != "system-uuid" || discovered.LastSeenAt == nil {
		t.Errorf("discovery merge did not fill hardware fields: %+v", discovered)
	}
	if discovered.Hostname != n.Hostname || discovered.BMCIP != n.BMCIP || discovered.BMCUser != n.BMCUser ||
		discovered.BMCPassword != n.BMCPassword || discovered.PinnedImageID != img.ID {
		t.Errorf("discovery merge changed operator fields: %+v", discovered)
	}
	tags, err := s.ListNodeTags(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || tags[0].Tag != "#k8s" || tags[1].Tag != "#rack-a" {
		t.Errorf("manual tags = %+v, want normalized deduplicated tags", tags)
	}
}

func TestApplyInventoryImportPasswordStatusAndAutoTagCollision(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:91")
	keepSecret := "keep-secret"
	if _, err := s.UpdateNode(ctx, n.ID, core.NodePatch{BMCPassword: &keepSecret}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceAutoTags(ctx, n.ID, []string{"#rack-a"}); err != nil {
		t.Fatal(err)
	}
	disabled := core.StatusDisabled
	if _, err := s.UpdateNode(ctx, n.ID, core.NodePatch{Status: &disabled}); err != nil {
		t.Fatal(err)
	}
	entry := core.InventoryNodeUpsert{
		MAC: n.MAC, Hostname: "updated", ManualTags: []string{"#rack-a", "Operators"},
		BMCIP: "192.0.2.11", BMCUser: "admin", BMCPassword: "", UpdateBMCPassword: true,
	}
	if _, err := s.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{entry}); err != nil {
		t.Fatal(err)
	}
	updated, err := s.GetNodeByID(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != core.StatusOffline || updated.Hostname != "updated" {
		t.Errorf("re-enabled node = status %q hostname %q", updated.Status, updated.Hostname)
	}
	if updated.BMCPassword != keepSecret {
		t.Errorf("blank import password overwrote stored password: %q, want %q", updated.BMCPassword, keepSecret)
	}
	tags, err := s.ListNodeTags(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	byTag := make(map[string]core.TagSource, len(tags))
	for _, tag := range tags {
		byTag[tag.Tag] = tag.Source
	}
	if len(tags) != 2 || byTag["#rack-a"] != core.TagAuto || byTag["#operators"] != core.TagManual {
		t.Errorf("tag collision handling = %+v", tags)
	}

	entry.BMCPassword = "new-secret"
	entry.UpdateBMCPassword = true
	if _, err := s.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{entry}); err != nil {
		t.Fatal(err)
	}
	updated, _ = s.GetNodeByID(ctx, n.ID)
	if updated.BMCPassword != "new-secret" {
		t.Errorf("non-empty password was not updated: %q", updated.BMCPassword)
	}
	entry.UpdateBMCPassword = false
	entry.BMCPassword = "ignored"
	if _, err := s.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{entry}); err != nil {
		t.Fatal(err)
	}
	updated, _ = s.GetNodeByID(ctx, n.ID)
	if updated.BMCPassword != "new-secret" {
		t.Errorf("password changed when update was disabled: %q", updated.BMCPassword)
	}
}

func TestApplyInventoryImportRollsBackAllEntries(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	entries := []core.InventoryNodeUpsert{
		{MAC: "aa:bb:cc:dd:ee:92", Hostname: "would-commit"},
		{MAC: "aa:bb:cc:dd:ee:93", PinnedImageID: "missing-image"},
	}
	if _, err := s.ApplyInventoryImport(ctx, entries); err == nil {
		t.Fatal("ApplyInventoryImport succeeded with an invalid image foreign key")
	}
	if _, err := s.GetNodeByMAC(ctx, entries[0].MAC); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("first entry survived rollback: %v", err)
	}
}

func TestClusterPinReplacesPendingImageName(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img, err := s.CreateImage(ctx, core.Image{Name: "cluster-pin", BuildStatus: core.BuildReady, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := s.CreateCluster(ctx, core.Cluster{Name: "pending-pin-cluster", ImageID: img.ID})
	if err != nil {
		t.Fatal(err)
	}
	const mac = "aa:bb:cc:dd:ee:96"
	if _, err := s.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{{MAC: mac, PendingPinnedImage: "future"}}); err != nil {
		t.Fatal(err)
	}
	node, err := s.AssignClusterNode(ctx, cluster.ID, mac, core.RoleWorker, "")
	if err != nil {
		t.Fatal(err)
	}
	if node.PinnedImageID != img.ID || node.PendingPinnedImage != "" {
		t.Errorf("cluster pin left stale pending state: %+v", node)
	}
}

func TestResolvePendingPinsForImage(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	explicit, err := s.CreateImage(ctx, core.Image{Name: "explicit"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{
		{MAC: "aa:bb:cc:dd:ee:94", PendingPinnedImage: "future"},
		{MAC: "aa:bb:cc:dd:ee:95", PinnedImageID: explicit.ID, PendingPinnedImage: "future"},
	}); err != nil {
		t.Fatal(err)
	}
	future, err := s.CreateImage(ctx, core.Image{Name: "future"})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := s.ResolvePendingPinsForImage(ctx, "future", future.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bound != 1 {
		t.Errorf("bound = %d, want 1", bound)
	}
	pending, _ := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:94")
	if pending.PinnedImageID != future.ID || pending.PendingPinnedImage != "" {
		t.Errorf("pending pin not resolved: %+v", pending)
	}
	explicitNode, _ := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:95")
	if explicitNode.PinnedImageID != explicit.ID || explicitNode.PendingPinnedImage != "future" {
		t.Errorf("explicit pin was displaced: %+v", explicitNode)
	}
}
