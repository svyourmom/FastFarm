package e2e

// audit_routes_test.go — Wave 3B contract audit part 1: every route the web
// client calls (web/src/api/client.ts request() paths + the SSE EventSource
// in events.ts) must exist in the internal/api server route table, and every
// server route must be covered by the client or be a documented node-facing
// endpoint. Drift in either direction of the frozen MVP API surface
// (docs/DESIGN_SPEC.md §7) fails the build even though no Go code compiles
// against the TypeScript.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// tsRoute is one route the web client calls.
type tsRoute struct {
	method string
	path   string // normalized: API_BASE-prefixed, template params as {id}
	source string // file:line, for failure messages
}

// TestWebClientRoutesExistOnServer parses both sides at the source level and
// checks client ⊆ server (plus: server routes the client never calls must be
// the documented node-facing set).
func TestWebClientRoutesExistOnServer(t *testing.T) {
	root := repoRoot(t)
	clientPath := filepath.Join(root, "web/src/api/client.ts")
	clientRoutes := parseClientRoutes(t, clientPath)
	eventRoutes := parseEventSourceRoutes(t, filepath.Join(root, "web/src/api/events.ts"))
	serverRoutes := parseServerRoutes(t, filepath.Join(root, "internal/api/server.go"))

	// Sanity: the parsers must actually find the known routes; a silently
	// empty parse would make the audit vacuous.
	// Counts re-audited 2027-01-01 (nv-uefi-unlocker Track B/D): server
	// 53 → 57 (GET /boot/{mac}/unlocker.ini + GET/PATCH /api/v1/unlocker +
	// POST /api/v1/unlocker/prepare) and client 38 → 41.
	if len(clientRoutes) != 41 {
		t.Fatalf("parsed %d client request() routes, want 41 — client.ts changed or parser drifted; re-audit", len(clientRoutes))
	}
	if len(eventRoutes) != 1 {
		t.Fatalf("parsed %d EventSource routes, want 1 (GET /api/v1/events)", len(eventRoutes))
	}
	if len(serverRoutes) != 57 {
		t.Fatalf("parsed %d server routes, want 57 — server.go route table changed; re-audit client coverage", len(serverRoutes))
	}

	for _, r := range append(clientRoutes, eventRoutes...) {
		if !routeExists(serverRoutes, r.method, r.path) {
			t.Errorf("%s: %s %s has no matching server route", r.source, r.method, r.path)
		}
	}

	// Reverse direction: every server route must be reachable from the UI
	// (directly or via a URL builder) or be one of the documented node-facing
	// endpoints the browser never calls. A NEW server route outside this set
	// means the web client (or this audit) forgot to cover it.
	covered := map[string]bool{}
	for _, r := range append(clientRoutes, eventRoutes...) {
		covered[r.method+" "+normalizeServerPath(r.path)] = true
	}
	// /boot/ and /assets/ are node-facing fetch prefixes (iPXE scripts,
	// image files): PXE clients fetch them at boot; the browser never links
	// to them, so they are covered by prefix rather than by a client route.
	prefixCovered := func(p string) bool {
		return strings.HasPrefix(p, "/boot/") || strings.HasPrefix(p, "/assets/")
	}
	// Server routes intentionally kept even though the UI never calls them
	// (re-audited 2026-12-17):
	//   GET /api/v1/clusters/{id} — detail route kept for API completeness;
	//   the UI refreshes cluster state via list + PATCH. Candidate for
	//   removal in a dedicated contract-slimming change (docs/DESIGN_SPEC.md
	//   §7 update included), not in a hygiene pass.
	serverOnly := map[string]bool{
		"GET /api/v1/clusters/{}": true,
	}
	nodeFacing := map[string]bool{ // docs/DESIGN_SPEC.md §7 "Boot & Discovery"; keys normalized
		"GET /boot/{}":                             true,
		"POST /api/v1/checkin":                     true,
		"POST /api/v1/plugins/register":            true, // companion startup registration + heartbeat
		"POST /api/v1/nodes/{}/ready":              true,
		"POST /api/v1/nodes/{}/logs":               true, // node agent log ingest (unified container logging)
		"GET /api/v1/nodes/{}/cluster-config":      true, // k8s agent post-boot fetch (clustering Slice A, D2)
		"GET /api/v1/nodes/{}/time-config":         true, // node agent boot-time time config fetch (§9.8)
		"POST /api/v1/clusters/{}/kubeconfig":      true, // CP agent kubeconfig upload (clustering Slice A, D7)
		"GET /api/v1/clusters/{}/addons/manifests": true, // CP agent add-on manifest fetch (GPU operators Slice B, D1)
		"POST /api/v1/clusters/{}/addons/status":   true, // CP agent add-on status report (GPU operators Slice B, D1)
		"GET /assets/{}/{}":                        true,
		"GET /{}":                                  true, // SPA fallback
	}
	// Slice B Track D wired the add-on management routes into client.ts
	// (listClusterAddons / updateClusterAddon); the Track B allowance is gone.
	for _, r := range serverRoutes {
		key := r.method + " " + normalizeServerPath(r.path)
		if covered[key] || nodeFacing[key] || serverOnly[key] {
			continue
		}
		if prefixCovered(r.path) {
			continue
		}
		t.Errorf("server route %s is not called by the web client and is not a documented node-facing route", key)
	}
}

