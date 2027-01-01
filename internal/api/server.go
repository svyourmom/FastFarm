// Package internal/api implements FastFarm's HTTP server (Track 2C): the
// node-facing boot & discovery endpoints, the management REST API consumed by
// the embedded Web UI, the SSE Live PXE Activity Feed, asset streaming with
// Range support, and SPA serving of the embedded web/dist bundle.
//
// The server talks exclusively through the frozen ports in internal/core
// (core.Store, core.EventBus, core.ImageBuilder, core.PXEHealthProvider), so
// every adapter can be substituted in tests. Routes and wire shapes follow
// docs/DESIGN_SPEC.md §7 and internal/core/dto.go (both frozen).
//
// Routing uses the stdlib net/http ServeMux with Go 1.22+ method/wildcard
// patterns. Note: the mux does not allow a wildcard mixed with literal text
// in one path segment, so GET /boot/{mac}.ipxe is registered as the catch-all
// GET /boot/{file...} and the ".ipxe" suffix is stripped by the handler.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/svyourmom/fastfarm/internal/builder"
	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/plugins"
	"github.com/svyourmom/fastfarm/internal/unlocker"
)

// maxRequestBody bounds JSON request bodies (hardware reports are small;
// inline Containerfiles are the largest legitimate payload).
const maxRequestBody = 4 << 20 // 4 MiB

// GitSyncer is the slice of gitsync.Service the API needs to trigger a manual
// sync. *gitsync.Service satisfies it; tests may substitute a fake.
type GitSyncer interface {
	Sync(ctx context.Context, repoID string) error
}

// Server is the FastFarm HTTP server. It is safe for concurrent use; immutable
// configuration is set at construction and mutable caches are mutex-guarded.
type Server struct {
	st         core.Store
	bus        core.EventBus
	builder    core.ImageBuilder
	buildQueue *builder.Queue
	hostArch   string
	health     core.PXEHealthProvider
	gitSync    GitSyncer
	logRing    core.LogRing
	plugins    *plugins.Service
	unlocker   *unlocker.Manager

	webFS        fs.FS  // embedded SPA (nil → static serving disabled)
	baseURL      string // fixed base for absolute asset URLs ("" → derive from request Host)
	imageDir     string // /data/images fallback for images without stored artifact paths
	sourcesDir   string // /data/sources: staged inline Containerfiles (<sourcesDir>/<image_id>/)
	discoveryDir string // /data/discovery (Discovery OS vmlinuz + initrd.img)
	now          func() time.Time
	sseHeartbeat time.Duration // SSE comment-frame interval (tests shorten it)

	// Counters feed core.PXECounters via Counters (the TFTP request count is
	// overlaid by pxe.HealthProvider from the TFTP listener).
	ipxeServed     atomic.Int64
	checkins       atomic.Int64
	readyCallbacks atomic.Int64

	// ntpCache memoizes upstream SNTP probe results per server name
	// (docs/DESIGN_SPEC.md §9.8); ntpCacheTTL bounds the probe rate so UI
	// polling never blocks on a dead NTP host. Guarded by ntpMu.
	ntpMu    sync.Mutex
	ntpCache map[string]core.UpstreamNTPDTO

	// logMu guards the explicit prior-state maps used to deduplicate polling
	// endpoints. Keys and values never contain cluster tokens or request bodies.
	logMu            sync.Mutex
	clusterConfigLog map[string]string // normalized MAC -> clusterID|role|hasCP
	addonManifestLog map[string]string // clusterID|normalized MAC -> status:digest

	// nodeLogMu guards the per-MAC ingest token buckets. Buckets are allocated
	// only after the registered-node lookup succeeds.
	nodeLogMu      sync.Mutex
	nodeLogBuckets map[string]*nodeLogBucket
}

// Option configures optional Server dependencies.
type Option func(*Server)

// WithBuilder wires the OCI-to-netboot build port (internal/builder, or the
// cmd/fastfarm stub until Track 2A merges). Without it POST
// /api/v1/images/{id}/build answers 501.
func WithBuilder(b core.ImageBuilder) Option { return func(s *Server) { s.builder = b } }

// WithBuildQueue wires the serialized manual/on-demand build queue. When a
// builder is supplied without a queue, NewServer constructs one automatically
// so existing embedders retain a single-worker build path.
func WithBuildQueue(q *builder.Queue) Option {
	return func(s *Server) { s.buildQueue = q }
}

