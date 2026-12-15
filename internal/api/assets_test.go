package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// writeAsset drops content under root/<id>/<name> the way the builder would.
func writeAsset(t *testing.T, root, id, name, content string) string {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// TestAssetStreaming covers GET /assets/{image_id}/{file}: full 200 bodies,
// Range requests answered with 206 + Content-Range, the file-name whitelist,
// and 404s for unknown images and missing artifacts.
func TestAssetStreaming(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	img := createImage(t, st, core.Image{Name: "assets-img", Arch: "x86_64"})
	kernel := "KERNEL-BYTES-0123456789"
	initrd := strings.Repeat("I", 100)
	writeAsset(t, srv.imageDir, img.ID, "vmlinuz", kernel)
	writeAsset(t, srv.imageDir, img.ID, "initrd.img", initrd)
	writeAsset(t, srv.imageDir, img.ID, "rootfs.squashfs", "ROOTFS")

	base := "/assets/" + img.ID + "/"

	// Plain GET: 200 with the full body and Content-Length.
	w := request(t, ts, http.MethodGet, base+"vmlinuz", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("vmlinuz: %d %s", w.Code, w.Body.String())
	}
	if w.Body.String() != kernel {
		t.Errorf("body = %q, want %q", w.Body.String(), kernel)
	}
	if cl := w.Header().Get("Content-Length"); cl != strconv.Itoa(len(kernel)) {
		t.Errorf("content-length = %q, want %d", cl, len(kernel))
	}

	// Range request: 206 Partial Content with the requested slice.
	w = requestHeader(t, ts, http.MethodGet, base+"vmlinuz", map[string]string{
		"Range": "bytes=7-12",
	})
	if w.Code != http.StatusPartialContent {
		t.Fatalf("range: %d, want 206 (%s)", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != kernel[7:13] {
		t.Errorf("range body = %q, want %q", got, kernel[7:13])
	}
	if cr := w.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 7-12/") {
		t.Errorf("content-range = %q", cr)
	}

	// Suffix range: last 4 bytes.
	w = requestHeader(t, ts, http.MethodGet, base+"initrd.img", map[string]string{
		"Range": "bytes=-4",
	})
	if w.Code != http.StatusPartialContent {
		t.Fatalf("suffix range: %d, want 206", w.Code)
	}
	if got := w.Body.String(); got != initrd[len(initrd)-4:] {
		t.Errorf("suffix body = %q", got)
	}

	// Whitelist: anything else under the image directory is rejected.
	for _, f := range []string{"secret.txt", "Containerfile", "vmlinuz.bak"} {
		w = request(t, ts, http.MethodGet, base+f, nil)
		if w.Code != http.StatusNotFound {
			t.Errorf("asset %q: %d, want 404", f, w.Code)
		}
	}

	// Unknown image id → 404; existing image with a missing artifact → 404.
	w = request(t, ts, http.MethodGet, "/assets/nope123/vmlinuz", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown image: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodGet, base+"rootfs.squashfs", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("rootfs: %d", w.Code)
	}
	// Remove the artifact and confirm the 404 path.
	if err := os.Remove(filepath.Join(srv.imageDir, img.ID, "rootfs.squashfs")); err != nil {
		t.Fatalf("remove rootfs: %v", err)
	}
	w = request(t, ts, http.MethodGet, base+"rootfs.squashfs", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("missing artifact: %d, want 404", w.Code)
	}
}

// TestDiscoveryAssets covers the Discovery OS bundle under
// /assets/discovery/{vmlinuz,initrd.img}.
func TestDiscoveryAssets(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	discKernel := "DISCOVERY-KERNEL"
	writeAsset(t, srv.discoveryDir, "", "vmlinuz", discKernel)
	writeAsset(t, srv.discoveryDir, "", "initrd.img", "DISCOVERY-INITRD")

	w := request(t, ts, http.MethodGet, "/assets/discovery/vmlinuz", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("discovery vmlinuz: %d %s", w.Code, w.Body.String())
	}
	if w.Body.String() != discKernel {
		t.Errorf("body = %q", w.Body.String())
	}

	w = requestHeader(t, ts, http.MethodGet, "/assets/discovery/initrd.img", map[string]string{
		"Range": "bytes=0-8",
	})
	if w.Code != http.StatusPartialContent || w.Body.String() != "DISCOVERY" {
		t.Errorf("range initrd: %d %q", w.Code, w.Body.String())
	}

	// Not present on disk → 404; not whitelisted → 404.
	w = request(t, ts, http.MethodGet, "/assets/discovery/rootfs.squashfs", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("missing discovery rootfs: %d, want 404", w.Code)
	}
	w = request(t, ts, http.MethodGet, "/assets/discovery/shadow.txt", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("non-asset discovery file: %d, want 404", w.Code)
	}
}

// TestDiscoveryAssetsPerArch covers the per-arch Discovery roots
// /assets/discovery-x86_64/ and /assets/discovery-arm64/ (the bundles the
// entrypoint stages under /data/discovery/<arch>/).
func TestDiscoveryAssetsPerArch(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	writeAsset(t, srv.discoveryDir, "x86_64", "vmlinuz", "X86-KERNEL")
	writeAsset(t, srv.discoveryDir, "x86_64", "initrd.img", "X86-INITRD")
	writeAsset(t, srv.discoveryDir, "arm64", "vmlinuz", "ARM-KERNEL")
	// arm64/initrd.img intentionally missing → 404.

	w := request(t, ts, http.MethodGet, "/assets/discovery-x86_64/vmlinuz", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("x86_64 vmlinuz: %d %s", w.Code, w.Body.String())
	}
	if w.Body.String() != "X86-KERNEL" {
		t.Errorf("body = %q, want %q", w.Body.String(), "X86-KERNEL")
	}

	w = requestHeader(t, ts, http.MethodGet, "/assets/discovery-arm64/vmlinuz", map[string]string{
		"Range": "bytes=0-2",
	})
	if w.Code != http.StatusPartialContent || w.Body.String() != "ARM" {
		t.Errorf("arm64 range: %d %q", w.Code, w.Body.String())
	}

	// Missing artifact under a staged arch → 404.
	w = request(t, ts, http.MethodGet, "/assets/discovery-arm64/initrd.img", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("missing arm64 initrd: %d, want 404", w.Code)
	}

	// Unknown arch root falls through to the image lookup → 404 (no such
	// image row).
	w = request(t, ts, http.MethodGet, "/assets/discovery-riscv/vmlinuz", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown arch root: %d, want 404", w.Code)
	}

	// The file whitelist still applies under per-arch roots.
	w = request(t, ts, http.MethodGet, "/assets/discovery-x86_64/shadow.txt", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("non-asset per-arch file: %d, want 404", w.Code)
	}
}

// TestAssetTraversalGuard verifies that encoded path traversal never serves
// file content: the mux cleans/redirects such paths and the handler keeps the
// resolved target under its root, so the response is never 200 with the
// target's bytes.
func TestAssetTraversalGuard(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	secret := "TOP-SECRET-CONTENT"
	// A file outside both asset roots that traversal would try to reach.
	writeAsset(t, srv.imageDir, "..", "escape.txt", secret)

	for _, p := range []string{
		"/assets/discovery/..%2f..%2fescape.txt",
		"/assets/discovery/../../image/escape.txt",
		"/assets/discovery-x86_64/..%2f..%2f..%2fescape.txt",
		"/assets/discovery-arm64/../../image/escape.txt",
		"/assets/%2e%2e/vmlinuz",
	} {
		w := request(t, ts, http.MethodGet, p, nil)
		if w.Code == http.StatusOK && strings.Contains(w.Body.String(), secret) {
			t.Errorf("traversal %q served secret content (status %d)", p, w.Code)
		}
	}
}
