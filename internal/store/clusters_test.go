package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// --- cluster test helpers ---------------------------------------------------

// mustCreateCluster creates a cluster named name and fails the test on error.
func mustCreateCluster(t *testing.T, s *Store, name string) *core.Cluster {
	t.Helper()
	c, err := s.CreateCluster(context.Background(), core.Cluster{Name: name})
	if err != nil {
		t.Fatalf("CreateCluster(%q): %v", name, err)
	}
	return c
}

// mustAssign assigns mac to cluster c with the given role and fails the test
// on error.
func mustAssign(t *testing.T, s *Store, c *core.Cluster, mac string, role core.ClusterRole) *core.Node {
	t.Helper()
	n, err := s.AssignClusterNode(context.Background(), c.ID, mac, role, "")
	if err != nil {
		t.Fatalf("AssignClusterNode(cluster %s, mac %q, role %q): %v", c.ID, mac, role, err)
	}
	return n
}

// mustImage creates an image record (for pin assertions) and fails the test
// on error.
func mustImage(t *testing.T, s *Store, name string) *core.Image {
	t.Helper()
	img, err := s.CreateImage(context.Background(), core.Image{Name: name})
	if err != nil {
		t.Fatalf("CreateImage(%q): %v", name, err)
	}
	return img
}

// --- cluster CRUD -----------------------------------------------------------

func TestCreateClusterGeneratesToken(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// A caller-supplied token is ignored (D3: server-side generation only).
	c, err := s.CreateCluster(ctx, core.Cluster{Name: "lab", Token: "not-my-token"})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	if c.ID == "" {
		t.Fatal("cluster ID is empty, want generated")
	}
	if c.Name != "lab" {
		t.Errorf("Name = %q, want %q", c.Name, "lab")
	}
	if c.ImageID != "" {
		t.Errorf("ImageID = %q, want empty", c.ImageID)
	}
	if c.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero, want set")
	}
	tok, err := hex.DecodeString(c.Token)
	if err != nil {
		t.Fatalf("token %q is not hex: %v", c.Token, err)
	}
	if len(tok) != 32 {
		t.Errorf("token decodes to %d bytes, want 32", len(tok))
	}
	if c.Token == "not-my-token" {
		t.Error("caller-supplied token was honored, want server-generated")
	}

	// Round-trips through GetClusterByID, including the plaintext token (D3).
	got, err := s.GetClusterByID(ctx, c.ID)
	if err != nil {
		t.Fatalf("GetClusterByID: %v", err)
	}
	if got.Token != c.Token {
		t.Errorf("Token = %q, want %q", got.Token, c.Token)
	}
	if got.ID != c.ID || got.Name != c.Name || got.ImageID != c.ImageID || !got.CreatedAt.Equal(c.CreatedAt) {
		t.Errorf("GetClusterByID = %+v, want %+v", *got, *c)
	}
}

func TestCreateClusterDuplicateName(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mustCreateCluster(t, s, "lab")
	_, err := s.CreateCluster(ctx, core.Cluster{Name: "lab"})
	if !errors.Is(err, core.ErrClusterNameTaken) {
		t.Fatalf("CreateCluster duplicate: err = %v, want ErrClusterNameTaken", err)
	}
}

func TestGetClusterByIDNotFound(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.GetClusterByID(context.Background(), "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows", err)
	}
}