// WithHostArch sets the host architecture used when NewServer constructs an
// internal queue. Externally constructed queues should also receive
// builder.WithQueueHostArch so their Containerfile guard matches.
func WithHostArch(arch string) Option { return func(s *Server) { s.hostArch = arch } }

// WithHealth wires the PXE health provider backing GET /api/v1/pxe/health.
func WithHealth(h core.PXEHealthProvider) Option { return func(s *Server) { s.health = h } }

// WithLogRing wires the server log ring (internal/logring) backing
// GET /api/v1/logs. Without it the endpoint answers 501.
func WithLogRing(lr core.LogRing) Option { return func(s *Server) { s.logRing = lr } }

// WithGitSync wires the Git sync service backing POST /api/v1/git/sync.
func WithGitSync(g GitSyncer) Option { return func(s *Server) { s.gitSync = g } }

// WithPlugins wires the companion-plugin registry, action proxy, and lifecycle
// hook dispatcher. Without it every /api/v1/plugins route answers 501.
func WithPlugins(p *plugins.Service) Option { return func(s *Server) { s.plugins = p } }

// WithUnlocker wires the diskless NVIDIA UEFI unlocker asset manager
// (docs/PLANS/nv-uefi-unlocker.md).
func WithUnlocker(u *unlocker.Manager) Option { return func(s *Server) { s.unlocker = u } }

// WithWebFS wires the embedded SPA bundle (web.FS()). Without it, non-API
// paths answer 404 instead of serving the UI.
func WithWebFS(f fs.FS) Option { return func(s *Server) { s.webFS = f } }

// WithBaseURL fixes the base URL used for absolute asset URLs in checkin
// responses and iPXE scripts (e.g. "http://192.168.1.50:8080"). When empty,
// the URL is derived per request from the Host header.
func WithBaseURL(u string) Option { return func(s *Server) { s.baseURL = u } }

// WithImageDir sets the /data/images root used when an image row has no
// stored artifact path. Default "/data/images".
func WithImageDir(dir string) Option { return func(s *Server) { s.imageDir = dir } }

// WithSourcesDir sets the root where inline UI Containerfiles are staged
// (<sourcesDir>/<image_id>/Containerfile). Keeping sources out of imageDir
// means build cleanup (swapIntoPlace) never deletes a staged Containerfile,
// so a second build of the same image still finds its source. Default
// "/data/sources".
func WithSourcesDir(dir string) Option { return func(s *Server) { s.sourcesDir = dir } }

// WithDiscoveryDir sets the Discovery OS artifact directory served under
// /assets/discovery/. Default "/data/discovery".
func WithDiscoveryDir(dir string) Option { return func(s *Server) { s.discoveryDir = dir } }

// WithNow injects the clock (tests). Default time.Now.
func WithNow(fn func() time.Time) Option { return func(s *Server) { s.now = fn } }

