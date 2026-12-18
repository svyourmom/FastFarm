package api

// cluster_test.go — clustering Slice A (Track B) handler tests: the UI
// cluster CRUD + assignment routes, the node-facing cluster-config fetch, the
// kubeconfig upload/download flow (D7), and the additive ReadyRequest
// k8s-state wiring. Integration tests run against the real migrated store,
// per the helpers_test.go convention.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// seedNode registers a node row through the real store (the checkin path is
// exercised elsewhere; clustering tests only need the row).
func seedNode(t *testing.T, st core.Store, mac string) *core.Node {
	t.Helper()
	n, err := st.UpsertDiscoveredNode(context.Background(), mac, "", "x86_64")
	if err != nil {
		t.Fatalf("upsert node %s: %v", mac, err)
	}
	return n
}

// markOnline flips a node online at the store level (the API ready gate
// requires a legal lifecycle transition; tests set up liveness directly).
func markOnline(t *testing.T, st core.Store, mac, ip string) {
	t.Helper()
	if _, err := st.MarkHeartbeat(context.Background(), mac, ip); err != nil {
		t.Fatalf("mark online %s: %v", mac, err)
	}
}

// setupCluster creates a #k8s image + cluster and returns their ids.
func setupCluster(t *testing.T, st core.Store, name string) (imageID, clusterID string) {
	t.Helper()
	img := createReadyImage(t, st, "k8s", []core.ImageTag{{Tag: "#k8s", Required: true}})
	cluster, err := st.CreateCluster(context.Background(), core.Cluster{Name: name, ImageID: img.ID})
	if err != nil {
		t.Fatalf("CreateCluster %q: %v", name, err)
	}
	return img.ID, cluster.ID
}

