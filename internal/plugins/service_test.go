package plugins

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// memoryStore implements the store methods used by Service. The embedded
// core.Store deliberately leaves unrelated methods nil: a test that accidentally
// calls one fails instead of silently testing a different persistence path.
type memoryStore struct {
	core.Store
	mu      sync.Mutex
	plugins map[string]core.Plugin
	nodes   map[string]core.Node
	tags    map[string][]core.NodeTag
	images  map[string]core.Image
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		plugins: make(map[string]core.Plugin),
		nodes:   make(map[string]core.Node),
		tags:    make(map[string][]core.NodeTag),
		images:  make(map[string]core.Image),
	}
}

func (s *memoryStore) UpsertPlugin(_ context.Context, p core.Plugin) (*core.Plugin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	p.UpdatedAt = time.Now()
	s.plugins[p.Name] = p
	copy := p
	return &copy, nil
}

func (s *memoryStore) GetPluginByName(_ context.Context, name string) (*core.Plugin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.plugins[name]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &p, nil
}

func (s *memoryStore) ListPlugins(_ context.Context) ([]core.Plugin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.plugins))
	for name := range s.plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]core.Plugin, 0, len(names))
	for _, name := range names {
		out = append(out, s.plugins[name])
	}
	return out, nil
}

func (s *memoryStore) DeletePlugin(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.plugins[name]; !ok {
		return sql.ErrNoRows
	}
	delete(s.plugins, name)
	return nil
}

func (s *memoryStore) GetNodeByID(_ context.Context, id string) (*core.Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &n, nil
}

func (s *memoryStore) GetNodeByMAC(_ context.Context, mac string) (*core.Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		if n.MAC == mac {
			copy := n
			return &copy, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (s *memoryStore) ListNodeTags(_ context.Context, nodeID string) ([]core.NodeTag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]core.NodeTag{}, s.tags[nodeID]...), nil
}

func (s *memoryStore) GetImageByID(_ context.Context, id string) (*core.Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img, ok := s.images[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &img, nil
}

func (s *memoryStore) addNode(n core.Node) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes[n.ID] = n
}

func (s *memoryStore) addImage(img core.Image) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.images[img.ID] = img
}

func (s *memoryStore) setTags(nodeID string, tags ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]core.NodeTag, 0, len(tags))
	for _, tag := range tags {
		rows = append(rows, core.NodeTag{NodeID: nodeID, Tag: tag, Source: core.TagManual})
	}
	s.tags[nodeID] = rows
}

func testNode() core.Node {
	return core.Node{
		ID: "node-test", MAC: "aa:bb:cc:dd:ee:ff", Hostname: "gpu-01",
		Arch: "x86_64", Status: core.StatusOnline, IPAddress: "192.168.10.50",
		BMCIP: "192.168.10.150", BMCUser: "root", BMCPassword: "calvin",
		PinnedImageID: "image-pin", LastBootedImageID: "image-last",
		ClusterID: "cl-prod", ClusterRole: core.RoleWorker,
	}
}

func testCapability(id string, scope core.PluginScope, params ...core.PluginParamDTO) core.PluginCapabilityDTO {
	return core.PluginCapabilityDTO{ID: id, Label: id, Scope: scope, Params: params}
}

func registerTestPlugin(t *testing.T, svc *Service, req core.RegisterPluginRequest) core.PluginDTO {
	t.Helper()
	dto, err := svc.Register(context.Background(), req)
	if err != nil {
		t.Fatalf("Register(%s): %v", req.Name, err)
	}
	return dto
}

type capturedPluginRequest struct {
	path string
	body []byte
}

func captureServer(t *testing.T, status int, response string) (*httptest.Server, <-chan capturedPluginRequest) {
	t.Helper()
	requests := make(chan capturedPluginRequest, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read plugin request: %v", err)
		}
		requests <- capturedPluginRequest{path: r.URL.Path, body: body}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(server.Close)
	return server, requests
}

