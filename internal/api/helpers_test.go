package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/events"
	"github.com/svyourmom/fastfarm/internal/store"
)

// openTestStore opens a real migrated SQLite store in a temp directory
// (integration tests run against the real store on purpose — it is a frozen,
// merged dependency).
func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// newTestBus creates a fresh event bus. The bus spawns no goroutines, so
// there is nothing to tear down; SSE subscribers are closed by their handlers
// when the test server shuts down.
func newTestBus(t *testing.T) *events.Bus {
	t.Helper()
	return events.New()
}

// newTestServer builds a Server with temp asset dirs and a short SSE
// heartbeat, applying the caller's options on top.
func newTestServer(t *testing.T, st core.Store, bus core.EventBus, opts ...Option) *Server {
	t.Helper()
	srv := NewServer(st, bus, opts...)
	t.Cleanup(srv.Close)
	srv.imageDir = t.TempDir()
	srv.sourcesDir = t.TempDir()
	srv.discoveryDir = t.TempDir()
	srv.sseHeartbeat = 20 * time.Millisecond
	return srv
}

// newTestAPIServer spins up an httptest server around the mux and returns it
// with cleanup registered.
func newTestAPIServer(t *testing.T, srv *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// request performs a real HTTP round trip against ts and records the
// response (status + body) in a ResponseRecorder.
func request(t *testing.T, ts *httptest.Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	w := httptest.NewRecorder()
	// WriteHeader (not a bare Code assignment) is required: ResponseRecorder
	// rewrites Code to 200 on the first body Write unless the header is
	// marked written.
	w.WriteHeader(resp.StatusCode)
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return w
}

// decode unmarshals a JSON response body into v.
func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	return v
}

// rawRequest performs a real HTTP round trip with a pre-serialized body and
// optional extra headers.
func rawRequest(t *testing.T, ts *httptest.Server, method, path, rawBody string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if rawBody != "" {
		rdr = strings.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	w := httptest.NewRecorder()
	w.WriteHeader(resp.StatusCode) // see request(): bare Code assignment gets reset by Write
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return w
}

// requestRaw performs a request with a raw (pre-serialized) body.
func requestRaw(t *testing.T, ts *httptest.Server, method, path, rawBody string) *httptest.ResponseRecorder {
	t.Helper()
	return rawRequest(t, ts, method, path, rawBody, nil)
}

// requestHeader performs a request with extra headers.
func requestHeader(t *testing.T, ts *httptest.Server, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return rawRequest(t, ts, method, path, "", headers)
}

// createImage creates an image row through the real store.
func createImage(t *testing.T, st core.Store, img core.Image) *core.Image {
	t.Helper()
	created, err := st.CreateImage(context.Background(), img)
	if err != nil {
		t.Fatalf("CreateImage %q: %v", img.Name, err)
	}
	return created
}

// createReadyImage creates an enabled, build-ready image (selection-eligible).
func createReadyImage(t *testing.T, st core.Store, name string, tags []core.ImageTag) *core.Image {
	t.Helper()
	return createImage(t, st, core.Image{
		Name:        name,
		Arch:        "x86_64",
		BuildStatus: core.BuildReady,
		Enabled:     true,
		Source:      core.SourceUI,
		Tags:        tags,
	})
}

// --- SSE reading ----------------------------------------------------------------

// sseClient reads frames from an SSE response.
type sseClient struct {
	t      *testing.T
	resp   *http.Response
	lines  chan string
	cancel context.CancelFunc
}

// openSSE connects to the server's /api/v1/events endpoint.
func openSSE(t *testing.T, ts *httptest.Server) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("sse request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatalf("sse connect: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = resp.Body.Close()
	})
	c := &sseClient{t: t, resp: resp, lines: make(chan string, 256), cancel: cancel}
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			c.lines <- sc.Text()
		}
		close(c.lines)
	}()
	return c
}

// Event waits up to timeout for the next data frame and decodes it. Comment
// frames (": heartbeat") are skipped.
func (c *sseClient) Event(timeout time.Duration) (core.Event, bool) {
	c.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				return core.Event{}, false
			}
			if len(line) < 6 || line[:6] != "data: " {
				continue // comment frames and blanks
			}
			var ev core.Event
			if err := json.Unmarshal([]byte(line[6:]), &ev); err != nil {
				c.t.Fatalf("decode sse frame %q: %v", line, err)
			}
			return ev, true
		case <-deadline:
			return core.Event{}, false
		}
	}
}

// Heartbeat waits up to timeout for a comment (keep-alive) frame. Data frames
// seen on the way are dropped — use one connection per assertion style.
func (c *sseClient) Heartbeat(timeout time.Duration) bool {
	c.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				return false
			}
			if len(line) > 0 && line[0] == ':' {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// --- fakes for adapters unavailable in this worktree ------------------------------

// fakeBuilder is the core.ImageBuilder fake (internal/builder is Track 2A and
// not present in this worktree).
type fakeBuilder struct {
	mu      sync.Mutex
	buildFn func(ctx context.Context, img core.Image, onLog func(line string)) error
	entered chan struct{} // signalled when Build starts (nil = don't signal)
	release chan struct{} // Build waits on this before returning (nil = don't wait)
	builds  int           // number of Build invocations
	ensureN int
	ensureF func(ctx context.Context) (*core.Image, error)
}

var _ core.ImageBuilder = (*fakeBuilder)(nil)

func (b *fakeBuilder) Build(ctx context.Context, img core.Image, onLog func(line string)) error {
	b.mu.Lock()
	b.builds++
	b.mu.Unlock()
	if b.entered != nil {
		select {
		case b.entered <- struct{}{}:
		default:
		}
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.mu.Lock()
	fn := b.buildFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, img, onLog)
	}
	return nil
}

func (b *fakeBuilder) EnsureDefault(ctx context.Context) (*core.Image, error) {
	b.mu.Lock()
	b.ensureN++
	fn := b.ensureF
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil, nil
}

// buildCount reports how many Build invocations the fake has seen.
func (b *fakeBuilder) buildCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.builds
}

// fakeGitSyncer records Sync calls (*gitsync.Service satisfies the same
// interface in production wiring).
type fakeGitSyncer struct {
	mu     sync.Mutex
	calls  []string
	errFor map[string]error
	syncFn func(repoID string) error
}

var _ GitSyncer = (*fakeGitSyncer)(nil)

func (f *fakeGitSyncer) Sync(_ context.Context, repoID string) error {
	f.mu.Lock()
	f.calls = append(f.calls, repoID)
	err := f.errFor[repoID]
	fn := f.syncFn
	f.mu.Unlock()
	if fn != nil {
		err = fn(repoID)
	}
	return err
}

func (f *fakeGitSyncer) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// SetErr makes Sync fail for the given repo (initializes the map lazily).
func (f *fakeGitSyncer) SetErr(repoID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.errFor == nil {
		f.errFor = make(map[string]error)
	}
	f.errFor[repoID] = err
}

// waitFor polls cond until it returns true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}
