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

func markK8sReady(t *testing.T, st core.Store, mac, nodeName string) {
	t.Helper()
	if err := st.MarkK8sState(context.Background(), mac, nodeName, true); err != nil {
		t.Fatalf("mark k8s ready %s: %v", mac, err)
	}
}

func saveClusterKubeconfig(t *testing.T, st core.Store, clusterID string) {
	t.Helper()
	if err := st.SaveClusterKubeconfig(context.Background(), clusterID, []byte("apiVersion: v1\n")); err != nil {
		t.Fatalf("save kubeconfig for %s: %v", clusterID, err)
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

	// Empty or whitespace-only upload → 400 without clobbering the stored blob.
	for _, empty := range []string{"", "   \n\t"} {
		w = requestRaw(t, ts, http.MethodPost, uploadURL+"aa:bb:cc:00:00:01", empty)
		if w.Code != http.StatusBadRequest {
			t.Errorf("empty upload %q: %d, want 400", empty, w.Code)
		}
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/kubeconfig", nil)
	if w.Body.String() != blob {
		t.Errorf("blob clobbered by empty upload: %q", w.Body.String())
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

func TestRebootCleanupClearsK8sState(t *testing.T) {
	t.Run("checkin into Discovery", func(t *testing.T) {
		st := openTestStore(t)
		srv := newTestServer(t, st, newTestBus(t))
		ts := newTestAPIServer(t, srv)
		const mac = "aa:bb:cc:00:05:01"
		seedNode(t, st, mac)
		markOnline(t, st, mac, "10.0.0.80")
		markK8sReady(t, st, mac, "old-worker")

		if w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac)); w.Code != http.StatusOK {
			t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
		}
		n, err := st.GetNodeByMAC(context.Background(), mac)
		if err != nil {
			t.Fatalf("GetNodeByMAC: %v", err)
		}
		if n.K8sNode != "" || n.K8sReady {
			t.Errorf("checkin left stale k8s state: %+v", n)
		}
	})

	t.Run("known node PXE into Discovery without reboot flag", func(t *testing.T) {
		st := openTestStore(t)
		srv := newTestServer(t, st, newTestBus(t))
		ts := newTestAPIServer(t, srv)
		stageDiscoveryBundle(t, srv, core.ArchX86_64)
		const mac = "aa:bb:cc:00:05:02"
		seedNode(t, st, mac)
		markOnline(t, st, mac, "10.0.0.81")
		markK8sReady(t, st, mac, "old-worker")

		if w := request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil); w.Code != http.StatusOK {
			t.Fatalf("GET iPXE: %d %s", w.Code, w.Body.String())
		}
		n, err := st.GetNodeByMAC(context.Background(), mac)
		if err != nil {
			t.Fatalf("GetNodeByMAC: %v", err)
		}
		if n.K8sNode != "" || n.K8sReady {
			t.Errorf("PXE Discovery left stale k8s state: %+v", n)
		}
	})

	t.Run("known node PXE build wait", func(t *testing.T) {
		st := openTestStore(t)
		builder := newOndemandTestBuilder()
		desired := createImage(t, st, core.Image{
			Name: "pending-k8s", Arch: core.ArchX86_64, BuildStatus: core.BuildPending,
			Enabled: true, Source: core.SourceUI, OCIRef: "example.invalid/pending-k8s:latest",
		})
		builder.hold(desired.ID)
		defer builder.releaseBuild(desired.ID)
		srv := newTestServer(t, st, newTestBus(t), WithBuilder(builder), WithHostArch(core.ArchX86_64))
		ts := newTestAPIServer(t, srv)
		const mac = "aa:bb:cc:00:05:03"
		node := seedNode(t, st, mac)
		markOnline(t, st, mac, "10.0.0.82")
		markK8sReady(t, st, mac, "old-worker")
		if _, err := st.UpdateNode(context.Background(), node.ID, core.NodePatch{PinnedImageID: &desired.ID}); err != nil {
			t.Fatalf("pin pending image: %v", err)
		}

		w := request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET build-wait iPXE: %d %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), desired.Name) {
			t.Fatalf("expected build-wait script for %s: %s", desired.Name, w.Body.String())
		}
		n, err := st.GetNodeByMAC(context.Background(), mac)
		if err != nil {
			t.Fatalf("GetNodeByMAC: %v", err)
		}
		if n.K8sNode != "" || n.K8sReady {
			t.Errorf("PXE build wait left stale k8s state: %+v", n)
		}
	})
}

