package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// gpuReport is a hardware report that extracts #nvidia + #x86_64 + #nvme +
// #mem-64g+ auto tags (internal/core/tagger.go MVP rules).
func gpuReport(mac string) core.CheckinRequest {
	return core.CheckinRequest{HardwareReport: core.HardwareReport{
		MAC:          mac,
		Hostname:     "gpu-node-1",
		SystemUUID:   "uuid-1234",
		Manufacturer: "Dell Inc.",
		ProductName:  "PowerEdge R750",
		Arch:         "x86_64",
		CPUModel:     "AMD EPYC 7763",
		CPUCores:     64,
		MemoryMiB:    131072,
		PCIDevices: []core.PCIDevice{
			{VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302", Summary: "NVIDIA H100"},
		},
		BlockDevices: []core.BlockDevice{
			{Name: "nvme0n1", SizeBytes: 3_840_000_000_000, Transport: "nvme"},
		},
	}}
}

func TestCheckinRegistersAndAssignsImage(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	img := createReadyImage(t, st, "gpu-train", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	// Subscribe before the action so the checkin event is captured live.
	sse := openSSE(t, ts)

	const mac = "AA:BB:CC:DD:EE:01"
	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	resp := decode[core.CheckinResponse](t, w)

	if resp.MAC != "aa:bb:cc:dd:ee:01" {
		t.Errorf("mac not normalized: %q", resp.MAC)
	}
	if resp.Status != core.StatusBooting {
		t.Errorf("status = %q, want booting", resp.Status)
	}
	if resp.NodeID == "" {
		t.Error("node_id empty")
	}
	if resp.Image == nil {
		t.Fatal("no image assigned despite a matching ready image")
	}
	if resp.Image.ID != img.ID || resp.Image.Name != "gpu-train" {
		t.Errorf("assigned %+v, want gpu-train (%s)", resp.Image, img.ID)
	}
	// Assignment URLs are absolute and rooted at the request host.
	for name, url := range map[string]string{
		"kernel": resp.Image.KernelURL,
		"initrd": resp.Image.InitrdURL,
		"rootfs": resp.Image.RootfsURL,
	} {
		if !strings.HasPrefix(url, "http://") {
			t.Errorf("%s url not absolute: %q", name, url)
		}
		if !strings.Contains(url, "/assets/"+img.ID+"/") {
			t.Errorf("%s url missing asset path: %q", name, url)
		}
	}
	// Effective tags include the extracted auto tags.
	for _, want := range []string{"#nvidia", "#x86_64", "#nvme", "#mem-64g+"} {
		if !contains(resp.Tags, want) {
			t.Errorf("tag %q missing from %v", want, resp.Tags)
		}
	}

	// EventCheckin was published.
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventCheckin {
		t.Fatalf("checkin event: %+v %v", ev, ok)
	}

	// Second checkin (same MAC): no downgrade, assignment still served.
	w = request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("re-checkin: %d %s", w.Code, w.Body.String())
	}
	resp2 := decode[core.CheckinResponse](t, w)
	if resp2.NodeID != resp.NodeID {
		t.Errorf("re-checkin created a new node: %q vs %q", resp2.NodeID, resp.NodeID)
	}
	if resp2.Image == nil {
		t.Error("re-checkin lost the image assignment")
	}

	// The hardware report is queryable through the node detail endpoint.
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/"+resp.NodeID, nil)
	got := decode[core.NodeDTO](t, w)
	if got.Hardware == nil || got.Hardware.MemoryMiB != 131072 {
		t.Errorf("hardware report = %+v", got.Hardware)
	}
}

func TestCheckinValidation(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	// Invalid MAC → 400.
	bad := gpuReport("not-a-mac")
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", bad); w.Code != http.StatusBadRequest {
		t.Errorf("bad mac: %d, want 400", w.Code)
	}
	// Missing arch → 400.
	noArch := gpuReport("dd:dd:dd:dd:dd:01")
	noArch.Arch = ""
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", noArch); w.Code != http.StatusBadRequest {
		t.Errorf("no arch: %d, want 400", w.Code)
	}
	// Malformed JSON → 400.
	if w := requestRaw(t, ts, http.MethodPost, "/api/v1/checkin", "{invalid"); w.Code != http.StatusBadRequest {
		t.Errorf("malformed: %d, want 400", w.Code)
	}
}

