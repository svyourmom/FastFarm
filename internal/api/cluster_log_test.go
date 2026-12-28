package api

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func captureClusterD4Logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logs
}

func TestClusterConfigLogDeduplicatesPolls(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "config-log")
	const (
		cpMAC     = "aa:bb:cc:00:60:01"
		workerMAC = "aa:bb:cc:00:60:02"
	)
	seedNode(t, st, cpMAC)
	seedNode(t, st, workerMAC)
	assignNode(t, st, clusterID, cpMAC, core.RoleControlPlane)
	assignNode(t, st, clusterID, workerMAC, core.RoleWorker)
	logs := captureClusterD4Logs(t)
	path := "/api/v1/nodes/" + workerMAC + "/cluster-config"
	poll := func() {
		t.Helper()
		w := request(t, ts, http.MethodGet, path, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("cluster config: %d %s", w.Code, w.Body.String())
		}
	}

	poll()
	poll()
	if got := strings.Count(logs.String(), "cluster: config "); got != 1 {
		t.Fatalf("unchanged config polls logged %d times, want 1:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "has_cp=false") {
		t.Fatalf("initial config log missing offline CP state: %q", logs.String())
	}

	logs.Reset()
	markOnline(t, st, cpMAC, "10.0.60.1")
	poll()
	poll()
	if got := strings.Count(logs.String(), "cluster: config "); got != 1 {
		t.Fatalf("changed config polls logged %d times, want 1:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "has_cp=true") {
		t.Fatalf("config transition log missing online CP state: %q", logs.String())
	}
}

func TestClusterAddonManifestLogDeduplicatesDigestAndStatus(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "manifest-log")
	const mac = "aa:bb:cc:00:61:01"
	seedNode(t, st, mac)
	assignNode(t, st, clusterID, mac, core.RoleControlPlane)
	if _, err := st.UpsertClusterAddon(context.Background(), clusterID, core.AddonNvidiaGPU, core.ClusterAddonPatch{Enabled: ptr(true)}); err != nil {
		t.Fatalf("enable add-on: %v", err)
	}
	logs := captureClusterD4Logs(t)
	path := "/api/v1/clusters/" + clusterID + "/addons/manifests?mac=" + mac

	first := request(t, ts, http.MethodGet, path, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first manifest: %d %s", first.Code, first.Body.String())
	}
	if got := strings.Count(logs.String(), "cluster: addons manifests "); got != 1 || !strings.Contains(logs.String(), "status=200") {
		t.Fatalf("first manifest logs = %q, want one 200 transition", logs.String())
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("first manifest response has no ETag")
	}

	logs.Reset()
	notModified := requestHeader(t, ts, http.MethodGet, path, map[string]string{"If-None-Match": etag})
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("ETag poll: %d %s", notModified.Code, notModified.Body.String())
	}
	repeated := request(t, ts, http.MethodGet, path, nil)
	if repeated.Code != http.StatusOK {
		t.Fatalf("repeated manifest: %d %s", repeated.Code, repeated.Body.String())
	}
	if got := strings.Count(logs.String(), "cluster: addons manifests "); got != 0 {
		t.Fatalf("304/unchanged 200 polls logged %d times, want 0:\n%s", got, logs.String())
	}

	if _, err := st.UpsertClusterAddon(context.Background(), clusterID, core.AddonNvidiaGPU, core.ClusterAddonPatch{ChartVersion: ptr("v0.0.1")}); err != nil {
		t.Fatalf("change chart version: %v", err)
	}
	logs.Reset()
	changed := request(t, ts, http.MethodGet, path, nil)
	if changed.Code != http.StatusOK {
		t.Fatalf("changed manifest: %d %s", changed.Code, changed.Body.String())
	}
	if got := strings.Count(logs.String(), "cluster: addons manifests "); got != 1 || !strings.Contains(logs.String(), "status=200") {
		t.Fatalf("new digest logs = %q, want one 200 transition", logs.String())
	}

	if _, err := st.UpsertClusterAddon(context.Background(), clusterID, core.AddonNvidiaGPU, core.ClusterAddonPatch{Enabled: ptr(false)}); err != nil {
		t.Fatalf("disable add-on: %v", err)
	}
	logs.Reset()
	empty := request(t, ts, http.MethodGet, path, nil)
	if empty.Code != http.StatusNoContent {
		t.Fatalf("empty manifest: %d %s", empty.Code, empty.Body.String())
	}
	if got := strings.Count(logs.String(), "status=204"); got != 1 {
		t.Fatalf("200 to 204 transition logs = %d, want 1:\n%s", got, logs.String())
	}

	logs.Reset()
	repeatedEmpty := request(t, ts, http.MethodGet, path, nil)
	if repeatedEmpty.Code != http.StatusNoContent {
		t.Fatalf("repeated empty manifest: %d %s", repeatedEmpty.Code, repeatedEmpty.Body.String())
	}
	if got := strings.Count(logs.String(), "cluster: addons manifests "); got != 0 {
		t.Fatalf("repetitive empty polls logged %d times, want 0:\n%s", got, logs.String())
	}
}