func TestClusterCRUD(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	img := createReadyImage(t, st, "k8s", []core.ImageTag{{Tag: "#k8s", Required: true}})

	// Create → 201 with computed status, image name, and token prefix; the
	// full token never appears on the wire (D3).
	w := request(t, ts, http.MethodPost, "/api/v1/clusters", core.CreateClusterRequest{Name: "lab", ImageID: img.ID})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	dto := decode[core.ClusterDTO](t, w)
	if dto.Name != "lab" || dto.ImageID != img.ID || dto.ImageName != "k8s" {
		t.Errorf("dto = %+v", dto)
	}
	if dto.Status != core.ClusterProvisioning {
		t.Errorf("status = %q, want provisioning", dto.Status)
	}
	if dto.NodeCount != 0 || dto.CPOnline || dto.WorkerReady != 0 || dto.HasKubeconfig {
		t.Errorf("empty-cluster dto = %+v", dto)
	}
	if len(dto.TokenPrefix) != 4 {
		t.Errorf("token_prefix = %q, want 4 chars", dto.TokenPrefix)
	}
	if strings.Contains(w.Body.String(), `"token"`) {
		t.Error("full token leaked on the wire")
	}
	stored, err := st.GetClusterByID(context.Background(), dto.ID)
	if err != nil {
		t.Fatalf("get stored cluster: %v", err)
	}
	if len(stored.Token) != 64 {
		t.Errorf("stored token length = %d, want 64 hex chars", len(stored.Token))
	}
	if dto.TokenPrefix != stored.Token[len(stored.Token)-4:] {
		t.Errorf("token_prefix = %q, want last 4 of stored token", dto.TokenPrefix)
	}

	// Validation: duplicate name → 409; empty name → 400; unknown image → 400.
	w = request(t, ts, http.MethodPost, "/api/v1/clusters", core.CreateClusterRequest{Name: "lab"})
	if w.Code != http.StatusConflict {
		t.Errorf("duplicate name: %d, want 409", w.Code)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters", core.CreateClusterRequest{Name: "  "})
	if w.Code != http.StatusBadRequest {
		t.Errorf("empty name: %d, want 400", w.Code)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters", core.CreateClusterRequest{Name: "lab2", ImageID: "nope"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("unknown image: %d, want 400", w.Code)
	}

	// List + get.
	w = request(t, ts, http.MethodGet, "/api/v1/clusters", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	list := decode[core.ClusterListResponse](t, w)
	if len(list.Clusters) != 1 || list.Clusters[0].ID != dto.ID {
		t.Errorf("list = %+v", list.Clusters)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+dto.ID, nil)
	if w.Code != http.StatusOK {
		t.Errorf("get: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/missing", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: %d, want 404", w.Code)
	}

	// Patch: rename (other fields unchanged), then rotate the token.
	taken, err := st.CreateCluster(context.Background(), core.Cluster{Name: "taken"})
	if err != nil {
		t.Fatalf("CreateCluster taken: %v", err)
	}
	newName := "lab-renamed"
	w = request(t, ts, http.MethodPatch, "/api/v1/clusters/"+dto.ID, core.UpdateClusterRequest{Name: &newName})
	if w.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	renamed := decode[core.ClusterDTO](t, w)
	if renamed.Name != newName || renamed.ImageID != img.ID {
		t.Errorf("renamed dto = %+v", renamed)
	}
	if w := request(t, ts, http.MethodPatch, "/api/v1/clusters/"+dto.ID, core.UpdateClusterRequest{Name: ptr(taken.Name)}); w.Code != http.StatusConflict {
		t.Errorf("rename onto taken name: %d, want 409", w.Code)
	}
	rotate := true
	w = request(t, ts, http.MethodPatch, "/api/v1/clusters/"+dto.ID, core.UpdateClusterRequest{RotateToken: &rotate})
	if w.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", w.Code, w.Body.String())
	}
	rotated := decode[core.ClusterDTO](t, w)
	after, err := st.GetClusterByID(context.Background(), dto.ID)
	if err != nil {
		t.Fatalf("get cluster after rotate: %v", err)
	}
	if after.Token == stored.Token {
		t.Error("rotate_token did not regenerate the token")
	}
	if rotated.TokenPrefix != after.Token[len(after.Token)-4:] {
		t.Errorf("token_prefix = %q after rotation, want last 4 of new token", rotated.TokenPrefix)
	}
	if rotated.Name != newName {
		t.Errorf("name = %q after rotation, want %q", rotated.Name, newName)
	}

	// Delete → 204, then 404.
	w = request(t, ts, http.MethodDelete, "/api/v1/clusters/"+dto.ID, nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+dto.ID, nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("get after delete: %d, want 404", w.Code)
	}
}

func TestClusterNodeAssignment(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	imgID, clusterID := setupCluster(t, st, "lab")
	seedNode(t, st, "aa:bb:cc:00:00:01") // control-plane
	seedNode(t, st, "aa:bb:cc:00:00:02") // worker
	seedNode(t, st, "aa:bb:cc:00:00:03") // second control-plane candidate

	// Assign the control-plane → 200 + membership DTO; the node is pinned to
	// the cluster image (D5).
	w := request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:01", Role: core.RoleControlPlane})
	if w.Code != http.StatusOK {
		t.Fatalf("assign cp: %d %s", w.Code, w.Body.String())
	}
	member := decode[core.ClusterNodeDTO](t, w)
	if member.MAC != "aa:bb:cc:00:00:01" || member.Role != core.RoleControlPlane {
		t.Errorf("member = %+v", member)
	}
	if member.Node == nil || member.Node.ClusterID != clusterID || member.Node.ClusterRole != core.RoleControlPlane {
		t.Errorf("member node = %+v", member.Node)
	}
	cp, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:00:00:01")
	if err != nil {
		t.Fatalf("get cp: %v", err)
	}
	if cp.PinnedImageID != imgID {
		t.Errorf("cp pin = %q, want cluster image %q", cp.PinnedImageID, imgID)
	}

	// A second control-plane → 409 (D4 single-CP constraint).
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:03", Role: core.RoleControlPlane})
	if w.Code != http.StatusConflict {
		t.Errorf("second cp: %d, want 409", w.Code)
	}

	// Assign the worker → 200, pinned as well.
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:02", Role: core.RoleWorker})
	if w.Code != http.StatusOK {
		t.Fatalf("assign worker: %d %s", w.Code, w.Body.String())
	}

	// Validation: bad role → 400, bad MAC → 400, unknown cluster/node → 404.
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:02", Role: "master"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad role: %d, want 400", w.Code)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "not-a-mac", Role: core.RoleWorker})
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad mac: %d, want 400", w.Code)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/missing/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:02", Role: core.RoleWorker})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:ff", Role: core.RoleWorker})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown node: %d, want 404", w.Code)
	}

	// List members.
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/nodes", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list members: %d %s", w.Code, w.Body.String())
	}
	list := decode[core.ClusterNodesResponse](t, w)
	if len(list.Nodes) != 2 {
		t.Fatalf("members = %+v, want 2", list.Nodes)
	}
	roles := map[string]core.ClusterRole{}
	for _, m := range list.Nodes {
		roles[m.MAC] = m.Role
	}
	if roles["aa:bb:cc:00:00:01"] != core.RoleControlPlane || roles["aa:bb:cc:00:00:02"] != core.RoleWorker {
		t.Errorf("roles = %v", roles)
	}

	// Unassign the worker → 204; pin and membership cleared; repeat → 404.
	w = request(t, ts, http.MethodDelete, "/api/v1/clusters/"+clusterID+"/nodes/aa:bb:cc:00:00:02", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("unassign: %d %s", w.Code, w.Body.String())
	}
	worker, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:00:00:02")
	if err != nil {
		t.Fatalf("get worker: %v", err)
	}
	if worker.ClusterID != "" || worker.ClusterRole != "" || worker.PinnedImageID != "" {
		t.Errorf("worker after unassign = %+v, want cleared membership and pin", worker)
	}
	w = request(t, ts, http.MethodDelete, "/api/v1/clusters/"+clusterID+"/nodes/aa:bb:cc:00:00:02", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unassign non-member: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodDelete, "/api/v1/clusters/missing/nodes/aa:bb:cc:00:00:01", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unassign in unknown cluster: %d, want 404", w.Code)
	}
}