// NewServer builds a Server around the frozen ports and returns it ready to
// serve via Handler.
func NewServer(st core.Store, bus core.EventBus, opts ...Option) *Server {
	s := &Server{
		st:               st,
		bus:              bus,
		now:              time.Now,
		imageDir:         "/data/images",
		sourcesDir:       "/data/sources",
		discoveryDir:     "/data/discovery",
		sseHeartbeat:     15 * time.Second,
		hostArch:         core.HostArch(),
		clusterConfigLog: make(map[string]string),
		addonManifestLog: make(map[string]string),
		nodeLogBuckets:   make(map[string]*nodeLogBucket),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.buildQueue == nil && s.builder != nil {
		s.buildQueue = builder.NewQueue(st, s.builder,
			builder.WithQueueEventBus(bus),
			builder.WithQueueHostArch(s.hostArch),
		)
	}
	return s
}

// Close drains the server's build queue. Queue.Close is idempotent, so external
// owners may also defer their own Close call during application shutdown.
func (s *Server) Close() {
	if s.buildQueue != nil {
		s.buildQueue.Close()
	}
}

// Handler builds the route table. It is safe to call more than once (each
// call returns an equivalent mux), but cmd/fastfarm calls it exactly once.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Boot & discovery (node-facing; docs/DESIGN_SPEC.md §7). The literal
	// ssh_pubkey route wins over the /boot/{file...} catch-all (Go's mux
	// prefers more specific patterns).
	mux.HandleFunc("GET /boot/ssh_pubkey", s.handleSSHPubkey)
	mux.HandleFunc("GET /boot/{mac}/unlocker.ini", s.handleUnlockerINI)
	mux.HandleFunc("GET /boot/{file...}", s.handleIPXEScript)
	mux.HandleFunc("POST /api/v1/checkin", s.handleCheckin)
	mux.HandleFunc("POST /api/v1/nodes/{mac}/ready", s.handleReady)
	mux.HandleFunc("POST /api/v1/nodes/{mac}/logs", s.handleNodeLogs)
	mux.HandleFunc("GET /assets/{image_id}/{file}", s.handleAsset)

	// Management API (Web UI / CLI-facing).
	mux.HandleFunc("GET /api/v1/pxe/health", s.handlePXEHealth)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	mux.HandleFunc("GET /api/v1/logs", s.handleLogs)
	mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	mux.HandleFunc("GET /api/v1/inventory/export", s.handleExportInventory)
	mux.HandleFunc("POST /api/v1/inventory/import", s.handleImportInventory)
	mux.HandleFunc("GET /api/v1/nodes/{id}", s.handleGetNode)
	mux.HandleFunc("PATCH /api/v1/nodes/{id}", s.handlePatchNode)
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", s.handleDeleteNode)
	mux.HandleFunc("POST /api/v1/nodes/{id}/reboot", s.handleRequestNodeReboot)
	mux.HandleFunc("DELETE /api/v1/nodes/{id}/reboot", s.handleCancelNodeReboot)
	mux.HandleFunc("GET /api/v1/images", s.handleListImages)
	mux.HandleFunc("POST /api/v1/images", s.handleCreateImage)
	mux.HandleFunc("PATCH /api/v1/images/{id}", s.handleUpdateImage)
	mux.HandleFunc("DELETE /api/v1/images/{id}", s.handleDeleteImage)
	mux.HandleFunc("POST /api/v1/images/{id}/build", s.handleBuildImage)
	mux.HandleFunc("GET /api/v1/images/{id}/logs", s.handleImageLogs)
	mux.HandleFunc("GET /api/v1/git/repos", s.handleListGitRepos)
	mux.HandleFunc("POST /api/v1/git/repos", s.handleCreateGitRepo)
	mux.HandleFunc("DELETE /api/v1/git/repos/{id}", s.handleDeleteGitRepo)
	mux.HandleFunc("POST /api/v1/git/sync", s.handleSyncGitRepos)
	mux.HandleFunc("GET /api/v1/selection/preview", s.handleSelectionPreview)
	mux.HandleFunc("GET /api/v1/settings", s.handleGetSettings)
	mux.HandleFunc("PATCH /api/v1/settings", s.handleUpdateSettings)

	// NVIDIA UEFI Unlocker (docs/PLANS/nv-uefi-unlocker.md).
	mux.HandleFunc("GET /api/v1/unlocker", s.handleGetUnlocker)
	mux.HandleFunc("PATCH /api/v1/unlocker", s.handleUpdateUnlocker)
	mux.HandleFunc("POST /api/v1/unlocker/prepare", s.handlePrepareUnlocker)

	// Companion plugins (docs/PLUGINS.md §4).
	mux.HandleFunc("POST /api/v1/plugins/register", s.handleRegisterPlugin)
	mux.HandleFunc("GET /api/v1/plugins", s.handleListPlugins)
	mux.HandleFunc("DELETE /api/v1/plugins/{name}", s.handleDeletePlugin)
	mux.HandleFunc("POST /api/v1/plugins/{name}/actions/{capability}", s.handlePluginAction)

	// Time management (docs/DESIGN_SPEC.md §9.8): cluster time source of
	// truth, upstream NTP status, stateless NTP/RTC-sync settings, plus the
	// node-facing time-config fetch agents apply on boot.
	mux.HandleFunc("GET /api/v1/time", s.handleGetTime)
	mux.HandleFunc("PATCH /api/v1/time", s.handleUpdateTime)
	mux.HandleFunc("GET /api/v1/nodes/{mac}/time-config", s.handleNodeTimeConfig)

	// Clustering (docs/PLANS/kubernetes-clustering.md Slice A): management
	// API for the Web UI, plus the node-facing cluster-config fetch.
	mux.HandleFunc("GET /api/v1/clusters", s.handleListClusters)
	mux.HandleFunc("POST /api/v1/clusters", s.handleCreateCluster)
	mux.HandleFunc("GET /api/v1/clusters/{id}", s.handleGetCluster)
	mux.HandleFunc("PATCH /api/v1/clusters/{id}", s.handleUpdateCluster)
	mux.HandleFunc("DELETE /api/v1/clusters/{id}", s.handleDeleteCluster)
	mux.HandleFunc("GET /api/v1/clusters/{id}/nodes", s.handleListClusterNodes)
	mux.HandleFunc("POST /api/v1/clusters/{id}/nodes", s.handleAssignClusterNode)
	mux.HandleFunc("DELETE /api/v1/clusters/{id}/nodes/{mac}", s.handleUnassignClusterNode)
	mux.HandleFunc("GET /api/v1/clusters/{id}/kubeconfig", s.handleGetClusterKubeconfig)
	mux.HandleFunc("GET /api/v1/nodes/{mac}/cluster-config", s.handleClusterConfig)
	mux.HandleFunc("POST /api/v1/clusters/{id}/kubeconfig", s.handleUploadClusterKubeconfig)

	// Cluster add-ons (docs/PLANS/kubernetes-gpu-operators.md Slice B):
	// management API for the GPU Operators card, plus the node-facing
	// manifest fetch and status report the control-plane k8s-agent drives
	// (MAC-keyed via ?mac=, same trust model as the kubeconfig upload).
	mux.HandleFunc("GET /api/v1/clusters/{id}/addons", s.handleListClusterAddons)
	mux.HandleFunc("PUT /api/v1/clusters/{id}/addons/{addon_id}", s.handleUpdateClusterAddon)
	mux.HandleFunc("GET /api/v1/clusters/{id}/addons/manifests", s.handleGetClusterAddonManifests)
	mux.HandleFunc("POST /api/v1/clusters/{id}/addons/status", s.handleUpdateClusterAddonStatus)

	// SPA fallback for everything else (catch-all last: the mux prefers the
	// most specific pattern, so all routes above win).
	mux.HandleFunc("GET /{path...}", s.handleSPA)

	return mux
}

