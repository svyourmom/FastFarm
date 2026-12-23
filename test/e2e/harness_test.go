// Package e2e holds the Wave 3B integration E2E suite (docs/WORK_PLAN.md
// §4 Track 3B): a full-stack test of the 7-step node lifecycle, a
// startup-banner subprocess assertion against docs/GETTING_STARTED.md, and a
// source-level contract audit of the API/DTO/route/DDL surfaces.
//
// Design: Docker is NOT required. The suite mirrors cmd/fastfarm/main.go's
// wiring in-process — real sqlite store (temp dir), real event bus, real
// builder, real gitsync service, real embedded TFTP (ephemeral port), real
// health provider, and the real api.Server handler — and drives it over
// loopback HTTP with host-built binaries. Bootloader/discovery/image assets
// are staged as stub files in the temp data dir (the production Dockerfile
// stages the real ones; the handlers only check existence / stream bytes).
//
// Known production behaviors asserted here as-is (NOT bugs to fix, per the
// Wave 3B brief):
//
//   - builder.EnsureDefault with an empty default source returns
//     ErrNoDefaultSource and startup continues (warn-and-continue; the
//     container image ships /opt/fastfarm/default-image/Containerfile).
//   - The synthetic "default" image has no store row and an empty Arch, so
//     it never appears in image listings or selection; listings are asserted
//     against real rows only.
//   - handleReady replies with the raw core.Node JSON (not NodeDTO); the
//     audit test pins that contract explicitly.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/api"
	"github.com/svyourmom/fastfarm/internal/builder"
	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/events"
	"github.com/svyourmom/fastfarm/internal/gitsync"
	"github.com/svyourmom/fastfarm/internal/pxe"
	"github.com/svyourmom/fastfarm/internal/store"
	"github.com/svyourmom/fastfarm/web"
)

// harness is one fully wired FastFarm instance: store + bus + builder +
// gitsync + TFTP + health + API server, all on loopback ephemeral ports.
type harness struct {
	t       *testing.T
	dataDir string
	st      *store.Store
	bus     *events.Bus
	builder *builder.Builder
	git     *gitsync.Service
	tftp    *pxe.Server
	srv     *api.Server
	httpSrv *http.Server
	client  *http.Client

	baseURL string // e.g. "http://127.0.0.1:34567"
	tftpURL string // bound TFTP address ("host:port")

	// dirs mirror the production data-dir layout (cmd/fastfarm/config.go).
	bootloaderDir string
	discoveryDir  string
	imageDir      string
	defaultImgDir string
}