func TestClusterStatusComputed(t *testing.T) {
	// D6 uses live k8s telemetry and kubeconfig, not just OS heartbeats. Each
	// case gets a fresh store so liveness never leaks between subtests.
	setupCP := func(t *testing.T, st core.Store, id string) {
		seedNode(t, st, "aa:bb:cc:00:00:01")
		assignNode(t, st, id, "aa:bb:cc:00:00:01", core.RoleControlPlane)
		markOnline(t, st, "aa:bb:cc:00:00:01", "10.0.0.5")
	}
	setupWorker := func(t *testing.T, st core.Store, id string) {
		seedNode(t, st, "aa:bb:cc:00:00:02")
		assignNode(t, st, id, "aa:bb:cc:00:00:02", core.RoleWorker)
		markOnline(t, st, "aa:bb:cc:00:00:02", "10.0.0.6")
	}
	cases := []struct {
		name            string
		setup           func(t *testing.T, st core.Store, clusterID string)
		want            core.ClusterStatus
		wantCPOnline    bool
		wantWorkerReady int
	}{
		{name: "empty cluster", setup: func(*testing.T, core.Store, string) {}, want: core.ClusterProvisioning},
		{name: "cp offline", setup: func(t *testing.T, st core.Store, id string) {
			seedNode(t, st, "aa:bb:cc:00:00:01")
			assignNode(t, st, id, "aa:bb:cc:00:00:01", core.RoleControlPlane)
		}, want: core.ClusterProvisioning},
		{name: "cp OS online without k8s state", setup: setupCP, want: core.ClusterProvisioning},
		{name: "cp k8s ready without kubeconfig", setup: func(t *testing.T, st core.Store, id string) {
			setupCP(t, st, id)
			markK8sReady(t, st, "aa:bb:cc:00:00:01", "cp-1")
		}, want: core.ClusterProvisioning},
		{name: "cp ready with no workers", setup: func(t *testing.T, st core.Store, id string) {
			setupCP(t, st, id)
			markK8sReady(t, st, "aa:bb:cc:00:00:01", "cp-1")
			saveClusterKubeconfig(t, st, id)
		}, want: core.ClusterReady, wantCPOnline: true},
		{name: "worker OS online but joining", setup: func(t *testing.T, st core.Store, id string) {
			setupCP(t, st, id)
			setupWorker(t, st, id)
			markK8sReady(t, st, "aa:bb:cc:00:00:01", "cp-1")
			saveClusterKubeconfig(t, st, id)
		}, want: core.ClusterForming, wantCPOnline: true},
		{name: "all members k8s ready", setup: func(t *testing.T, st core.Store, id string) {
			setupCP(t, st, id)
			setupWorker(t, st, id)
			markK8sReady(t, st, "aa:bb:cc:00:00:01", "cp-1")
			markK8sReady(t, st, "aa:bb:cc:00:00:02", "worker-1")
			saveClusterKubeconfig(t, st, id)
		}, want: core.ClusterReady, wantCPOnline: true, wantWorkerReady: 1},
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
			if dto.Status != tc.want || dto.CPOnline != tc.wantCPOnline || dto.WorkerReady != tc.wantWorkerReady {
				t.Errorf("liveness = %+v, want status=%q cp_online=%v worker_ready=%d",
					dto, tc.want, tc.wantCPOnline, tc.wantWorkerReady)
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

// --- cluster add-ons (Slice B Track B) ------------------------------------------

func TestClusterAddonListDefaults(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "addon-list")

	// A fresh cluster has no add-on rows: the API still returns both catalog
	// entries in canonical order with defaults synthesized (Slice B Track 0).
	w := request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID+"/addons", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list addons: %d %s", w.Code, w.Body.String())
	}
	addons := decode[[]core.ClusterAddonDTO](t, w)
	if len(addons) != 2 {
		t.Fatalf("got %d addons, want 2 catalog entries", len(addons))
	}
	if addons[0].AddonID != core.AddonNvidiaGPU || addons[1].AddonID != core.AddonAMDGPU {
		t.Errorf("addon order = %s,%s want canonical nvidia,amd", addons[0].AddonID, addons[1].AddonID)
	}
	if addons[0].Enabled || addons[0].DriverMode != core.DriverModePreinstalled || addons[0].Status != core.AddonDisabled {
		t.Errorf("nvidia default = %+v", addons[0])
	}
	if addons[1].DriverMode != core.DriverModeInTree || addons[1].Status != core.AddonDisabled {
		t.Errorf("amd default = %+v", addons[1])
	}
	if addons[0].ChartVersion != "" || addons[0].ValuesYAML != "" || addons[0].GPUCapacity != 0 {
		t.Errorf("default addon carries unexpected fields: %+v", addons[0])
	}

	// Unknown cluster → 404.
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/nope/addons", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: %d, want 404", w.Code)
	}
}