// Counters reports the API-tracked PXE counters (TFTPRequests is left to the
// health provider, which overlays it from the TFTP listener).
func (s *Server) Counters() core.PXECounters {
	return core.PXECounters{
		IPXEScriptsServed: s.ipxeServed.Load(),
		Checkins:          s.checkins.Load(),
		ReadyCallbacks:    s.readyCallbacks.Load(),
	}
}

// --- helpers -----------------------------------------------------------------

// logf formats and sanitizes one complete API log message. Sanitizing after
// formatting covers raw request paths, metadata, and error strings alike.
func logf(format string, args ...any) {
	log.Printf("%s", sanitizeLogText(fmt.Sprintf(format, args...)))
}

// sanitizeLogText keeps dynamic metadata on one log-ring entry. Log metadata
// can originate in node reports, image names, cluster names, URLs, or errors,
// so control characters must not be allowed to create forged log lines.
func sanitizeLogText(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, value)
}

// publish sends ev on the event bus (no-op when no bus is wired).
func (s *Server) publish(ev core.Event) {
	if s.bus == nil {
		return
	}
	if ev.ID == "" {
		ev.ID = core.NewEventID()
	}
	if ev.Time.IsZero() {
		ev.Time = s.now()
	}
	s.bus.Publish(ev)
}

// baseURLFor returns the base URL for absolute asset URLs: the configured
// fixed base when set, otherwise derived from the request's Host header.
func (s *Server) baseURLFor(r *http.Request) string {
	if s.baseURL != "" {
		return strings.TrimRight(s.baseURL, "/")
	}
	if r != nil && r.Host != "" {
		return "http://" + r.Host
	}
	return "http://localhost:8080"
}

// writeJSON serializes v as the response body with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logf("api: write json: %v", err)
	}
}

// writeError answers with the frozen ErrorResponse envelope ({"error": ...}),
// which web/src/api/client.ts reads on non-2xx responses.
func writeError(w http.ResponseWriter, status int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if status >= 500 {
		logf("api: HTTP %d: %s", status, sanitizeLogText(redactAPIErrorSecrets(msg)))
	}
	writeJSON(w, status, core.ErrorResponse{Error: msg})
}

// decodeJSON decodes the request body into v, bounding the body size. It
// returns false (after answering 400) on malformed or oversized input.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: %v", err)
		return false
	}
	return true
}