func receivePluginRequest(t *testing.T, requests <-chan capturedPluginRequest) capturedPluginRequest {
	t.Helper()
	select {
	case req := <-requests:
		return req
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for plugin request")
		return capturedPluginRequest{}
	}
}

func TestServiceRegisterListTTLAndDelete(t *testing.T) {
	st := newMemoryStore()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	svc := New(st, WithNow(func() time.Time { return now }))
	req := validRegisterRequest()
	req.Capabilities = []core.PluginCapabilityDTO{}
	req.Hooks = nil

	dto := registerTestPlugin(t, svc, req)
	if dto.Status != core.PluginStatusOnline || dto.Name != req.Name || dto.CallbackURL != req.CallbackURL {
		t.Fatalf("Register() DTO = %+v", dto)
	}
	if dto.Capabilities == nil || dto.Hooks == nil {
		t.Fatal("Register() returned nil capability/hook slices")
	}

	now = now.Add(DefaultTTL)
	if got := svc.Status(core.Plugin{LastSeenAt: now.Add(-DefaultTTL)}); got != core.PluginStatusOnline {
		t.Fatalf("Status at TTL boundary = %s, want online", got)
	}
	now = now.Add(time.Nanosecond)
	if got := svc.Status(core.Plugin{LastSeenAt: now.Add(-DefaultTTL - time.Nanosecond)}); got != core.PluginStatusOffline {
		t.Fatalf("Status beyond TTL = %s, want offline", got)
	}
	listed, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 1 || listed[0].Status != core.PluginStatusOffline {
		t.Fatalf("List() = %+v, want one offline plugin", listed)
	}

	if err := svc.Delete(context.Background(), req.Name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	listed, err = svc.List(context.Background())
	if err != nil || listed == nil || len(listed) != 0 {
		t.Fatalf("List after delete = %#v, %v; want non-nil empty slice", listed, err)
	}
	if err := svc.Delete(context.Background(), req.Name); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("Delete missing error = %v, want ErrPluginNotFound", err)
	}
}

func TestProxyActionBuildsAuthoritativeNodeContextAndScopesBMC(t *testing.T) {
	for _, tt := range []struct {
		name          string
		needsBMCCreds bool
		wantBMC       bool
	}{
		{name: "credentials requested", needsBMCCreds: true, wantBMC: true},
		{name: "credentials not requested", needsBMCCreds: false, wantBMC: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, requests := captureServer(t, http.StatusOK, `{"status":"ok","profile":"raw"}`)
			st := newMemoryStore()
			node := testNode()
			st.addNode(node)
			st.setTags(node.ID, "#gpu", "#nvme")
			st.addImage(core.Image{ID: "image-pin", Name: "pinned", Arch: "x86_64"})
			st.addImage(core.Image{ID: "image-last", Name: "last-booted", Arch: "x86_64"})
			svc := New(st)
			req := core.RegisterPluginRequest{
				Name: "farmhand", Version: "1.0.0", CallbackURL: server.URL,
				NeedsBMCCreds: tt.needsBMCCreds,
				Capabilities: []core.PluginCapabilityDTO{testCapability("power.reboot", core.PluginScopeNode,
					core.PluginParamDTO{Name: "url", Label: "Image URL", Type: core.PluginParamURL, Required: true},
				)},
			}
			registerTestPlugin(t, svc, req)

			status, body, err := svc.ProxyAction(context.Background(), req.Name, "power.reboot", core.PluginActionRequest{
				NodeID: node.ID,
				Extra:  map[string]any{"url": "https://example.test/ubuntu.iso", "undeclared": "preserved"},
			})
			if err != nil || status != http.StatusOK || string(body) != `{"status":"ok","profile":"raw"}` {
				t.Fatalf("ProxyAction() = %d, %s, %v", status, body, err)
			}
			got := receivePluginRequest(t, requests)
			if got.path != "/actions/power.reboot" {
				t.Fatalf("plugin path = %q", got.path)
			}
			var contextPayload core.PluginNodeContext
			if err := json.Unmarshal(got.body, &contextPayload); err != nil {
				t.Fatalf("decode NodeContext: %v; body=%s", err, got.body)
			}
			if contextPayload.NodeID != node.ID || contextPayload.MAC != node.MAC || contextPayload.Hostname != node.Hostname ||
				contextPayload.IP != node.IPAddress || contextPayload.LastBootedImage != "last-booted" || contextPayload.PinnedImage != "pinned" ||
				contextPayload.ClusterID != node.ClusterID || contextPayload.ClusterRole != node.ClusterRole {
				t.Fatalf("NodeContext = %+v", contextPayload)
			}
			if len(contextPayload.Tags) != 2 || contextPayload.Extra["url"] != "https://example.test/ubuntu.iso" || contextPayload.Extra["undeclared"] != "preserved" {
				t.Fatalf("NodeContext tags/extra = %+v / %+v", contextPayload.Tags, contextPayload.Extra)
			}
			if tt.wantBMC {
				if contextPayload.BMC == nil || contextPayload.BMC.IP != node.BMCIP || contextPayload.BMC.Username != node.BMCUser || contextPayload.BMC.Password != node.BMCPassword {
					t.Fatalf("BMC context = %+v, want credentials", contextPayload.BMC)
				}
			} else if contextPayload.BMC != nil {
				t.Fatalf("BMC context = %+v, want omitted", contextPayload.BMC)
			}
		})
	}
}