func TestClusterAddonUpdate(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "addon-update")
	base := "/api/v1/clusters/" + clusterID + "/addons/"

	// Enable NVIDIA with no other fields: default driver mode applies and the
	// status re-arms to pending (D1: the CP agent reports within one sync).
	w := request(t, ts, http.MethodPut, base+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{Enabled: ptr(true)})
	if w.Code != http.StatusOK {
		t.Fatalf("enable nvidia: %d %s", w.Code, w.Body.String())
	}
	dto := decode[core.ClusterAddonDTO](t, w)
	if !dto.Enabled || dto.DriverMode != core.DriverModePreinstalled || dto.Status != core.AddonPending {
		t.Errorf("after enable = %+v", dto)
	}

	// Driver mode change re-arms status again (still enabled → pending).
	w = request(t, ts, http.MethodPut, base+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{DriverMode: ptr(core.DriverModeOperator)})
	if w.Code != http.StatusOK {
		t.Fatalf("set driver mode: %d %s", w.Code, w.Body.String())
	}
	dto = decode[core.ClusterAddonDTO](t, w)
	if dto.DriverMode != core.DriverModeOperator || dto.Status != core.AddonPending || !dto.Enabled {
		t.Errorf("after driver mode change = %+v", dto)
	}

	// A status report moves it to ready; an identical re-write is a no-op that
	// preserves the reported status (store semantics, Slice B Track 0).
	if err := st.UpdateClusterAddonStatus(context.Background(), clusterID, core.ClusterAddonStatusReport{
		AddonID: core.AddonNvidiaGPU, Status: core.AddonReady, GPUCapacity: 2,
	}); err != nil {
		t.Fatalf("seed status report: %v", err)
	}
	w = request(t, ts, http.MethodPut, base+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{Enabled: ptr(true), DriverMode: ptr(core.DriverModeOperator)})
	if w.Code != http.StatusOK {
		t.Fatalf("identical re-write: %d %s", w.Code, w.Body.String())
	}
	dto = decode[core.ClusterAddonDTO](t, w)
	if dto.Status != core.AddonReady || dto.GPUCapacity != 2 {
		t.Errorf("identical re-write must preserve reported status: %+v", dto)
	}

	// values_yaml round-trip and clear.
	w = request(t, ts, http.MethodPut, base+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{ValuesYAML: ptr("monitoring:\n  enabled: true\n")})
	if w.Code != http.StatusOK {
		t.Fatalf("set values_yaml: %d %s", w.Code, w.Body.String())
	}
	if got := decode[core.ClusterAddonDTO](t, w).ValuesYAML; got != "monitoring:\n  enabled: true\n" {
		t.Errorf("values_yaml round-trip = %q", got)
	}
	w = request(t, ts, http.MethodPut, base+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{ValuesYAML: ptr("")})
	if w.Code != http.StatusOK {
		t.Fatalf("clear values_yaml: %d %s", w.Code, w.Body.String())
	}
	if got := decode[core.ClusterAddonDTO](t, w).ValuesYAML; got != "" {
		t.Errorf("values_yaml after clear = %q, want empty", got)
	}

	// Validation rejections (clean 400s, not wrapped 500s).
	cases := []struct {
		name    string
		addon   string
		req     core.UpdateClusterAddonRequest
		wantMsg string
	}{
		{"unknown addon", "intel-gpu", core.UpdateClusterAddonRequest{Enabled: ptr(true)}, ""},
		{"amd driver mode on nvidia", string(core.AddonNvidiaGPU), core.UpdateClusterAddonRequest{DriverMode: ptr(core.DriverModeKMM)}, ""},
		{"nvidia driver mode on amd", string(core.AddonAMDGPU), core.UpdateClusterAddonRequest{DriverMode: ptr(core.DriverModeOperator)}, ""},
		{"malformed yaml", string(core.AddonNvidiaGPU), core.UpdateClusterAddonRequest{ValuesYAML: ptr("::: not yaml :::\n\tbad: [")}, ""},
		{"non-mapping yaml", string(core.AddonNvidiaGPU), core.UpdateClusterAddonRequest{ValuesYAML: ptr("- a\n- b\n")}, ""},
		{"oversized yaml", string(core.AddonNvidiaGPU), core.UpdateClusterAddonRequest{ValuesYAML: ptr(strings.Repeat("x", maxAddonValuesBytes+1))}, "exceeds"},
	}
	for _, tc := range cases {
		w := request(t, ts, http.MethodPut, base+tc.addon, tc.req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", tc.name, w.Code, w.Body.String())
		}
	}

	// Unknown cluster → 404.
	w = request(t, ts, http.MethodPut, "/api/v1/clusters/nope/addons/"+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{Enabled: ptr(true)})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: %d, want 404", w.Code)
	}
}