func TestClusterAddonStatusLogDeduplicatesReports(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "status-log")
	const mac = "aa:bb:cc:00:62:01"
	seedNode(t, st, mac)
	assignNode(t, st, clusterID, mac, core.RoleControlPlane)
	if _, err := st.UpsertClusterAddon(context.Background(), clusterID, core.AddonNvidiaGPU, core.ClusterAddonPatch{Enabled: ptr(true)}); err != nil {
		t.Fatalf("enable add-on: %v", err)
	}
	logs := captureClusterD4Logs(t)
	path := "/api/v1/clusters/" + clusterID + "/addons/status?mac=" + mac
	post := func(report core.AddonStatusReportDTO) {
		t.Helper()
		w := request(t, ts, http.MethodPost, path, core.AddonStatusUpdateRequest{Addons: []core.AddonStatusReportDTO{report}})
		if w.Code != http.StatusNoContent {
			t.Fatalf("status report: %d %s", w.Code, w.Body.String())
		}
	}
	report := core.AddonStatusReportDTO{AddonID: core.AddonNvidiaGPU, Status: core.AddonInstalling}
	post(report)
	if got := strings.Count(logs.String(), "cluster: addon "); got != 1 || !strings.Contains(logs.String(), "status=installing") {
		t.Fatalf("first status logs = %q, want one installing transition", logs.String())
	}

	logs.Reset()
	post(report)
	if got := strings.Count(logs.String(), "cluster: addon "); got != 0 {
		t.Fatalf("identical status report logged %d times, want 0:\n%s", got, logs.String())
	}

	logs.Reset()
	report.StatusMessage = "pulling"
	report.GPUCapacity = 2
	post(report)
	if got := strings.Count(logs.String(), "cluster: addon "); got != 1 || !strings.Contains(logs.String(), "gpu_capacity=2") {
		t.Fatalf("message/capacity change logs = %q, want one transition", logs.String())
	}

	logs.Reset()
	post(report)
	if got := strings.Count(logs.String(), "cluster: addon "); got != 0 {
		t.Fatalf("repeated message/capacity report logged %d times, want 0:\n%s", got, logs.String())
	}

	logs.Reset()
	report.Status = core.AddonReady
	post(report)
	if got := strings.Count(logs.String(), "cluster: addon "); got != 1 || !strings.Contains(logs.String(), "status=ready") {
		t.Fatalf("ready transition logs = %q, want one ready transition", logs.String())
	}
}

func TestReadyLogsK8sReadyTrueToFalseOnce(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	_, clusterID := setupCluster(t, st, "ready-log")
	const mac = "aa:bb:cc:00:63:01"
	seedNode(t, st, mac)
	assignNode(t, st, clusterID, mac, core.RoleWorker)
	markOnline(t, st, mac, "10.0.63.1")
	logs := captureClusterD4Logs(t)
	path := "/api/v1/nodes/" + mac + "/ready"
	post := func(ready bool) {
		t.Helper()
		w := request(t, ts, http.MethodPost, path, core.ReadyRequest{IP: "10.0.63.1", K8sNode: "worker-1", K8sReady: ready})
		if w.Code != http.StatusOK {
			t.Fatalf("ready: %d %s", w.Code, w.Body.String())
		}
	}

	post(true)
	logs.Reset()
	post(true)
	if got := strings.Count(logs.String(), "cluster: node "); got != 0 {
		t.Fatalf("unchanged ready state logged %d times, want 0:\n%s", got, logs.String())
	}

	post(false)
	if got := strings.Count(logs.String(), "cluster: node "); got != 1 || !strings.Contains(logs.String(), "k8s_ready=true->false") {
		t.Fatalf("true to false logs = %q, want one transition", logs.String())
	}

	logs.Reset()
	post(false)
	if got := strings.Count(logs.String(), "cluster: node "); got != 0 {
		t.Fatalf("unchanged false state logged %d times, want 0:\n%s", got, logs.String())
	}
	node, err := st.GetNodeByMAC(context.Background(), mac)
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if node.K8sNode != "worker-1" || node.K8sReady {
		t.Fatalf("stored k8s state = %+v, want worker-1 false", node)
	}
}