func TestListClusters(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	empty, err := s.ListClusters(ctx)
	if err != nil {
		t.Fatalf("ListClusters: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("ListClusters on empty store = %d clusters, want 0", len(empty))
	}

	a := mustCreateCluster(t, s, "alpha")
	b := mustCreateCluster(t, s, "beta")
	list, err := s.ListClusters(ctx)
	if err != nil {
		t.Fatalf("ListClusters: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListClusters = %d clusters, want 2", len(list))
	}
	seen := map[string]bool{}
	for _, c := range list {
		seen[c.ID] = true
	}
	if !seen[a.ID] || !seen[b.ID] {
		t.Errorf("ListClusters missing cluster(s): got %v, want %s and %s", seen, a.ID, b.ID)
	}
	if a.Token == b.Token {
		t.Error("two clusters share the same join token, want distinct")
	}
}

func TestUpdateClusterPatch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img := mustImage(t, s, "k8s")
	c := mustCreateCluster(t, s, "alpha")

	// Empty patch is a no-op that still returns the row.
	got, err := s.UpdateCluster(ctx, c.ID, core.ClusterPatch{})
	if err != nil {
		t.Fatalf("UpdateCluster(empty): %v", err)
	}
	if got.Name != "alpha" || got.ImageID != "" {
		t.Errorf("after empty patch: %+v, want unchanged", *got)
	}

	// Rename + set image.
	name := "renamed"
	imageID := img.ID
	got, err = s.UpdateCluster(ctx, c.ID, core.ClusterPatch{Name: &name, ImageID: &imageID})
	if err != nil {
		t.Fatalf("UpdateCluster(rename+image): %v", err)
	}
	if got.Name != "renamed" || got.ImageID != img.ID {
		t.Errorf("after rename+image: Name = %q ImageID = %q, want %q / %q", got.Name, got.ImageID, "renamed", img.ID)
	}

	// RotateToken regenerates a fresh 32-byte hex token (D3).
	before := got.Token
	got, err = s.UpdateCluster(ctx, c.ID, core.ClusterPatch{RotateToken: true})
	if err != nil {
		t.Fatalf("UpdateCluster(rotate): %v", err)
	}
	if got.Token == before {
		t.Error("token unchanged after rotation")
	}
	tok, err := hex.DecodeString(got.Token)
	if err != nil || len(tok) != 32 {
		t.Errorf("rotated token %q: not 32-byte hex (%v)", got.Token, err)
	}

	// ImageID "" clears the reference (SQL NULL).
	empty := ""
	got, err = s.UpdateCluster(ctx, c.ID, core.ClusterPatch{ImageID: &empty})
	if err != nil {
		t.Fatalf("UpdateCluster(clear image): %v", err)
	}
	if got.ImageID != "" {
		t.Errorf("ImageID = %q after clear, want empty", got.ImageID)
	}

	// Renaming onto a taken name fails with ErrClusterNameTaken.
	other := mustCreateCluster(t, s, "beta")
	taken := "renamed"
	if _, err := s.UpdateCluster(ctx, other.ID, core.ClusterPatch{Name: &taken}); !errors.Is(err, core.ErrClusterNameTaken) {
		t.Fatalf("rename onto taken name: err = %v, want ErrClusterNameTaken", err)
	}

	// Unknown cluster.
	if _, err := s.UpdateCluster(ctx, "nope", core.ClusterPatch{RotateToken: true}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("UpdateCluster unknown: err = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.UpdateCluster(ctx, "nope", core.ClusterPatch{}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("UpdateCluster unknown (empty patch): err = %v, want sql.ErrNoRows", err)
	}
}

// --- membership -------------------------------------------------------------

func TestAssignClusterNode(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img := mustImage(t, s, "k8s")
	c, err := s.CreateCluster(ctx, core.Cluster{Name: "lab", ImageID: img.ID})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}

	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:02")

	// Stale k8s state from a previous life is cleared on assign.
	if err := s.MarkK8sState(ctx, "aa:bb:cc:dd:ee:01", "old-cp", true); err != nil {
		t.Fatalf("MarkK8sState: %v", err)
	}

	n := mustAssign(t, s, c, "aa:bb:cc:dd:ee:01", core.RoleControlPlane)
	if n.ClusterID != c.ID || n.ClusterRole != core.RoleControlPlane {
		t.Errorf("assigned node = %+v, want cluster %s role control-plane", *n, c.ID)
	}
	if n.PinnedImageID != img.ID {
		t.Errorf("PinnedImageID = %q, want cluster image %q (D5)", n.PinnedImageID, img.ID)
	}
	if n.K8sNode != "" || n.K8sReady {
		t.Errorf("stale k8s state survived assign: %q/%v", n.K8sNode, n.K8sReady)
	}

	// A second control-plane is rejected (D4).
	_, err = s.AssignClusterNode(ctx, c.ID, "aa:bb:cc:dd:ee:02", core.RoleControlPlane, "")
	if !errors.Is(err, core.ErrControlPlaneExists) {
		t.Fatalf("second CP: err = %v, want ErrControlPlaneExists", err)
	}

	// Workers are fine.
	w := mustAssign(t, s, c, "aa:bb:cc:dd:ee:02", core.RoleWorker)
	if w.ClusterID != c.ID || w.ClusterRole != core.RoleWorker {
		t.Errorf("worker node = %+v, want cluster %s role worker", *w, c.ID)
	}

	// Re-assigning the existing control-plane as control-plane refreshes
	// without tripping the single-CP rule.
	if _, err := s.AssignClusterNode(ctx, c.ID, "aa:bb:cc:dd:ee:01", core.RoleControlPlane, ""); err != nil {
		t.Fatalf("re-assign same CP: %v", err)
	}

	// Invalid role.
	if _, err := s.AssignClusterNode(ctx, c.ID, "aa:bb:cc:dd:ee:02", core.ClusterRole("boss"), ""); err == nil {
		t.Fatal("invalid role accepted, want error")
	}

	// Unknown cluster / node.
	if _, err := s.AssignClusterNode(ctx, "nope", "aa:bb:cc:dd:ee:02", core.RoleWorker, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assign to unknown cluster: err = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.AssignClusterNode(ctx, c.ID, "aa:bb:cc:dd:ee:99", core.RoleWorker, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assign unknown node: err = %v, want sql.ErrNoRows", err)
	}
}

func TestAssignClusterNodeWithoutImageKeepsPin(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	other := mustImage(t, s, "other")
	c := mustCreateCluster(t, s, "lab") // no image of its own

	n := mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	pin := other.ID
	if _, err := s.UpdateNode(ctx, n.ID, core.NodePatch{PinnedImageID: &pin}); err != nil {
		t.Fatalf("UpdateNode(pin): %v", err)
	}

	got := mustAssign(t, s, c, n.MAC, core.RoleWorker)
	if got.PinnedImageID != other.ID {
		t.Errorf("PinnedImageID = %q, want pre-existing pin kept (%q) when the cluster has no image", got.PinnedImageID, other.ID)
	}
}

func TestAssignClusterNodeMovesBetweenClusters(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := mustCreateCluster(t, s, "alpha")
	b := mustCreateCluster(t, s, "beta")

	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	mustAssign(t, s, a, "aa:bb:cc:dd:ee:01", core.RoleControlPlane)

	// Move the node from alpha (as CP) to beta (as worker).
	got := mustAssign(t, s, b, "aa:bb:cc:dd:ee:01", core.RoleWorker)
	if got.ClusterID != b.ID || got.ClusterRole != core.RoleWorker {
		t.Errorf("moved node = %+v, want cluster %s role worker", *got, b.ID)
	}

	// alpha lost its only member → provisioning; beta's CP has not
	// heartbeated yet → provisioning there too.
	la, err := s.ClusterLiveness(ctx, a.ID)
	if err != nil {
		t.Fatalf("ClusterLiveness(alpha): %v", err)
	}
	if la.NodeCount != 0 || la.CPOnline || la.Status != core.ClusterProvisioning {
		t.Errorf("alpha liveness = %+v, want 0 members / provisioning", la)
	}
	lb, err := s.ClusterLiveness(ctx, b.ID)
	if err != nil {
		t.Fatalf("ClusterLiveness(beta): %v", err)
	}
	if lb.NodeCount != 1 || lb.CPOnline || lb.Status != core.ClusterProvisioning {
		t.Errorf("beta liveness = %+v, want 1 member / CP offline / provisioning", lb)
	}
}

func TestUnassignClusterNode(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img := mustImage(t, s, "k8s")
	other := mustImage(t, s, "other")
	c, err := s.CreateCluster(ctx, core.Cluster{Name: "lab", ImageID: img.ID})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}

	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:02")

	// Member with the cluster image pinned: unassign clears cluster, k8s
	// state, and the matching pin.
	mustAssign(t, s, c, "aa:bb:cc:dd:ee:01", core.RoleControlPlane)
	if err := s.MarkK8sState(ctx, "aa:bb:cc:dd:ee:01", "node1", true); err != nil {
		t.Fatalf("MarkK8sState: %v", err)
	}
	if err := s.UnassignClusterNode(ctx, c.ID, "aa:bb:cc:dd:ee:01"); err != nil {
		t.Fatalf("UnassignClusterNode: %v", err)
	}
	n1, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n1.ClusterID != "" || n1.ClusterRole != "" || n1.K8sNode != "" || n1.K8sReady || n1.PinnedImageID != "" {
		t.Errorf("after unassign: %+v, want cluster/k8s/pin fields cleared", *n1)
	}

	// Member whose pin was re-pointed to a different image after assign:
	// unassign clears membership but keeps that pin.
	n2 := mustUpsert(t, s, "aa:bb:cc:dd:ee:02")
	mustAssign(t, s, c, n2.MAC, core.RoleWorker)
	manual := other.ID
	if _, err := s.UpdateNode(ctx, n2.ID, core.NodePatch{PinnedImageID: &manual}); err != nil {
		t.Fatalf("UpdateNode(pin): %v", err)
	}
	if err := s.UnassignClusterNode(ctx, c.ID, n2.MAC); err != nil {
		t.Fatalf("UnassignClusterNode: %v", err)
	}
	got2, err := s.GetNodeByMAC(ctx, n2.MAC)
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if got2.ClusterID != "" || got2.ClusterRole != "" {
		t.Errorf("after unassign: %+v, want membership cleared", *got2)
	}
	if got2.PinnedImageID != other.ID {
		t.Errorf("PinnedImageID = %q, want %q kept (pin no longer matches the cluster image)", got2.PinnedImageID, other.ID)
	}

	// Unknown cluster / non-member node.
	if err := s.UnassignClusterNode(ctx, "nope", "aa:bb:cc:dd:ee:01"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unassign unknown cluster: err = %v, want sql.ErrNoRows", err)
	}
	mustUpsert(t, s, "aa:bb:cc:dd:ee:03")
	if err := s.UnassignClusterNode(ctx, c.ID, "aa:bb:cc:dd:ee:03"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unassign non-member: err = %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteClusterUnassignsMembers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	img := mustImage(t, s, "k8s")
	other := mustImage(t, s, "other")
	c, err := s.CreateCluster(ctx, core.Cluster{Name: "lab", ImageID: img.ID})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	keep := mustCreateCluster(t, s, "keep")

	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:02")
	n1 := mustAssign(t, s, c, "aa:bb:cc:dd:ee:01", core.RoleControlPlane)
	mustAssign(t, s, c, "aa:bb:cc:dd:ee:02", core.RoleWorker)
	// ee:01's pin is re-pointed to a foreign image: it must survive the
	// delete; ee:02 keeps the cluster image pin and k8s state.
	foreign := other.ID
	if _, err := s.UpdateNode(ctx, n1.ID, core.NodePatch{PinnedImageID: &foreign}); err != nil {
		t.Fatalf("UpdateNode(pin): %v", err)
	}
	if err := s.MarkK8sState(ctx, "aa:bb:cc:dd:ee:02", "node2", true); err != nil {
		t.Fatalf("MarkK8sState: %v", err)
	}

	if err := s.DeleteCluster(ctx, c.ID); err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}
	if _, err := s.GetClusterByID(ctx, c.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetClusterByID after delete: err = %v, want sql.ErrNoRows", err)
	}

	got1, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if got1.ClusterID != "" || got1.ClusterRole != "" || got1.PinnedImageID != foreign {
		t.Errorf("member 1 after delete: %+v, want unassigned with foreign pin kept", *got1)
	}
	got2, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:02")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if got2.ClusterID != "" || got2.ClusterRole != "" || got2.K8sNode != "" || got2.K8sReady || got2.PinnedImageID != "" {
		t.Errorf("member 2 after delete: %+v, want fully unassigned with matching pin cleared", *got2)
	}

	// The untouched cluster survives.
	if _, err := s.GetClusterByID(ctx, keep.ID); err != nil {
		t.Fatalf("GetClusterByID(keep): %v", err)
	}

	// Unknown cluster.
	if err := s.DeleteCluster(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("DeleteCluster unknown: err = %v, want sql.ErrNoRows", err)
	}
}

