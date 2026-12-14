package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/web"
)

func TestNodeListGetPatchDelete(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	// A ready image tagged #nvidia (matches the gpu report's auto tags) so
	// checkin assigns and boots the node (→ booting).
	createReadyImage(t, st, "any-image", []core.ImageTag{{Tag: "#nvidia"}})

	// Empty list.
	w := request(t, ts, http.MethodGet, "/api/v1/nodes", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if env := decode[core.NodeListResponse](t, w); len(env.Nodes) != 0 {
		t.Fatalf("expected empty list, got %v", env.Nodes)
	}

	// Create via checkin, then read back the full record.
	const mac = "11:22:33:44:55:66"
	w = request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	id := decode[core.CheckinResponse](t, w).NodeID
	getURL := "/api/v1/nodes/" + id

	w = request(t, ts, http.MethodGet, getURL, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	got := decode[core.NodeDTO](t, w)
	if got.MAC != mac {
		t.Errorf("mac = %q, want %q", got.MAC, mac)
	}
	if got.Status != core.StatusBooting {
		t.Errorf("status = %q, want booting", got.Status)
	}
	if got.LastSeenAt == nil {
		t.Error("last_seen_at is nil")
	}
	if got.Hardware == nil || got.Hardware.Hostname != "gpu-node-1" {
		t.Errorf("hardware report missing on detail endpoint: %+v", got.Hardware)
	}
	// Auto tags were extracted by the checkin handler.
	for _, want := range []string{"#nvidia", "#x86_64", "#nvme"} {
		if !contains(got.AutoTags, want) {
			t.Errorf("auto tag %q missing: %v", want, got.AutoTags)
		}
	}

	// Manual tag normalization: trim, lowercase, # prefix, dedupe, drop
	// empties. "#nvidia" collides with the auto tag of the same name and is
	// dropped (node_tags allows one row per tag; it stays effective via auto).
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{
		"manual_tags": []string{" #NVIDIA ", "cuda", "", "  ", "nvidia", "new-tag"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("patch tags: %d %s", w.Code, w.Body.String())
	}
	patched := decode[core.NodeDTO](t, w)
	wantManual := []string{"#cuda", "#new-tag"}
	if strings.Join(patched.ManualTags, ",") != strings.Join(wantManual, ",") {
		t.Errorf("manual tags = %v, want %v", patched.ManualTags, wantManual)
	}
	// Wire tag list is deduplicated across auto+manual.
	if n := countOf(patched.Tags, "#nvidia"); n != 1 {
		t.Errorf("#nvidia appears %d times in wire tags: %v", n, patched.Tags)
	}
	if !contains(patched.Tags, "#cuda") || !contains(patched.Tags, "#new-tag") {
		t.Errorf("manual tags missing from wire tags: %v", patched.Tags)
	}

	// Invalid status value → 400.
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{"status": "bogus"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("bogus status: %d, want 400 (%s)", w.Code, w.Body.String())
	}
	// v2-reserved status → 400 (ErrWarningReserved).
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{"status": string(core.StatusWarning)})
	if w.Code != http.StatusBadRequest {
		t.Errorf("warning status: %d, want 400", w.Code)
	}

	// Legal move booting → online (boot completed) → 200.
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{"status": string(core.StatusOnline)})
	if w.Code != http.StatusOK {
		t.Fatalf("booting→online: %d %s", w.Code, w.Body.String())
	}

	// Same-state is a no-op success.
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{"status": string(core.StatusOnline)})
	if w.Code != http.StatusOK {
		t.Errorf("same-state patch: %d, want 200", w.Code)
	}

	// Fast re-boot (Wave 3.5 boot-chain): online → booting is legal via API.
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{"status": string(core.StatusBooting)})
	if w.Code != http.StatusOK {
		t.Errorf("online→booting: %d, want 200", w.Code)
	}
	if got := decode[core.NodeDTO](t, w); got.Status != core.StatusBooting {
		t.Errorf("status = %q, want booting", got.Status)
	}

	// Disabled via API is legal from any state.
	w = request(t, ts, http.MethodPatch, getURL, map[string]any{"status": string(core.StatusDisabled)})
	if w.Code != http.StatusOK {
		t.Errorf("disable: %d, want 200", w.Code)
	}
	if got := decode[core.NodeDTO](t, w); got.Status != core.StatusDisabled {
		t.Errorf("status = %q, want disabled", got.Status)
	}

	// Delete → 204, then 404s.
	w = request(t, ts, http.MethodDelete, getURL, nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if w = request(t, ts, http.MethodGet, getURL, nil); w.Code != http.StatusNotFound {
		t.Errorf("get after delete: %d, want 404", w.Code)
	}
	if w = request(t, ts, http.MethodDelete, getURL, nil); w.Code != http.StatusNotFound {
		t.Errorf("double delete: %d, want 404", w.Code)
	}

	// Unknown node.
	if w = request(t, ts, http.MethodGet, "/api/v1/nodes/nope", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown node: %d, want 404", w.Code)
	}
}