func TestClusterLogStateCleanupOnUnassignDeleteClusterAndDeleteNode(t *testing.T) {
	const mac = "aa:bb:cc:00:64:01"
	seedState := func(srv *Server, clusterID string) {
		t.Helper()
		srv.logMu.Lock()
		srv.clusterConfigLog[mac] = clusterID + "|worker|false"
		srv.addonManifestLog[clusterID+"|"+mac] = "200:digest"
		srv.clusterConfigLog["aa:bb:cc:00:64:ff"] = "other-cluster|worker|false"
		srv.addonManifestLog["other-cluster|aa:bb:cc:00:64:ff"] = "204"
		srv.logMu.Unlock()
	}
	assertTargetStateCleared := func(t *testing.T, srv *Server, clusterID string) {
		t.Helper()
		srv.logMu.Lock()
		_, configExists := srv.clusterConfigLog[mac]
		_, manifestExists := srv.addonManifestLog[clusterID+"|"+mac]
		_, otherConfigExists := srv.clusterConfigLog["aa:bb:cc:00:64:ff"]
		_, otherManifestExists := srv.addonManifestLog["other-cluster|aa:bb:cc:00:64:ff"]
		srv.logMu.Unlock()
		if configExists || manifestExists {
			t.Errorf("target state remains after cleanup: config=%t manifest=%t", configExists, manifestExists)
		}
		if !otherConfigExists || !otherManifestExists {
			t.Errorf("cleanup removed unrelated state: config=%t manifest=%t", otherConfigExists, otherManifestExists)
		}
	}

	t.Run("unassign", func(t *testing.T) {
		st := openTestStore(t)
		srv := newTestServer(t, st, newTestBus(t))
		ts := newTestAPIServer(t, srv)
		_, clusterID := setupCluster(t, st, "unassign-log-cleanup")
		seedNode(t, st, mac)
		assignNode(t, st, clusterID, mac, core.RoleWorker)
		seedState(srv, clusterID)
		w := request(t, ts, http.MethodDelete, "/api/v1/clusters/"+clusterID+"/nodes/"+mac, nil)
		if w.Code != http.StatusNoContent {
			t.Fatalf("unassign: %d %s", w.Code, w.Body.String())
		}
		assertTargetStateCleared(t, srv, clusterID)
	})

	t.Run("cluster delete", func(t *testing.T) {
		st := openTestStore(t)
		srv := newTestServer(t, st, newTestBus(t))
		ts := newTestAPIServer(t, srv)
		_, clusterID := setupCluster(t, st, "delete-log-cleanup")
		seedState(srv, clusterID)
		w := request(t, ts, http.MethodDelete, "/api/v1/clusters/"+clusterID, nil)
		if w.Code != http.StatusNoContent {
			t.Fatalf("delete cluster: %d %s", w.Code, w.Body.String())
		}
		assertTargetStateCleared(t, srv, clusterID)
	})

	t.Run("node delete", func(t *testing.T) {
		st := openTestStore(t)
		srv := newTestServer(t, st, newTestBus(t))
		ts := newTestAPIServer(t, srv)
		_, clusterID := setupCluster(t, st, "node-delete-log-cleanup")
		node := seedNode(t, st, mac)
		assignNode(t, st, clusterID, mac, core.RoleWorker)
		seedState(srv, clusterID)
		w := request(t, ts, http.MethodDelete, "/api/v1/nodes/"+node.ID, nil)
		if w.Code != http.StatusNoContent {
			t.Fatalf("delete node: %d %s", w.Code, w.Body.String())
		}
		assertTargetStateCleared(t, srv, clusterID)
	})
}