func TestProxyActionGlobalAndMACResolution(t *testing.T) {
	server, requests := captureServer(t, http.StatusOK, `{"status":"ok"}`)
	st := newMemoryStore()
	node := testNode()
	st.addNode(node)
	svc := New(st)
	req := core.RegisterPluginRequest{
		Name: "global-plugin", Version: "1", CallbackURL: server.URL,
		Capabilities: []core.PluginCapabilityDTO{
			testCapability("cluster.refresh", core.PluginScopeGlobal),
			testCapability("node.refresh", core.PluginScopeNode),
		},
	}
	registerTestPlugin(t, svc, req)

	status, _, err := svc.ProxyAction(context.Background(), req.Name, "cluster.refresh", core.PluginActionRequest{Extra: map[string]any{"reason": "test"}})
	if err != nil || status != http.StatusOK {
		t.Fatalf("global ProxyAction() = %d, %v", status, err)
	}
	got := receivePluginRequest(t, requests)
	var global map[string]any
	if err := json.Unmarshal(got.body, &global); err != nil {
		t.Fatalf("decode global body: %v", err)
	}
	if len(global) != 1 || global["extra"].(map[string]any)["reason"] != "test" {
		t.Fatalf("global body = %s", got.body)
	}

	status, _, err = svc.ProxyAction(context.Background(), req.Name, "node.refresh", core.PluginActionRequest{MAC: "AA-BB-CC-DD-EE-FF"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("MAC ProxyAction() = %d, %v", status, err)
	}
	_ = receivePluginRequest(t, requests)
}

func TestProxyActionPreflightErrorsAndRawPluginErrors(t *testing.T) {
	server, requests := captureServer(t, http.StatusUnprocessableEntity, `{"detail":"no","extra":"untouched"}`)
	st := newMemoryStore()
	node := testNode()
	node.BMCIP = ""
	st.addNode(node)
	svc := New(st, WithNow(func() time.Time { return time.Now() }))
	req := core.RegisterPluginRequest{
		Name: "farmhand", Version: "1", CallbackURL: server.URL, NeedsBMCCreds: true,
		Capabilities: []core.PluginCapabilityDTO{testCapability("node.action", core.PluginScopeNode,
			core.PluginParamDTO{Name: "count", Label: "Count", Type: core.PluginParamNumber, Required: true},
		)},
	}
	registerTestPlugin(t, svc, req)

	tests := []struct {
		name       string
		plugin     string
		capability string
		request    core.PluginActionRequest
		wantStatus int
		wantError  error
	}{
		{"unknown plugin", "missing", "node.action", core.PluginActionRequest{NodeID: node.ID}, http.StatusNotFound, ErrPluginNotFound},
		{"unknown capability", req.Name, "missing", core.PluginActionRequest{NodeID: node.ID}, http.StatusNotFound, ErrCapabilityNotFound},
		{"missing target", req.Name, "node.action", core.PluginActionRequest{}, http.StatusBadRequest, ErrBadRequest},
		{"unknown target", req.Name, "node.action", core.PluginActionRequest{NodeID: "missing", Extra: map[string]any{"count": 1}}, http.StatusNotFound, ErrNodeNotFound},
		{"missing required param", req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID}, http.StatusBadRequest, ErrBadRequest},
		{"invalid param", req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID, Extra: map[string]any{"count": "many"}}, http.StatusBadRequest, ErrBadRequest},
		{"BMC required", req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID, Extra: map[string]any{"count": 1}}, http.StatusBadRequest, ErrBMCRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, _, err := svc.ProxyAction(context.Background(), tt.plugin, tt.capability, tt.request)
			if status != tt.wantStatus || !errors.Is(err, tt.wantError) {
				t.Fatalf("ProxyAction() = %d, %v; want %d, %v", status, err, tt.wantStatus, tt.wantError)
			}
		})
	}
	select {
	case got := <-requests:
		t.Fatalf("preflight unexpectedly contacted plugin: %+v", got)
	default:
	}

	// Use a node with BMC configured and valid params to verify that companion
	// 4xx responses and their bytes are relayed rather than rewritten.
	node.BMCIP = "192.168.10.150"
	st.addNode(node)
	status, body, err := svc.ProxyAction(context.Background(), req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID, Extra: map[string]any{"count": 1}})
	if err != nil || status != http.StatusUnprocessableEntity || string(body) != `{"detail":"no","extra":"untouched"}` {
		t.Fatalf("raw plugin error relay = %d, %s, %v", status, body, err)
	}
	_ = receivePluginRequest(t, requests)

	st.plugins[req.Name] = core.Plugin{
		Name: req.Name, Version: req.Version, CallbackURL: server.URL, NeedsBMCCreds: true,
		Capabilities: capabilitiesFromDTO(req.Capabilities), LastSeenAt: time.Now().Add(-2 * DefaultTTL),
	}
	status, _, err = svc.ProxyAction(context.Background(), req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID, Extra: map[string]any{"count": 1}})
	if status != http.StatusConflict || !errors.Is(err, ErrPluginOffline) {
		t.Fatalf("offline ProxyAction() = %d, %v; want 409/ErrPluginOffline", status, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestProxyActionTransportErrorsAndTimeout(t *testing.T) {
	st := newMemoryStore()
	node := testNode()
	st.addNode(node)
	svc := New(st, WithActionClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}))
	req := core.RegisterPluginRequest{
		Name: "farmhand", Version: "1", CallbackURL: "http://plugin.test",
		Capabilities: []core.PluginCapabilityDTO{testCapability("node.action", core.PluginScopeNode)},
	}
	registerTestPlugin(t, svc, req)
	status, _, err := svc.ProxyAction(context.Background(), req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID})
	if status != http.StatusBadGateway || !errors.Is(err, ErrBadGateway) {
		t.Fatalf("network ProxyAction() = %d, %v; want 502/ErrBadGateway", status, err)
	}

	timedOut := New(st,
		WithActionTimeout(20*time.Millisecond),
		WithActionClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}),
	)
	registerTestPlugin(t, timedOut, req)
	status, _, err = timedOut.ProxyAction(context.Background(), req.Name, "node.action", core.PluginActionRequest{NodeID: node.ID})
	if status != http.StatusGatewayTimeout || !errors.Is(err, ErrActionTimeout) {
		t.Fatalf("timeout ProxyAction() = %d, %v; want 504/ErrActionTimeout", status, err)
	}
}

