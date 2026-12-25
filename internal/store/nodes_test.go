package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// --- node test helpers ---------------------------------------------------------

// mustUpsert discovers a node and fails the test on error.
func mustUpsert(t *testing.T, s *Store, mac string) *core.Node {
	t.Helper()
	n, err := s.UpsertDiscoveredNode(context.Background(), mac, "", "x86_64")
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode(%q): %v", mac, err)
	}
	return n
}

// mustSetStatus moves a node to st via UpdateNode.
func mustSetStatus(t *testing.T, s *Store, id string, st core.NodeStatus) {
	t.Helper()
	if _, err := s.UpdateNode(context.Background(), id, core.NodePatch{Status: &st}); err != nil {
		t.Fatalf("UpdateNode(status %s): %v", st, err)
	}
}

// setLastSeen pins a node's last_seen_at (bypassing the store API) so sweeper
// assertions are deterministic.
func setLastSeen(t *testing.T, s *Store, id string, at time.Time) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE nodes SET last_seen_at = ? WHERE id = ?`, formatTime(at), id); err != nil {
		t.Fatalf("set last_seen_at for %s: %v", id, err)
	}
}

// --- discovery / upsert ------------------------------------------------------

func TestUpsertDiscoveredNodeCreatesDiscovering(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	n, err := s.UpsertDiscoveredNode(ctx, "AA:BB:CC:DD:EE:01", "sys-uuid-1", "x86_64")
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode: %v", err)
	}
	if n.ID == "" {
		t.Error("node ID is empty")
	}
	if n.MAC != "aa:bb:cc:dd:ee:01" {
		t.Errorf("MAC = %q, want normalized aa:bb:cc:dd:ee:01", n.MAC)
	}
	if n.Status != core.StatusDiscovering {
		t.Errorf("status = %q, want %q", n.Status, core.StatusDiscovering)
	}
	if n.SystemUUID != "sys-uuid-1" || n.Arch != "x86_64" {
		t.Errorf("system_uuid/arch = %q/%q", n.SystemUUID, n.Arch)
	}
	if n.LastSeenAt == nil {
		t.Error("LastSeenAt is nil")
	}
	if n.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero")
	}
	if n.Hostname != "" || n.IPAddress != "" || n.PinnedImageID != "" || n.LastBootedImageID != "" {
		t.Errorf("unexpected preset fields: %+v", n)
	}

	byMAC, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil || byMAC.ID != n.ID {
		t.Errorf("GetNodeByMAC = %+v, %v", byMAC, err)
	}
	byID, err := s.GetNodeByID(ctx, n.ID)
	if err != nil || byID.MAC != n.MAC {
		t.Errorf("GetNodeByID = %+v, %v", byID, err)
	}
}

func TestUpsertDiscoveredNodeRefreshesLastSeen(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mac := "aa:bb:cc:dd:ee:02"

	n1, err := s.UpsertDiscoveredNode(ctx, mac, "", "x86_64")
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	setLastSeen(t, s, n1.ID, past)

	n2, err := s.UpsertDiscoveredNode(ctx, mac, "uuid-later", "arm64")
	if err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if n2.ID != n1.ID {
		t.Errorf("node id changed on re-upsert: %q != %q", n2.ID, n1.ID)
	}
	if n2.LastSeenAt == nil || !n2.LastSeenAt.After(past) {
		t.Errorf("last_seen_at not refreshed: %v (pinned past was %v)", n2.LastSeenAt, past)
	}
	if n2.Status != core.StatusDiscovering {
		t.Errorf("status = %q, want discovering", n2.Status)
	}
	// The upsert refreshes last_seen_at and fills previously empty discovery
	// attributes, while a non-empty architecture remains authoritative.
	if n2.SystemUUID != "uuid-later" || n2.Arch != "x86_64" {
		t.Errorf("re-upsert discovery merge = system_uuid %q arch %q", n2.SystemUUID, n2.Arch)
	}
}

func TestUpsertDiscoveredNodeNeverDowngradesStatus(t *testing.T) {
	statuses := []core.NodeStatus{
		core.StatusOnline, core.StatusOffline, core.StatusBooting, core.StatusDisabled,
	}
	for _, st := range statuses {
		t.Run(string(st), func(t *testing.T) {
			s := newTestStore(t)
			ctx := context.Background()
			mac := "aa:bb:cc:dd:ee:03"

			n := mustUpsert(t, s, mac)
			mustSetStatus(t, s, n.ID, st)

			again, err := s.UpsertDiscoveredNode(ctx, mac, "", "x86_64")
			if err != nil {
				t.Fatalf("re-upsert: %v", err)
			}
			if again.ID != n.ID {
				t.Errorf("node id changed: %q != %q", again.ID, n.ID)
			}
			if again.Status != st {
				t.Errorf("status = %q, want unchanged %q", again.Status, st)
			}
		})
	}
}

func TestGetNodeNotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:ff"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetNodeByMAC(missing) = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetNodeByID(ctx, "deadbeef"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetNodeByID(missing) = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetNodeByMAC(ctx, "not-a-mac"); err == nil {
		t.Error("GetNodeByMAC(invalid MAC) succeeded, want error")
	}
}

func TestListNodesOrdering(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	n1 := mustUpsert(t, s, "aa:bb:cc:dd:ee:11")
	n2 := mustUpsert(t, s, "aa:bb:cc:dd:ee:12")
	n3 := mustUpsert(t, s, "aa:bb:cc:dd:ee:13")

	// Pin created_at values so ordering is deterministic.
	setNodeCreatedAt(t, s, n3.ID, "2021-01-01T00:00:00.000000000Z")
	setNodeCreatedAt(t, s, n2.ID, "2022-01-01T00:00:00.000000000Z")
	setNodeCreatedAt(t, s, n1.ID, "2023-01-01T00:00:00.000000000Z")

	nodes, err := s.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("ListNodes returned %d nodes, want 3", len(nodes))
	}
	wantOrder := []string{n3.ID, n2.ID, n1.ID}
	for i, want := range wantOrder {
		if nodes[i].ID != want {
			t.Errorf("ListNodes[%d].ID = %q, want %q (created_at order)", i, nodes[i].ID, want)
		}
	}

	// Ties on created_at are broken by id ascending.
	tie := "2020-06-01T00:00:00.000000000Z"
	setNodeCreatedAt(t, s, n2.ID, tie)
	setNodeCreatedAt(t, s, n3.ID, tie)
	nodes, err = s.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	first, second := nodes[0].ID, nodes[1].ID
	if first > second {
		t.Errorf("tie not broken by id ascending: %q > %q", first, second)
	}
	if nodes[2].ID != n1.ID {
		t.Errorf("newest node moved: ListNodes[2] = %q, want %q", nodes[2].ID, n1.ID)
	}
}

func TestListNodesEmpty(t *testing.T) {
	s := newTestStore(t)
	nodes, err := s.ListNodes(context.Background())
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != 0 {
		t.Errorf("ListNodes on empty db returned %d nodes, want 0", len(nodes))
	}
}

// --- UpdateNode / DeleteNode ---------------------------------------------------

func TestUpdateNodePatchSemantics(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	img, err := s.CreateImage(ctx, core.Image{Name: "pin-target", Enabled: true})
	if err != nil {
		t.Fatalf("CreateImage: %v", err)
	}
	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:21")

	host := "node-a"
	st := core.StatusOnline
	ip := "10.1.2.3"
	pin := img.ID
	booted := img.ID
	u, err := s.UpdateNode(ctx, n.ID, core.NodePatch{
		Hostname: &host, Status: &st, IPAddress: &ip,
		PinnedImageID: &pin, LastBootedID: &booted,
	})
	if err != nil {
		t.Fatalf("UpdateNode: %v", err)
	}
	if u.Hostname != "node-a" || u.Status != core.StatusOnline || u.IPAddress != "10.1.2.3" ||
		u.PinnedImageID != img.ID || u.LastBootedImageID != img.ID {
		t.Errorf("patch not fully applied: %+v", u)
	}

	// Nil fields leave everything else unchanged.
	host2 := "node-b"
	u, err = s.UpdateNode(ctx, n.ID, core.NodePatch{Hostname: &host2})
	if err != nil {
		t.Fatalf("UpdateNode(hostname only): %v", err)
	}
	if u.Hostname != "node-b" {
		t.Errorf("hostname = %q, want node-b", u.Hostname)
	}
	if u.Status != core.StatusOnline || u.IPAddress != "10.1.2.3" ||
		u.PinnedImageID != img.ID || u.LastBootedImageID != img.ID {
		t.Errorf("nil patch fields clobbered existing values: %+v", u)
	}

	// PinnedImageID "" clears the pin (SQL NULL → "").
	empty := ""
	u, err = s.UpdateNode(ctx, n.ID, core.NodePatch{PinnedImageID: &empty})
	if err != nil {
		t.Fatalf("UpdateNode(clear pin): %v", err)
	}
	if u.PinnedImageID != "" {
		t.Errorf("PinnedImageID = %q, want cleared", u.PinnedImageID)
	}
	if u.LastBootedImageID != img.ID {
		t.Errorf("LastBootedImageID = %q, want unchanged %q", u.LastBootedImageID, img.ID)
	}
}

func TestUpdateNodeBMCFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:25")

	if n.BMCIP != "" || n.BMCUser != "" || n.BMCPassword != "" {
		t.Fatalf("fresh node has BMC values: %+v", n)
	}
	ip, user, password := "192.168.10.150", "root", "calvin"
	updated, err := s.UpdateNode(ctx, n.ID, core.NodePatch{
		BMCIP: &ip, BMCUser: &user, BMCPassword: &password,
	})
	if err != nil {
		t.Fatalf("UpdateNode(set BMC fields): %v", err)
	}
	if updated.BMCIP != ip || updated.BMCUser != user || updated.BMCPassword != password {
		t.Errorf("BMC fields not set: %+v", updated)
	}

	// An unrelated patch leaves every BMC field untouched.
	hostname := "node-with-bmc"
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{Hostname: &hostname})
	if err != nil {
		t.Fatalf("UpdateNode(hostname only): %v", err)
	}
	if updated.BMCIP != ip || updated.BMCUser != user || updated.BMCPassword != password {
		t.Errorf("nil BMC patch fields clobbered values: %+v", updated)
	}

	// Updating one BMC field preserves the other two, including the password.
	ip = "192.168.10.151"
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{BMCIP: &ip})
	if err != nil {
		t.Fatalf("UpdateNode(update BMC IP): %v", err)
	}
	if updated.BMCIP != ip || updated.BMCUser != user || updated.BMCPassword != password {
		t.Errorf("BMC IP-only patch changed other fields: %+v", updated)
	}

	// Explicit empty strings clear their columns without affecting the IP.
	empty := ""
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{
		BMCUser: &empty, BMCPassword: &empty,
	})
	if err != nil {
		t.Fatalf("UpdateNode(clear BMC user/password): %v", err)
	}
	if updated.BMCIP != ip || updated.BMCUser != "" || updated.BMCPassword != "" {
		t.Errorf("BMC clear semantics wrong: %+v", updated)
	}

	// Set credentials again, then clear only the IP; nil user/password keep.
	user, password = "admin", "new-secret"
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{
		BMCUser: &user, BMCPassword: &password,
	})
	if err != nil {
		t.Fatalf("UpdateNode(reset BMC credentials): %v", err)
	}
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{BMCIP: &empty})
	if err != nil {
		t.Fatalf("UpdateNode(clear BMC IP): %v", err)
	}
	if updated.BMCIP != "" || updated.BMCUser != user || updated.BMCPassword != password {
		t.Errorf("BMC IP clear changed credentials: %+v", updated)
	}

	// A normalized MAC lookup scans the same persisted values.
	byMAC, err := s.GetNodeByMAC(ctx, "AA-BB-CC-DD-EE-25")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if byMAC.BMCIP != "" || byMAC.BMCUser != user || byMAC.BMCPassword != password {
		t.Errorf("persisted BMC fields = %+v, want IP cleared and credentials retained", byMAC)
	}
}

func TestUpdateNodeNotFound(t *testing.T) {
	s := newTestStore(t)
	host := "x"
	if _, err := s.UpdateNode(context.Background(), "ghost", core.NodePatch{Hostname: &host}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateNode(missing) = %v, want sql.ErrNoRows", err)
	}
	ip := "192.168.10.150"
	if _, err := s.UpdateNode(context.Background(), "ghost", core.NodePatch{BMCIP: &ip}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateNode(missing BMC patch) = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.UpdateNode(context.Background(), "ghost", core.NodePatch{}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("UpdateNode(missing empty patch) = %v, want sql.ErrNoRows", err)
	}
}

func TestUpdateNodeRebootRequested(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:26")
	mustSetStatus(t, s, n.ID, core.StatusOnline)
	if err := s.MarkK8sState(ctx, n.MAC, "node-26", true); err != nil {
		t.Fatalf("MarkK8sState: %v", err)
	}

	requested := true
	updated, err := s.UpdateNode(ctx, n.ID, core.NodePatch{RebootRequested: &requested})
	if err != nil {
		t.Fatalf("UpdateNode(set reboot request): %v", err)
	}
	if !updated.RebootRequested {
		t.Error("UpdateNode did not set reboot_requested")
	}
	if updated.K8sNode != "node-26" || !updated.K8sReady {
		t.Error("reboot-only patch cleared online k8s state")
	}

	cleared := false
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{RebootRequested: &cleared})
	if err != nil {
		t.Fatalf("UpdateNode(clear reboot request): %v", err)
	}
	if updated.RebootRequested {
		t.Error("UpdateNode did not clear reboot_requested")
	}

	hostname := "node-26-renamed"
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{Hostname: &hostname})
	if err != nil {
		t.Fatalf("UpdateNode(unrelated patch): %v", err)
	}
	if updated.K8sNode != "node-26" || !updated.K8sReady {
		t.Error("unrelated online patch cleared k8s state")
	}

	if _, err := s.UpdateNode(ctx, n.ID, core.NodePatch{RebootRequested: &requested}); err != nil {
		t.Fatalf("UpdateNode(set reboot request again): %v", err)
	}
	offline := core.StatusOffline
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{Status: &offline})
	if err != nil {
		t.Fatalf("UpdateNode(offline): %v", err)
	}
	if updated.RebootRequested {
		t.Error("non-online status transition did not clear stale reboot request")
	}
	if updated.K8sNode != "" || updated.K8sReady {
		t.Error("non-online status transition left stale k8s state")
	}

	// An explicit flag patch takes precedence over the implicit status clear,
	// but never preserves stale Kubernetes telemetry.
	if err := s.MarkK8sState(ctx, n.MAC, "node-26", true); err != nil {
		t.Fatalf("MarkK8sState before explicit patch: %v", err)
	}
	updated, err = s.UpdateNode(ctx, n.ID, core.NodePatch{Status: &offline, RebootRequested: &requested})
	if err != nil {
		t.Fatalf("UpdateNode(explicit reboot request with offline status): %v", err)
	}
	if !updated.RebootRequested {
		t.Error("explicit RebootRequested patch was overridden by status clearing")
	}
	if updated.K8sNode != "" || updated.K8sReady {
		t.Error("explicit reboot patch preserved stale k8s state on offline node")
	}
}

func TestDeleteNodeCascadesReportsAndTags(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:22")
	if err := s.SaveHardwareReport(ctx, n.ID, sampleReport(n.MAC)); err != nil {
		t.Fatalf("SaveHardwareReport: %v", err)
	}
	if err := s.ReplaceAutoTags(ctx, n.ID, []string{"#nvidia"}); err != nil {
		t.Fatalf("ReplaceAutoTags: %v", err)
	}
	if err := s.SetManualTags(ctx, n.ID, []string{"#ops"}); err != nil {
		t.Fatalf("SetManualTags: %v", err)
	}

	if err := s.DeleteNode(ctx, n.ID); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}

	if got := queryInt(t, s, `SELECT COUNT(*) FROM node_reports WHERE node_id = ?`, n.ID); got != 0 {
		t.Errorf("node_reports rows after delete = %d, want 0 (cascade)", got)
	}
	if got := queryInt(t, s, `SELECT COUNT(*) FROM node_tags WHERE node_id = ?`, n.ID); got != 0 {
		t.Errorf("node_tags rows after delete = %d, want 0 (cascade)", got)
	}
	if _, err := s.GetNodeByID(ctx, n.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetNodeByID after delete = %v, want sql.ErrNoRows", err)
	}
	if err := s.DeleteNode(ctx, n.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second DeleteNode = %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteAndRediscover(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mac := "aa:bb:cc:dd:ee:23"

	n1 := mustUpsert(t, s, mac)
	mustSetStatus(t, s, n1.ID, core.StatusOnline)
	if err := s.DeleteNode(ctx, n1.ID); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}

	n2, err := s.UpsertDiscoveredNode(ctx, mac, "", "x86_64")
	if err != nil {
		t.Fatalf("rediscover: %v", err)
	}
	if n2.ID == n1.ID {
		t.Error("rediscovery reused the deleted node id")
	}
	if n2.Status != core.StatusDiscovering {
		t.Errorf("rediscovered status = %q, want discovering", n2.Status)
	}
	nodes, err := s.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Errorf("ListNodes = %d nodes, want 1", len(nodes))
	}
}

// --- heartbeat / sweeper ---------------------------------------------------------

func TestMarkHeartbeat(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mac := "aa:bb:cc:dd:ee:24"

	n := mustUpsert(t, s, mac)
	hb, err := s.MarkHeartbeat(ctx, mac, "192.168.1.50")
	if err != nil {
		t.Fatalf("MarkHeartbeat: %v", err)
	}
	if hb.ID != n.ID {
		t.Errorf("heartbeat returned different node: %q != %q", hb.ID, n.ID)
	}
	if hb.Status != core.StatusOnline {
		t.Errorf("status = %q, want online", hb.Status)
	}
	if hb.IPAddress != "192.168.1.50" {
		t.Errorf("ip_address = %q, want 192.168.1.50", hb.IPAddress)
	}
	if hb.LastSeenAt == nil {
		t.Error("last_seen_at is nil after heartbeat")
	}

	// A second heartbeat refreshes the IP and last_seen_at.
	setLastSeen(t, s, n.ID, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	hb2, err := s.MarkHeartbeat(ctx, mac, "192.168.1.51")
	if err != nil {
		t.Fatalf("second MarkHeartbeat: %v", err)
	}
	if hb2.IPAddress != "192.168.1.51" {
		t.Errorf("ip_address = %q, want 192.168.1.51", hb2.IPAddress)
	}
	if hb2.LastSeenAt == nil || hb2.LastSeenAt.Year() < 2026 {
		t.Errorf("last_seen_at not refreshed: %v", hb2.LastSeenAt)
	}

	// Unknown MAC: heartbeat creates nothing.
	if _, err := s.MarkHeartbeat(ctx, "aa:bb:cc:dd:ee:fe", "10.0.0.1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("MarkHeartbeat(unknown) = %v, want sql.ErrNoRows", err)
	}
}

func TestMarkOfflineBefore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	old := time.Now().Add(-2 * time.Hour)
	fresh := time.Now().Add(time.Hour)

	mk := func(mac string, st core.NodeStatus, seen *time.Time) *core.Node {
		n := mustUpsert(t, s, mac)
		mustSetStatus(t, s, n.ID, st)
		if seen != nil {
			setLastSeen(t, s, n.ID, *seen)
		}
		return n
	}
	oldOnline := mk("aa:bb:cc:dd:ee:31", core.StatusOnline, &old)
	oldBooting := mk("aa:bb:cc:dd:ee:32", core.StatusBooting, &old)
	freshOnline := mk("aa:bb:cc:dd:ee:33", core.StatusOnline, &fresh)
	oldDiscovering := mk("aa:bb:cc:dd:ee:34", core.StatusDiscovering, &old)
	oldOffline := mk("aa:bb:cc:dd:ee:35", core.StatusOffline, &old)
	oldDisabled := mk("aa:bb:cc:dd:ee:36", core.StatusDisabled, &old)

	affected, err := s.MarkOfflineBefore(ctx, time.Now())
	if err != nil {
		t.Fatalf("MarkOfflineBefore: %v", err)
	}
	if affected != 2 {
		t.Errorf("affected = %d, want 2 (old online + old booting)", affected)
	}

	cases := []struct {
		id   string
		want core.NodeStatus
	}{
		{oldOnline.ID, core.StatusOffline},
		{oldBooting.ID, core.StatusOffline},
		{freshOnline.ID, core.StatusOnline},
		{oldDiscovering.ID, core.StatusDiscovering},
		{oldOffline.ID, core.StatusOffline},
		{oldDisabled.ID, core.StatusDisabled},
	}
	for _, c := range cases {
		n, err := s.GetNodeByID(ctx, c.id)
		if err != nil {
			t.Fatalf("GetNodeByID(%s): %v", c.id, err)
		}
		if n.Status != c.want {
			t.Errorf("node %s status = %q, want %q", c.id, n.Status, c.want)
		}
	}

	// Sweeping again is a no-op.
	again, err := s.MarkOfflineBefore(ctx, time.Now())
	if err != nil {
		t.Fatalf("second MarkOfflineBefore: %v", err)
	}
	if again != 0 {
		t.Errorf("second sweep affected = %d, want 0", again)
	}
}

func TestConsumeNodeRebootSingleDelivery(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:37")
	requested := true
	if _, err := s.UpdateNode(ctx, n.ID, core.NodePatch{RebootRequested: &requested}); err != nil {
		t.Fatalf("UpdateNode(set reboot request): %v", err)
	}

	const workers = 8
	type result struct {
		consumed bool
		err      error
	}
	start := make(chan struct{})
	results := make(chan result, workers)
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			consumed, err := s.ConsumeNodeReboot(ctx, n.ID)
			results <- result{consumed: consumed, err: err}
		}()
	}
	close(start)

	delivered := 0
	for i := 0; i < workers; i++ {
		r := <-results
		if r.err != nil {
			t.Errorf("ConsumeNodeReboot: %v", r.err)
		}
		if r.consumed {
			delivered++
		}
	}
	if delivered != 1 {
		t.Errorf("successful deliveries = %d, want exactly 1", delivered)
	}
	stored, err := s.GetNodeByID(ctx, n.ID)
	if err != nil {
		t.Fatalf("GetNodeByID: %v", err)
	}
	if stored.RebootRequested {
		t.Error("reboot_requested remains set after consumption")
	}
	consumed, err := s.ConsumeNodeReboot(ctx, n.ID)
	if err != nil || consumed {
		t.Errorf("second ConsumeNodeReboot = %v, %v; want false, nil", consumed, err)
	}
}

func TestMarkOfflineBeforeClearsRebootRequested(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	oldNode := mustUpsert(t, s, "aa:bb:cc:dd:ee:38")
	freshNode := mustUpsert(t, s, "aa:bb:cc:dd:ee:39")
	mustSetStatus(t, s, oldNode.ID, core.StatusOnline)
	mustSetStatus(t, s, freshNode.ID, core.StatusOnline)
	setLastSeen(t, s, oldNode.ID, time.Now().Add(-time.Hour))
	setLastSeen(t, s, freshNode.ID, time.Now().Add(time.Hour))
	for _, n := range []*core.Node{oldNode, freshNode} {
		if err := s.MarkK8sState(ctx, n.MAC, "node-"+n.MAC, true); err != nil {
			t.Fatalf("MarkK8sState(%s): %v", n.MAC, err)
		}
	}

	requested := true
	for _, id := range []string{oldNode.ID, freshNode.ID} {
		if _, err := s.UpdateNode(ctx, id, core.NodePatch{RebootRequested: &requested}); err != nil {
			t.Fatalf("UpdateNode(set reboot request for %s): %v", id, err)
		}
	}
	affected, err := s.MarkOfflineBefore(ctx, time.Now())
	if err != nil {
		t.Fatalf("MarkOfflineBefore: %v", err)
	}
	if affected != 1 {
		t.Fatalf("MarkOfflineBefore affected = %d, want 1", affected)
	}
	oldNode, err = s.GetNodeByID(ctx, oldNode.ID)
	if err != nil {
		t.Fatalf("GetNodeByID(old): %v", err)
	}
	if oldNode.RebootRequested {
		t.Error("offline sweep left stale reboot_requested set")
	}
	if oldNode.K8sNode != "" || oldNode.K8sReady {
		t.Error("offline sweep left stale k8s state on affected node")
	}
	freshNode, err = s.GetNodeByID(ctx, freshNode.ID)
	if err != nil {
		t.Fatalf("GetNodeByID(fresh): %v", err)
	}
	if !freshNode.RebootRequested {
		t.Error("offline sweep cleared reboot_requested on an untouched online node")
	}
	if freshNode.K8sNode == "" || !freshNode.K8sReady {
		t.Error("offline sweep cleared k8s state on an untouched online node")
	}
}

// --- hardware reports -------------------------------------------------------------

func sampleReport(mac string) core.HardwareReport {
	return core.HardwareReport{
		MAC:          mac,
		Hostname:     "node-1",
		SystemUUID:   "uuid-1",
		Manufacturer: "Dell Inc.",
		ProductName:  "PowerEdge R650",
		Arch:         "x86_64",
		CPUModel:     "Intel Xeon Gold 6346",
		CPUCores:     32,
		CPUThreads:   64,
		MemoryMiB:    131072,
		NICs: []core.NICReport{
			{Name: "eth0", MAC: mac, SpeedMbps: 25000, LinkUp: true},
		},
		PCIDevices: []core.PCIDevice{
			{VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302", Summary: "NVIDIA H100"},
		},
		BlockDevices: []core.BlockDevice{
			{Name: "nvme0n1", SizeBytes: 1 << 40, Transport: "nvme", Model: "AF30A6002560"},
		},
	}
}

func TestHardwareReportRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:41")

	// No reports yet → (nil, nil).
	r, err := s.LatestHardwareReport(ctx, n.ID)
	if r != nil || err != nil {
		t.Errorf("LatestHardwareReport(empty) = (%v, %v), want (nil, nil)", r, err)
	}

	// Unknown node: save fails with ErrNoRows; latest is still (nil, nil).
	if err := s.SaveHardwareReport(ctx, "ghost", sampleReport("aa:bb:cc:dd:ee:41")); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("SaveHardwareReport(unknown node) = %v, want sql.ErrNoRows", err)
	}
	if r, err := s.LatestHardwareReport(ctx, "ghost"); r != nil || err != nil {
		t.Errorf("LatestHardwareReport(unknown) = (%v, %v), want (nil, nil)", r, err)
	}

	// Round-trip the full report through JSON.
	r1 := sampleReport(n.MAC)
	r1.CPUModel = "older model"
	if err := s.SaveHardwareReport(ctx, n.ID, r1); err != nil {
		t.Fatalf("SaveHardwareReport: %v", err)
	}
	// Backdate r1 so r2 is unambiguously the latest.
	if _, err := s.db.Exec(`UPDATE node_reports SET reported_at = ? WHERE node_id = ?`,
		"2000-01-01T00:00:00.000000000Z", n.ID); err != nil {
		t.Fatalf("backdate reports: %v", err)
	}

	r2 := sampleReport(n.MAC)
	r2.CPUModel = "newer model"
	r2.CPUCores = 48
	if err := s.SaveHardwareReport(ctx, n.ID, r2); err != nil {
		t.Fatalf("SaveHardwareReport second: %v", err)
	}

	latest, err := s.LatestHardwareReport(ctx, n.ID)
	if err != nil {
		t.Fatalf("LatestHardwareReport: %v", err)
	}
	if !reflect.DeepEqual(latest, &r2) {
		t.Errorf("LatestHardwareReport = %+v, want %+v", latest, r2)
	}

	// Ties on reported_at are broken by insert order (id DESC).
	if _, err := s.db.Exec(`UPDATE node_reports SET reported_at = ? WHERE node_id = ?`,
		"2020-01-01T00:00:00.000000000Z", n.ID); err != nil {
		t.Fatalf("tie reported_at: %v", err)
	}
	latest, err = s.LatestHardwareReport(ctx, n.ID)
	if err != nil {
		t.Fatalf("LatestHardwareReport(tie): %v", err)
	}
	if !reflect.DeepEqual(latest, &r2) {
		t.Errorf("tie broken incorrectly: got %+v, want %+v", latest, r2)
	}
}

// --- node tags ---------------------------------------------------------------

func TestNodeTagsReplacePreservesOtherSource(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:51")

	tags, err := s.ListNodeTags(ctx, n.ID)
	if err != nil {
		t.Fatalf("ListNodeTags: %v", err)
	}
	if len(tags) != 0 {
		t.Errorf("fresh node has %d tags, want 0", len(tags))
	}

	// Unknown node fails.
	if err := s.ReplaceAutoTags(ctx, "ghost", []string{"#x"}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("ReplaceAutoTags(unknown) = %v, want sql.ErrNoRows", err)
	}
	if err := s.SetManualTags(ctx, "ghost", []string{"#x"}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("SetManualTags(unknown) = %v, want sql.ErrNoRows", err)
	}

	if err := s.SetManualTags(ctx, n.ID, []string{"#ops", "#gpu"}); err != nil {
		t.Fatalf("SetManualTags: %v", err)
	}
	// Duplicates and empty strings are skipped.
	if err := s.ReplaceAutoTags(ctx, n.ID, []string{"#nvidia", "#nvidia", "", "#infiniband"}); err != nil {
		t.Fatalf("ReplaceAutoTags: %v", err)
	}

	tags, err = s.ListNodeTags(ctx, n.ID)
	if err != nil {
		t.Fatalf("ListNodeTags: %v", err)
	}
	want := []core.NodeTag{
		{NodeID: n.ID, Tag: "#gpu", Source: core.TagManual},
		{NodeID: n.ID, Tag: "#infiniband", Source: core.TagAuto},
		{NodeID: n.ID, Tag: "#nvidia", Source: core.TagAuto},
		{NodeID: n.ID, Tag: "#ops", Source: core.TagManual},
	}
	if !reflect.DeepEqual(tags, want) {
		t.Errorf("ListNodeTags = %+v, want %+v", tags, want)
	}

	// Replacing auto tags preserves manual ones.
	if err := s.ReplaceAutoTags(ctx, n.ID, []string{"#amd"}); err != nil {
		t.Fatalf("ReplaceAutoTags: %v", err)
	}
	tags, _ = s.ListNodeTags(ctx, n.ID)
	want = []core.NodeTag{
		{NodeID: n.ID, Tag: "#amd", Source: core.TagAuto},
		{NodeID: n.ID, Tag: "#gpu", Source: core.TagManual},
		{NodeID: n.ID, Tag: "#ops", Source: core.TagManual},
	}
	if !reflect.DeepEqual(tags, want) {
		t.Errorf("after ReplaceAutoTags = %+v, want %+v", tags, want)
	}

	// Replacing manual tags preserves auto ones.
	if err := s.SetManualTags(ctx, n.ID, []string{"#lab1"}); err != nil {
		t.Fatalf("SetManualTags: %v", err)
	}
	tags, _ = s.ListNodeTags(ctx, n.ID)
	want = []core.NodeTag{
		{NodeID: n.ID, Tag: "#amd", Source: core.TagAuto},
		{NodeID: n.ID, Tag: "#lab1", Source: core.TagManual},
	}
	if !reflect.DeepEqual(tags, want) {
		t.Errorf("after SetManualTags = %+v, want %+v", tags, want)
	}

	// Clearing auto tags leaves only manual ones.
	if err := s.ReplaceAutoTags(ctx, n.ID, nil); err != nil {
		t.Fatalf("ReplaceAutoTags(nil): %v", err)
	}
	tags, _ = s.ListNodeTags(ctx, n.ID)
	if len(tags) != 1 || tags[0].Tag != "#lab1" || tags[0].Source != core.TagManual {
		t.Errorf("after clearing auto tags = %+v, want only #lab1/manual", tags)
	}
}

func TestListAllNodeTags(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Empty store → empty slice (non-nil, like the per-node variant).
	all, err := s.ListAllNodeTags(ctx)
	if err != nil {
		t.Fatalf("ListAllNodeTags: %v", err)
	}
	if len(all) != 0 {
		t.Errorf("ListAllNodeTags on empty store = %+v, want empty", all)
	}

	n1 := mustUpsert(t, s, "aa:bb:cc:dd:ee:61")
	n2 := mustUpsert(t, s, "aa:bb:cc:dd:ee:62")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:63") // tagless node: absent from the result
	if err := s.SetManualTags(ctx, n1.ID, []string{"#ops", "#gpu"}); err != nil {
		t.Fatalf("SetManualTags(n1): %v", err)
	}
	if err := s.ReplaceAutoTags(ctx, n1.ID, []string{"#nvidia"}); err != nil {
		t.Fatalf("ReplaceAutoTags(n1): %v", err)
	}
	if err := s.SetManualTags(ctx, n2.ID, []string{"#lab2"}); err != nil {
		t.Fatalf("SetManualTags(n2): %v", err)
	}

	all, err = s.ListAllNodeTags(ctx)
	if err != nil {
		t.Fatalf("ListAllNodeTags: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("ListAllNodeTags = %d rows, want 4", len(all))
	}

	// Rows are ordered by node_id, then tag (matching per-node ordering).
	for i := 1; i < len(all); i++ {
		prev, cur := all[i-1], all[i]
		if prev.NodeID > cur.NodeID ||
			(prev.NodeID == cur.NodeID && prev.Tag > cur.Tag) {
			t.Errorf("rows out of order at %d: %+v then %+v", i, prev, cur)
		}
	}

	// Grouping by NodeID must reproduce the per-node ListNodeTags results.
	byNode := make(map[string][]core.NodeTag)
	for _, tag := range all {
		byNode[tag.NodeID] = append(byNode[tag.NodeID], tag)
	}
	for _, n := range []*core.Node{n1, n2} {
		want, err := s.ListNodeTags(ctx, n.ID)
		if err != nil {
			t.Fatalf("ListNodeTags(%s): %v", n.ID, err)
		}
		if !reflect.DeepEqual(byNode[n.ID], want) {
			t.Errorf("grouped tags for %s = %+v, want %+v", n.ID, byNode[n.ID], want)
		}
	}
	if len(byNode) != 2 {
		t.Errorf("grouped node ids = %d, want 2 (tagless node absent)", len(byNode))
	}
}
