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

type inventoryRecordingStore struct {
	core.Store
	mu      sync.Mutex
	applied [][]core.InventoryNodeUpsert
}

func (s *inventoryRecordingStore) ApplyInventoryImport(ctx context.Context, entries []core.InventoryNodeUpsert) ([]core.Node, error) {
	s.mu.Lock()
	s.applied = append(s.applied, append([]core.InventoryNodeUpsert(nil), entries...))
	s.mu.Unlock()
	return s.Store.ApplyInventoryImport(ctx, entries)
}

func (s *inventoryRecordingStore) appliedCalls() [][]core.InventoryNodeUpsert {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]core.InventoryNodeUpsert(nil), s.applied...)
}

func TestInventoryImportHooksAndWritesSkipUnchangedNodes(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	const (
		unchangedMAC = "aa:bb:cc:dd:ee:50"
		updatedMAC   = "aa:bb:cc:dd:ee:51"
		createdMAC   = "aa:bb:cc:dd:ee:52"
	)
	if _, err := st.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{
		{MAC: unchangedMAC, Hostname: "same", ManualTags: []string{"#same"}},
		{MAC: updatedMAC, Hostname: "before"},
	}); err != nil {
		t.Fatal(err)
	}

	type receivedHook struct {
		path string
		node core.PluginNodeContext
	}
	hooks := make(chan receivedHook, 4)
	companion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var node core.PluginNodeContext
		if err := json.NewDecoder(r.Body).Decode(&node); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		hooks <- receivedHook{path: r.URL.Path, node: node}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(companion.Close)

	svc := plugins.New(st, plugins.WithHookClient(companion.Client()))
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if _, err := st.UpsertPlugin(ctx, core.Plugin{
		Name: "inventory-hook-test", Version: "1", CallbackURL: companion.URL,
		Hooks: []string{plugins.HookNodeUpdated}, LastSeenAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	recorder := &inventoryRecordingStore{Store: st}
	srv := newTestServer(t, recorder, newTestBus(t), WithPlugins(svc))
	ts := newTestAPIServer(t, srv)
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:50
    hostname: same
    manual_tags: ["#same"]
  - mac: aa:bb:cc:dd:ee:51
    hostname: after
  - mac: aa:bb:cc:dd:ee:52
    hostname: created
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	result := decode[core.InventoryImportResultDTO](t, w)
	if result.Created != 1 || result.Updated != 1 || result.Unchanged != 1 {
		t.Errorf("import counts = %+v", result)
	}
	calls := recorder.appliedCalls()
	if len(calls) != 1 || len(calls[0]) != 2 {
		t.Fatalf("store apply calls = %+v, want one call with only changed rows", calls)
	}
	for _, entry := range calls[0] {
		if entry.MAC == unchangedMAC {
			t.Errorf("unchanged node was rewritten: %+v", entry)
		}
	}

	seen := make(map[string]bool)
	for len(seen) < 2 {
		select {
		case hook := <-hooks:
			if hook.path != "/hooks/node.updated" {
				t.Errorf("hook path = %q", hook.path)
			}
			seen[hook.node.MAC] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for hooks; got %v", seen)
		}
	}
	if !seen[updatedMAC] || !seen[createdMAC] || seen[unchangedMAC] {
		t.Errorf("hook recipients = %v, want updated and created only", seen)
	}
	select {
	case extra := <-hooks:
		t.Errorf("unexpected extra hook for %s", extra.node.MAC)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestInventoryParserErrorsNeverReflectPasswordSecrets(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "block scalar",
			body: "version: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:60\n    bmc:\n      password: |-\n        block-canary\n      broken: [\n",
		},
		{
			name: "escaped password key",
			body: "version: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:60\n    bmc:\n      \"pass\\x77ord\": \"escaped-canary\"\n      broken: [\n",
		},
		{
			name: "malformed second document",
			body: "version: 1\nnodes: []\n---\nversion: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:60\n    bmc:\n      password: second-canary\n      broken: [\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := openTestStore(t)
			srv := newTestServer(t, st, newTestBus(t))
			ts := newTestAPIServer(t, srv)
			w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", tt.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "canary") {
				t.Errorf("parser response disclosed a password canary: %s", w.Body.String())
			}
			result := decode[core.InventoryImportResultDTO](t, w)
			if len(result.Errors) == 0 {
				t.Errorf("validation errors missing: %+v", result)
			}
			nodes, err := st.ListNodes(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != 0 {
				t.Errorf("invalid apply wrote nodes: %+v", nodes)
			}
		})
	}
}

func TestInventoryDisabledPreseededNodeExitsPXE(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	const mac = "aa:bb:cc:dd:ee:61"
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:61
    hostname: disabled-preseeded
    disabled: true
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe?arch=x86_64", nil)
	if w.Code != http.StatusOK || w.Body.String() != "#!ipxe\nexit" {
		t.Errorf("disabled pre-seeded boot = %d %q, want exit script", w.Code, w.Body.String())
	}
}