func TestClusterConfigEndpoint(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "lab")
	seedNode(t, st, "aa:bb:cc:00:00:01") // control-plane
	seedNode(t, st, "aa:bb:cc:00:00:02") // worker
	seedNode(t, st, "aa:bb:cc:00:00:04") // never assigned
	stored, err := st.GetClusterByID(context.Background(), clusterID)
	if err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	for mac, role := range map[string]core.ClusterRole{
		"aa:bb:cc:00:00:01": core.RoleControlPlane,
		"aa:bb:cc:00:00:02": core.RoleWorker,
	} {
		w := request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
			core.ClusterNodeRequest{MAC: mac, Role: role})
		if w.Code != http.StatusOK {
			t.Fatalf("assign %s: %d %s", mac, w.Code, w.Body.String())
		}
	}

	// Unknown MAC → 404; unassigned node → 404.
	w := request(t, ts, http.MethodGet, "/api/v1/nodes/aa:bb:cc:00:00:ff/cluster-config", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown mac: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/aa:bb:cc:00:00:04/cluster-config", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unassigned node: %d, want 404", w.Code)
	}

	// Worker fetch before the CP heartbeats: full token (D3 — node-facing is
	// the only place it is served), no cp_endpoint yet (D2).
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/aa:bb:cc:00:00:02/cluster-config", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("worker config: %d %s", w.Code, w.Body.String())
	}
	cfg := decode[core.ClusterAssignmentDTO](t, w)
	if cfg.ID != clusterID || cfg.Name != "lab" || cfg.Role != core.RoleWorker {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.Token != stored.Token || len(cfg.Token) != 64 {
		t.Errorf("token = %q, want the stored 64-char token", cfg.Token)
	}
	if cfg.CPEndpoint != "" {
		t.Errorf("cp_endpoint = %q, want empty until the CP is online", cfg.CPEndpoint)
	}

	// CP heartbeats with a live IP → the endpoint appears for everyone.
	markOnline(t, st, "aa:bb:cc:00:00:01", "10.0.0.5")
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/aa:bb:cc:00:00:02/cluster-config", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("worker config after cp online: %d %s", w.Code, w.Body.String())
	}
	cfg = decode[core.ClusterAssignmentDTO](t, w)
	if cfg.CPEndpoint != "https://10.0.0.5:6443" {
		t.Errorf("cp_endpoint = %q, want https://10.0.0.5:6443", cfg.CPEndpoint)
	}
	// The CP fetches its own config: same payload, control-plane role.
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/aa:bb:cc:00:00:01/cluster-config", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cp config: %d %s", w.Code, w.Body.String())
	}
	cfg = decode[core.ClusterAssignmentDTO](t, w)
	if cfg.Role != core.RoleControlPlane || cfg.CPEndpoint != "https://10.0.0.5:6443" {
		t.Errorf("cp cfg = %+v", cfg)
	}
}