func TestDeleteNodeDropsClusterMember(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	c := mustCreateCluster(t, s, "lab")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	n := mustAssign(t, s, c, "aa:bb:cc:dd:ee:01", core.RoleControlPlane)

	if err := s.DeleteNode(ctx, n.ID); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}

	// The membership dies with the node row; the cluster survives.
	l, err := s.ClusterLiveness(ctx, c.ID)
	if err != nil {
		t.Fatalf("ClusterLiveness: %v", err)
	}
	if l.NodeCount != 0 || l.CPOnline || l.Status != core.ClusterProvisioning {
		t.Errorf("liveness after member delete = %+v, want 0 members / provisioning", l)
	}
	if _, err := s.GetClusterByID(ctx, c.ID); err != nil {
		t.Fatalf("GetClusterByID: %v", err)
	}
}

func TestClusterMembers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	c := mustCreateCluster(t, s, "lab")

	empty, err := s.ClusterMembers(ctx, c.ID)
	if err != nil {
		t.Fatalf("ClusterMembers: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("ClusterMembers on empty cluster = %d, want 0", len(empty))
	}

	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:02")
	mustAssign(t, s, c, "aa:bb:cc:dd:ee:01", core.RoleControlPlane)
	mustAssign(t, s, c, "aa:bb:cc:dd:ee:02", core.RoleWorker)

	members, err := s.ClusterMembers(ctx, c.ID)
	if err != nil {
		t.Fatalf("ClusterMembers: %v", err)
	}
	if len(members) != 2 {
		t.Fatalf("ClusterMembers = %d members, want 2", len(members))
	}
	byMAC := map[string]core.ClusterRole{}
	for _, m := range members {
		byMAC[m.Node.MAC] = m.Role
	}
	if byMAC["aa:bb:cc:dd:ee:01"] != core.RoleControlPlane || byMAC["aa:bb:cc:dd:ee:02"] != core.RoleWorker {
		t.Errorf("member roles = %v, want ee:01 control-plane / ee:02 worker", byMAC)
	}

	// Unknown cluster.
	if _, err := s.ClusterMembers(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ClusterMembers unknown: err = %v, want sql.ErrNoRows", err)
	}
}

