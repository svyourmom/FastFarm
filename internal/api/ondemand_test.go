package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/pxe"
)

// ondemandTestBuilder is a controllable ImageBuilder. Build calls are recorded
// before they block, which lets tests observe the exact FIFO order and keep an
// image in building state for API assertions. The queue, rather than this fake,
// persists terminal statuses.
type ondemandTestBuilder struct {
	mu        sync.Mutex
	order     []string
	release   map[string]chan struct{}
	releaseMu map[string]*sync.Once
	active    int32
	maxActive int32
}

func newOndemandTestBuilder() *ondemandTestBuilder {
	return &ondemandTestBuilder{
		release:   make(map[string]chan struct{}),
		releaseMu: make(map[string]*sync.Once),
	}
}

func (b *ondemandTestBuilder) hold(imageID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.release[imageID] == nil {
		b.release[imageID] = make(chan struct{})
		b.releaseMu[imageID] = &sync.Once{}
	}
}

func (b *ondemandTestBuilder) releaseBuild(imageID string) {
	b.mu.Lock()
	ch := b.release[imageID]
	once := b.releaseMu[imageID]
	b.mu.Unlock()
	if ch != nil && once != nil {
		once.Do(func() { close(ch) })
	}
}

func (b *ondemandTestBuilder) Build(ctx context.Context, img core.Image, _ func(string)) error {
	current := atomic.AddInt32(&b.active, 1)
	for {
		maximum := atomic.LoadInt32(&b.maxActive)
		if current <= maximum || atomic.CompareAndSwapInt32(&b.maxActive, maximum, current) {
			break
		}
	}
	defer atomic.AddInt32(&b.active, -1)

	b.mu.Lock()
	b.order = append(b.order, img.ID)
	release := b.release[img.ID]
	b.mu.Unlock()
	if release != nil {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (b *ondemandTestBuilder) EnsureDefault(context.Context) (*core.Image, error) {
	return nil, nil
}

func (b *ondemandTestBuilder) builds() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.order...)
}

func (b *ondemandTestBuilder) maximumActive() int32 {
	return atomic.LoadInt32(&b.maxActive)
}