func TestCheckinNoEligibleImageKeepsDiscovering(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus) // no ready images at all
	ts := newTestAPIServer(t, srv)

	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport("ee:ee:ee:ee:ee:01"))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	resp := decode[core.CheckinResponse](t, w)
	if resp.Image != nil {
		t.Errorf("unexpected assignment: %+v", resp.Image)
	}
	if resp.Status != core.StatusDiscovering {
		t.Errorf("status = %q, want discovering (no image to boot)", resp.Status)
	}
	// The node was still registered.
	if resp.NodeID == "" {
		t.Error("node not registered")
	}
}

func TestCheckinDisabledNodeRejected(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	createReadyImage(t, st, "gpu-train", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	const mac = "ff:ff:ff:ff:ff:01"
	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d", w.Code)
	}
	id := decode[core.CheckinResponse](t, w).NodeID

	// Operator disables the node.
	disabled := core.StatusDisabled
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+id, map[string]any{"status": string(disabled)})
	if w.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", w.Code, w.Body.String())
	}

	// Checkin from a disabled node → 409.
	w = request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusConflict {
		t.Errorf("disabled checkin: %d, want 409 (%s)", w.Code, w.Body.String())
	}
}

func TestReadyFlow(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	createReadyImage(t, st, "gpu-train", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	const mac = "aa:bb:cc:00:00:09"
	// Subscribe before the action: the bus replays a ring snapshot on
	// connect, so subscribing after checkin would replay that event first.
	sse := openSSE(t, ts)

	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	// The checkin event arrives live before anything else.
	if ev, ok := sse.Event(3 * time.Second); !ok || ev.Type != core.EventCheckin {
		t.Fatalf("checkin event: %+v %v", ev, ok)
	}

	// First ready callback: booting → online + EventOnline.
	w = request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{
		IP: "10.0.0.9", Image: "gpu-train",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("ready: %d %s", w.Code, w.Body.String())
	}
	node := decode[core.Node](t, w)
	if node.Status != core.StatusOnline {
		t.Errorf("status = %q, want online", node.Status)
	}
	if node.IPAddress != "10.0.0.9" {
		t.Errorf("ip = %q", node.IPAddress)
	}
	if node.LastBootedImageID == "" {
		t.Error("last_booted_image_id not recorded")
	}
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventOnline {
		t.Fatalf("online event: %+v %v", ev, ok)
	}

	// Heartbeat from an online node: no-op refresh, no second event.
	w = request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{IP: "10.0.0.9"})
	if w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
	}
	if _, ok := sse.Event(150 * time.Millisecond); ok {
		t.Error("heartbeat must not publish an online event")
	}

	// Validation: missing ip → 400; unknown MAC → 404.
	w = request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{})
	if w.Code != http.StatusBadRequest {
		t.Errorf("no ip: %d, want 400", w.Code)
	}
	w = request(t, ts, http.MethodPost, "/api/v1/nodes/aa:bb:cc:00:00:ff/ready", core.ReadyRequest{IP: "1.2.3.4"})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown mac: %d, want 404", w.Code)
	}
}

func TestIPXEScriptUnknownMACGetsDiscovery(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	sse := openSSE(t, ts)

	w := request(t, ts, http.MethodGet, "/boot/de:ad:be:ef:00:01.ipxe", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content-type = %q", ct)
	}
	body := w.Body.String()
	if !strings.HasPrefix(body, "#!ipxe\n") {
		t.Errorf("script must start with #!ipxe: %q", body)
	}
	if !strings.Contains(body, "/assets/discovery/vmlinuz") || !strings.Contains(body, "/assets/discovery/initrd.img") {
		t.Errorf("discovery assets missing from script:\n%s", body)
	}
	if !strings.HasPrefix(body, "#!ipxe\nkernel http://") {
		t.Errorf("discovery script shape unexpected:\n%s", body)
	}

	// Unknown MAC PXE-booting into Discovery publishes EventDiscovery.
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventDiscovery || ev.MAC != "de:ad:be:ef:00:01" {
		t.Fatalf("discovery event: %+v %v", ev, ok)
	}
}