func TestNodePatchStatusMatrix(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()

	// newNode creates a node through the store's discovery upsert and moves it
	// to the requested starting status via legal transitions.
	newNode := func(mac string, start core.NodeStatus) string {
		n, err := st.UpsertDiscoveredNode(ctx, mac, "uuid-"+mac, "x86_64")
		if err != nil {
			t.Fatalf("UpsertDiscoveredNode %s: %v", mac, err)
		}
		switch start {
		case core.StatusBooting:
			if _, err := st.UpdateNode(ctx, n.ID, core.NodePatch{Status: &start}); err != nil {
				t.Fatalf("-> booting: %v", err)
			}
		case core.StatusOnline:
			if _, err := st.MarkHeartbeat(ctx, mac, "10.0.0.1"); err != nil {
				t.Fatalf("-> online: %v", err)
			}
		case core.StatusOffline:
			if _, err := st.MarkHeartbeat(ctx, mac, "10.0.0.1"); err != nil {
				t.Fatalf("heartbeat: %v", err)
			}
			if _, err := st.MarkOfflineBefore(ctx, time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("-> offline: %v", err)
			}
		case core.StatusDisabled:
			if _, err := st.UpdateNode(ctx, n.ID, core.NodePatch{Status: &start}); err != nil {
				t.Fatalf("-> disabled: %v", err)
			}
		case core.StatusDiscovering:
		default:
			t.Fatalf("unhandled start status %q", start)
		}
		return n.ID
	}

	cases := []struct {
		name     string
		mac      string
		from, to core.NodeStatus
		want     int
	}{
		{"discovering→online invalid", "aa:aa:00:00:00:01", core.StatusDiscovering, core.StatusOnline, http.StatusConflict},
		{"online→booting legal (fast re-boot)", "aa:aa:00:00:00:02", core.StatusOnline, core.StatusBooting, http.StatusOK},
		{"disabled→discovering re-enable", "aa:aa:00:00:00:03", core.StatusDisabled, core.StatusDiscovering, http.StatusOK},
		{"offline→online legal", "aa:aa:00:00:00:04", core.StatusOffline, core.StatusOnline, http.StatusOK},
		{"discovering→booting legal", "aa:aa:00:00:00:05", core.StatusDiscovering, core.StatusBooting, http.StatusOK},
		{"booting→offline legal", "aa:aa:00:00:00:06", core.StatusBooting, core.StatusOffline, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := newNode(tc.mac, tc.from)
			w := request(t, ts, http.MethodPatch, "/api/v1/nodes/"+id, map[string]any{"status": string(tc.to)})
			if w.Code != tc.want {
				t.Fatalf("%s→%s: %d, want %d (%s)", tc.from, tc.to, w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusOK {
				if got := decode[core.NodeDTO](t, w); got.Status != tc.to {
					t.Errorf("status = %q, want %q", got.Status, tc.to)
				}
			}
		})
	}

	// Hostname and pin patches.
	id := newNode("aa:aa:00:00:00:07", core.StatusDiscovering)
	w := request(t, ts, http.MethodPatch, "/api/v1/nodes/"+id, map[string]any{
		"hostname":        "renamed-node",
		"pinned_image_id": "",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("hostname patch: %d %s", w.Code, w.Body.String())
	}
	if got := decode[core.NodeDTO](t, w); got.Hostname != "renamed-node" {
		t.Errorf("hostname = %q", got.Hostname)
	}
}

func TestImageCRUD(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	body := map[string]any{
		"name":        "img-a",
		"oci_ref":     "ghcr.io/example/img:1",
		"priority":    5,
		"enabled":     true,
		"kernel_args": "console=ttyS0",
		"tags":        []core.ImageTagDTO{{Tag: "#cuda", Required: true}},
	}
	w := request(t, ts, http.MethodPost, "/api/v1/images", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	created := decode[core.ImageDTO](t, w)
	if created.ID == "" {
		t.Fatal("empty id")
	}
	if !created.Enabled {
		t.Error("enabled should default true")
	}
	if created.Source != core.SourceUI {
		t.Errorf("source = %q, want ui", created.Source)
	}
	if created.Priority != 5 || created.KernelArgs != "console=ttyS0" {
		t.Errorf("created = %+v", created)
	}
	if len(created.Tags) != 1 || created.Tags[0].Tag != "#cuda" || !created.Tags[0].Required {
		t.Errorf("tags = %v", created.Tags)
	}

	// Duplicate name → 409.
	w = request(t, ts, http.MethodPost, "/api/v1/images", body)
	if w.Code != http.StatusConflict {
		t.Errorf("duplicate: %d, want 409 (%s)", w.Code, w.Body.String())
	}

	// Missing name → 400.
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{"oci_ref": "x:1"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("no name: %d, want 400", w.Code)
	}
	// Neither oci_ref nor containerfile → 400.
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{"name": "img-b"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("no source: %d, want 400", w.Code)
	}
	// Both → 400.
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{
		"name": "img-b", "oci_ref": "x:1", "containerfile": "FROM x",
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("both sources: %d, want 400", w.Code)
	}

	// List + get.
	w = request(t, ts, http.MethodGet, "/api/v1/images", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d", w.Code)
	}
	if env := decode[core.ImageListResponse](t, w); len(env.Images) != 1 {
		t.Fatalf("list len = %d", len(env.Images))
	}
	w = request(t, ts, http.MethodGet, "/api/v1/images/"+created.ID, nil)
	// No per-image GET route is registered; the SPA catch-all answers 404 JSON
	// for unknown api paths (the UI lists + patches by id).
	if w.Code != http.StatusNotFound {
		t.Logf("GET image by id: %d (informational)", w.Code)
	}

	// Update priority + replace tags.
	w = request(t, ts, http.MethodPatch, "/api/v1/images/"+created.ID, map[string]any{
		"priority": 9,
		"tags":     []core.ImageTagDTO{{Tag: "#nvidia", Required: false}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	up := decode[core.ImageDTO](t, w)
	if up.Priority != 9 {
		t.Errorf("priority = %d, want 9", up.Priority)
	}
	if len(up.Tags) != 1 || up.Tags[0].Tag != "#nvidia" || up.Tags[0].Required {
		t.Errorf("tags = %v", up.Tags)
	}

	// Unknown image update → 404.
	w = request(t, ts, http.MethodPatch, "/api/v1/images/nope", map[string]any{"priority": 1})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown update: %d, want 404", w.Code)
	}

	// Delete → 204, then 404.
	w = request(t, ts, http.MethodDelete, "/api/v1/images/"+created.ID, nil)
	if w.Code != http.StatusNoContent {
		t.Errorf("delete: %d, want 204", w.Code)
	}
	w = request(t, ts, http.MethodDelete, "/api/v1/images/"+created.ID, nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("double delete: %d, want 404", w.Code)
	}
}

func TestContainerfileStaging(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	// Inline content (multi-line) is staged under <imageDir>/<id>/Containerfile,
	// trimmed with exactly one trailing newline.
	inline := "FROM ubuntu:24.04\nRUN echo hello"
	w := request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{
		"name": "img-inline", "containerfile": inline,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create inline: %d %s", w.Code, w.Body.String())
	}
	dto := decode[core.ImageDTO](t, w)
	want := filepath.Join(srv.imageDir, dto.ID, "Containerfile")
	if dto.ContainerfilePath != want {
		t.Fatalf("containerfile_path = %q, want %q", dto.ContainerfilePath, want)
	}
	data, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("read staged containerfile: %v", err)
	}
	if string(data) != inline+"\n" {
		t.Errorf("staged content = %q, want %q", data, inline+"\n")
	}

	// Single-line leading FROM is also inline content.
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{
		"name": "img-from", "containerfile": "FROM alpine:3.20",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create from: %d", w.Code)
	}
	dto2 := decode[core.ImageDTO](t, w)
	if dto2.ContainerfilePath != filepath.Join(srv.imageDir, dto2.ID, "Containerfile") {
		t.Errorf("FROM line not treated as inline: %q", dto2.ContainerfilePath)
	}

	// A plain path is stored verbatim.
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{
		"name": "img-path", "containerfile": "/defs/img/Containerfile",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create path: %d", w.Code)
	}
	if got := decode[core.ImageDTO](t, w); got.ContainerfilePath != "/defs/img/Containerfile" {
		t.Errorf("path not stored verbatim: %q", got.ContainerfilePath)
	}

	// Update with containerfile "" clears the source.
	w = request(t, ts, http.MethodPatch, "/api/v1/images/"+dto.ID, map[string]any{"containerfile": ""})
	if w.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
	if got := decode[core.ImageDTO](t, w); got.ContainerfilePath != "" {
		t.Errorf("clear failed: %q", got.ContainerfilePath)
	}
}

func TestBuildLifecycle(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := &fakeBuilder{}
	srv := newTestServer(t, st, bus, WithBuilder(builder))
	ts := newTestAPIServer(t, srv)

	img := createImage(t, st, core.Image{
		Name: "build-me", Arch: "x86_64", Source: core.SourceUI,
		ContainerfilePath: "Containerfile",
	})

	// Subscribe before triggering so build events are not missed.
	sse := openSSE(t, ts)

	// Success path: the fake builder streams logs and records the log tail +
	// artifact paths through the store (mirroring the real builder contract).
	builder.mu.Lock()
	builder.buildFn = func(ctx context.Context, img core.Image, onLog func(string)) error {
		onLog("pulling base image")
		onLog("packing squashfs")
		logText := "pulling base image\npacking squashfs\n"
		kp := filepath.Join(srv.imageDir, img.ID, "vmlinuz")
		ip := filepath.Join(srv.imageDir, img.ID, "initrd.img")
		rp := filepath.Join(srv.imageDir, img.ID, "rootfs.squashfs")
		if _, err := st.UpdateImageBuild(context.WithoutCancel(ctx), img.ID, core.ImageBuildPatch{
			BuildLog: &logText, KernelPath: &kp, InitrdPath: &ip, RootfsPath: &rp,
		}); err != nil {
			return err
		}
		return nil
	}
	builder.mu.Unlock()

	w := request(t, ts, http.MethodPost, "/api/v1/images/"+img.ID+"/build", map[string]any{})
	if w.Code != http.StatusAccepted {
		t.Fatalf("build: %d %s", w.Code, w.Body.String())
	}
	if dto := decode[core.ImageDTO](t, w); dto.BuildStatus != core.BuildBuilding {
		t.Errorf("immediate status = %q, want building", dto.BuildStatus)
	}

	// Both onLog lines arrive as build events.
	for i := 0; i < 2; i++ {
		ev, ok := sse.Event(3 * time.Second)
		if !ok {
			t.Fatalf("build event %d: timeout", i)
		}
		if ev.Type != core.EventBuild || ev.Image != "build-me" {
			t.Errorf("event %d = %+v", i, ev)
		}
	}

	// Async completion flips the row to ready.
	ok := waitFor(t, 3*time.Second, func() bool {
		row, err := st.GetImageByID(context.Background(), img.ID)
		return err == nil && row.BuildStatus == core.BuildReady
	})
	if !ok {
		t.Fatal("build did not reach ready")
	}

	// Logs endpoint returns the recorded tail.
	w = request(t, ts, http.MethodGet, "/api/v1/images/"+img.ID+"/logs", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("logs: %d", w.Code)
	}
	logs := decode[core.ImageLogsDTO](t, w)
	if logs.BuildStatus != core.BuildReady {
		t.Errorf("logs status = %q", logs.BuildStatus)
	}
	if !strings.Contains(logs.Log, "packing squashfs") {
		t.Errorf("log = %q", logs.Log)
	}

	// Failure path: failed status + error event.
	builder.mu.Lock()
	builder.buildFn = func(ctx context.Context, img core.Image, onLog func(string)) error {
		onLog("about to fail")
		return errors.New("oci pull failed")
	}
	builder.mu.Unlock()
	w = request(t, ts, http.MethodPost, "/api/v1/images/"+img.ID+"/build", map[string]any{})
	if w.Code != http.StatusAccepted {
		t.Fatalf("build2: %d", w.Code)
	}
	ok = waitFor(t, 3*time.Second, func() bool {
		row, err := st.GetImageByID(context.Background(), img.ID)
		return err == nil && row.BuildStatus == core.BuildFailed
	})
	if !ok {
		t.Fatal("build did not reach failed")
	}
	// Drain the "about to fail" build event, then the error event.
	if ev, ok := sse.Event(3 * time.Second); !ok || ev.Type != core.EventBuild {
		t.Fatalf("pre-failure build event: %+v %v", ev, ok)
	}
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventError || !strings.Contains(ev.Message, "oci pull failed") {
		t.Fatalf("error event: %+v %v", ev, ok)
	}

	// Build on an unknown image → 404.
	w = request(t, ts, http.MethodPost, "/api/v1/images/nope/build", map[string]any{})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown build: %d, want 404", w.Code)
	}
}

func TestBuildConcurrentGuard(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := &fakeBuilder{release: make(chan struct{})}
	srv := newTestServer(t, st, bus, WithBuilder(builder))
	ts := newTestAPIServer(t, srv)

	img := createImage(t, st, core.Image{Name: "slow-build", Arch: "x86_64", Source: core.SourceUI})

	w := request(t, ts, http.MethodPost, "/api/v1/images/"+img.ID+"/build", map[string]any{})
	if w.Code != http.StatusAccepted {
		t.Fatalf("build: %d", w.Code)
	}
	// Second build while the first is still running → 409.
	w = request(t, ts, http.MethodPost, "/api/v1/images/"+img.ID+"/build", map[string]any{})
	if w.Code != http.StatusConflict {
		t.Errorf("concurrent build: %d, want 409", w.Code)
	}
	close(builder.release) // let the first build finish
	ok := waitFor(t, 3*time.Second, func() bool {
		row, err := st.GetImageByID(context.Background(), img.ID)
		return err == nil && row.BuildStatus == core.BuildReady
	})
	if !ok {
		t.Fatal("build did not finish")
	}
}

func TestBuildWithoutBuilderIs501(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus) // no WithBuilder
	ts := newTestAPIServer(t, srv)
	img := createImage(t, st, core.Image{Name: "no-builder", Arch: "x86_64", Source: core.SourceUI})

	w := request(t, ts, http.MethodPost, "/api/v1/images/"+img.ID+"/build", map[string]any{})
	if w.Code != http.StatusNotImplemented {
		t.Errorf("build without builder: %d, want 501", w.Code)
	}
	if env := decode[core.ErrorResponse](t, w); env.Error == "" {
		t.Errorf("expected error envelope, got %s", w.Body.String())
	}
}

func TestGitReposAndSync(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	gs := &fakeGitSyncer{}
	srv := newTestServer(t, st, bus, WithGitSync(gs))
	ts := newTestAPIServer(t, srv)

	// Empty list.
	w := request(t, ts, http.MethodGet, "/api/v1/git/repos", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d", w.Code)
	}
	if env := decode[core.GitRepoListResponse](t, w); len(env.Repos) != 0 {
		t.Fatalf("expected empty repos, got %v", env.Repos)
	}

	// Create repo: store applies the branch/poll-interval defaults.
	w = request(t, ts, http.MethodPost, "/api/v1/git/repos", map[string]any{
		"url": "https://example.com/repo.git",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	repo := decode[core.GitRepo](t, w)
	if repo.ID == "" || repo.Branch != "main" || repo.PollIntervalSec != 300 {
		t.Errorf("repo = %+v", repo)
	}

	// Missing URL → 400.
	w = request(t, ts, http.MethodPost, "/api/v1/git/repos", map[string]any{})
	if w.Code != http.StatusBadRequest {
		t.Errorf("no url: %d, want 400", w.Code)
	}

	// Sync-all: every repo is synced, refreshed list comes back (200).
	w = request(t, ts, http.MethodPost, "/api/v1/git/sync", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("sync: %d %s", w.Code, w.Body.String())
	}
	env := decode[core.GitRepoListResponse](t, w)
	if len(env.Repos) != 1 || env.Repos[0].ID != repo.ID {
		t.Errorf("sync response = %+v", env)
	}
	if calls := gs.Calls(); len(calls) != 1 || calls[0] != repo.ID {
		t.Errorf("sync calls = %v", calls)
	}

	// A failing repo sync is best effort: the endpoint still answers 200
	// (gitsync records LastError on the repo row itself).
	gs.SetErr(repo.ID, errors.New("git clone failed"))
	w = request(t, ts, http.MethodPost, "/api/v1/git/sync", nil)
	if w.Code != http.StatusOK {
		t.Errorf("sync with failing repo: %d, want 200", w.Code)
	}
	if calls := gs.Calls(); len(calls) != 2 {
		t.Errorf("sync calls = %v, want 2", calls)
	}

	// Without a syncer configured → 501.
	srv2 := newTestServer(t, st, bus)
	ts2 := newTestAPIServer(t, srv2)
	w = request(t, ts2, http.MethodPost, "/api/v1/git/sync", nil)
	if w.Code != http.StatusNotImplemented {
		t.Errorf("sync without gitSync: %d, want 501", w.Code)
	}
}

func TestSelectionPreview(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()

	low := createReadyImage(t, st, "low", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	high := createReadyImage(t, st, "high", []core.ImageTag{
		{Tag: "#nvidia", Required: true}, {Tag: "#cuda", Required: true},
	})

	// Node carrying both tags selects the higher-scoring image (2 matched
	// tags × 10 beats 1 × 10).
	node, err := st.UpsertDiscoveredNode(ctx, "bb:bb:bb:00:00:01", "uuid-1", "x86_64")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := st.SetManualTags(ctx, node.ID, []string{"#nvidia", "#cuda"}); err != nil {
		t.Fatalf("SetManualTags: %v", err)
	}
	// Node with no matching tags: nothing eligible.
	other, err := st.UpsertDiscoveredNode(ctx, "bb:bb:bb:00:00:02", "uuid-2", "x86_64")
	if err != nil {
		t.Fatalf("upsert2: %v", err)
	}

	w := request(t, ts, http.MethodGet, "/api/v1/selection/preview", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
	preview := decode[core.SelectionPreviewDTO](t, w)
	if len(preview.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(preview.Rows))
	}
	byNode := map[string]core.PreviewRowDTO{}
	for _, r := range preview.Rows {
		byNode[r.NodeID] = r
	}
	row := byNode[node.ID]
	if row.NextImageID != high.ID || row.NextImage != "high" {
		t.Errorf("tagged node selection = %+v, want high (%s)", row, high.ID)
	}
	if row.Score != 20 {
		t.Errorf("score = %d, want 20", row.Score)
	}
	if row.Reason == "" {
		t.Error("reason empty")
	}
	_ = low
	row2 := byNode[other.ID]
	if row2.NextImageID != "" || row2.Reason != core.ReasonNoEligibleImage {
		t.Errorf("untagged node selection = %+v, want no eligible image", row2)
	}
	if row2.Changed {
		t.Error("changed should be false when nothing is selected")
	}
}

func TestSettingsGetPatch(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	// Unset key → empty string, 200.
	w := request(t, ts, http.MethodGet, "/api/v1/settings", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("settings get: %d %s", w.Code, w.Body.String())
	}
	if got := decode[core.SettingsDTO](t, w); got.SSHPubkey != "" {
		t.Errorf("value = %q, want empty", got.SSHPubkey)
	}

	// Patch stores the value and echoes the refreshed DTO.
	w = request(t, ts, http.MethodPatch, "/api/v1/settings", map[string]any{
		"ssh_pubkey": "ssh-ed25519 AAAAC3 test@host",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("settings patch: %d %s", w.Code, w.Body.String())
	}
	if got := decode[core.SettingsDTO](t, w); got.SSHPubkey != "ssh-ed25519 AAAAC3 test@host" {
		t.Errorf("patch response = %+v", got)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/settings", nil)
	if got := decode[core.SettingsDTO](t, w); got.SSHPubkey != "ssh-ed25519 AAAAC3 test@host" {
		t.Errorf("get after patch = %+v", got)
	}
}

// stubHealth is the core.PXEHealthProvider fake for the health endpoint test.
type stubHealth struct{ err error }

func (h stubHealth) Health(_ context.Context) (*core.PXEHealth, error) {
	if h.err != nil {
		return nil, h.err
	}
	return &core.PXEHealth{
		Interface:    "eth0",
		IPAddress:    "10.0.0.5",
		TFTP:         core.ServiceStatus{State: core.StateListening, Addr: "0.0.0.0:69"},
		HTTP:         core.ServiceStatus{State: core.StateListening, Addr: "0.0.0.0:8080"},
		Counters:     core.PXECounters{Checkins: 3},
		RecentErrors: []core.RecentError{},
	}, nil
}

func TestPXEHealthEndpoint(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus, WithHealth(stubHealth{}))
	ts := newTestAPIServer(t, srv)

	w := request(t, ts, http.MethodGet, "/api/v1/pxe/health", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("health: %d %s", w.Code, w.Body.String())
	}
	h := decode[core.PXEHealth](t, w)
	if h.Interface != "eth0" || h.TFTP.State != core.StateListening || h.Counters.Checkins != 3 {
		t.Errorf("health = %+v", h)
	}

	// Without a provider → 501.
	srv2 := newTestServer(t, st, bus)
	ts2 := newTestAPIServer(t, srv2)
	w = request(t, ts2, http.MethodGet, "/api/v1/pxe/health", nil)
	if w.Code != http.StatusNotImplemented {
		t.Errorf("health without provider: %d, want 501", w.Code)
	}
}

func TestSPAFallbackAndAPI404s(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus, WithWebFS(web.FS()))
	ts := newTestAPIServer(t, srv)

	// Root serves the embedded index.html.
	w := request(t, ts, http.MethodGet, "/", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("root: %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("root content-type = %q", ct)
	}
	if !strings.Contains(w.Body.String(), "<title>FastFarm</title>") {
		t.Errorf("root body = %.120q", w.Body.String())
	}

	// Unknown client-side route falls back to index.html (SPA routing).
	w = request(t, ts, http.MethodGet, "/nodes/some-id", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("spa fallback: %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "<title>FastFarm</title>") {
		t.Errorf("spa fallback body = %.120q", w.Body.String())
	}

	// Unknown API path → JSON 404, not the SPA shell.
	w = request(t, ts, http.MethodGet, "/api/v1/nope", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("api 404: %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("api 404 content-type = %q", ct)
	}
	if env := decode[core.ErrorResponse](t, w); env.Error == "" {
		t.Errorf("api 404 envelope = %s", w.Body.String())
	}

	// /boot with a non-.ipxe name → 404 (handler rejects the suffix).
	w = request(t, ts, http.MethodGet, "/boot/readme.txt", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("boot non-ipxe: %d, want 404", w.Code)
	}
}

// TestSPAAssetsPrefixServesUIBundle is the regression pin for the black-page
// bug: the Vite build emits the SPA's own JS/CSS under /assets/
// (single-segment paths like /assets/index-<hash>.js). Those must be served
// from the embedded bundle — the dedicated GET /assets/{image_id}/{file}
// route only matches two-segment image-asset paths, so single-segment UI
// asset requests land in the SPA fallback, which must not blanket-404 the
// whole /assets/ prefix. Only assets/* paths absent from the bundle keep
// answering the JSON error envelope.
func TestSPAAssetsPrefixServesUIBundle(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	uiFS := fstest.MapFS{
		"index.html":              &fstest.MapFile{Data: []byte("<html><title>FastFarm</title></html>")},
		"assets/index-abc123.js":  &fstest.MapFile{Data: []byte("console.log(1)")},
		"assets/index-abc123.css": &fstest.MapFile{Data: []byte("body{margin:0}")},
	}
	srv := newTestServer(t, st, bus, WithWebFS(uiFS))
	ts := newTestAPIServer(t, srv)

	for _, tc := range []struct{ path, wantCT string }{
		{"/assets/index-abc123.js", "javascript"},
		{"/assets/index-abc123.css", "text/css"},
	} {
		w := request(t, ts, http.MethodGet, tc.path, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d, want 200", tc.path, w.Code)
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, tc.wantCT) {
			t.Errorf("%s content-type = %q, want %q", tc.path, ct, tc.wantCT)
		}
		if w.Body.Len() == 0 {
			t.Errorf("%s: empty body", tc.path)
		}
	}

	// An assets/* path that is not in the bundle still answers the JSON
	// error envelope, never the SPA shell.
	w := request(t, ts, http.MethodGet, "/assets/nope.js", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown asset: %d, want 404", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("unknown asset content-type = %q, want JSON", ct)
	}

	// Unknown client-side routes still fall back to the SPA shell.
	w = request(t, ts, http.MethodGet, "/nodes/some-id", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<title>FastFarm</title>") {
		t.Errorf("spa fallback: %d body=%.80q", w.Code, w.Body.String())
	}
}

func TestServerCounters(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	const mac = "cc:cc:cc:00:00:01"
	// A ready image matching the report's tags so checkin boots the node
	// (discovering → booting) and ready can then move it online.
	createReadyImage(t, st, "any-image", []core.ImageTag{{Tag: "#nvidia"}})
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac)); w.Code != http.StatusOK {
		t.Fatalf("checkin: %d", w.Code)
	}
	if w := request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil); w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d", w.Code)
	}
	if w := request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{IP: "10.1.1.1"}); w.Code != http.StatusOK {
		t.Fatalf("ready: %d %s", w.Code, w.Body.String())
	}
	c := srv.Counters()
	if c.Checkins != 1 || c.IPXEScriptsServed != 1 || c.ReadyCallbacks != 1 {
		t.Errorf("counters = %+v", c)
	}
}

func TestDeleteBuiltinImageRejected(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	if _, err := st.CreateImage(context.Background(), core.Image{
		ID:          "default",
		Name:        "default",
		Arch:        "x86_64",
		BuildStatus: core.BuildReady,
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
	}); err != nil {
		t.Fatalf("CreateImage: %v", err)
	}

	w := request(t, ts, http.MethodDelete, "/api/v1/images/default", nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("DELETE builtin status = %d body=%s, want 409", w.Code, w.Body.String())
	}
	if _, err := st.GetImageByID(context.Background(), "default"); err != nil {
		t.Fatalf("builtin image was removed despite 409: %v", err)
	}
}

// contains / countOf are small slice helpers.
func contains(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

func countOf(hay []string, needle string) int {
	n := 0
	for _, s := range hay {
		if s == needle {
			n++
		}
	}
	return n
}