// --- liveness, kubeconfig, k8s state ----------------------------------------

func TestClusterLiveness(t *testing.T) {
	t.Run("empty cluster is provisioning", func(t *testing.T) {
		s := newTestStore(t)
		ctx := context.Background()
		c := mustCreateCluster(t, s, "lab-empty")
		l, err := s.ClusterLiveness(ctx, c.ID)
		if err != nil {
			t.Fatalf("ClusterLiveness: %v", err)
		}
		if l.NodeCount != 0 || l.CPOnline || l.WorkerReady != 0 || l.Status != core.ClusterProvisioning {
			t.Errorf("liveness = %+v, want 0 members / provisioning", l)
		}
	})

	type workerState struct {
		online bool
		ready  bool
	}
	tests := []struct {
		name            string
		cpOnline        bool
		cpReady         bool
		withKubeconfig  bool
		workers         []workerState
		wantStatus      core.ClusterStatus
		wantCPOnline    bool
		wantWorkerReady int
	}{
		{
			name: "CP OS online without k8s readiness", cpOnline: true,
			wantStatus: core.ClusterProvisioning,
		},
		{
			name: "CP k8s ready without kubeconfig", cpOnline: true, cpReady: true,
			wantStatus: core.ClusterProvisioning,
		},
		{
			name: "CP not ready with kubeconfig", cpOnline: true, withKubeconfig: true,
			wantStatus: core.ClusterProvisioning,
		},
		{
			name: "CP ready with no workers", cpOnline: true, cpReady: true, withKubeconfig: true,
			wantStatus: core.ClusterReady, wantCPOnline: true,
		},
		{
			name: "CP ready but worker is joining", cpOnline: true, cpReady: true, withKubeconfig: true,
			workers:    []workerState{{online: true, ready: false}},
			wantStatus: core.ClusterForming, wantCPOnline: true,
		},
		{
			name: "CP and all workers ready", cpOnline: true, cpReady: true, withKubeconfig: true,
			workers:    []workerState{{online: true, ready: true}, {online: true, ready: true}},
			wantStatus: core.ClusterReady, wantCPOnline: true, wantWorkerReady: 2,
		},
		{
			name: "CP offline remains provisioning with ready worker", cpOnline: false,
			workers:    []workerState{{online: true, ready: true}},
			wantStatus: core.ClusterProvisioning, wantWorkerReady: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := context.Background()
			c := mustCreateCluster(t, s, "lab-liveness")
			const cpMAC = "aa:bb:cc:dd:ee:01"
			mustUpsert(t, s, cpMAC)
			mustAssign(t, s, c, cpMAC, core.RoleControlPlane)
			if tt.cpOnline {
				if _, err := s.MarkHeartbeat(ctx, cpMAC, "10.0.0.1"); err != nil {
					t.Fatalf("MarkHeartbeat(CP): %v", err)
				}
				if err := s.MarkK8sState(ctx, cpMAC, "cp-node", tt.cpReady); err != nil {
					t.Fatalf("MarkK8sState(CP): %v", err)
				}
			}
			if tt.withKubeconfig {
				if err := s.SaveClusterKubeconfig(ctx, c.ID, []byte("apiVersion: v1\n")); err != nil {
					t.Fatalf("SaveClusterKubeconfig: %v", err)
				}
			}
			for i, worker := range tt.workers {
				mac := fmt.Sprintf("aa:bb:cc:dd:ee:%02x", i+2)
				mustUpsert(t, s, mac)
				mustAssign(t, s, c, mac, core.RoleWorker)
				if worker.online {
					if _, err := s.MarkHeartbeat(ctx, mac, "10.0.0.9"); err != nil {
						t.Fatalf("MarkHeartbeat(worker): %v", err)
					}
					if err := s.MarkK8sState(ctx, mac, fmt.Sprintf("worker-%d", i), worker.ready); err != nil {
						t.Fatalf("MarkK8sState(worker): %v", err)
					}
				}
			}
			l, err := s.ClusterLiveness(ctx, c.ID)
			if err != nil {
				t.Fatalf("ClusterLiveness: %v", err)
			}
			if l.NodeCount != 1+len(tt.workers) || l.CPOnline != tt.wantCPOnline ||
				l.WorkerReady != tt.wantWorkerReady || l.Status != tt.wantStatus {
				t.Errorf("liveness = %+v, want nodes=%d cpOnline=%v workerReady=%d status=%s",
					l, 1+len(tt.workers), tt.wantCPOnline, tt.wantWorkerReady, tt.wantStatus)
			}
		})
	}
}