func waitForBuild(t *testing.T, b *ondemandTestBuilder, imageID string) {
	t.Helper()
	if !waitFor(t, 5*time.Second, func() bool {
		for _, id := range b.builds() {
			if id == imageID {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("timed out waiting for build of %s; order=%v", imageID, b.builds())
	}
}

func waitForImageStatus(t *testing.T, st core.Store, imageID string, status core.BuildStatus) {
	t.Helper()
	if !waitFor(t, 5*time.Second, func() bool {
		img, err := st.GetImageByID(context.Background(), imageID)
		return err == nil && img.BuildStatus == status
	}) {
		img, err := st.GetImageByID(context.Background(), imageID)
		t.Fatalf("timed out waiting for image %s status %q (image=%+v err=%v)", imageID, status, img, err)
	}
}

func createOnDemandImage(t *testing.T, st core.Store, name string, status core.BuildStatus) *core.Image {
	t.Helper()
	return createImage(t, st, core.Image{
		Name:        name,
		Arch:        core.ArchX86_64,
		BuildStatus: status,
		Enabled:     true,
		Source:      core.SourceUI,
		OCIRef:      "example.invalid/" + name + ":latest",
	})
}

func TestOnDemandManualBuildQueueHTTP(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := newOndemandTestBuilder()
	first := createOnDemandImage(t, st, "first", core.BuildPending)
	second := createImage(t, st, core.Image{
		Name: "second", Arch: core.ArchX86_64, BuildStatus: core.BuildReady,
		Enabled: true, Source: core.SourceGit, OCIRef: "example.invalid/second:latest",
		GitCommit: "new-commit", BuiltCommit: "old-commit",
	})
	builder.hold(first.ID)
	builder.hold(second.ID)
	srv := newTestServer(t, st, bus, WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)

	w := request(t, ts, http.MethodPost, "/api/v1/images/"+first.ID+"/build", nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("idle build: %d %s", w.Code, w.Body.String())
	}
	firstDTO := decode[core.ImageDTO](t, w)
	if firstDTO.BuildStatus != core.BuildBuilding || firstDTO.BuildQueued {
		t.Errorf("idle build DTO = %+v, want building and not queued", firstDTO)
	}
	waitForBuild(t, builder, first.ID)

	// A busy rebuild of a ready image waits without destroying its working
	// artifacts or changing its persisted status prematurely.
	w = request(t, ts, http.MethodPost, "/api/v1/images/"+second.ID+"/build", nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("queued build: %d %s", w.Code, w.Body.String())
	}
	secondDTO := decode[core.ImageDTO](t, w)
	if !secondDTO.BuildQueued || secondDTO.BuildStatus != core.BuildReady {
		t.Errorf("queued build DTO = %+v, want ready with build_queued", secondDTO)
	}
	if !secondDTO.UpdateAvailable || secondDTO.BuiltCommit != "old-commit" {
		t.Errorf("Git update metadata = %+v, want old built commit and update available", secondDTO)
	}
	stored, err := st.GetImageByID(context.Background(), second.ID)
	if err != nil || stored.BuildStatus != core.BuildReady {
		t.Fatalf("queued ready image was clobbered: image=%+v err=%v", stored, err)
	}

	for _, id := range []string{first.ID, second.ID} {
		if w := request(t, ts, http.MethodPost, "/api/v1/images/"+id+"/build", nil); w.Code != http.StatusConflict {
			t.Errorf("duplicate build %s: %d, want 409", id, w.Code)
		}
	}
	builtin := createImage(t, st, core.Image{
		Name: "builtin", Arch: core.ArchX86_64, BuildStatus: core.BuildReady,
		Enabled: true, Source: core.SourceBuiltin, OCIRef: "example.invalid/builtin:latest",
	})
	if w := request(t, ts, http.MethodPost, "/api/v1/images/"+builtin.ID+"/build", nil); w.Code != http.StatusConflict {
		t.Errorf("builtin build: %d, want 409", w.Code)
	}
	if w := request(t, ts, http.MethodPost, "/api/v1/images/missing/build", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown build: %d, want 404", w.Code)
	}

	builder.releaseBuild(first.ID)
	waitForBuild(t, builder, second.ID)
	waitForImageStatus(t, st, first.ID, core.BuildReady)
	stored, err = st.GetImageByID(context.Background(), second.ID)
	if err != nil || stored.BuildStatus != core.BuildBuilding {
		t.Errorf("second image after dequeue = %+v, err=%v; want building", stored, err)
	}
	builder.releaseBuild(second.ID)
	waitForImageStatus(t, st, second.ID, core.BuildReady)
	if got := builder.builds(); len(got) != 2 || got[0] != first.ID || got[1] != second.ID {
		t.Errorf("build order = %v, want [%s %s]", got, first.ID, second.ID)
	}
	if got := builder.maximumActive(); got != 1 {
		t.Errorf("maximum concurrent builds = %d, want 1", got)
	}
	if !waitFor(t, 5*time.Second, func() bool { return !srv.buildQueue.IsQueued(second.ID) }) {
		t.Error("second image remained queued after its build finished")
	}
}

func TestOnDemandPinPreviewCheckinAndIPXE(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := newOndemandTestBuilder()
	defaultImage := createImage(t, st, core.Image{
		Name: "default-x86_64", Arch: core.ArchX86_64, BuildStatus: core.BuildReady,
		Enabled: true, IsDefault: true, Source: core.SourceBuiltin,
		OCIRef: "example.invalid/default:latest",
	})
	blocker := createOnDemandImage(t, st, "blocker", core.BuildPending)
	desired := createImage(t, st, core.Image{
		Name: "gpu-train", Arch: core.ArchX86_64, BuildStatus: core.BuildPending,
		Enabled: true, Source: core.SourceGit, OCIRef: "example.invalid/gpu:latest",
		Tags: []core.ImageTag{{Tag: "#gpu-demand", Required: true}},
	})
	builder.hold(blocker.ID)
	builder.hold(desired.ID)
	srv := newTestServer(t, st, bus, WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()
	const mac = "aa:bb:cc:00:10:01"
	node, err := st.UpsertDiscoveredNode(ctx, mac, "uuid-on-demand", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetManualTags(ctx, node.ID, []string{"#gpu-demand"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateNode(ctx, node.ID, core.NodePatch{PinnedImageID: &desired.ID}); err != nil {
		t.Fatal(err)
	}

	// The preview sees a pending desired image before any build demand exists.
	w := request(t, ts, http.MethodGet, "/api/v1/selection/preview", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("pending preview: %d %s", w.Code, w.Body.String())
	}
	row := previewRowForNode(t, decode[core.SelectionPreviewDTO](t, w), node.ID)
	if row.NextImageID != desired.ID || row.NextImageStatus != core.BuildPending || row.NextImageQueued {
		t.Errorf("pending preview row = %+v", row)
	}

	// Hold one build open, then pin the desired image. It must be queued without
	// changing its pending status and must be visible as queued in the preview.
	w = request(t, ts, http.MethodPost, "/api/v1/images/"+blocker.ID+"/build", nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("blocker build: %d %s", w.Code, w.Body.String())
	}
	waitForBuild(t, builder, blocker.ID)
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, map[string]any{"pinned_image_id": desired.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("pin pending image: %d %s", w.Code, w.Body.String())
	}
	if !srv.buildQueue.IsQueued(desired.ID) {
		t.Error("pending pin was not queued behind the active build")
	}
	stored, err := st.GetImageByID(ctx, desired.ID)
	if err != nil || stored.BuildStatus != core.BuildPending {
		t.Errorf("queued desired image = %+v, err=%v; want pending", stored, err)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/selection/preview", nil)
	row = previewRowForNode(t, decode[core.SelectionPreviewDTO](t, w), node.ID)
	if row.NextImageStatus != core.BuildPending || !row.NextImageQueued {
		t.Errorf("queued preview row = %+v", row)
	}

	// Both node-facing paths suppress assignment while the desired image is
	// waiting, and PXE receives the bounded 30-second retry script.
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("waiting iPXE: %d %s", w.Code, w.Body.String())
	}
	wantWait := pxe.RenderBuildWait(desired.Name, pxe.JoinURL(ts.URL, "/boot/"+mac+".ipxe"), 30)
	if got := w.Body.String(); got != wantWait {
		t.Errorf("waiting iPXE script mismatch\ngot:\n%s\nwant:\n%s", got, wantWait)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("waiting checkin: %d %s", w.Code, w.Body.String())
	}
	checkin := decode[core.CheckinResponse](t, w)
	if checkin.Image != nil || checkin.Status != core.StatusDiscovering {
		t.Errorf("waiting checkin = %+v, want no image and discovering", checkin)
	}

	// Releasing the blocker starts exactly the queued desired build. Once it is
	// active, the preview and PXE path reflect building rather than queued.
	builder.releaseBuild(blocker.ID)
	waitForBuild(t, builder, desired.ID)
	waitForImageStatus(t, st, desired.ID, core.BuildBuilding)
	w = request(t, ts, http.MethodGet, "/api/v1/selection/preview", nil)
	row = previewRowForNode(t, decode[core.SelectionPreviewDTO](t, w), node.ID)
	if row.NextImageStatus != core.BuildBuilding || row.NextImageQueued {
		t.Errorf("building preview row = %+v", row)
	}
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if got := w.Body.String(); got != wantWait {
		t.Errorf("building iPXE script mismatch\ngot:\n%s\nwant:\n%s", got, wantWait)
	}

	builder.releaseBuild(desired.ID)
	waitForImageStatus(t, st, desired.ID, core.BuildReady)
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/assets/"+desired.ID+"/vmlinuz") {
		t.Errorf("ready iPXE did not boot desired image: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("ready checkin: %d %s", w.Code, w.Body.String())
	}
	checkin = decode[core.CheckinResponse](t, w)
	if checkin.Image == nil || checkin.Image.ID != desired.ID || checkin.Status != core.StatusBooting {
		t.Errorf("ready checkin = %+v, want desired assignment and booting", checkin)
	}
	if got := builder.builds(); len(got) != 2 || got[0] != blocker.ID || got[1] != desired.ID {
		t.Errorf("build order = %v, want blocker then desired", got)
	}
	if got := builder.maximumActive(); got != 1 {
		t.Errorf("maximum concurrent builds = %d, want 1", got)
	}
	_ = defaultImage // the ready default remains available for fallback tests.
}

func previewRowForNode(t *testing.T, preview core.SelectionPreviewDTO, nodeID string) core.PreviewRowDTO {
	t.Helper()
	for _, row := range preview.Rows {
		if row.NodeID == nodeID {
			return row
		}
	}
	t.Fatalf("preview has no row for node %s: %+v", nodeID, preview.Rows)
	return core.PreviewRowDTO{}
}

func TestOnDemandFailedAndForeignImagesFallBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		foreign bool
		failed  bool
		builtin bool
	}{
		{name: "failed", failed: true},
		{name: "foreign Containerfile", foreign: true},
		{name: "pending builtin", builtin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			bus := newTestBus(t)
			builder := newOndemandTestBuilder()
			fallback := createImage(t, st, core.Image{
				Name: "default-x86_64", Arch: core.ArchX86_64, BuildStatus: core.BuildReady,
				Enabled: true, IsDefault: true, Source: core.SourceBuiltin,
				OCIRef: "example.invalid/default:latest",
			})
			var desired *core.Image
			if tc.builtin {
				desired = createImage(t, st, core.Image{
					Name: "desired", Arch: core.ArchX86_64, BuildStatus: core.BuildPending,
					Enabled: true, Source: core.SourceBuiltin, OCIRef: "example.invalid/desired:latest",
				})
			} else {
				desired = createOnDemandImage(t, st, "desired", core.BuildPending)
			}
			switch {
			case tc.foreign:
				desired.Arch = core.ArchARM64
				desired.OCIRef = ""
				desired.ContainerfilePath = "/repo/Containerfile"
				if _, err := st.UpdateImage(context.Background(), desired.ID, core.ImagePatch{
					Arch: &desired.Arch, OCIRef: &desired.OCIRef, ContainerfilePath: &desired.ContainerfilePath,
				}); err != nil {
					t.Fatal(err)
				}
			case tc.failed:
				failed := core.BuildFailed
				if _, err := st.UpdateImageBuild(context.Background(), desired.ID, core.ImageBuildPatch{Status: &failed}); err != nil {
					t.Fatal(err)
				}
			}
			srv := newTestServer(t, st, bus, WithBuilder(builder), WithHostArch(core.ArchX86_64))
			ts := newTestAPIServer(t, srv)
			const mac = "aa:bb:cc:00:20:01"
			node, err := st.UpsertDiscoveredNode(context.Background(), mac, "uuid-fallback", core.ArchX86_64)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpdateNode(context.Background(), node.ID, core.NodePatch{PinnedImageID: &desired.ID}); err != nil {
				t.Fatal(err)
			}

			w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
			if w.Code != http.StatusOK {
				t.Fatalf("fallback checkin: %d %s", w.Code, w.Body.String())
			}
			checkin := decode[core.CheckinResponse](t, w)
			if checkin.Image == nil || checkin.Image.ID != fallback.ID {
				t.Errorf("fallback assignment = %+v, want %s", checkin.Image, fallback.ID)
			}
			w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/assets/"+fallback.ID+"/vmlinuz") {
				t.Errorf("fallback iPXE: %d %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "building image") {
				t.Errorf("unbuildable desired image caused an infinite wait: %s", w.Body.String())
			}
			if got := builder.builds(); len(got) != 0 {
				t.Errorf("unbuildable desired image triggered builds: %v", got)
			}
		})
	}
}

func TestOnDemandBuildWaitRetryURLDropsUntrustedQuery(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := newOndemandTestBuilder()
	desired := createOnDemandImage(t, st, "desired", core.BuildPending)
	srv := newTestServer(t, st, bus, WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	const mac = "aa:bb:cc:00:20:02"
	node, err := st.UpsertDiscoveredNode(context.Background(), mac, "uuid-retry-query", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateNode(context.Background(), node.ID, core.NodePatch{PinnedImageID: &desired.ID}); err != nil {
		t.Fatal(err)
	}

	w := request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe?arch=x86_64&evil=foo%0Aboot", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("build-wait iPXE: %d %s", w.Code, w.Body.String())
	}
	retryURL := pxe.JoinURL(ts.URL, "/boot/"+mac+".ipxe") + "?arch=x86_64"
	want := pxe.RenderBuildWait(desired.Name, retryURL, 30)
	if got := w.Body.String(); got != want {
		t.Errorf("sanitized build-wait script mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
	if lines := strings.Split(w.Body.String(), "\n"); len(lines) != 4 {
		t.Errorf("hostile query injected script lines: %q", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "evil") || strings.Contains(w.Body.String(), "%0A") {
		t.Errorf("untrusted query reached retry URL: %s", w.Body.String())
	}
}

func TestOnDemandClusterTriggersAndSyncReconciliation(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := newOndemandTestBuilder()
	srv := newTestServer(t, st, bus, WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()

	nodeImage := createImage(t, st, core.Image{
		Name: "node-image", Arch: core.ArchX86_64, BuildStatus: core.BuildPending,
		Enabled: true, OCIRef: "example.invalid/node:latest",
		Tags: []core.ImageTag{{Tag: "#node", Required: true}},
	})
	clusterImage := createOnDemandImage(t, st, "cluster-image", core.BuildPending)
	unused := createOnDemandImage(t, st, "unused", core.BuildPending)
	node, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:30:01", "uuid-reconcile", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetManualTags(ctx, node.ID, []string{"#node"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCluster(ctx, core.Cluster{Name: "reconcile", ImageID: clusterImage.ID}); err != nil {
		t.Fatal(err)
	}

	// Reconciliation includes node and cluster demand, but not unused recipes.
	srv.ReconcilePendingBuilds(ctx)
	waitForBuild(t, builder, nodeImage.ID)
	waitForBuild(t, builder, clusterImage.ID)
	waitForImageStatus(t, st, nodeImage.ID, core.BuildReady)
	waitForImageStatus(t, st, clusterImage.ID, core.BuildReady)
	if got := builder.builds(); len(got) != 2 {
		t.Errorf("reconciled builds = %v, want node and cluster only", got)
	}
	storedUnused, err := st.GetImageByID(ctx, unused.ID)
	if err != nil || storedUnused.BuildStatus != core.BuildPending {
		t.Errorf("unused image = %+v, err=%v; want pending", storedUnused, err)
	}

	createdImage := createOnDemandImage(t, st, "created-cluster-image", core.BuildPending)
	w := request(t, ts, http.MethodPost, "/api/v1/clusters", core.CreateClusterRequest{Name: "created", ImageID: createdImage.ID})
	if w.Code != http.StatusCreated {
		t.Fatalf("create cluster: %d %s", w.Code, w.Body.String())
	}
	created := decode[core.ClusterDTO](t, w)
	waitForBuild(t, builder, createdImage.ID)

	updatedImage := createOnDemandImage(t, st, "updated-cluster-image", core.BuildPending)
	w = request(t, ts, http.MethodPatch, "/api/v1/clusters/"+created.ID, core.UpdateClusterRequest{ImageID: &updatedImage.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("update cluster: %d %s", w.Code, w.Body.String())
	}
	waitForBuild(t, builder, updatedImage.ID)

	assignedImage := createOnDemandImage(t, st, "assigned-cluster-image", core.BuildPending)
	assignedCluster, err := st.CreateCluster(ctx, core.Cluster{Name: "assigned", ImageID: assignedImage.ID})
	if err != nil {
		t.Fatal(err)
	}
	member, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:30:02", "uuid-member", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/clusters/"+assignedCluster.ID+"/nodes", core.ClusterNodeRequest{MAC: member.MAC, Role: core.RoleWorker})
	if w.Code != http.StatusOK {
		t.Fatalf("assign cluster node: %d %s", w.Code, w.Body.String())
	}
	waitForBuild(t, builder, assignedImage.ID)
	if got := builder.builds(); len(got) != 5 {
		t.Errorf("build count after cluster triggers = %d (%v), want 5", len(got), got)
	}
}

func TestReadyGitUpdateBootsUntilExplicitRebuild(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	builder := newOndemandTestBuilder()
	img := createImage(t, st, core.Image{
		Name: "ready-git", Arch: core.ArchX86_64, BuildStatus: core.BuildReady,
		Enabled: true, IsDefault: true, Source: core.SourceGit,
		OCIRef: "example.invalid/ready-git:latest", GitCommit: "new", BuiltCommit: "old",
	})
	srv := newTestServer(t, st, bus, WithBuilder(builder))
	ts := newTestAPIServer(t, srv)
	w := request(t, ts, http.MethodGet, "/api/v1/images", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list images: %d %s", w.Code, w.Body.String())
	}
	images := decode[core.ImageListResponse](t, w)
	if len(images.Images) != 1 || !images.Images[0].UpdateAvailable || images.Images[0].BuiltCommit != "old" {
		t.Errorf("Git image DTO = %+v", images.Images)
	}
	const mac = "aa:bb:cc:00:40:01"
	if _, err := st.UpsertDiscoveredNode(context.Background(), mac, "uuid-ready-git", core.ArchX86_64); err != nil {
		t.Fatal(err)
	}
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/assets/"+img.ID+"/vmlinuz") {
		t.Errorf("ready Git image did not keep booting old artifacts: %d %s", w.Code, w.Body.String())
	}
	if got := builder.builds(); len(got) != 0 {
		t.Errorf("Git update triggered an automatic rebuild: %v", got)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/images/"+img.ID+"/build", nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("explicit rebuild: %d %s", w.Code, w.Body.String())
	}
	waitForBuild(t, builder, img.ID)
}
