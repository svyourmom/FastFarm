package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/plugins"
)

func TestPluginRegistryProxyTTLAndDelete(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	node, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:01", "uuid-plugin", core.ArchX86_64)
	if err != nil {
		t.Fatalf("seed node: %v", err)
	}
	bmcIP, bmcUser, bmcPassword := "192.0.2.10", "root", "test-only-password"
	if _, err := st.UpdateNode(ctx, node.ID, core.NodePatch{
		BMCIP: &bmcIP, BMCUser: &bmcUser, BMCPassword: &bmcPassword,
	}); err != nil {
		t.Fatalf("set node BMC: %v", err)
	}

	captured := make(chan core.PluginNodeContext, 1)
	const (
		successBody = `{"status":"ok","detail":"rebooted","profile":"farmhand"}`
		errorBody   = `{"detail":"BMC unavailable","retry":true}`
	)
	companion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/actions/power.reboot":
			var nodeContext core.PluginNodeContext
			if err := json.NewDecoder(r.Body).Decode(&nodeContext); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			captured <- nodeContext
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(successBody))
		case "/actions/relay.error":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(errorBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer companion.Close()

	var (
		nowMu sync.Mutex
		now   = time.Now()
	)
	svc := plugins.New(st,
		plugins.WithNow(func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}),
		plugins.WithTTL(time.Minute),
	)
	ts := newTestAPIServer(t, newTestServer(t, st, newTestBus(t), WithPlugins(svc)))

	manifest := core.RegisterPluginRequest{
		Name:          "farmhand",
		Version:       "1.0.0",
		CallbackURL:   companion.URL,
		NeedsBMCCreds: true,
		Capabilities: []core.PluginCapabilityDTO{
			{ID: "power.reboot", Label: "Reboot", Scope: core.PluginScopeNode},
			{ID: "relay.error", Label: "Relay error", Scope: core.PluginScopeNode},
		},
	}
	w := request(t, ts, http.MethodPost, "/api/v1/plugins/register", manifest)
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	registered := decode[core.PluginDTO](t, w)
	if registered.Name != manifest.Name || registered.Status != core.PluginStatusOnline || len(registered.Capabilities) != 2 {
		t.Fatalf("registered DTO = %+v", registered)
	}

	w = request(t, ts, http.MethodGet, "/api/v1/plugins", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	listed := decode[core.PluginListResponse](t, w)
	if len(listed.Plugins) != 1 || listed.Plugins[0].Status != core.PluginStatusOnline {
		t.Fatalf("listed plugins = %+v", listed.Plugins)
	}

	w = request(t, ts, http.MethodPost, "/api/v1/plugins/farmhand/actions/power.reboot", core.PluginActionRequest{
		NodeID: node.ID,
		Extra:  map[string]any{"force": true},
	})
	if w.Code != http.StatusOK || w.Body.String() != successBody {
		t.Fatalf("proxy success: %d %q, want raw %q", w.Code, w.Body.String(), successBody)
	}
	select {
	case got := <-captured:
		if got.NodeID != node.ID || got.BMC == nil {
			t.Fatalf("forwarded node context = %+v", got)
		}
		if got.BMC.IP != bmcIP || got.BMC.Username != bmcUser || got.BMC.Password != bmcPassword {
			t.Fatalf("forwarded BMC context = %+v", got.BMC)
		}
		if got.Extra["force"] != true {
			t.Fatalf("forwarded extra = %#v", got.Extra)
		}
	case <-time.After(time.Second):
		t.Fatal("companion did not receive action")
	}

	// A companion-generated 5xx is not converted into a FastFarm preflight or
	// transport error: its status and exact JSON bytes pass through unchanged.
	w = request(t, ts, http.MethodPost, "/api/v1/plugins/farmhand/actions/relay.error", core.PluginActionRequest{NodeID: node.ID})
	if w.Code != http.StatusServiceUnavailable || w.Body.String() != errorBody {
		t.Fatalf("proxy error relay: %d %q, want %d %q", w.Code, w.Body.String(), http.StatusServiceUnavailable, errorBody)
	}

	nowMu.Lock()
	now = now.Add(2 * time.Minute)
	nowMu.Unlock()
	w = request(t, ts, http.MethodGet, "/api/v1/plugins", nil)
	listed = decode[core.PluginListResponse](t, w)
	if len(listed.Plugins) != 1 || listed.Plugins[0].Status != core.PluginStatusOffline {
		t.Fatalf("plugins after TTL = %+v", listed.Plugins)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/plugins/farmhand/actions/power.reboot", core.PluginActionRequest{NodeID: node.ID})
	if w.Code != http.StatusConflict {
		t.Fatalf("offline action: %d %s, want 409", w.Code, w.Body.String())
	}
	var errorResponse core.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &errorResponse); err != nil || !strings.Contains(errorResponse.Error, "offline") {
		t.Fatalf("offline error = %q (%v)", w.Body.String(), err)
	}
	select {
	case got := <-captured:
		t.Fatalf("offline action unexpectedly reached companion: %+v", got)
	default:
	}

	w = request(t, ts, http.MethodDelete, "/api/v1/plugins/farmhand", nil)
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("delete: %d %q", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodGet, "/api/v1/plugins", nil)
	if listed = decode[core.PluginListResponse](t, w); len(listed.Plugins) != 0 {
		t.Fatalf("plugins after delete = %+v", listed.Plugins)
	}
	w = request(t, ts, http.MethodDelete, "/api/v1/plugins/farmhand", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("delete missing: %d %s, want 404", w.Code, w.Body.String())
	}
}