func TestClusterKubeconfig(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	c := mustCreateCluster(t, s, "lab")

	// Nothing uploaded yet.
	kc, err := s.GetClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("GetClusterKubeconfig: %v", err)
	}
	if kc != nil {
		t.Errorf("kubeconfig = %q, want nil before upload", kc)
	}

	// Round-trip + overwrite.
	if err := s.SaveClusterKubeconfig(ctx, c.ID, []byte("apiVersion: v1\n")); err != nil {
		t.Fatalf("SaveClusterKubeconfig: %v", err)
	}
	kc, err = s.GetClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("GetClusterKubeconfig: %v", err)
	}
	if string(kc) != "apiVersion: v1\n" {
		t.Errorf("kubeconfig = %q, want the uploaded blob", kc)
	}
	if err := s.SaveClusterKubeconfig(ctx, c.ID, []byte("second")); err != nil {
		t.Fatalf("SaveClusterKubeconfig(overwrite): %v", err)
	}
	kc, err = s.GetClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("GetClusterKubeconfig: %v", err)
	}
	if string(kc) != "second" {
		t.Errorf("kubeconfig = %q, want %q after overwrite", kc, "second")
	}

	// Empty and whitespace-only blobs are rejected without clobbering.
	for _, empty := range [][]byte{nil, {}, []byte("   \n\t")} {
		if err := s.SaveClusterKubeconfig(ctx, c.ID, empty); err == nil {
			t.Fatalf("empty kubeconfig %q accepted, want error", empty)
		}
	}
	kc, err = s.GetClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("GetClusterKubeconfig: %v", err)
	}
	if string(kc) != "second" {
		t.Errorf("kubeconfig = %q after rejected empty upload, want %q unchanged", kc, "second")
	}

	// Oversized blob is rejected (D7 bound) without clobbering the stored
	// one; exactly-at-the-limit is accepted.
	big := make([]byte, maxKubeconfigBytes+1)
	for i := range big {
		big[i] = 'x'
	}
	if err := s.SaveClusterKubeconfig(ctx, c.ID, big); err == nil {
		t.Fatal("oversized kubeconfig accepted, want error")
	}
	kc, err = s.GetClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("GetClusterKubeconfig: %v", err)
	}
	if string(kc) != "second" {
		t.Errorf("kubeconfig = %q after rejected upload, want %q unchanged", kc, "second")
	}
	atLimit := bytes.Repeat([]byte("x"), maxKubeconfigBytes)
	if err := s.SaveClusterKubeconfig(ctx, c.ID, atLimit); err != nil {
		t.Fatalf("kubeconfig at limit rejected: %v", err)
	}

	// Unknown cluster.
	if err := s.SaveClusterKubeconfig(ctx, "nope", []byte("x")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("SaveClusterKubeconfig unknown: err = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.GetClusterKubeconfig(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetClusterKubeconfig unknown: err = %v, want sql.ErrNoRows", err)
	}
}