// TestNodeFetchRoutesExist verifies the server still exposes the GET routes
// under /boot/ (iPXE scripts) and /assets/ (image files) that PXE clients
// fetch at boot. The web UI no longer builds these URLs itself — client.ts's
// former ipxeScriptUrl/assetUrl builders were removed as dead code (nothing
// imported them) — so this audit checks the server side of the contract only.
func TestNodeFetchRoutesExist(t *testing.T) {
	root := repoRoot(t)
	serverRoutes := parseServerRoutes(t, filepath.Join(root, "internal/api/server.go"))

	for _, prefix := range []string{"/boot/", "/assets/"} {
		found := false
		for _, r := range serverRoutes {
			if r.method == "GET" && strings.HasPrefix(r.path, prefix) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no GET server route starts with %q (node-facing fetch surface)", prefix)
		}
	}
}

// --- parsers -----------------------------------------------------------------

// parseClientRoutes extracts request<T>(path, init) calls from client.ts.
// Every call site in client.ts carries its init (jsonPost/jsonPatch/
// { method: 'DELETE' }) on the same line, which keeps method inference exact.
func parseClientRoutes(t *testing.T, path string) []tsRoute {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var routes []tsRoute
	for i, line := range strings.Split(string(src), "\n") {
		if !strings.Contains(line, "request<") {
			continue
		}
		p, ok := firstStringLiteral(line)
		if !ok || !strings.HasPrefix(p, "/") {
			continue
		}
		method := "GET"
		switch {
		case strings.Contains(line, "jsonPatch"):
			method = "PATCH"
		case strings.Contains(line, "jsonPost"), strings.Contains(line, "yamlPost"), strings.Contains(line, "method: 'POST'"):
			method = "POST"
		case strings.Contains(line, "jsonPut"):
			method = "PUT"
		case strings.Contains(line, "'DELETE'"):
			method = "DELETE"
		}
		routes = append(routes, tsRoute{
			method: method,
			path:   "/api/v1" + normalizeTemplateParams(p),
			source: filepath.Base(path) + ":" + itoa(i+1),
		})
	}
	return routes
}

// parseEventSourceRoutes extracts `new EventSource('...')` URLs (the SSE
// stream is the one client route that bypasses request()).
func parseEventSourceRoutes(t *testing.T, path string) []tsRoute {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var routes []tsRoute
	for i, line := range strings.Split(string(src), "\n") {
		if !strings.Contains(line, "new EventSource(") {
			continue
		}
		p, ok := firstStringLiteral(line)
		if !ok {
			t.Fatalf("%s:%d: EventSource URL is not a string literal", path, i+1)
		}
		routes = append(routes, tsRoute{method: "GET", path: p, source: filepath.Base(path) + ":" + itoa(i+1)})
	}
	return routes
}

// serverRoute is one mux.HandleFunc entry from internal/api/server.go.
type serverRoute struct {
	method string
	path   string // e.g. "/api/v1/nodes/{id}"
}

// parseServerRoutes extracts mux.HandleFunc("METHOD /path", ...) patterns.
func parseServerRoutes(t *testing.T, path string) []serverRoute {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	re := regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+) (/[^"]*)"`)
	var routes []serverRoute
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		routes = append(routes, serverRoute{method: m[1], path: m[2]})
	}
	return routes
}

// routeExists reports whether the server table has a route matching a
// client route (API_BASE already prefixed on the client side; wildcard
// segment names may differ, e.g. client {id} vs server {mac}).
func routeExists(routes []serverRoute, method, clientPath string) bool {
	want := normalizeServerPath(clientPath)
	for _, r := range routes {
		if r.method == method && normalizeServerPath(r.path) == want {
			return true
		}
	}
	return false
}

// normalizeServerPath collapses every whole-segment {wildcard} to {} so
// {id}, {mac}, {file...} all compare equal, and strips any query string:
// the client may carry one (GET /api/v1/logs?after=&limit= is the first
// query-param route) while server route patterns never do.
func normalizeServerPath(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	seg := strings.Split(p, "/")
	for i, s := range seg {
		if len(s) > 1 && s[0] == '{' && s[len(s)-1] == '}' {
			seg[i] = "{}"
		}
	}
	return strings.Join(seg, "/")
}

// normalizeTemplateParams rewrites `${...}` interpolations to {id} so
// `/nodes/${encodeURIComponent(id)}` becomes `/nodes/{id}`.
var templateParamRe = regexp.MustCompile(`\$\{[^}]*\}`)

func normalizeTemplateParams(p string) string {
	return templateParamRe.ReplaceAllString(p, "{id}")
}

// firstStringLiteral returns the first single-quoted or backtick string on
// the line.
func firstStringLiteral(line string) (string, bool) {
	for i := 0; i < len(line); i++ {
		q := line[i]
		if q != '\'' && q != '`' {
			continue
		}
		if j := strings.IndexByte(line[i+1:], q); j >= 0 {
			return line[i+1 : i+1+j], true
		}
	}
	return "", false
}

// itoa avoids pulling strconv in for one call site.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