func TestPluginRoutesRequireService(t *testing.T) {
	st := openTestStore(t)
	ts := newTestAPIServer(t, newTestServer(t, st, newTestBus(t)))
	tests := []struct {
		name   string
		method string
		path   string
	}{
		{name: "register", method: http.MethodPost, path: "/api/v1/plugins/register"},
		{name: "list", method: http.MethodGet, path: "/api/v1/plugins"},
		{name: "delete", method: http.MethodDelete, path: "/api/v1/plugins/farmhand"},
		{name: "action", method: http.MethodPost, path: "/api/v1/plugins/farmhand/actions/power.reboot"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := request(t, ts, tt.method, tt.path, nil)
			if w.Code != http.StatusNotImplemented {
				t.Fatalf("status = %d %s, want 501", w.Code, w.Body.String())
			}
		})
	}
}

func TestNodeBMCFieldsAreWriteOnly(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	node, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:02", "uuid-bmc", core.ArchX86_64)
	if err != nil {
		t.Fatalf("seed node: %v", err)
	}
	ts := newTestAPIServer(t, newTestServer(t, st, newTestBus(t)))

	booting := core.StatusBooting
	bmcIP, bmcUser, bmcPassword := "192.0.2.20", "admin", "super-secret-bmc-password"
	w := request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, core.PatchNodeRequest{
		Status: &booting, BMCIP: &bmcIP, BMCUser: &bmcUser, BMCPassword: &bmcPassword,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("patch BMC: %d %s", w.Code, w.Body.String())
	}
	dto := decode[core.NodeDTO](t, w)
	if dto.BMCIP != bmcIP || dto.BMCUser != bmcUser || !dto.HasBMCPassword {
		t.Fatalf("patched node DTO = %+v", dto)
	}
	assertBMCSecretNotExposed(t, w, bmcPassword)
	stored, err := st.GetNodeByID(ctx, node.ID)
	if err != nil || stored.BMCPassword != bmcPassword {
		t.Fatalf("stored BMC password = %q, err = %v", stored.BMCPassword, err)
	}

	w = request(t, ts, http.MethodGet, "/api/v1/nodes", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list nodes: %d %s", w.Code, w.Body.String())
	}
	list := decode[core.NodeListResponse](t, w)
	if len(list.Nodes) != 1 || list.Nodes[0].BMCIP != bmcIP || list.Nodes[0].BMCUser != bmcUser || !list.Nodes[0].HasBMCPassword {
		t.Fatalf("listed node = %+v", list.Nodes)
	}
	assertBMCSecretNotExposed(t, w, bmcPassword)

	w = request(t, ts, http.MethodGet, "/api/v1/nodes/"+node.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get node: %d %s", w.Code, w.Body.String())
	}
	assertBMCSecretNotExposed(t, w, bmcPassword)

	// Omitting bmc_password keeps the stored secret; the response still exposes
	// only the boolean presence marker.
	newUser := "new-admin"
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, map[string]any{"bmc_user": newUser})
	if w.Code != http.StatusOK {
		t.Fatalf("patch without password: %d %s", w.Code, w.Body.String())
	}
	assertBMCSecretNotExposed(t, w, bmcPassword)
	stored, err = st.GetNodeByID(ctx, node.ID)
	if err != nil || stored.BMCPassword != bmcPassword || stored.BMCUser != newUser {
		t.Fatalf("stored node after omitted password = %+v, err = %v", stored, err)
	}

	w = request(t, ts, http.MethodPost, "/api/v1/nodes/"+node.MAC+"/ready", core.ReadyRequest{IP: "192.0.2.30"})
	if w.Code != http.StatusOK {
		t.Fatalf("ready: %d %s", w.Code, w.Body.String())
	}
	assertBMCSecretNotExposed(t, w, bmcPassword)

	clearPassword := ""
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, core.PatchNodeRequest{BMCPassword: &clearPassword})
	if w.Code != http.StatusOK {
		t.Fatalf("clear password: %d %s", w.Code, w.Body.String())
	}
	if dto = decode[core.NodeDTO](t, w); dto.HasBMCPassword {
		t.Fatalf("node still reports a password after clear: %+v", dto)
	}
	stored, err = st.GetNodeByID(ctx, node.ID)
	if err != nil || stored.BMCPassword != "" {
		t.Fatalf("stored password after clear = %q, err = %v", stored.BMCPassword, err)
	}
}