// newHarness boots a full FastFarm stack against t.TempDir() and registers
// teardown via t.Cleanup. It fails the test immediately on any wiring error.
func newHarness(t *testing.T) *harness {
	t.Helper()
	dataDir := t.TempDir()

	st, err := store.Open(filepath.Join(dataDir, "fastfarm.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	bus := events.New()

	bootloaderDir := filepath.Join(dataDir, "bootloaders")
	discoveryDir := filepath.Join(dataDir, "discovery")
	imageDir := filepath.Join(dataDir, "images")
	defaultImgDir := filepath.Join(imageDir, "default")
	for _, dir := range []string{bootloaderDir, discoveryDir, defaultImgDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	// Stub assets: the health provider only checks existence, and the asset
	// handler streams whatever bytes are there. Content is irrelevant to the
	// contracts under test.
	for _, f := range []string{
		filepath.Join(bootloaderDir, "undionly.kpxe"),
		filepath.Join(bootloaderDir, "ipxe.efi"),
		filepath.Join(discoveryDir, "vmlinuz"),
		filepath.Join(discoveryDir, "initrd.img"),
		filepath.Join(defaultImgDir, "vmlinuz"),
		filepath.Join(defaultImgDir, "initrd.img"),
		filepath.Join(defaultImgDir, "rootfs.squashfs"),
	} {
		if err := os.WriteFile(f, []byte("stub"), 0o644); err != nil {
			t.Fatalf("write stub asset %s: %v", f, err)
		}
	}

	// Real builder (empty default source → EnsureDefault reports
	// ErrNoDefaultSource and startup continues, exactly like a dev build).
	bld := builder.New(st,
		builder.WithDataDir(imageDir),
		builder.WithDefaultSource(""),
		builder.WithEventBus(bus),
	)

	ctx := context.Background()
	buildQueue := builder.NewQueue(st, bld,
		builder.WithQueueEventBus(bus),
		builder.WithQueueHostArch(core.HostArch()),
	)
	if err := buildQueue.Start(ctx); err != nil {
		t.Fatalf("build queue Start: %v", err)
	}
	t.Cleanup(buildQueue.Close)

	// Real gitsync service with the same post-sync pending-pin and demand
	// reconciliation order as cmd/fastfarm/main.go. The server is assigned
	// before any test registers a repository and triggers a sync.
	var srv *api.Server
	gs := gitsync.New(st,
		gitsync.WithEventBus(bus),
		gitsync.WithWorkDir(filepath.Join(dataDir, "git")),
		gitsync.WithOnSyncComplete(func(ctx context.Context, synced []core.Image) {
			if srv == nil {
				return
			}
			if err := srv.ResolvePendingPinsForImages(ctx, synced); err != nil {
				t.Logf("api: resolve pending inventory pins after Git sync: %v", err)
			}
			srv.ReconcilePendingBuilds(ctx)
		}),
	)
	if err := gs.Start(ctx); err != nil {
		t.Fatalf("gitsync.Start: %v", err)
	}
	t.Cleanup(gs.Stop)

	// Real embedded TFTP on an ephemeral port (main.go binds :69; port 69
	// needs root and is not assertable here — the TFTP *server* contract is
	// covered by internal/pxe unit tests, this instance proves the wiring).
	tftp := pxe.NewServer(pxe.Config{Addr: "127.0.0.1:0", Root: bootloaderDir})
	if err := tftp.Start(); err != nil {
		t.Fatalf("tftp.Start: %v", err) // a bind failure on 127.0.0.1:0 is a real bug
	}
	t.Cleanup(func() { _ = tftp.Close() })
	if tftp.Addr() == "" {
		t.Fatalf("tftp did not report a bound address")
	}

	// Real health provider wired like main.go, but with a live HTTP probe
	// against the actual bound port (filled in below via closure).
	h := &harness{
		t:             t,
		dataDir:       dataDir,
		st:            st,
		bus:           bus,
		builder:       bld,
		git:           gs,
		tftp:          tftp,
		tftpURL:       tftp.Addr(),
		bootloaderDir: bootloaderDir,
		discoveryDir:  discoveryDir,
		imageDir:      imageDir,
		defaultImgDir: defaultImgDir,
	}

	// Bind HTTP first (like main.go) so the base URL is known before the
	// health provider and API server are constructed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpPort := ln.Addr().(*net.TCPAddr).Port
	h.baseURL = fmt.Sprintf("http://127.0.0.1:%d", httpPort)

	health := pxe.NewHealthProvider(pxe.HealthConfig{
		Interface: "lo", // harness stands in for auto-detection
		IPAddress: "127.0.0.1",
		TFTP:      tftp,
		HTTP: func() core.ServiceStatus {
			// Live dial probe mirroring main.go (Wave 3.5): the listener
			// is bound before Serve, so a successful connect means the
			// port really accepts connections.
			conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				return core.ServiceStatus{State: core.StateListening, Addr: ln.Addr().String(), Error: err.Error()}
			}
			_ = conn.Close()
			return core.ServiceStatus{State: core.StateReachable, Addr: ln.Addr().String()}
		},
		BootloaderDir:   bootloaderDir,
		DiscoveryDir:    discoveryDir,
		DefaultImageDir: defaultImgDir,
		Counters:        h.counters,
	})

	srv = api.NewServer(st, bus,
		api.WithBuilder(bld),
		api.WithBuildQueue(buildQueue),
		api.WithHostArch(core.HostArch()),
		api.WithHealth(health),
		api.WithWebFS(web.FS()),
		api.WithImageDir(imageDir),
		api.WithDiscoveryDir(discoveryDir),
		api.WithGitSync(gs),
		api.WithBaseURL(h.baseURL),
	)
	h.srv = srv

	h.httpSrv = &http.Server{Handler: h.srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	h.client = &http.Client{Timeout: 10 * time.Second}
	go func() { _ = h.httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.httpSrv.Shutdown(shutdownCtx)
	})

	return h
}

// counters wires the API-track request counters into the health payload
// (Server.Counters leaves TFTPRequests to the caller, exactly as
// internal/pxe/health.go documents).
func (h *harness) counters() core.PXECounters {
	c := h.srv.Counters()
	c.TFTPRequests = h.tftp.RequestsServed()
	return c
}

// url joins the harness base URL with an API path.
func (h *harness) url(path string) string { return h.baseURL + path }

// --- HTTP helpers (fail-fast, JSON-typed) -----------------------------------

// req performs a request and returns the response with the body fully read.
func (h *harness) req(method, path string, body any) (*http.Response, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal request body: %v", err)
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, h.url(path), rdr)
	if err != nil {
		h.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read body %s %s: %v", method, path, err)
	}
	return resp, data
}

// getJSON performs GET and decodes the JSON body into out (map or struct).
func (h *harness) getJSON(path string, out any) *http.Response {
	h.t.Helper()
	resp, data := h.req(http.MethodGet, path, nil)
	if err := json.Unmarshal(data, out); err != nil {
		h.t.Fatalf("GET %s: decode response: %v (body: %s)", path, err, data)
	}
	return resp
}

// postJSON performs POST with a JSON body and decodes the reply into out.
func (h *harness) postJSON(path string, body, out any) *http.Response {
	h.t.Helper()
	resp, data := h.req(http.MethodPost, path, body)
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			h.t.Fatalf("POST %s: decode response: %v (body: %s)", path, err, data)
		}
	}
	return resp
}