// notFound maps sql.ErrNoRows (the store's not-found sentinel) to a 404;
// other store errors become 500. It reports whether the error was handled.
func notFound(w http.ResponseWriter, err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not found")
		return true
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return true
	}
	return false
}

var apiSecretKeyPattern = regexp.MustCompile(`(?i)(bmc[._-]?password["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s;,}]+)`)
var apiGitURLCredentialsPattern = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/@]+@`)
var apiGitSCPURLCredentialsPattern = regexp.MustCompile(`(?i)(^|[\s("'])([^/@]+@)([a-z0-9.-]+):`)

// redactAPIErrorSecrets keeps structured BMC and Git URL credentials out of
// centralized 5xx logs while leaving ordinary internal errors unchanged. The
// response body is formatted separately and therefore retains its original text.
func redactAPIErrorSecrets(message string) string {
	message = apiGitURLCredentialsPattern.ReplaceAllString(message, "${1}redacted@")
	message = apiGitSCPURLCredentialsPattern.ReplaceAllString(message, "${1}redacted@${3}:")
	message = sanitizeLogText(message)
	message = apiSecretKeyPattern.ReplaceAllString(message, "${1}[redacted]")
	message = apiGitURLCredentialsPattern.ReplaceAllString(message, "${1}redacted@")
	return apiGitSCPURLCredentialsPattern.ReplaceAllString(message, "${1}redacted@${3}:")
}

// normalizeMAC mirrors the store's MAC normalization (any common notation →
// lowercase colon-separated). It reports ok=false for anything the store
// would reject, so handlers can answer 400 before touching the store.
func normalizeMAC(mac string) (string, bool) {
	var digits strings.Builder
	for _, r := range strings.TrimSpace(mac) {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r >= 'a' && r <= 'f':
			digits.WriteRune(r)
		case r >= 'A' && r <= 'F':
			digits.WriteRune(r + ('a' - 'A'))
		case r == ':' || r == '-' || r == '.' || r == ' ':
			// separator: ignored
		default:
			return "", false
		}
	}
	hexDigits := digits.String()
	if len(hexDigits) != 12 {
		return "", false
	}
	parts := make([]string, 6)
	for i := range parts {
		parts[i] = hexDigits[2*i : 2*i+2]
	}
	return strings.Join(parts, ":"), true
}

// nodeTagsOf loads a node's effective tag set (auto + manual, deduplicated,
// auto tags first).
func (s *Server) nodeTagsOf(ctx context.Context, nodeID string) []string {
	tags, err := s.st.ListNodeTags(ctx, nodeID)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if _, dup := seen[t.Tag]; dup {
			continue
		}
		seen[t.Tag] = struct{}{}
		out = append(out, t.Tag)
	}
	return out
}

// imagePath resolves the on-disk artifact path for one image asset, falling
// back to <imageDir>/<image_id>/<file> when the row stores no path.
func (s *Server) imagePath(img *core.Image, file string) string {
	var stored string
	switch file {
	case "vmlinuz":
		stored = img.KernelPath
	case "initrd.img":
		stored = img.InitrdPath
	case "rootfs.squashfs":
		stored = img.RootfsPath
	}
	if stored != "" {
		return stored
	}
	return path.Join(s.imageDir, img.ID, file)
}

// handlePXEHealth answers GET /api/v1/pxe/health from the wired provider.
func (s *Server) handlePXEHealth(w http.ResponseWriter, r *http.Request) {
	if s.health == nil {
		writeError(w, http.StatusNotImplemented, "pxe health provider not wired")
		return
	}
	h, err := s.health.Health(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// Default and maximum page sizes for GET /api/v1/logs (docs/PLANS/logs-page.md
// Track C): limit defaults to logsDefaultLimit and is capped at logsMaxLimit.
const (
	logsDefaultLimit = 500
	logsMaxLimit     = 5000
)

// handleLogs answers GET /api/v1/logs?after=<seq>&limit=<n> — the server
// log tail for the Logs page. Omitted (or zero) after returns the newest
// limit lines; after=N returns lines with Seq > N (the poll-tail cursor:
// pass the previous response's next_seq back). limit defaults to 500 and
// is capped at 5000; malformed values answer 400.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if s.logRing == nil {
		writeError(w, http.StatusNotImplemented, "log ring not wired")
		return
	}
	q := r.URL.Query()
	var after uint64
	if raw := q.Get("after"); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid after parameter: %q", raw)
			return
		}
		after = v
	}
	limit := logsDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, http.StatusBadRequest, "invalid limit parameter: %q", raw)
			return
		}
		limit = min(v, logsMaxLimit)
	}
	lines, nextSeq, evicted := s.logRing.After(after, limit)
	writeJSON(w, http.StatusOK, core.LogsResponse{Lines: lines, NextSeq: nextSeq, Evicted: evicted})
}