// stageDiscoveryBundle drops a complete per-arch Discovery bundle under
// srv.discoveryDir (the layout the entrypoint stages in /data/discovery/<arch>).
func stageDiscoveryBundle(t *testing.T, srv *Server, arch string) {
	t.Helper()
	writeAsset(t, srv.discoveryDir, arch, "vmlinuz", arch+"-KERNEL")
	writeAsset(t, srv.discoveryDir, arch, "initrd.img", arch+"-INITRD")
}

// x86_64DiscoveryArgs is the x86_64 Discovery kernel-args literal (also
// pinned by test/e2e for the legacy flat-bundle fallback).
const x86_64DiscoveryArgs = "console=tty0 console=ttyS0,115200 earlyprintk=efi FF_SERVER="

// arm64DiscoveryArgs is the arm64 Discovery kernel-args literal (PL011
// serial console, no x86-only earlyprintk).
const arm64DiscoveryArgs = "console=tty0 console=ttyAMA0,115200 FF_SERVER="

// TestIPXEScriptUnknownMACArchQuery covers the ?arch= contract of
// GET /boot/{mac}.ipxe for unknown MACs (mixed-arch PXE D4): per-arch
// bundle selection, per-arch kernel args, the aarch64 alias, the legacy
// empty-arch flat fallback, and rejection of unsupported arches.
func TestIPXEScriptUnknownMACArchQuery(t *testing.T) {
	tests := []struct {
		name      string
		arch      string // ?arch= value
		stage     []string
		stageFlat bool
		// Assertions on the served script.
		wantKernel string // asset path the kernel line must carry
		wantArgs   string // kernel-args substring
		noArgs     string // must NOT appear in the script
		// Missing-arch diagnostics (set when the arch cannot be served).
		wantMissing      string
		wantStagedInDiag string
	}{
		{
			name:       "x86_64 per-arch bundle",
			arch:       "x86_64",
			stage:      []string{"x86_64"},
			wantKernel: "/assets/discovery-x86_64/vmlinuz",
			wantArgs:   x86_64DiscoveryArgs,
		},
		{
			name:       "arm64 per-arch bundle",
			arch:       "arm64",
			stage:      []string{"arm64"},
			wantKernel: "/assets/discovery-arm64/vmlinuz",
			wantArgs:   arm64DiscoveryArgs,
			noArgs:     "earlyprintk",
		},
		{
			name:       "aarch64 alias normalizes to arm64",
			arch:       "aarch64",
			stage:      []string{"arm64"},
			wantKernel: "/assets/discovery-arm64/vmlinuz",
			wantArgs:   arm64DiscoveryArgs,
			noArgs:     "earlyprintk",
		},
		{
			name:       "x86 alias normalizes to x86_64",
			arch:       "x86",
			stage:      []string{"x86_64"},
			wantKernel: "/assets/discovery-x86_64/vmlinuz",
			wantArgs:   x86_64DiscoveryArgs,
		},
		{
			name:      "empty arch falls back to legacy flat bundle",
			arch:      "",
			stageFlat: true,
			// The flat fallback pins the x86_64 kernel args (the
			// literal test/e2e asserts), regardless of host arch.
			wantKernel: "/assets/discovery/vmlinuz",
			wantArgs:   x86_64DiscoveryArgs,
		},
		{
			name:             "i386 rejected even with bundles staged",
			arch:             "i386",
			stage:            []string{"x86_64", "arm64"},
			wantMissing:      `architecture "i386"`,
			wantStagedInDiag: "x86_64, arm64",
		},
		{
			name:             "arm32 rejected",
			arch:             "arm32",
			wantMissing:      `architecture "arm32"`,
			wantStagedInDiag: "", // nothing staged → "No Discovery images" line
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := openTestStore(t)
			bus := newTestBus(t)
			srv := newTestServer(t, st, bus)
			ts := newTestAPIServer(t, srv)
			for _, arch := range tt.stage {
				stageDiscoveryBundle(t, srv, arch)
			}
			if tt.stageFlat {
				writeAsset(t, srv.discoveryDir, "", "vmlinuz", "FLAT-KERNEL")
				writeAsset(t, srv.discoveryDir, "", "initrd.img", "FLAT-INITRD")
			}

			path := "/boot/de:ad:be:ef:00:02.ipxe"
			if tt.arch != "" {
				path += "?arch=" + tt.arch
			}
			w := request(t, ts, http.MethodGet, path, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			if !strings.HasPrefix(body, "#!ipxe\n") {
				t.Fatalf("script must start with #!ipxe: %q", body)
			}
			if tt.wantMissing != "" {
				for _, want := range []string{
					"echo FastFarm: no bootable image for " + tt.wantMissing,
					"echo Supported architectures: x86_64, arm64",
					"exit 1",
				} {
					if !strings.Contains(body, want) {
						t.Errorf("arch-missing script missing %q:\n%s", want, body)
					}
				}
				if tt.wantStagedInDiag != "" {
					if !strings.Contains(body, "echo Discovery images staged: "+tt.wantStagedInDiag) {
						t.Errorf("diagnostic missing staged list %q:\n%s", tt.wantStagedInDiag, body)
					}
				} else if !strings.Contains(body, "echo No Discovery images are staged on this server") {
					t.Errorf("empty-staged diagnostic line missing:\n%s", body)
				}
				return
			}
			if !strings.Contains(body, tt.wantKernel) {
				t.Errorf("script missing kernel path %q:\n%s", tt.wantKernel, body)
			}
			if !strings.Contains(body, tt.wantArgs) {
				t.Errorf("script missing kernel args %q:\n%s", tt.wantArgs, body)
			}
			if tt.noArgs != "" && strings.Contains(body, tt.noArgs) {
				t.Errorf("script must not contain %q:\n%s", tt.noArgs, body)
			}
		})
	}
}