// assertBMCSecretNotExposed checks both the raw secret and the write-only JSON
// key anywhere in a response (including list envelopes and raw core.Node ready
// responses). has_bmc_password is intentionally allowed.
func assertBMCSecretNotExposed(t *testing.T, w *httptest.ResponseRecorder, password string) {
	t.Helper()
	body := w.Body.Bytes()
	if password != "" && strings.Contains(string(body), password) {
		t.Fatalf("response contains BMC password: %s", body)
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode response for password-key check: %v; body=%s", err, body)
	}
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if _, ok := value["bmc_password"]; ok {
				t.Errorf("response contains bmc_password key: %s", body)
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(payload)
}

type capturedPluginNodeHook struct {
	event string
	node  core.PluginNodeContext
}

// waitPluginNodeHook waits for one asynchronously delivered node-scoped hook.
// Each trigger in TestPluginLifecycleHookTriggers is waited on before the next
// one is started, so a failure cannot be hidden by a later event.
func waitPluginNodeHook(t *testing.T, hooks <-chan capturedPluginNodeHook, event string) core.PluginNodeContext {
	t.Helper()
	select {
	case got := <-hooks:
		if got.event != event {
			t.Fatalf("hook event = %q, want %q", got.event, event)
		}
		return got.node
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s hook", event)
		return core.PluginNodeContext{}
	}
}

func TestPluginLifecycleHookTriggers(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	hooks := make(chan capturedPluginNodeHook, 16)
	companion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var nodeContext core.PluginNodeContext
		if err := json.NewDecoder(r.Body).Decode(&nodeContext); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		hooks <- capturedPluginNodeHook{
			event: strings.TrimPrefix(r.URL.Path, "/hooks/"),
			node:  nodeContext,
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer companion.Close()

	svc := plugins.New(st)
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("start plugin service: %v", err)
	}
	defer func() { _ = svc.Close() }()
	_, err := svc.Register(ctx, core.RegisterPluginRequest{
		Name:         "hook-recorder",
		Version:      "1.0.0",
		CallbackURL:  companion.URL,
		Capabilities: []core.PluginCapabilityDTO{},
		Hooks: []string{
			plugins.HookNodeDiscovered,
			plugins.HookNodeBooting,
			plugins.HookNodeOnline,
			plugins.HookNodeOffline,
			plugins.HookNodeUpdated,
			plugins.HookNodeDeleted,
			plugins.HookClusterAssigned,
		},
	})
	if err != nil {
		t.Fatalf("register hook plugin: %v", err)
	}

	ts := newTestAPIServer(t, newTestServer(t, st, newTestBus(t), WithPlugins(svc)))
	const mac = "aa:bb:cc:dd:ee:42"
	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	nodeID := decode[core.CheckinResponse](t, w).NodeID
	if got := waitPluginNodeHook(t, hooks, plugins.HookNodeDiscovered); got.NodeID != nodeID {
		t.Fatalf("discovered node ID = %q, want %q", got.NodeID, nodeID)
	}

	// A selected image makes the next iPXE request an image script and moves
	// the discovering node to booting before the hook is emitted.
	img := createReadyImage(t, st, "plugin-image", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("iPXE: %d %s", w.Code, w.Body.String())
	}
	if got := waitPluginNodeHook(t, hooks, plugins.HookNodeBooting); got.NodeID != nodeID || got.Status != core.StatusBooting {
		t.Fatalf("booting context = %+v", got)
	}

	w = request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{
		IP: "192.0.2.42", Image: img.Name,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("ready: %d %s", w.Code, w.Body.String())
	}
	if got := waitPluginNodeHook(t, hooks, plugins.HookNodeOnline); got.NodeID != nodeID || got.Status != core.StatusOnline {
		t.Fatalf("online context = %+v", got)
	}

	hostname := "plugin-node-updated"
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+nodeID, core.PatchNodeRequest{Hostname: &hostname})
	if w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body.String())
	}
	if got := waitPluginNodeHook(t, hooks, plugins.HookNodeUpdated); got.Hostname != hostname {
		t.Fatalf("updated context hostname = %q, want %q", got.Hostname, hostname)
	}

	cluster, err := st.CreateCluster(ctx, core.Cluster{Name: "plugin-lab", ImageID: img.ID})
	if err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+cluster.ID+"/nodes", core.ClusterNodeRequest{
		MAC: mac, Role: core.RoleWorker,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("assign cluster: %d %s", w.Code, w.Body.String())
	}
	if got := waitPluginNodeHook(t, hooks, plugins.HookClusterAssigned); got.ClusterID != cluster.ID || got.ClusterRole != core.RoleWorker {
		t.Fatalf("cluster assignment context = %+v", got)
	}

	sweeper := NewOfflineSweeper(st, newTestBus(t)).
		WithThreshold(time.Minute).
		WithSweeperNow(func() time.Time { return time.Now().Add(time.Hour) }).
		WithOnNodeOffline(func(node core.Node) {
			svc.EmitNodeHook(plugins.HookNodeOffline, node)
		})
	flipped, err := sweeper.SweepOnce(ctx)
	if err != nil || flipped != 1 {
		t.Fatalf("sweep = %d, %v; want one offline node", flipped, err)
	}
	if got := waitPluginNodeHook(t, hooks, plugins.HookNodeOffline); got.NodeID != nodeID || got.Status != core.StatusOffline {
		t.Fatalf("offline context = %+v", got)
	}

	if err := st.SetManualTags(ctx, nodeID, []string{"#delete-snapshot"}); err != nil {
		t.Fatalf("set deletion snapshot tag: %v", err)
	}
	w = request(t, ts, http.MethodDelete, "/api/v1/nodes/"+nodeID, nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete node: %d %s", w.Code, w.Body.String())
	}
	got := waitPluginNodeHook(t, hooks, plugins.HookNodeDeleted)
	if got.NodeID != nodeID || got.MAC != mac {
		t.Fatalf("deleted context = %+v", got)
	}
	foundSnapshotTag := false
	for _, tag := range got.Tags {
		if tag == "#delete-snapshot" {
			foundSnapshotTag = true
		}
	}
	if !foundSnapshotTag {
		t.Fatalf("deleted context lost pre-delete tags: %+v", got.Tags)
	}
}