func TestKubeconfigFlow(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "lab")
	seedNode(t, st, "aa:bb:cc:00:00:01") // control-plane
	seedNode(t, st, "aa:bb:cc:00:00:02") // worker
	for mac, role := range map[string]core.ClusterRole{
		"aa:bb:cc:00:00:01": core.RoleControlPlane,
		"aa:bb:cc:00:00:02": core.RoleWorker,
	} {
		w := request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
			core.ClusterNodeRequest{MAC: mac, Role: role})
		if w.Code != http.StatusOK {
			t.Fatalf("assign %s: %d %s", mac, w.Code, w.Body.String())
		}
	}
	uploadURL := "/api/v1/clusters/" + clusterID + "/kubeconfig?mac="

	// 409 until uploaded (D7).
	w := request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/kubeconfig", nil)
	if w.Code != http.StatusConflict {
		t.Errorf("get before upload: %d, want 409", w.Code)
	}

	// Caller verification: missing mac → 400; worker → 403; unknown node →
	// 404; unknown cluster → 404.
	w = requestRaw(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/kubeconfig", "apiVersion: v1\n")
	if w.Code != http.StatusBadRequest {
		t.Errorf("no mac: %d, want 400", w.Code)
	}
	w = requestRaw(t, ts, http.MethodPost, uploadURL+"aa:bb:cc:00:00:02", "apiVersion: v1\n")
	if w.Code != http.StatusForbidden {
		t.Errorf("worker upload: %d, want 403", w.Code)
	}
	w = requestRaw(t, ts, http.MethodPost, uploadURL+"aa:bb:cc:00:00:ff", "apiVersion: v1\n")
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown node upload: %d, want 404", w.Code)
	}
	w = requestRaw(t, ts, http.MethodPost, "/api/v1/clusters/missing/kubeconfig?mac=aa:bb:cc:00:00:01", "apiVersion: v1\n")
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown cluster upload: %d, want 404", w.Code)
	}

	// The CP uploads → 204; download works and the DTO flips has_kubeconfig.
	const blob = "apiVersion: v1\nclusters:\n- cluster:\n    server: https://10.0.0.5:6443\n"
	w = requestRaw(t, ts, http.MethodPost, uploadURL+"aa:bb:cc:00:00:01", blob)
	if w.Code != http.StatusNoContent {
		t.Fatalf("cp upload: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/kubeconfig", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("download: %d %s", w.Code, w.Body.String())
	}
	if w.Body.String() != blob {
		t.Errorf("body = %q, want %q", w.Body.String(), blob)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("Content-Disposition = %q, want attachment", cd)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID, nil)
	if dto := decode[core.ClusterDTO](t, w); !dto.HasKubeconfig {
		t.Errorf("has_kubeconfig = false after upload")
	}

	// Oversized upload → 400 (bounded blob, D7).
	w = requestRaw(t, ts, http.MethodPost, uploadURL+"aa:bb:cc:00:00:01",
		strings.Repeat("x", maxKubeconfigBytes+1))
	if w.Code != http.StatusBadRequest {
		t.Errorf("oversized upload: %d, want 400", w.Code)
	}
	// The rejected upload did not clobber the stored blob.
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/kubeconfig", nil)
	if w.Body.String() != blob {
		t.Errorf("blob clobbered by rejected upload: %q", w.Body.String())
	}
}