func TestProxyActionRedactsCredentialsInReturnedErrorAndLog(t *testing.T) {
	const password = "calvin"
	st := newMemoryStore()
	node := testNode()
	node.BMCPassword = password
	st.addNode(node)

	var logs bytes.Buffer
	svc := New(st,
		WithActionClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("bmc.password=%s raw=%s", password, password)
		})}),
		WithLogger(log.New(&logs, "", 0)),
	)
	registerTestPlugin(t, svc, core.RegisterPluginRequest{
		Name: "farmhand", Version: "1", CallbackURL: "http://plugin.test", NeedsBMCCreds: true,
		Capabilities: []core.PluginCapabilityDTO{testCapability("node.action", core.PluginScopeNode)},
	})

	status, _, err := svc.ProxyAction(context.Background(), "farmhand", "node.action", core.PluginActionRequest{NodeID: node.ID})
	if status != http.StatusBadGateway || !errors.Is(err, ErrBadGateway) {
		t.Fatalf("ProxyAction() = %d, %v; want 502/ErrBadGateway", status, err)
	}
	if err == nil || strings.Contains(err.Error(), password) {
		t.Fatalf("returned error contains credential: %v", err)
	}
	if got := logs.String(); strings.Contains(got, password) || !strings.Contains(got, "[redacted]") {
		t.Fatalf("action log contains credentials or lacks redaction: %q", got)
	}
}