// TestIPXEScriptArchMissingPublishesEventError verifies the EventError
// side channel: an unknown MAC requesting an unsupported arch gets the
// arch-missing diagnostic AND an EventError on the SSE feed (no
// EventDiscovery — the client never reaches the Discovery OS).
func TestIPXEScriptArchMissingPublishesEventError(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	sse := openSSE(t, ts)

	w := request(t, ts, http.MethodGet, "/boot/de:ad:be:ef:00:03.ipxe?arch=i386", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "exit 1") {
		t.Errorf("expected arch-missing script:\n%s", w.Body.String())
	}
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventError || ev.MAC != "de:ad:be:ef:00:03" {
		t.Fatalf("arch-missing event: %+v %v", ev, ok)
	}
}

// TestIPXEScriptSupportedArchMissingBundle covers a supported arch with no
// bundle staged for it: the request gets the arch-missing diagnostic (naming
// the arches that ARE staged) while the staged arch keeps booting.
func TestIPXEScriptSupportedArchMissingBundle(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)
	stageDiscoveryBundle(t, srv, "x86_64")

	// ?arch=arm64 with no arm64 bundle (and no flat bundle) → missing,
	// regardless of this host's own architecture.
	w := request(t, ts, http.MethodGet, "/boot/de:ad:be:ef:00:04.ipxe?arch=arm64", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `architecture "arm64"`) || !strings.Contains(body, "echo Discovery images staged: x86_64") || !strings.Contains(body, "exit 1") {
		t.Errorf("unexpected arch-missing script:\n%s", body)
	}

	// The staged arch still boots.
	w = request(t, ts, http.MethodGet, "/boot/de:ad:be:ef:00:05.ipxe?arch=x86_64", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "/assets/discovery-x86_64/vmlinuz") {
		t.Errorf("staged arch not served:\n%s", w.Body.String())
	}
}