func TestReadyReportsK8sState(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "lab")
	seedNode(t, st, "aa:bb:cc:00:00:02")
	w := request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes",
		core.ClusterNodeRequest{MAC: "aa:bb:cc:00:00:02", Role: core.RoleWorker})
	if w.Code != http.StatusOK {
		t.Fatalf("assign: %d %s", w.Code, w.Body.String())
	}
	// The ready lifecycle gate rejects discovering→online; bring the node up
	// first (as a real boot would: booting → online).
	markOnline(t, st, "aa:bb:cc:00:00:02", "10.0.0.7")

	// Ready with k8s fields → the raw node reply and the NodeDTO both carry
	// them, alongside the membership fields (additive contract).
	w = request(t, ts, http.MethodPost, "/api/v1/nodes/aa:bb:cc:00:00:02/ready", core.ReadyRequest{
		IP: "10.0.0.7", K8sNode: "worker-1", K8sReady: true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("ready: %d %s", w.Code, w.Body.String())
	}
	node := decode[core.Node](t, w)
	if node.K8sNode != "worker-1" || !node.K8sReady {
		t.Errorf("ready reply node = %+v, want k8s state", node)
	}
	if node.ClusterID != clusterID || node.ClusterRole != core.RoleWorker {
		t.Errorf("ready reply membership = %+v", node)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/"+node.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get node: %d %s", w.Code, w.Body.String())
	}
	dto := decode[core.NodeDTO](t, w)
	if dto.ClusterID != clusterID || dto.ClusterRole != core.RoleWorker ||
		dto.K8sNode != "worker-1" || !dto.K8sReady {
		t.Errorf("node dto = %+v, want cluster + k8s fields", dto)
	}

	// Old agents omit both fields: the heartbeat still succeeds and the
	// stored k8s state is preserved (not cleared by absence).
	w = request(t, ts, http.MethodPost, "/api/v1/nodes/aa:bb:cc:00:00:02/ready", core.ReadyRequest{IP: "10.0.0.7"})
	if w.Code != http.StatusOK {
		t.Fatalf("old-agent ready: %d %s", w.Code, w.Body.String())
	}
	node = decode[core.Node](t, w)
	if node.K8sNode != "worker-1" || !node.K8sReady {
		t.Errorf("k8s state cleared by an old agent: %+v", node)
	}
}