func TestEmitNodeHookDeliversOnlyOnlineSubscribersAndScopesBMC(t *testing.T) {
	authorizedServer, authorizedRequests := captureServer(t, http.StatusOK, `{}`)
	unauthorizedServer, unauthorizedRequests := captureServer(t, http.StatusOK, `{}`)
	st := newMemoryStore()
	node := testNode()
	st.addNode(node)
	st.setTags(node.ID, "#gpu")
	now := time.Now()
	st.plugins["authorized"] = core.Plugin{
		Name: "authorized", Version: "1", CallbackURL: authorizedServer.URL,
		NeedsBMCCreds: true, Capabilities: []core.PluginCapability{}, Hooks: []string{HookNodeUpdated}, LastSeenAt: now,
	}
	st.plugins["unauthorized"] = core.Plugin{
		Name: "unauthorized", Version: "1", CallbackURL: unauthorizedServer.URL,
		NeedsBMCCreds: false, Capabilities: []core.PluginCapability{}, Hooks: []string{HookNodeUpdated}, LastSeenAt: now,
	}
	st.plugins["offline"] = core.Plugin{
		Name: "offline", Version: "1", CallbackURL: authorizedServer.URL,
		Capabilities: []core.PluginCapability{}, Hooks: []string{HookNodeUpdated}, LastSeenAt: now.Add(-2 * DefaultTTL),
	}
	svc := New(st, WithNow(func() time.Time { return now }))
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Close()
	svc.EmitNodeHook(HookNodeUpdated, node)

	authorized := receivePluginRequest(t, authorizedRequests)
	unauthorized := receivePluginRequest(t, unauthorizedRequests)
	if authorized.path != "/hooks/node.updated" || unauthorized.path != "/hooks/node.updated" {
		t.Fatalf("hook paths = %q and %q", authorized.path, unauthorized.path)
	}
	var withBMC, withoutBMC core.PluginNodeContext
	if err := json.Unmarshal(authorized.body, &withBMC); err != nil {
		t.Fatalf("decode authorized hook: %v", err)
	}
	if err := json.Unmarshal(unauthorized.body, &withoutBMC); err != nil {
		t.Fatalf("decode unauthorized hook: %v", err)
	}
	if withBMC.BMC == nil || withBMC.BMC.Password != node.BMCPassword || withoutBMC.BMC != nil {
		t.Fatalf("hook BMC scoping: authorized=%+v unauthorized=%+v", withBMC.BMC, withoutBMC.BMC)
	}
}