// TestIPXEScriptKnownNodeDiscoveryIgnoresArchQuery verifies that a known
// node falling back to Discovery resolves the bundle against the node's own
// architecture (the hardware report is authoritative), ignoring ?arch=.
func TestIPXEScriptKnownNodeDiscoveryIgnoresArchQuery(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus) // no ready images → discovery fallback
	ts := newTestAPIServer(t, srv)
	stageDiscoveryBundle(t, srv, "x86_64")
	stageDiscoveryBundle(t, srv, "arm64")

	// x86_64 node asking for ?arch=arm64 still gets the x86_64 bundle.
	const mac = "aa:bb:cc:00:00:11"
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac)); w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	w := request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe?arch=arm64", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "/assets/discovery-x86_64/vmlinuz") || !strings.Contains(body, x86_64DiscoveryArgs) {
		t.Errorf("x86_64 node must get the x86_64 bundle:\n%s", body)
	}
	if strings.Contains(body, "/assets/discovery-arm64/") || strings.Contains(body, "ttyAMA0") {
		t.Errorf("?arch= must not override a known node's arch:\n%s", body)
	}

	// An aarch64 hardware report (the arm64 alias) gets the arm64 bundle
	// even when ?arch= says x86_64.
	const mac2 = "aa:bb:cc:00:00:12"
	rep := gpuReport(mac2)
	rep.Arch = "aarch64"
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", rep); w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodGet, "/boot/"+mac2+".ipxe?arch=x86_64", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	body = w.Body.String()
	if !strings.Contains(body, "/assets/discovery-arm64/vmlinuz") || !strings.Contains(body, arm64DiscoveryArgs) {
		t.Errorf("aarch64 node must get the arm64 bundle:\n%s", body)
	}
	if strings.Contains(body, "earlyprintk") {
		t.Errorf("arm64 script must not carry x86 earlyprintk:\n%s", body)
	}
}

// TestIPXEScriptKnownNodeUnsupportedArch verifies that a registered node
// whose hardware report says an unsupported arch (true 32-bit x86) gets the
// arch-missing diagnostic + EventError instead of a Discovery boot.
func TestIPXEScriptKnownNodeUnsupportedArch(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus) // no ready images
	ts := newTestAPIServer(t, srv)
	stageDiscoveryBundle(t, srv, "x86_64")

	const mac = "aa:bb:cc:00:00:13"
	sse := openSSE(t, ts)
	rep := gpuReport(mac)
	rep.Arch = "i386"
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", rep); w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	// Drain the checkin event published live above.
	if ev, ok := sse.Event(3 * time.Second); !ok || ev.Type != core.EventCheckin {
		t.Fatalf("checkin event: %+v %v", ev, ok)
	}

	w := request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `architecture "i386"`) || !strings.Contains(body, "exit 1") {
		t.Errorf("expected arch-missing script:\n%s", body)
	}
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventError || ev.MAC != mac {
		t.Fatalf("arch-missing event: %+v %v", ev, ok)
	}
}

func TestIPXEScriptKnownNodeBootsImage(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	img := createReadyImage(t, st, "gpu-train", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	const mac = "aa:bb:cc:00:00:02"
	// Subscribe before the action so the snapshot does not replay the
	// checkin event in front of the boot event.
	sse := openSSE(t, ts)
	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d", w.Code)
	}
	// Sweep the node back to offline so the PXE re-boot path (offline →
	// booting) is exercised.
	if _, err := st.MarkOfflineBefore(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("MarkOfflineBefore: %v", err)
	}
	// Drain the checkin event published live above.
	if ev, ok := sse.Event(3 * time.Second); !ok || ev.Type != core.EventCheckin {
		t.Fatalf("checkin event: %+v %v", ev, ok)
	}

	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "kernel http://") || !strings.Contains(body, "rootfs=http://") {
		t.Errorf("image script shape unexpected:\n%s", body)
	}
	if !strings.Contains(body, "/assets/"+img.ID+"/vmlinuz") || !strings.Contains(body, "/assets/"+img.ID+"/initrd.img") {
		t.Errorf("image asset URLs missing:\n%s", body)
	}

	// The node moved offline → booting and EventBoot was published.
	node, err := st.GetNodeByMAC(context.Background(), mac)
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if node.Status != core.StatusBooting {
		t.Errorf("status = %q, want booting", node.Status)
	}
	ev, ok := sse.Event(3 * time.Second)
	if !ok || ev.Type != core.EventBoot || ev.Image != "gpu-train" {
		t.Fatalf("boot event: %+v %v", ev, ok)
	}
}

func TestIPXEScriptDisabledNodeExits(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	const mac = "aa:bb:cc:00:00:03"
	w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d", w.Code)
	}
	id := decode[core.CheckinResponse](t, w).NodeID
	disabled := core.StatusDisabled
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+id, map[string]any{"status": string(disabled)})
	if w.Code != http.StatusOK {
		t.Fatalf("disable: %d", w.Code)
	}

	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("ipxe: %d", w.Code)
	}
	if got := w.Body.String(); got != "#!ipxe\nexit" {
		t.Errorf("disabled script = %q, want %q", got, "#!ipxe\nexit")
	}
}