func TestInventoryPreseededPinDemandAndPatchPrecedence(t *testing.T) {
	st := openTestStore(t)
	builder := newOndemandTestBuilder()
	srv := newTestServer(t, st, newTestBus(t), WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()
	desired := createOnDemandImage(t, st, "preseeded-desired", core.BuildPending)
	patched := createOnDemandImage(t, st, "preseeded-patched", core.BuildPending)
	unused := createOnDemandImage(t, st, "preseeded-unused", core.BuildPending)
	ready := createReadyImage(t, st, "preseeded-ready", nil)
	builder.hold(desired.ID)
	builder.hold(patched.ID)

	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:70
    pinned_image: preseeded-desired
  - mac: aa:bb:cc:dd:ee:71
    pinned_image: stale-pending
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	result := decode[core.InventoryImportResultDTO](t, w)
	if len(result.BuildsQueued) != 1 || result.BuildsQueued[0] != desired.Name {
		t.Errorf("queued builds = %v, want only %s", result.BuildsQueued, desired.Name)
	}
	waitForBuild(t, builder, desired.ID)
	if srv.buildQueue.IsQueued(unused.ID) {
		t.Error("unused pending image was queued")
	}

	node, err := st.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:71")
	if err != nil {
		t.Fatal(err)
	}
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, map[string]any{"pinned_image_id": patched.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("pin pre-seeded node: %d %s", w.Code, w.Body.String())
	}
	node, err = st.GetNodeByMAC(ctx, node.MAC)
	if err != nil {
		t.Fatal(err)
	}
	if node.PinnedImageID != patched.ID || node.PendingPinnedImage != "" {
		t.Errorf("explicit pin did not replace pending pin: %+v", node)
	}
	if !srv.buildQueue.IsQueued(patched.ID) {
		t.Error("explicit pin on pre-seeded node did not queue its pending image")
	}

	const explicitPending = "operator-pending"
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, map[string]any{
		"pinned_image_id": ready.ID, "pending_pinned_image": explicitPending,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("explicit patch precedence: %d %s", w.Code, w.Body.String())
	}
	node, _ = st.GetNodeByMAC(ctx, node.MAC)
	if node.PinnedImageID != ready.ID || node.PendingPinnedImage != explicitPending {
		t.Errorf("explicit pending field was not honored: %+v", node)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/nodes", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list nodes: %d", w.Code)
	}
	list := decode[core.NodeListResponse](t, w)
	var found bool
	for _, dto := range list.Nodes {
		if dto.ID == node.ID {
			found = true
			if dto.PendingPinnedImage != explicitPending || dto.PinnedImageName != ready.Name {
				t.Errorf("list DTO pending/pin = %+v", dto)
			}
		}
	}
	if !found {
		t.Error("patched node missing from list DTO")
	}

	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, map[string]any{"pinned_image_id": ""})
	if w.Code != http.StatusOK {
		t.Fatalf("clear concrete pin: %d %s", w.Code, w.Body.String())
	}
	node, _ = st.GetNodeByMAC(ctx, node.MAC)
	if node.PinnedImageID != "" || node.PendingPinnedImage != "" {
		t.Errorf("concrete pin patch did not clear pending pin: %+v", node)
	}
}

func TestInventoryReconcileQueuesOnlyPreseededExplicitPin(t *testing.T) {
	st := openTestStore(t)
	builder := newOndemandTestBuilder()
	srv := newTestServer(t, st, newTestBus(t), WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ctx := context.Background()
	desired := createOnDemandImage(t, st, "reconcile-preseeded", core.BuildPending)
	unused := createOnDemandImage(t, st, "reconcile-unused", core.BuildPending)
	if _, err := st.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{{MAC: "aa:bb:cc:dd:ee:72", PinnedImageID: desired.ID}}); err != nil {
		t.Fatal(err)
	}

	srv.ReconcilePendingBuilds(ctx)
	waitForBuild(t, builder, desired.ID)
	if srv.buildQueue.IsQueued(unused.ID) {
		t.Error("unused image was queued during reconciliation")
	}
	stored, err := st.GetImageByID(ctx, unused.ID)
	if err != nil || stored.BuildStatus != core.BuildPending {
		t.Errorf("unused image = %+v, err=%v; want pending", stored, err)
	}
}

func TestInventoryDisabledPendingPinBindsWithoutBuildDemand(t *testing.T) {
	st := openTestStore(t)
	builder := newOndemandTestBuilder()
	srv := newTestServer(t, st, newTestBus(t), WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:74
    pinned_image: disabled-future-image
    disabled: true
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{
		"name": "disabled-future-image", "arch": core.ArchX86_64, "oci_ref": "example.invalid/disabled-future:latest",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create image: %d %s", w.Code, w.Body.String())
	}
	created := decode[core.ImageDTO](t, w)
	node, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:dd:ee:74")
	if err != nil {
		t.Fatal(err)
	}
	if node.PinnedImageID != created.ID || node.PendingPinnedImage != "" || node.Status != core.StatusDisabled {
		t.Errorf("disabled pending pin did not bind cleanly: %+v", node)
	}
	time.Sleep(100 * time.Millisecond)
	if got := builder.builds(); len(got) != 0 {
		t.Errorf("disabled node triggered builds: %v", got)
	}
}

func TestInventoryImportDoesNotClaimFailedQueueEnqueue(t *testing.T) {
	st := openTestStore(t)
	builder := newOndemandTestBuilder()
	srv := newTestServer(t, st, newTestBus(t), WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	img := createOnDemandImage(t, st, "queue-closed-image", core.BuildPending)
	srv.buildQueue.Close()
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:73
    pinned_image: queue-closed-image
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("apply with closed queue: %d %s", w.Code, w.Body.String())
	}
	result := decode[core.InventoryImportResultDTO](t, w)
	if len(result.BuildsQueued) != 0 {
		t.Errorf("failed enqueue was reported as queued: %v", result.BuildsQueued)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0].Message, "could not be queued") {
		t.Errorf("queue failure warning = %+v", result.Warnings)
	}
	node, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:dd:ee:73")
	if err != nil || node.PinnedImageID != img.ID {
		t.Errorf("node import did not commit despite queue failure: node=%+v err=%v", node, err)
	}
}