func TestEmitNodeHookDoesNotBlockAndRedactsFailures(t *testing.T) {
	st := newMemoryStore()
	node := testNode()
	st.addNode(node)
	const password = "calvin"
	started := make(chan struct{})
	st.plugins["slow"] = core.Plugin{
		Name: "slow", Version: "1", CallbackURL: "http://plugin.test",
		Capabilities: []core.PluginCapability{}, Hooks: []string{HookNodeUpdated}, LastSeenAt: time.Now(),
	}
	var logs bytes.Buffer
	svc := New(st,
		WithHookClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			close(started)
			<-req.Context().Done()
			return nil, fmt.Errorf("bmc.password=%s", password)
		})}),
		WithHookTimeout(time.Second),
		WithLogger(log.New(&logs, "", 0)),
	)
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Close()

	emitted := make(chan struct{})
	go func() {
		svc.EmitNodeHook(HookNodeUpdated, node)
		close(emitted)
	}()
	select {
	case <-emitted:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("EmitNodeHook blocked on a slow hook")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("hook worker did not start request")
	}
	// Closing the service cancels the request context and lets the blocked
	// transport return. The error path must not expose the credential.
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := logs.String(); strings.Contains(got, password) || !strings.Contains(got, "[redacted]") {
		t.Fatalf("hook log contains credentials or lacks redaction: %q", got)
	}
}

func TestEmitImageHookPayload(t *testing.T) {
	server, requests := captureServer(t, http.StatusOK, `{}`)
	st := newMemoryStore()
	st.plugins["images"] = core.Plugin{
		Name: "images", Version: "1", CallbackURL: server.URL,
		Capabilities: []core.PluginCapability{}, Hooks: []string{HookImageReady}, LastSeenAt: time.Now(),
	}
	svc := New(st)
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Close()
	img := core.Image{ID: "image-1", Name: "ubuntu", Arch: "x86_64"}
	svc.EmitImageHook(HookImageReady, img)
	got := receivePluginRequest(t, requests)
	if got.path != "/hooks/image.ready" {
		t.Fatalf("image hook path = %q", got.path)
	}
	var payload core.PluginImageContext
	if err := json.Unmarshal(got.body, &payload); err != nil {
		t.Fatalf("decode image hook: %v", err)
	}
	if payload.ImageID != img.ID || payload.Name != img.Name || payload.Arch != img.Arch || payload.Extra == nil || len(payload.Extra) != 0 {
		t.Fatalf("image hook payload = %+v", payload)
	}
}

func TestRedactSecrets(t *testing.T) {
	tests := []struct {
		name     string
		message  string
		password string
	}{
		{name: "unquoted", message: "bmc.password=calvin; raw=calvin; bmc_password=calvin", password: "calvin"},
		{name: "double quoted spaces", message: `bmc_password="two words"`, password: "two words"},
		{name: "single quoted spaces", message: "bmc_password='two words'", password: "two words"},
		{name: "JSON quoted spaces", message: `{"bmc_password":"two words"}`, password: "two words"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactSecrets(tt.message, tt.password)
			if strings.Contains(got, tt.password) || !strings.Contains(got, "[redacted]") {
				t.Fatalf("redactSecrets() = %q", got)
			}
		})
	}
}