func TestClusterAddonManifests(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "addon-manifests")
	seedNode(t, st, "aa:bb:cc:00:00:01")
	seedNode(t, st, "aa:bb:cc:00:00:02")
	assignNode(t, st, clusterID, "aa:bb:cc:00:00:01", core.RoleControlPlane)
	assignNode(t, st, clusterID, "aa:bb:cc:00:00:02", core.RoleWorker)
	manifestsURL := "/api/v1/clusters/" + clusterID + "/addons/manifests"

	// No add-ons enabled → 204 (the agent removes fastfarm-addons.yaml).
	w := request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:01", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("empty manifests: %d %s, want 204", w.Code, w.Body.String())
	}

	// Enable both operators → 200 with the rendered bundle + ETag.
	for _, addon := range []core.ClusterAddonID{core.AddonNvidiaGPU, core.AddonAMDGPU} {
		w = request(t, ts, http.MethodPut, "/api/v1/clusters/"+clusterID+"/addons/"+string(addon),
			core.UpdateClusterAddonRequest{Enabled: ptr(true)})
		if w.Code != http.StatusOK {
			t.Fatalf("enable %s: %d %s", addon, w.Code, w.Body.String())
		}
	}
	w = request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:01", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("manifests: %d %s", w.Code, w.Body.String())
	}
	etag := w.Header().Get("ETag")
	if len(etag) != 66 || etag[0] != '"' || etag[65] != '"' {
		t.Errorf("ETag = %q, want quoted 64-char sha256", etag)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/yaml") {
		t.Errorf("Content-Type = %q, want text/yaml", ct)
	}
	body := w.Body.String()
	for _, want := range []string{"helm.cattle.io/v1", "fastfarm-nvidia-gpu-operator", "fastfarm-amd-gpu-operator", "fastfarm-cert-manager"} {
		if !strings.Contains(body, want) {
			t.Errorf("manifest missing %q", want)
		}
	}

	// Deterministic digest: a second fetch carries the same ETag.
	w2 := request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:01", nil)
	if w2.Header().Get("ETag") != etag {
		t.Errorf("ETag not stable across fetches: %q vs %q", etag, w2.Header().Get("ETag"))
	}

	// If-None-Match (quoted, raw, and weak forms) → 304; a stale digest → 200.
	digest := strings.Trim(etag, "\"")
	for _, inm := range []string{etag, digest, "W/" + etag} {
		w := requestHeader(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:01",
			map[string]string{"If-None-Match": inm})
		if w.Code != http.StatusNotModified {
			t.Errorf("If-None-Match %q: %d, want 304", inm, w.Code)
		}
	}
	w = requestHeader(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:01",
		map[string]string{"If-None-Match": "\"0000000000000000000000000000000000000000000000000000000000000000\""})
	if w.Code != http.StatusOK {
		t.Errorf("stale digest: %d, want 200", w.Code)
	}

	// Disabling everything again flips back to 204.
	for _, addon := range []core.ClusterAddonID{core.AddonNvidiaGPU, core.AddonAMDGPU} {
		w = request(t, ts, http.MethodPut, "/api/v1/clusters/"+clusterID+"/addons/"+string(addon),
			core.UpdateClusterAddonRequest{Enabled: ptr(false)})
		if w.Code != http.StatusOK {
			t.Fatalf("disable %s: %d %s", addon, w.Code, w.Body.String())
		}
	}
	w = request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:01", nil)
	if w.Code != http.StatusNoContent {
		t.Errorf("after disable: %d, want 204", w.Code)
	}

	// Trust model (kubeconfig-upload precedent): worker → 403, unassigned
	// node → 403, unknown MAC → 404, missing/invalid mac → 400.
	w = request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:02", nil)
	if w.Code != http.StatusForbidden {
		t.Errorf("worker mac: %d, want 403", w.Code)
	}
	seedNode(t, st, "aa:bb:cc:00:00:03") // unassigned
	w = request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:00:03", nil)
	if w.Code != http.StatusForbidden {
		t.Errorf("unassigned mac: %d, want 403", w.Code)
	}
	w = request(t, ts, http.MethodGet, manifestsURL+"?mac=aa:bb:cc:00:99:99", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown mac: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodGet, manifestsURL, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("missing mac: %d, want 400", w.Code)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/clusters/nope/addons/manifests?mac=aa:bb:cc:00:00:01", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: %d, want 404", w.Code)
	}
}