func TestClusterStatusComputed(t *testing.T) {
	// D6: provisioning (no members or CP offline) → ready (CP online and all
	// workers online, vacuously true with none) → forming otherwise. Each
	// case gets a fresh store so liveness never leaks between subtests.
	cases := []struct {
		name  string
		setup func(t *testing.T, st core.Store, clusterID string)
		want  core.ClusterStatus
	}{
		{"empty cluster", func(*testing.T, core.Store, string) {}, core.ClusterProvisioning},
		{"cp offline", func(t *testing.T, st core.Store, id string) {
			seedNode(t, st, "aa:bb:cc:00:00:01")
			assignNode(t, st, id, "aa:bb:cc:00:00:01", core.RoleControlPlane)
		}, core.ClusterProvisioning},
		{"cp online, no workers", func(t *testing.T, st core.Store, id string) {
			seedNode(t, st, "aa:bb:cc:00:00:01")
			assignNode(t, st, id, "aa:bb:cc:00:00:01", core.RoleControlPlane)
			markOnline(t, st, "aa:bb:cc:00:00:01", "10.0.0.5")
		}, core.ClusterReady},
		{"worker offline", func(t *testing.T, st core.Store, id string) {
			seedNode(t, st, "aa:bb:cc:00:00:01")
			seedNode(t, st, "aa:bb:cc:00:00:02")
			assignNode(t, st, id, "aa:bb:cc:00:00:01", core.RoleControlPlane)
			assignNode(t, st, id, "aa:bb:cc:00:00:02", core.RoleWorker)
			markOnline(t, st, "aa:bb:cc:00:00:01", "10.0.0.5")
		}, core.ClusterForming},
		{"all online", func(t *testing.T, st core.Store, id string) {
			seedNode(t, st, "aa:bb:cc:00:00:01")
			seedNode(t, st, "aa:bb:cc:00:00:02")
			assignNode(t, st, id, "aa:bb:cc:00:00:01", core.RoleControlPlane)
			assignNode(t, st, id, "aa:bb:cc:00:00:02", core.RoleWorker)
			markOnline(t, st, "aa:bb:cc:00:00:01", "10.0.0.5")
			markOnline(t, st, "aa:bb:cc:00:00:02", "10.0.0.6")
		}, core.ClusterReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			srv := newTestServer(t, st, newTestBus(t))
			ts := newTestAPIServer(t, srv)
			_, clusterID := setupCluster(t, st, "lab")
			tc.setup(t, st, clusterID)
			w := request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("get cluster: %d %s", w.Code, w.Body.String())
			}
			dto := decode[core.ClusterDTO](t, w)
			if dto.Status != tc.want {
				t.Errorf("status = %q, want %q (node_count=%d cp_online=%v worker_ready=%d)",
					dto.Status, tc.want, dto.NodeCount, dto.CPOnline, dto.WorkerReady)
			}
		})
	}
}

// assignNode is the store-level assign used by test setups (the API route is
// covered by TestClusterNodeAssignment).
func assignNode(t *testing.T, st core.Store, clusterID, mac string, role core.ClusterRole) {
	t.Helper()
	if _, err := st.AssignClusterNode(context.Background(), clusterID, mac, role, ""); err != nil {
		t.Fatalf("assign %s to %s: %v", mac, clusterID, err)
	}
}

// ptr is a tiny generic pointer helper for optional request fields.
func ptr[T any](v T) *T { return &v }

func TestClusterNodeAssignRejectsArchMismatch(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)

	// setupCluster creates an x86_64 k8s image; an arm64 node must be rejected
	// with 400 so it is never pinned to an x86_64 kernel.
	_, clusterID := setupCluster(t, st, "x86-cluster")
	if _, err := st.UpsertDiscoveredNode(context.Background(), "aa:bb:cc:00:99:01", "", core.ArchARM64); err != nil {
		t.Fatalf("seed arm64 node: %v", err)
	}

	w := request(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/nodes", core.ClusterNodeRequest{
		MAC:  "aa:bb:cc:00:99:01",
		Role: core.RoleWorker,
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("assign arm64 to x86_64 cluster: %d %s, want 400", w.Code, w.Body.String())
	}
}

func TestClusterKubeconfigUploadRewritesLoopbackToCPIP(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)

	_, clusterID := setupCluster(t, st, "kc-rewrite")
	seedNode(t, st, "aa:bb:cc:00:88:01")
	assignNode(t, st, clusterID, "aa:bb:cc:00:88:01", core.RoleControlPlane)
	markOnline(t, st, "aa:bb:cc:00:88:01", "10.0.0.77")

	rawKC := "apiVersion: v1\nclusters:\n- cluster:\n    server: https://127.0.0.1:6443\n"
	w := requestRaw(t, ts, http.MethodPost, "/api/v1/clusters/"+clusterID+"/kubeconfig?mac=aa:bb:cc:00:88:01", rawKC)
	if w.Code != http.StatusNoContent {
		t.Fatalf("upload kubeconfig: %d %s", w.Code, w.Body.String())
	}

	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/kubeconfig", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("download kubeconfig: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "server: https://10.0.0.77:6443") {
		t.Errorf("downloaded kubeconfig did not rewrite loopback URL:\n%s", w.Body.String())
	}
}