func TestRegisterLogsOnlyPinnedManifestChanges(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*core.RegisterPluginRequest)
		wantLog bool
	}{
		{name: "identical heartbeat"},
		{name: "version", mutate: func(req *core.RegisterPluginRequest) {
			req.Version = "1.1.0"
		}, wantLog: true},
		{name: "callback", mutate: func(req *core.RegisterPluginRequest) {
			req.CallbackURL = "http://127.0.0.1:8082"
		}, wantLog: true},
		{name: "capability count", mutate: func(req *core.RegisterPluginRequest) {
			req.Capabilities = []core.PluginCapabilityDTO{}
		}, wantLog: true},
		{name: "hooks only", mutate: func(req *core.RegisterPluginRequest) {
			req.Hooks = []string{HookNodeDeleted}
		}},
		{name: "BMC scope only", mutate: func(req *core.RegisterPluginRequest) {
			req.NeedsBMCCreds = true
		}},
		{name: "same count capability parameter", mutate: func(req *core.RegisterPluginRequest) {
			req.Capabilities[0].Params[0].Label = "Updated image"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newMemoryStore()
			var logs bytes.Buffer
			svc := New(st, WithLogger(log.New(&logs, "", 0)))
			req := validRegisterRequest()
			registerTestPlugin(t, svc, req)
			if !strings.Contains(logs.String(), "plugins: registered") {
				t.Fatalf("first registration did not log: %q", logs.String())
			}
			logs.Reset()

			if tt.mutate != nil {
				tt.mutate(&req)
			}
			registerTestPlugin(t, svc, req)
			if got := strings.Contains(logs.String(), "plugins: registered"); got != tt.wantLog {
				t.Fatalf("registration log = %t, want %t: %q", got, tt.wantLog, logs.String())
			}
		})
	}
}

func TestRegisterLogsOfflineToOnlineTransition(t *testing.T) {
	now := time.Now()
	st := newMemoryStore()
	var logs bytes.Buffer
	svc := New(st,
		WithNow(func() time.Time { return now }),
		WithTTL(time.Minute),
		WithLogger(log.New(&logs, "", 0)),
	)
	req := validRegisterRequest()
	registerTestPlugin(t, svc, req)
	logs.Reset()

	// Simulate an expired heartbeat without changing the manifest. The next
	// registration is offline -> online and must be logged by D4.
	st.mu.Lock()
	p := st.plugins[req.Name]
	p.LastSeenAt = now.Add(-2 * time.Minute)
	st.plugins[req.Name] = p
	st.mu.Unlock()
	registerTestPlugin(t, svc, req)
	if !strings.Contains(logs.String(), "plugins: registered") {
		t.Fatalf("offline-to-online transition did not log: %q", logs.String())
	}
}

func TestRegisterLogSanitizesVersion(t *testing.T) {
	st := newMemoryStore()
	var logs bytes.Buffer
	svc := New(st, WithLogger(log.New(&logs, "", 0)))
	req := validRegisterRequest()
	req.Version = "1.0.0\r\napi: forged-version"
	registerTestPlugin(t, svc, req)
	got := logs.String()
	for _, injected := range []string{"\napi: forged-version", "\r"} {
		if strings.Contains(got, injected) {
			t.Errorf("plugin log contains injected version %q: %q", injected, got)
		}
	}
	if !strings.Contains(got, "v1.0.0api: forged-version") {
		t.Fatalf("plugin log missing sanitized version: %q", got)
	}
}

func TestProxyActionRejectsOversizedResponse(t *testing.T) {
	oversized := strings.Repeat("x", maxActionResponseBytes+16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(oversized))
	}))
	defer server.Close()

	st := newMemoryStore()
	st.plugins["loud"] = core.Plugin{
		Name: "loud", Version: "1.0.0", CallbackURL: server.URL,
		Capabilities: []core.PluginCapability{{ID: "global.dump", Label: "Dump", Scope: core.PluginScopeGlobal}},
		LastSeenAt:   time.Now(),
	}
	svc := New(st)
	status, body, err := svc.ProxyAction(context.Background(), "loud", "global.dump", core.PluginActionRequest{})
	if status != http.StatusBadGateway || !errors.Is(err, ErrBadGateway) || body != nil {
		t.Fatalf("oversized response: status=%d err=%v bodyLen=%d, want 502 ErrBadGateway", status, err, len(body))
	}
}
