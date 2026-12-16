package e2e

// audit_routes_test.go — Wave 3B contract audit part 1: every route the web
// client calls (web/src/api/client.ts request() paths + the SSE EventSource
// in events.ts + the two node-facing URL builders) must exist in the
// internal/api server route table. Drift in either direction of the frozen
// MVP API surface (docs/DESIGN_SPEC.md §7) fails the build even though no Go
// code compiles against the TypeScript.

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
	// Counts re-audited 2026-12-15 (kubernetes-clustering Slice A, Track B):
	// server +11 for the cluster routes (9 UI + 2 node-facing). The 9 UI
	// cluster routes are not yet in client.ts — Track D wires them; see
	// uiPendingClientWiring below.
	if len(clientRoutes) != 19 {
		t.Fatalf("parsed %d client request() routes, want 19 — client.ts changed or parser drifted; re-audit", len(clientRoutes))
	}
	if len(eventRoutes) != 1 {
		t.Fatalf("parsed %d EventSource routes, want 1 (GET /api/v1/events)", len(eventRoutes))
	}
	if len(serverRoutes) != 37 {
		t.Fatalf("parsed %d server routes, want 37 — server.go route table changed; re-audit client coverage", len(serverRoutes))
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
	// URL builders in client.ts: ipxeScriptUrl → /boot/{mac}.ipxe and
	// assetUrl → /assets/{id}/{file} are link targets, matched by prefix.
	prefixCovered := func(p string) bool {
		return strings.HasPrefix(p, "/boot/") || strings.HasPrefix(p, "/assets/")
	}
	nodeFacing := map[string]bool{ // docs/DESIGN_SPEC.md §7 "Boot & Discovery"; keys normalized
		"GET /boot/{}":                        true,
		"POST /api/v1/checkin":                true,
		"POST /api/v1/nodes/{}/ready":         true,
		"GET /api/v1/nodes/{}/cluster-config": true, // k8s agent post-boot fetch (clustering Slice A, D2)
		"POST /api/v1/clusters/{}/kubeconfig": true, // CP agent kubeconfig upload (clustering Slice A, D7)
		"GET /assets/{}/{}":                   true,
		"GET /{}":                             true, // SPA fallback
	}
	// uiPendingClientWiring: bounded allowance for the 9 cluster UI routes
	// added in clustering Slice A (Track B) whose client.ts wiring lands in
	// Track D — client.ts is Track D-owned and cannot be touched here. When
	// Track D wires them, DELETE this allowance and bump the client count
	// above (the audit's own failure messages say "re-audit").
	uiPendingClientWiring := map[string]bool{
		"GET /api/v1/clusters":                true,
		"POST /api/v1/clusters":               true,
		"GET /api/v1/clusters/{}":             true,
		"PATCH /api/v1/clusters/{}":           true,
		"DELETE /api/v1/clusters/{}":          true,
		"GET /api/v1/clusters/{}/nodes":       true,
		"POST /api/v1/clusters/{}/nodes":      true,
		"DELETE /api/v1/clusters/{}/nodes/{}": true,
		"GET /api/v1/clusters/{}/kubeconfig":  true,
	}
	for _, r := range serverRoutes {
		key := r.method + " " + normalizeServerPath(r.path)
		if covered[key] || nodeFacing[key] || uiPendingClientWiring[key] {
			continue
		}
		if prefixCovered(r.path) {
			continue
		}
		t.Errorf("server route %s is not called by the web client and is not a documented node-facing route", key)
	}
}

// TestClientURLBuildersMatchServer verifies the two node-facing URL builders
// in client.ts point at real server routes (prefix match, since the server
// uses wildcard segments).
func TestClientURLBuildersMatchServer(t *testing.T) {
	root := repoRoot(t)
	src, err := os.ReadFile(filepath.Join(root, "web/src/api/client.ts"))
	if err != nil {
		t.Fatalf("read client.ts: %v", err)
	}
	serverRoutes := parseServerRoutes(t, filepath.Join(root, "internal/api/server.go"))

	// ipxeScriptUrl builds `/boot/${mac}.ipxe`; assetUrl builds
	// `/assets/${id}/${file}`.
	builders := []struct {
		fn     string
		prefix string
	}{
		{"ipxeScriptUrl", "/boot/"},
		{"assetUrl", "/assets/"},
	}
	for _, b := range builders {
		if !strings.Contains(string(src), b.fn) {
			t.Errorf("client.ts no longer defines %s", b.fn)
			continue
		}
		found := false
		for _, r := range serverRoutes {
			if r.method == "GET" && strings.HasPrefix(r.path, b.prefix) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no GET server route starts with %q (client %s builds URLs there)", b.prefix, b.fn)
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
		case strings.Contains(line, "jsonPost"):
			method = "POST"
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
