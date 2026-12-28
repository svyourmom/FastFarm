package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

func registerLogTestNode(t *testing.T, st core.Store, mac string) string {
	t.Helper()
	node, err := st.UpsertDiscoveredNode(context.Background(), mac, "uuid-"+mac, core.ArchX86_64)
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode: %v", err)
	}
	return node.ID
}

func TestNodeLogsValidationAndRegisteredNodeLookup(t *testing.T) {
	st := openTestStore(t)
	const mac = "52:54:00:aa:bb:80"
	registerLogTestNode(t, st, mac)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)

	tests := []struct {
		name string
		path string
		want int
	}{
		{name: "invalid mac precedes source", path: "/api/v1/nodes/not-a-mac/logs?source=invalid", want: http.StatusBadRequest},
		{name: "invalid source", path: "/api/v1/nodes/" + mac + "/logs?source=invalid", want: http.StatusBadRequest},
		{name: "unknown node", path: "/api/v1/nodes/52:54:00:aa:bb:81/logs", want: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := rawRequest(t, ts, http.MethodPost, tt.path, "log line", map[string]string{"Content-Type": "text/plain"})
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
		})
	}

	// Spoofed unknown MACs must not allocate limiter state, even after enough
	// requests to exhaust a bucket if one had incorrectly been created.
	for i := 0; i < nodeLogBurst+5; i++ {
		w := rawRequest(t, ts, http.MethodPost, "/api/v1/nodes/52:54:00:aa:bb:81/logs", "x", map[string]string{"Content-Type": "text/plain"})
		if w.Code != http.StatusNotFound {
			t.Fatalf("unknown-node request %d status = %d, want 404", i, w.Code)
		}
	}
	srv.nodeLogMu.Lock()
	buckets := len(srv.nodeLogBuckets)
	srv.nodeLogMu.Unlock()
	if buckets != 0 {
		t.Fatalf("rate-limiter buckets = %d, want 0 for unknown MACs", buckets)
	}
}

func TestNodeLogsSanitizesAndCapsOutput(t *testing.T) {
	st := openTestStore(t)
	const mac = "52:54:00:aa:bb:82"
	registerLogTestNode(t, st, mac)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	var body strings.Builder
	body.WriteString("boot\x01 message\x7f\n\r\n")
	body.WriteString("unicode\u2028 line\u2029 next\u0085 end\n")
	body.WriteString(strings.Repeat("x", maxNodeLogLineBytes+100) + "\n")
	for i := 0; i < maxNodeLogLines+5; i++ {
		fmt.Fprintf(&body, "line-%03d\n", i)
	}
	w := rawRequest(t, ts, http.MethodPost, "/api/v1/nodes/52-54-00-AA-BB-82/logs?source=k3s-agent", body.String(), map[string]string{"Content-Type": "text/plain"})
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", w.Code, w.Body.String())
	}
	got := logs.String()
	if count := strings.Count(got, "node["); count != maxNodeLogLines {
		t.Fatalf("emitted lines = %d, want %d\nlogs: %s", count, maxNodeLogLines, got)
	}
	for _, want := range []string{
		"node[" + mac + "] k3s-agent: boot message\n",
		"node[" + mac + "] k3s-agent: unicode line next end\n",
		"node[" + mac + "] k3s-agent: " + strings.Repeat("x", maxNodeLogLineBytes) + "\n",
		"line-196\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("logs missing %q", want)
		}
	}
	for _, unwanted := range []string{"\x01", "\x7f", "\u2028", "\u2029", "\u0085", "line-197\n", strings.Repeat("x", maxNodeLogLineBytes+1)} {
		if strings.Contains(got, unwanted) {
			t.Errorf("logs contain unwanted %q", unwanted)
		}
	}
}

func TestNodeLogsBodyTooLarge(t *testing.T) {
	st := openTestStore(t)
	const mac = "52:54:00:aa:bb:83"
	registerLogTestNode(t, st, mac)
	ts := newTestAPIServer(t, newTestServer(t, st, newTestBus(t)))

	w := rawRequest(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/logs", strings.Repeat("x", maxNodeLogBodyBytes+1), map[string]string{"Content-Type": "text/plain"})
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (%s)", w.Code, w.Body.String())
	}
	var response core.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Error == "" {
		t.Fatalf("error response = %q, err = %v", w.Body.String(), err)
	}
}

type failingLogReader struct{}

func (failingLogReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestNodeLogsReadError(t *testing.T) {
	st := openTestStore(t)
	const mac = "52:54:00:aa:bb:84"
	registerLogTestNode(t, st, mac)
	srv := newTestServer(t, st, newTestBus(t))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/"+mac+"/logs", failingLogReader{})
	req.SetPathValue("mac", mac)
	w := httptest.NewRecorder()
	srv.handleNodeLogs(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestNodeLogsRateLimitBurstRefillAndDeleteCleanup(t *testing.T) {
	st := openTestStore(t)
	const mac = "52:54:00:aa:bb:85"
	nodeID := registerLogTestNode(t, st, mac)
	now := time.Now()
	srv := newTestServer(t, st, newTestBus(t), WithNow(func() time.Time { return now }))
	ts := newTestAPIServer(t, srv)

	for i := 0; i < nodeLogBurst; i++ {
		w := rawRequest(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/logs", "x", map[string]string{"Content-Type": "text/plain"})
		if w.Code != http.StatusNoContent {
			t.Fatalf("burst request %d status = %d, want 204", i+1, w.Code)
		}
	}
	w := rawRequest(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/logs", "x", map[string]string{"Content-Type": "text/plain"})
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("limited status = %d, want 429 (%s)", w.Code, w.Body.String())
	}
	if got := decode[core.ErrorResponse](t, w).Error; got != "rate limit exceeded" {
		t.Fatalf("rate-limit error = %q", got)
	}

	now = now.Add(time.Second)
	w = rawRequest(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/logs", "x", map[string]string{"Content-Type": "text/plain"})
	if w.Code != http.StatusNoContent {
		t.Fatalf("request after refill status = %d, want 204", w.Code)
	}

	srv.logMu.Lock()
	srv.clusterConfigLog[mac] = "cluster|worker|false"
	srv.addonManifestLog["cluster|"+mac] = "200:digest"
	srv.logMu.Unlock()
	w = rawRequest(t, ts, http.MethodDelete, "/api/v1/nodes/"+nodeID, "", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204 (%s)", w.Code, w.Body.String())
	}
	srv.nodeLogMu.Lock()
	_, bucketExists := srv.nodeLogBuckets[mac]
	srv.nodeLogMu.Unlock()
	srv.logMu.Lock()
	_, configExists := srv.clusterConfigLog[mac]
	_, manifestExists := srv.addonManifestLog["cluster|"+mac]
	srv.logMu.Unlock()
	if bucketExists || configExists || manifestExists {
		t.Fatalf("delete left log state: bucket=%t config=%t manifest=%t", bucketExists, configExists, manifestExists)
	}
}