func TestClusterAddonStatus(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "addon-status")
	seedNode(t, st, "aa:bb:cc:00:00:01")
	seedNode(t, st, "aa:bb:cc:00:00:02")
	assignNode(t, st, clusterID, "aa:bb:cc:00:00:01", core.RoleControlPlane)
	assignNode(t, st, clusterID, "aa:bb:cc:00:00:02", core.RoleWorker)
	statusURL := "/api/v1/clusters/" + clusterID + "/addons/status"

	// Enable NVIDIA; the CP reports ready with 4 allocatable GPUs.
	w := request(t, ts, http.MethodPut, "/api/v1/clusters/"+clusterID+"/addons/"+string(core.AddonNvidiaGPU),
		core.UpdateClusterAddonRequest{Enabled: ptr(true)})
	if w.Code != http.StatusOK {
		t.Fatalf("enable nvidia: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:00:01", core.AddonStatusUpdateRequest{
		Addons: []core.AddonStatusReportDTO{{
			AddonID: core.AddonNvidiaGPU, Status: core.AddonReady, GPUCapacity: 4,
		}},
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("status post: %d %s", w.Code, w.Body.String())
	}
	stored, err := st.ListClusterAddons(context.Background(), clusterID)
	if err != nil {
		t.Fatalf("list addons: %v", err)
	}
	if len(stored) != 1 || stored[0].Status != core.AddonReady || stored[0].GPUCapacity != 4 {
		t.Errorf("stored addon after report = %+v", stored)
	}

	// Reports for disabled add-ons (no row) are dropped, not errors: the
	// agent may race a config change.
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:00:01", core.AddonStatusUpdateRequest{
		Addons: []core.AddonStatusReportDTO{{AddonID: core.AddonAMDGPU, Status: core.AddonReady}},
	})
	if w.Code != http.StatusNoContent {
		t.Errorf("disabled addon report: %d, want 204", w.Code)
	}
	stored, _ = st.ListClusterAddons(context.Background(), clusterID)
	if len(stored) != 1 {
		t.Errorf("disabled addon report created a row: %+v", stored)
	}

	// Negative capacity clamps to zero (store semantics via the API).
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:00:01", core.AddonStatusUpdateRequest{
		Addons: []core.AddonStatusReportDTO{{AddonID: core.AddonNvidiaGPU, Status: core.AddonDegraded, GPUCapacity: -5, StatusMessage: "crashloop"}},
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("negative capacity post: %d %s", w.Code, w.Body.String())
	}
	stored, _ = st.ListClusterAddons(context.Background(), clusterID)
	if stored[0].GPUCapacity != 0 || stored[0].Status != core.AddonDegraded || stored[0].StatusMessage != "crashloop" {
		t.Errorf("after degraded report = %+v", stored[0])
	}

	// Caller bugs fail loud: unknown add-on ID or invalid status → 400.
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:00:01", core.AddonStatusUpdateRequest{
		Addons: []core.AddonStatusReportDTO{{AddonID: "intel-gpu", Status: core.AddonReady}},
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("unknown addon id: %d, want 400", w.Code)
	}
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:00:01", core.AddonStatusUpdateRequest{
		Addons: []core.AddonStatusReportDTO{{AddonID: core.AddonNvidiaGPU, Status: "exploded"}},
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("invalid status: %d, want 400", w.Code)
	}

	// Trust model: worker → 403, unknown MAC → 404, missing mac → 400.
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:00:02", core.AddonStatusUpdateRequest{})
	if w.Code != http.StatusForbidden {
		t.Errorf("worker mac: %d, want 403", w.Code)
	}
	w = request(t, ts, http.MethodPost, statusURL+"?mac=aa:bb:cc:00:99:99", core.AddonStatusUpdateRequest{})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown mac: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodPost, statusURL, core.AddonStatusUpdateRequest{})
	if w.Code != http.StatusBadRequest {
		t.Errorf("missing mac: %d, want 400", w.Code)
	}
}