// getRaw performs GET and returns status + raw body (for non-JSON checks).
func (h *harness) getRaw(path string) (int, string) {
	h.t.Helper()
	resp, data := h.req(http.MethodGet, path, nil)
	return resp.StatusCode, string(data)
}

// fetchURL performs GET against an absolute URL (asset URLs handed out by
// checkin are absolute, rooted at the base URL).
func (h *harness) fetchURL(rawURL string) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		h.t.Fatalf("new request %s: %v", rawURL, err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read body %s: %v", rawURL, err)
	}
	return resp, data
}

// --- Event capture -----------------------------------------------------------

// eventLog collects events from a bus subscriber. Because Bus.Subscribe
// delivers the ring-buffer snapshot first, events published before the
// subscriber was created are still observed — assertions are deterministic
// without sleeps.
type eventLog struct {
	sub core.Subscriber
	mu  sync.Mutex
	evs []core.Event
}

func (h *harness) subscribe() *eventLog {
	h.t.Helper()
	el := &eventLog{sub: h.bus.Subscribe()}
	h.t.Cleanup(func() { _ = el.sub.Close() })
	go func() {
		for ev := range el.sub.Events() {
			el.mu.Lock()
			el.evs = append(el.evs, ev)
			el.mu.Unlock()
		}
	}()
	return el
}

// waitFor blocks until at least n events of the given type have been
// observed and returns them (polling with a 2s deadline; Bus.Publish fans
// out synchronously, so in practice the first poll already sees them).
func (el *eventLog) waitFor(n int, typ core.EventType) []core.Event {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		el.mu.Lock()
		var matched []core.Event
		for _, ev := range el.evs {
			if ev.Type == typ {
				matched = append(matched, ev)
			}
		}
		el.mu.Unlock()
		if len(matched) >= n {
			return matched
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

// ofType returns every observed event of the given type.
func (el *eventLog) ofType(typ core.EventType) []core.Event {
	el.mu.Lock()
	defer el.mu.Unlock()
	var out []core.Event
	for _, ev := range el.evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

// all returns a snapshot of every observed event.
func (el *eventLog) all() []core.Event {
	el.mu.Lock()
	defer el.mu.Unlock()
	return append([]core.Event(nil), el.evs...)
}