func TestHasClusterKubeconfig(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	c := mustCreateCluster(t, s, "lab")

	// Nothing uploaded yet.
	has, err := s.HasClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("HasClusterKubeconfig: %v", err)
	}
	if has {
		t.Error("HasClusterKubeconfig = true before upload, want false")
	}

	if err := s.SaveClusterKubeconfig(ctx, c.ID, []byte("apiVersion: v1\n")); err != nil {
		t.Fatalf("SaveClusterKubeconfig: %v", err)
	}
	has, err = s.HasClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("HasClusterKubeconfig: %v", err)
	}
	if !has {
		t.Error("HasClusterKubeconfig = false after upload, want true")
	}

	// A legacy 0-byte blob in SQLite still counts as unset (matches the DTO's
	// len > 0 semantics, even though SaveClusterKubeconfig now rejects empty writes).
	if _, err := s.db.ExecContext(ctx, `UPDATE clusters SET kubeconfig = ? WHERE id = ?`, []byte(""), c.ID); err != nil {
		t.Fatalf("seed empty kubeconfig: %v", err)
	}
	has, err = s.HasClusterKubeconfig(ctx, c.ID)
	if err != nil {
		t.Fatalf("HasClusterKubeconfig(empty): %v", err)
	}
	if has {
		t.Error("HasClusterKubeconfig = true for empty blob, want false")
	}

	// Unknown cluster matches GetClusterKubeconfig's contract.
	if _, err := s.HasClusterKubeconfig(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("HasClusterKubeconfig unknown: err = %v, want sql.ErrNoRows", err)
	}
}

