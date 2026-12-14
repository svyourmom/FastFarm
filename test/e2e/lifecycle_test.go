package e2e

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/api"
	"github.com/svyourmom/fastfarm/internal/core"
)

// TestNodeLifecycleSevenSteps drives the full MVP node lifecycle end to
// end against a real wired stack (docs/DESIGN_SPEC.md §3 sequence):
//
//	step 1  GET  /api/v1/pxe/health        → all-green readiness + Option 66/67
//	step 2  GET  /boot/{unknown-mac}.ipxe  → Discovery OS script, EventDiscovery, no node row
//	step 3  POST /api/v1/checkin           → node registered, auto tags, image assigned, EventCheckin
//	step 4  GET  /boot/{mac}.ipxe          → image script with rootfs= URL, EventBoot
//	step 5  POST /api/v1/nodes/{mac}/ready → raw core.Node online + heartbeat no-op, EventOnline
//	step 6  OfflineSweeper.SweepOnce       → offline flip via injected clock, EventOffline
//	step 7  DELETE /api/v1/nodes/{id}      → 204 + cascade; next boot serves Discovery again
//
// The sweeper is driven manually with an injected clock (no sleeping): the
// background Run loop is a production concern covered by internal/api unit
// tests; here we assert the SweepOnce contract deterministically.
func TestNodeLifecycleSevenSteps(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	const mac = "aa:bb:cc:dd:ee:ff"
	events := h.subscribe()

	// Fixture: one ready, enabled, tagged image the NVIDIA report can select.
	// Assets are staged under the image dir so /assets/{id}/... streams them.
	imgID := "img-e2e-nvidia"
	imgDir := filepath.Join(h.imageDir, imgID)
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		t.Fatalf("mkdir image dir: %v", err)
	}
	for _, f := range []string{"vmlinuz", "initrd.img", "rootfs.squashfs"} {
		if err := os.WriteFile(filepath.Join(imgDir, f), []byte("stub"), 0o644); err != nil {
			t.Fatalf("write image asset %s: %v", f, err)
		}
	}
	fixture, err := h.st.CreateImage(ctx, core.Image{
		ID:          imgID,
		Name:        "e2e-nvidia-rocky",
		Arch:        "x86_64",
		Source:      core.SourceUI,
		BuildStatus: core.BuildReady,
		Enabled:     true,
		KernelArgs:  "console=ttyS0",
		Priority:    5,
		Tags:        []core.ImageTag{{ImageID: imgID, Tag: core.TagNVIDIA}},
	})
	if err != nil {
		t.Fatalf("CreateImage: %v", err)
	}

	// --- Step 1: PXE health reports every service and asset ready ----------
	t.Run("step1_health_all_green", func(t *testing.T) {
		var health core.PXEHealth
		resp := h.getJSON("/api/v1/pxe/health", &health)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if health.Interface != "lo" || health.IPAddress != "127.0.0.1" {
			t.Errorf("interface/ip = %q/%q, want lo/127.0.0.1", health.Interface, health.IPAddress)
		}
		if health.TFTP.State != core.StateListening || health.TFTP.Addr != h.tftpURL {
			t.Errorf("tftp status = %+v, want listening at %s", health.TFTP, h.tftpURL)
		}
		if health.HTTP.State != core.StateReachable {
			t.Errorf("http state = %q, want reachable (live dial probe)", health.HTTP.State)
		}
		if health.BootloadersBIOS != string(core.AssetReady) || health.BootloadersUEFI != string(core.AssetReady) {
			t.Errorf("bootloaders = %q/%q, want ready/ready", health.BootloadersBIOS, health.BootloadersUEFI)
		}
		if health.DiscoveryOS != core.AssetReady || health.DefaultImage != core.AssetReady {
			t.Errorf("discovery/default = %q/%q, want ready/ready", health.DiscoveryOS, health.DefaultImage)
		}
		// DHCP option payloads the operator configures on the router.
		if health.Option66 != "127.0.0.1" {
			t.Errorf("option_66 = %q, want 127.0.0.1", health.Option66)
		}
		if health.Option67UEFI != "ipxe.efi" || health.Option67BIOS != "undionly.kpxe" {
			t.Errorf("option_67 = %q/%q, want ipxe.efi/undionly.kpxe", health.Option67UEFI, health.Option67BIOS)
		}
		if health.Counters.IPXEScriptsServed != 0 || health.Counters.Checkins != 0 || health.Counters.ReadyCallbacks != 0 {
			t.Errorf("counters not zero at startup: %+v", health.Counters)
		}
	})

	// --- Step 2: unknown MAC boots the Discovery OS --------------------------
	t.Run("step2_unknown_mac_discovery", func(t *testing.T) {
		status, body := h.getRaw("/boot/" + mac + ".ipxe")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		want := "#!ipxe\n" +
			"kernel " + h.baseURL + "/assets/discovery/vmlinuz console=tty0 console=ttyS0,115200 earlyprintk=efi FF_SERVER=" + h.baseURL + "\n" +
			"initrd " + h.baseURL + "/assets/discovery/initrd.img\n" +
			"boot"
		if body != want {
			t.Errorf("discovery script mismatch:\n got: %q\nwant: %q", body, want)
		}
		// Unknown MAC must NOT create a node row (registration happens at
		// checkin, where arch and the full report are known).
		nodes, err := h.st.ListNodes(ctx)
		if err != nil {
			t.Fatalf("ListNodes: %v", err)
		}
		if len(nodes) != 0 {
			t.Errorf("node rows after discovery boot = %d, want 0", len(nodes))
		}
		// EventDiscovery published with the normalized MAC and no node ID.
		evs := events.waitFor(1, core.EventDiscovery)
		if len(evs) != 1 {
			t.Fatalf("discovery events = %d, want 1 (all: %v)", len(evs), events.all())
		}
		if evs[0].MAC != mac || evs[0].NodeID != "" {
			t.Errorf("discovery event = %+v, want mac %q and empty node_id", evs[0], mac)
		}
	})

	// --- Step 3: checkin registers the node and assigns the image -----------
	var nodeID string
	t.Run("step3_checkin_assigns_image", func(t *testing.T) {
		report := core.HardwareReport{
			MAC: mac, Hostname: "node-01", SystemUUID: "uuid-e2e-01",
			Arch: "x86_64", CPUModel: "E2E CPU", CPUCores: 8, CPUThreads: 16,
			MemoryMiB: 131072, // 128 GiB → #mem-64g+ (not #mem-256g+)
			PCIDevices: []core.PCIDevice{{
				VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302", Summary: "NVIDIA H100",
			}},
			NICs: []core.NICReport{{Name: "eth0", MAC: mac, SpeedMbps: 25000, LinkUp: true}},
			BlockDevices: []core.BlockDevice{{
				Name: "nvme0n1", SizeBytes: 3840000000000, Transport: "nvme", Model: "E2E NVMe",
			}},
		}
		var resp core.CheckinResponse
		ckResp := h.postJSON("/api/v1/checkin", core.CheckinRequest{HardwareReport: report}, &resp)
		if ckResp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", ckResp.StatusCode)
		}
		nodeID = resp.NodeID
		if nodeID == "" {
			t.Fatal("checkin returned empty node_id")
		}
		if resp.MAC != mac {
			t.Errorf("mac = %q, want %q", resp.MAC, mac)
		}
		if resp.Status != core.StatusBooting {
			t.Errorf("status = %q, want booting", resp.Status)
		}
		// Auto tags from the hardware report: vendor, memory, NVMe, arch.
		for _, want := range []string{core.TagNVIDIA, core.TagMem64G, core.TagNVMe, "#x86_64"} {
			if !containsTag(resp.Tags, want) {
				t.Errorf("tags %v missing %q", resp.Tags, want)
			}
		}
		if containsTag(resp.Tags, core.TagMem256G) {
			t.Errorf("tags %v must not contain %q (128 GiB < 256 GiB)", resp.Tags, core.TagMem256G)
		}
		// Image assignment: absolute URLs rooted at the base URL.
		if resp.Image == nil {
			t.Fatalf("no image assignment in checkin reply (tags: %v)", resp.Tags)
		}
		assign := resp.Image
		if assign.ID != fixture.ID || assign.Name != fixture.Name {
			t.Errorf("assigned image = %s/%s, want %s/%s", assign.ID, assign.Name, fixture.ID, fixture.Name)
		}
		for name, got := range map[string]string{
			"kernel_url": assign.KernelURL,
			"initrd_url": assign.InitrdURL,
			"rootfs_url": assign.RootfsURL,
		} {
			want := h.baseURL + "/assets/" + imgID + "/" + map[string]string{
				"kernel_url": "vmlinuz", "initrd_url": "initrd.img", "rootfs_url": "rootfs.squashfs",
			}[name]
			if got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		if assign.KernelArgs != "console=ttyS0" {
			t.Errorf("kernel_args = %q, want %q", assign.KernelArgs, "console=ttyS0")
		}
		// The assigned artifact URLs must actually stream the staged files.
		assetResp, assetBody := h.fetchURL(assign.KernelURL)
		if assetResp.StatusCode != http.StatusOK || string(assetBody) != "stub" {
			t.Errorf("asset GET %s = %d %q, want 200 %q", assign.KernelURL, assetResp.StatusCode, assetBody, "stub")
		}
		// EventCheckin published with node ID and selected image name.
		evs := events.waitFor(1, core.EventCheckin)
		if len(evs) != 1 {
			t.Fatalf("checkin events = %d, want 1 (all: %v)", len(evs), events.all())
		}
		if evs[0].NodeID != nodeID || evs[0].Image != fixture.Name {
			t.Errorf("checkin event = %+v, want node %s image %q", evs[0], nodeID, fixture.Name)
		}
		// Store side: hardware report persisted (incl. the reported hostname —
		// note the nodes.hostname COLUMN is only written via PATCH; the report
		// hostname lives in node_reports and surfaces as hardware.hostname).
		saved, err := h.st.LatestHardwareReport(ctx, nodeID)
		if err != nil || saved == nil {
			t.Fatalf("LatestHardwareReport: %v", err)
		}
		if saved.MemoryMiB != 131072 {
			t.Errorf("stored report memory_mib = %d, want 131072", saved.MemoryMiB)
		}
		if saved.Hostname != "node-01" {
			t.Errorf("stored report hostname = %q, want node-01", saved.Hostname)
		}
		tags, err := h.st.ListNodeTags(ctx, nodeID)
		if err != nil {
			t.Fatalf("ListNodeTags: %v", err)
		}
		if len(tags) == 0 {
			t.Error("no auto tags stored for node")
		}
	})

	// --- Step 4: known MAC re-boot serves the image script -------------------
	t.Run("step4_known_mac_image_script", func(t *testing.T) {
		status, body := h.getRaw("/boot/" + mac + ".ipxe")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		// Wave 3.5: the image script carries FF_SERVER/FF_IMAGE/FF_MAC
		// boot params (after the image's own kernel args, before rootfs=)
		// so the ready agent knows where to call back and what it booted.
		want := "#!ipxe\n" +
			"kernel " + h.baseURL + "/assets/" + imgID + "/vmlinuz console=ttyS0" +
			" FF_SERVER=" + h.baseURL +
			" FF_IMAGE=" + fixture.Name +
			" FF_MAC=" + mac +
			" rootfs=" + h.baseURL + "/assets/" + imgID + "/rootfs.squashfs\n" +
			"initrd " + h.baseURL + "/assets/" + imgID + "/initrd.img\n" +
			"boot"
		if body != want {
			t.Errorf("image script mismatch:\n got: %q\nwant: %q", body, want)
		}
		evs := events.waitFor(1, core.EventBoot)
		if len(evs) != 1 {
			t.Fatalf("boot events = %d, want 1 (all: %v)", len(evs), events.all())
		}
		if evs[0].MAC != mac || evs[0].NodeID != nodeID || evs[0].Image != fixture.Name {
			t.Errorf("boot event = %+v, want mac %q node %s image %q", evs[0], mac, nodeID, fixture.Name)
		}
	})

	// --- Step 5: ready callback flips the node online ------------------------
	t.Run("step5_ready_online_and_heartbeat", func(t *testing.T) {
		readyBody := map[string]any{"ip": "192.168.7.50", "image": fixture.Name}
		var node core.Node // handleReady replies with the RAW core.Node (contract audited separately)
		rdResp := h.postJSON("/api/v1/nodes/"+mac+"/ready", readyBody, &node)
		if rdResp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", rdResp.StatusCode)
		}
		if node.ID != nodeID {
			t.Errorf("node id = %q, want %q", node.ID, nodeID)
		}
		if node.Status != core.StatusOnline {
			t.Errorf("status = %q, want online", node.Status)
		}
		if node.IPAddress != "192.168.7.50" {
			t.Errorf("ip_address = %q, want 192.168.7.50", node.IPAddress)
		}
		if node.LastSeenAt == nil {
			t.Error("last_seen_at is nil after ready callback")
		}
		if node.LastBootedImageID != imgID {
			t.Errorf("last_booted_image_id = %q, want %s", node.LastBootedImageID, imgID)
		}
		// The hostname COLUMN is only written by PATCH /api/v1/nodes/{id};
		// checkin stores the reported hostname in node_reports instead (it
		// surfaces as hardware.hostname on the detail DTO). Assert the actual
		// contract: untouched column stays empty.
		if node.Hostname != "" {
			t.Errorf("hostname = %q, want empty (only PATCH writes the column)", node.Hostname)
		}
		evs := events.waitFor(1, core.EventOnline)
		if len(evs) != 1 {
			t.Fatalf("online events = %d, want 1 (all: %v)", len(evs), events.all())
		}
		if evs[0].NodeID != nodeID || evs[0].Image != fixture.Name {
			t.Errorf("online event = %+v, want node %s image %q", evs[0], nodeID, fixture.Name)
		}

		// Heartbeat re-arm: online → online is a no-op refresh (no second
		// event, last_seen re-armed, still 200).
		before := *node.LastSeenAt
		var again core.Node
		hbResp := h.postJSON("/api/v1/nodes/"+mac+"/ready", map[string]any{"ip": "192.168.7.50"}, &again)
		if hbResp.StatusCode != http.StatusOK || again.Status != core.StatusOnline {
			t.Fatalf("heartbeat status = %d/%q, want 200/online", hbResp.StatusCode, again.Status)
		}
		if !again.LastSeenAt.After(before) && !again.LastSeenAt.Equal(before) {
			t.Errorf("last_seen went backwards: %v → %v", before, again.LastSeenAt)
		}
		if got := len(events.ofType(core.EventOnline)); got != 1 {
			t.Errorf("online events after heartbeat = %d, want 1 (no duplicate transition event)", got)
		}
	})

	// --- Step 6: offline sweeper flips the stale node ------------------------
	t.Run("step6_sweeper_offline", func(t *testing.T) {
		// Injected clock: now + 10min makes the 90s threshold cutoff land in
		// the future, so the just-heartbeated node is stale. No sleeping.
		future := time.Now().Add(10 * time.Minute)
		sw := api.NewOfflineSweeper(h.st, h.bus).
			WithThreshold(90 * time.Second).
			WithSweeperNow(func() time.Time { return future })

		flipped, err := sw.SweepOnce(ctx)
		if err != nil {
			t.Fatalf("SweepOnce: %v", err)
		}
		if flipped != 1 {
			t.Fatalf("flipped = %d, want 1", flipped)
		}
		node, err := h.st.GetNodeByMAC(ctx, mac)
		if err != nil {
			t.Fatalf("GetNodeByMAC: %v", err)
		}
		if node.Status != core.StatusOffline {
			t.Errorf("status = %q, want offline", node.Status)
		}
		evs := events.waitFor(1, core.EventOffline)
		if len(evs) != 1 {
			t.Fatalf("offline events = %d, want 1 (all: %v)", len(evs), events.all())
		}
		if evs[0].NodeID != nodeID || evs[0].MAC != mac {
			t.Errorf("offline event = %+v, want node %s mac %s", evs[0], nodeID, mac)
		}
		// Idempotent: a second sweep with the same clock flips nothing.
		flipped, err = sw.SweepOnce(ctx)
		if err != nil || flipped != 0 {
			t.Errorf("second SweepOnce = (%d, %v), want (0, nil)", flipped, err)
		}
		// The management API reflects the flip (list envelope contract).
		var list struct {
			Nodes []core.NodeDTO `json:"nodes"`
		}
		h.getJSON("/api/v1/nodes", &list)
		if len(list.Nodes) != 1 || list.Nodes[0].Status != core.StatusOffline {
			t.Errorf("GET /api/v1/nodes = %+v, want one offline node", list.Nodes)
		}
	})

	// --- Step 7: delete cascades; the MAC is unknown again -------------------
	t.Run("step7_delete_and_cascade", func(t *testing.T) {
		resp, body := h.req(http.MethodDelete, "/api/v1/nodes/"+nodeID, nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d, want 204 (body: %s)", resp.StatusCode, body)
		}
		if len(body) != 0 {
			t.Errorf("204 body = %q, want empty", body)
		}
		// Node gone from the API and the store.
		goneResp, _ := h.req(http.MethodGet, "/api/v1/nodes/"+nodeID, nil)
		if goneResp.StatusCode != http.StatusNotFound {
			t.Errorf("GET deleted node = %d, want 404", goneResp.StatusCode)
		}
		if _, err := h.st.GetNodeByMAC(ctx, mac); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("GetNodeByMAC after delete = %v, want sql.ErrNoRows", err)
		}
		// Cascade: hardware reports and tags deleted with the node
		// (LatestHardwareReport documents (nil, nil) for "none exists").
		if saved, err := h.st.LatestHardwareReport(ctx, nodeID); err != nil || saved != nil {
			t.Errorf("hardware report survived node delete: (%v, %v), want (nil, nil)", saved, err)
		}
		tags, err := h.st.ListNodeTags(ctx, nodeID)
		if err != nil {
			t.Fatalf("ListNodeTags after delete: %v", err)
		}
		if len(tags) != 0 {
			t.Errorf("node tags survived delete: %v", tags)
		}
		// Next boot of the same MAC is Discovery again (row is gone).
		status, script := h.getRaw("/boot/" + mac + ".ipxe")
		if status != http.StatusOK {
			t.Fatalf("post-delete boot status = %d, want 200", status)
		}
		if !strings.HasPrefix(script, "#!ipxe\nkernel "+h.baseURL+"/assets/discovery/vmlinuz") {
			t.Errorf("post-delete script is not the discovery script: %q", script)
		}
		if got := len(events.ofType(core.EventDiscovery)); got != 2 {
			t.Errorf("discovery events = %d, want 2 (initial + post-delete)", got)
		}
	})
}

// containsTag reports whether tags includes want.
func containsTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}