func TestClusterGPUNodeCountsInDTO(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "gpu-counts")

	// Two members tagged #nvidia / #amd (D4 recommendation banner input).
	nv := seedNode(t, st, "aa:bb:cc:00:00:11")
	am := seedNode(t, st, "aa:bb:cc:00:00:12")
	assignNode(t, st, clusterID, nv.MAC, core.RoleWorker)
	assignNode(t, st, clusterID, am.MAC, core.RoleWorker)
	if err := st.SetManualTags(context.Background(), nv.ID, []string{core.TagNVIDIA}); err != nil {
		t.Fatalf("tag nvidia node: %v", err)
	}
	if err := st.SetManualTags(context.Background(), am.ID, []string{core.TagAMD}); err != nil {
		t.Fatalf("tag amd node: %v", err)
	}

	// Detail view: counts + synthesized add-on view.
	w := request(t, ts, http.MethodGet, "/api/v1/clusters/"+clusterID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get cluster: %d %s", w.Code, w.Body.String())
	}
	dto := decode[core.ClusterDTO](t, w)
	if dto.NvidiaNodes != 1 || dto.AMDNodes != 1 {
		t.Errorf("detail counts = nvidia %d amd %d, want 1/1", dto.NvidiaNodes, dto.AMDNodes)
	}
	if len(dto.Addons) != 2 {
		t.Errorf("detail addons = %d, want 2 catalog entries", len(dto.Addons))
	}

	// List view: same counts via the batched query.
	w = request(t, ts, http.MethodGet, "/api/v1/clusters", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list clusters: %d %s", w.Code, w.Body.String())
	}
	list := decode[core.ClusterListResponse](t, w)
	if len(list.Clusters) != 1 {
		t.Fatalf("list has %d clusters, want 1", len(list.Clusters))
	}
	if list.Clusters[0].NvidiaNodes != 1 || list.Clusters[0].AMDNodes != 1 {
		t.Errorf("list counts = nvidia %d amd %d, want 1/1", list.Clusters[0].NvidiaNodes, list.Clusters[0].AMDNodes)
	}
}