func TestClusterKubeconfigFlags(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := mustCreateCluster(t, s, "lab-a")
	b := mustCreateCluster(t, s, "lab-b")
	c := mustCreateCluster(t, s, "lab-c")
	if err := s.SaveClusterKubeconfig(ctx, b.ID, []byte("apiVersion: v1\n")); err != nil {
		t.Fatalf("SaveClusterKubeconfig: %v", err)
	}

	flags, err := s.ClusterKubeconfigFlags(ctx)
	if err != nil {
		t.Fatalf("ClusterKubeconfigFlags: %v", err)
	}
	if len(flags) != 3 {
		t.Fatalf("flags = %d entries, want 3 (every cluster present)", len(flags))
	}
	for id, want := range map[string]bool{a.ID: false, b.ID: true, c.ID: false} {
		if flags[id] != want {
			t.Errorf("flags[%s] = %v, want %v", id, flags[id], want)
		}
	}
}

func TestAllClusterLiveness(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Three clusters: ready (CP + all workers online), forming (one worker
	// offline), and memberless — plus an unrelated node outside any cluster.
	ready := mustCreateCluster(t, s, "lab-ready")
	forming := mustCreateCluster(t, s, "lab-forming")
	empty := mustCreateCluster(t, s, "lab-empty")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:11")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:12")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:21")
	w22 := mustUpsert(t, s, "aa:bb:cc:dd:ee:22")
	mustUpsert(t, s, "aa:bb:cc:dd:ee:99") // unassigned — must not affect any cluster
	mustAssign(t, s, ready, "aa:bb:cc:dd:ee:11", core.RoleControlPlane)
	mustAssign(t, s, ready, "aa:bb:cc:dd:ee:12", core.RoleWorker)
	mustAssign(t, s, forming, "aa:bb:cc:dd:ee:21", core.RoleControlPlane)
	mustAssign(t, s, forming, "aa:bb:cc:dd:ee:22", core.RoleWorker)
	for _, mac := range []string{"aa:bb:cc:dd:ee:11", "aa:bb:cc:dd:ee:12",
		"aa:bb:cc:dd:ee:21", "aa:bb:cc:dd:ee:22"} {
		if _, err := s.MarkHeartbeat(ctx, mac, "10.0.0.9"); err != nil {
			t.Fatalf("MarkHeartbeat(%s): %v", mac, err)
		}
		if err := s.MarkK8sState(ctx, mac, "node-"+mac, true); err != nil {
			t.Fatalf("MarkK8sState(%s): %v", mac, err)
		}
	}
	for _, c := range []*core.Cluster{ready, forming} {
		if err := s.SaveClusterKubeconfig(ctx, c.ID, []byte("apiVersion: v1\n")); err != nil {
			t.Fatalf("SaveClusterKubeconfig(%s): %v", c.ID, err)
		}
	}
	// One worker of the forming cluster drops offline.
	offline := core.StatusOffline
	if _, err := s.UpdateNode(ctx, w22.ID, core.NodePatch{Status: &offline}); err != nil {
		t.Fatalf("UpdateNode(offline): %v", err)
	}

	all, err := s.AllClusterLiveness(ctx)
	if err != nil {
		t.Fatalf("AllClusterLiveness: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("AllClusterLiveness = %d entries, want 3 (every cluster present)", len(all))
	}
	if got := all[ready.ID]; !got.CPOnline || got.WorkerReady != 1 || got.Status != core.ClusterReady {
		t.Errorf("AllClusterLiveness[ready] = %+v, want CP and worker k8s ready", got)
	}
	if got := all[forming.ID]; got.CPOnline == false || got.WorkerReady != 0 || got.Status != core.ClusterForming {
		t.Errorf("AllClusterLiveness[forming] = %+v, want CP ready and no ready workers", got)
	}

	// The batched map must agree with the per-cluster queries exactly.
	for _, c := range []*core.Cluster{ready, forming} {
		want, err := s.ClusterLiveness(ctx, c.ID)
		if err != nil {
			t.Fatalf("ClusterLiveness(%s): %v", c.ID, err)
		}
		got := all[c.ID]
		if got != want {
			t.Errorf("AllClusterLiveness[%s] = %+v, want %+v", c.ID, got, want)
		}
	}

	// Memberless cluster: zero-member provisioning summary, present in the map.
	got := all[empty.ID]
	if got.NodeCount != 0 || got.CPOnline || got.WorkerReady != 0 || got.Status != core.ClusterProvisioning {
		t.Errorf("AllClusterLiveness[memberless] = %+v, want zero-member provisioning", got)
	}
}

func TestMarkK8sState(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")

	// A freshly discovered node reports no k8s state.
	n, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.K8sNode != "" || n.K8sReady {
		t.Errorf("fresh node k8s state = %q/%v, want empty/false", n.K8sNode, n.K8sReady)
	}

	if err := s.MarkK8sState(ctx, "aa:bb:cc:dd:ee:01", "farm-cp-1", true); err != nil {
		t.Fatalf("MarkK8sState: %v", err)
	}
	n, err = s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.K8sNode != "farm-cp-1" || !n.K8sReady {
		t.Errorf("k8s state = %q/%v, want farm-cp-1/true", n.K8sNode, n.K8sReady)
	}

	// Clearing (empty k8s node, ready false).
	if err := s.MarkK8sState(ctx, "aa:bb:cc:dd:ee:01", "", false); err != nil {
		t.Fatalf("MarkK8sState(clear): %v", err)
	}
	n, err = s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.K8sNode != "" || n.K8sReady {
		t.Errorf("k8s state = %q/%v after clear, want empty/false", n.K8sNode, n.K8sReady)
	}

	// Unknown MAC.
	if err := s.MarkK8sState(ctx, "aa:bb:cc:dd:ee:99", "x", true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("MarkK8sState unknown: err = %v, want sql.ErrNoRows", err)
	}
}