// handleGetSettings answers GET /api/v1/settings.
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	key, err := s.st.GetSetting(r.Context(), core.SettingSSHPubkey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, core.SettingsDTO{SSHPubkey: key})
}

// handleUpdateSettings answers PATCH /api/v1/settings (ssh_pubkey).
func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req core.UpdateSettingsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.SSHPubkey != nil {
		if err := s.st.SetSetting(r.Context(), core.SettingSSHPubkey, *req.SSHPubkey); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}
	key, err := s.st.GetSetting(r.Context(), core.SettingSSHPubkey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, core.SettingsDTO{SSHPubkey: key})
}

// handleSelectionPreview answers GET /api/v1/selection/preview: the desired
// image across all nodes, including pending/building winners and queue state.
func (s *Server) handleSelectionPreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	previewNodes := make([]core.PreviewNode, 0, len(nodes))
	for _, n := range nodes {
		previewNodes = append(previewNodes, core.PreviewNode{
			Node: n,
			Tags: s.nodeTagsOf(ctx, n.ID),
		})
	}
	var queued map[string]bool
	if s.buildQueue != nil {
		queued = s.buildQueue.QueuedIDs()
	}
	writeJSON(w, http.StatusOK, core.PreviewDesiredSelection(previewNodes, images, queued, s.now()))
}

// handleEvents serves the SSE Live PXE Activity Feed (GET /api/v1/events).
//
// Each connection subscribes to the bus (which first replays the 200-event
// ring snapshot, then streams live events), writes one `data: <json>` frame
// per event, and keeps the connection alive with periodic comment frames.
// The subscriber is closed when the client disconnects (request context).
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.bus == nil {
		writeError(w, http.StatusNotImplemented, "event bus not wired")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	sub := s.bus.Subscribe()
	defer func() { _ = sub.Close() }()

	heartbeat := s.sseHeartbeat
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-sub.Events():
			if !ok {
				return // bus closed the subscriber
			}
			data, err := json.Marshal(ev)
			if err != nil {
				logf("api: sse marshal: %v", err)
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// handleSPA serves the embedded Web UI, falling back to index.html for
// unknown non-API paths (client-side routing). Unmatched API/boot paths and
// unknown assets/* paths answer the JSON error envelope instead of the SPA
// shell.
//
// The assets/* prefix needs care: the Vite build emits the SPA's own JS/CSS
// under /assets/ (single-segment paths like /assets/index-<hash>.js), and
// those MUST be served from the embedded bundle — the dedicated
// GET /assets/{image_id}/{file} route only matches two-segment image-asset
// paths, so single-segment UI asset requests land here. Only assets/* paths
// that are absent from the bundle (e.g. a malformed image-asset URL) get the
// JSON error envelope.
func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	clean := strings.TrimPrefix(r.URL.Path, "/")
	if strings.HasPrefix(clean, "api/") || strings.HasPrefix(clean, "boot/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if s.webFS == nil {
		writeError(w, http.StatusNotFound, "web UI not bundled")
		return
	}
	target := clean
	if target == "" {
		target = "index.html"
	}
	if f, err := s.webFS.Open(target); err == nil {
		st, err := f.Stat()
		_ = f.Close()
		if err == nil {
			if !st.IsDir() {
				http.ServeFileFS(w, r, s.webFS, target)
				return
			}
			idx := target + "/index.html"
			if f2, err := s.webFS.Open(idx); err == nil {
				_ = f2.Close()
				http.ServeFileFS(w, r, s.webFS, idx)
				return
			}
		}
	}
	// Unknown assets/* path → JSON error envelope, never the SPA shell.
	if strings.HasPrefix(clean, "assets/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	// SPA fallback: unknown client-side route → index.html shell.
	if f, err := s.webFS.Open("index.html"); err == nil {
		_ = f.Close()
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, s.webFS, "index.html")
		return
	}
	http.NotFound(w, r)
}
