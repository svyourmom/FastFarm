package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/unlocker"
)

func seedStagedUnlockerFamily(t *testing.T, mgr *unlocker.Manager, fam string) {
	t.Helper()
	if err := mgr.EnsureBaseAssets(); err != nil {
		t.Fatalf("EnsureBaseAssets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mgr.AssetsDir(), unlocker.BootEFIName), []byte("MZ-bootx64"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range unlocker.FilesForFamily(fam) {
		if err := os.WriteFile(filepath.Join(mgr.AssetsDir(), f), []byte("bin-"+f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnlockerConfigAndBootFlow(t *testing.T) {
	st := openTestStore(t)
	mgr := unlocker.NewManager(t.TempDir(), unlocker.WithBinDir(""))
	seedStagedUnlockerFamily(t, mgr, unlocker.FamilyGA102)

	srv := newTestServer(t, st, nil, WithUnlocker(mgr), WithBaseURL("http://ff.local:8080"))
	h := srv.Handler()

	// Seed a ready x86_64 image and an RTX 3080 (ga102) node.
	img := createReadyImage(t, st, "k8s-nvdriver-x86_64", []core.ImageTag{{Tag: "#nvidia", Required: true}})
	ctx := context.Background()
	node, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:42", "uuid-42", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHardwareReport(ctx, node.ID, core.HardwareReport{
		MAC:  node.MAC,
		Arch: core.ArchX86_64,
		PCIDevices: []core.PCIDevice{
			{VendorID: "0x10de", DeviceID: "0x2206", Class: "0x0300", Summary: "RTX 3080"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceAutoTags(ctx, node.ID, []string{"#nvidia", "#x86_64"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateNode(ctx, node.ID, core.NodePatch{PinnedImageID: &img.ID}); err != nil {
		t.Fatal(err)
	}

	// Default mode is off -> iPXE script has no unlocker preamble.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot/aa:bb:cc:dd:ee:42.ipxe", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("boot script status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "BOOTX64.EFI") {
		t.Fatalf("unlocker unexpectedly injected while mode=off:\n%s", rec.Body.String())
	}

	// PATCH /api/v1/unlocker -> mode=tagged, countdown=2, extra_tx_ini valid.
	patchBody := `{"mode":"tagged","countdown_sec":2,"reconnect":"off","quadro":false,"extra_tx_ini":"rebar = auto\n"}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/unlocker", strings.NewReader(patchBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/unlocker status=%d body=%s", rec.Code, rec.Body.String())
	}
	var stDTO core.UnlockerStatusDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &stDTO); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if stDTO.Config.Mode != unlocker.ModeTagged || stDTO.EligibleNodes != 1 {
		t.Fatalf("unexpected status DTO: %+v", stDTO)
	}

	// Without #nv-unlock tag, still skipped in mode=tagged.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot/aa:bb:cc:dd:ee:42.ipxe", nil))
	if strings.Contains(rec.Body.String(), "BOOTX64.EFI") {
		t.Fatalf("unlocker unexpectedly injected without #nv-unlock tag")
	}

	// Tag node with #nv-unlock and set per-node override via PATCH /api/v1/nodes/{id}.
	rec = httptest.NewRecorder()
	nodePatch := `{"manual_tags":["#nv-unlock"],"unlocker_tx_ini":"reconnect = on\n"}`
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/nodes/"+node.ID, strings.NewReader(nodePatch)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH node status=%d body=%s", rec.Code, rec.Body.String())
	}
	var nodeDTO core.NodeDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &nodeDTO); err != nil {
		t.Fatal(err)
	}
	if len(nodeDTO.UnlockerFamilies) != 1 || nodeDTO.UnlockerFamilies[0] != unlocker.FamilyGA102 {
		t.Fatalf("UnlockerFamilies = %v, want [ga102]", nodeDTO.UnlockerFamilies)
	}

	// Now boot script injects UEFI-guarded unlocker + ga102 files + FF_NV_UNLOCK=1.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot/aa:bb:cc:dd:ee:42.ipxe", nil))
	script := rec.Body.String()
	for _, want := range []string{
		"iseq ${platform} efi || goto ff_boot",
		"imgfetch --name tx.ini http://ff.local:8080/boot/aa:bb:cc:dd:ee:42/unlocker.ini",
		"imgfetch --name tx-no-early-reconnect.txt http://ff.local:8080/assets/unlocker/tx-no-early-reconnect.txt",
		"imgfetch --name booter_load_ga102.bin http://ff.local:8080/assets/unlocker/booter_load_ga102.bin",
		"imgfetch --name v67-ga102-four-plm.bin http://ff.local:8080/assets/unlocker/v67-ga102-four-plm.bin",
		"chain http://ff.local:8080/assets/unlocker/BOOTX64.EFI",
		"imgfree",
		"FF_NV_UNLOCK=1",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("iPXE script missing %q:\n%s", want, script)
		}
	}

	// GET /boot/{mac}/unlocker.ini reflects merged global + per-node override.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot/aa:bb:cc:dd:ee:42/unlocker.ini", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unlocker.ini status=%d body=%s", rec.Code, rec.Body.String())
	}
	ini := rec.Body.String()
	for _, want := range []string{
		"i_know_what_i_am_doing = 2\n",
		"exit_fw = true\n",
		"no_log = true\n",
		"reconnect = on\n",
		"quadro = false\n",
		"rebar = auto\n",
	} {
		if !strings.Contains(ini, want) {
			t.Errorf("unlocker.ini missing %q:\n%s", want, ini)
		}
	}

	// GET /assets/unlocker/BOOTX64.EFI serves staged file; unknown file 404s.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/unlocker/BOOTX64.EFI", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "MZ-bootx64" {
		t.Fatalf("GET BOOTX64.EFI status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/unlocker/evil.bin", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET evil.bin status=%d, want 404", rec.Code)
	}

	// POST /api/v1/nodes/{mac}/ready reports live unlock verdict -> stored on node & NodeDTO.
	readyBody := `{"ip":"10.0.0.42","image":"k8s-nvdriver-x86_64","nv_unlock_status":"unlocked","nv_unlock_detail":"1/1 GPUs unlocked (10de:2206)"}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/nodes/aa:bb:cc:dd:ee:42/ready", strings.NewReader(readyBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST ready status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes/"+node.ID, nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &nodeDTO); err != nil {
		t.Fatal(err)
	}
	if nodeDTO.NvUnlockStatus != "unlocked" || !strings.Contains(nodeDTO.NvUnlockDetail, "10de:2206") {
		t.Fatalf("NodeDTO unlock verdict = (%q, %q)", nodeDTO.NvUnlockStatus, nodeDTO.NvUnlockDetail)
	}

	// Next PXE boot clears the stale volatile unlock verdict.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot/aa:bb:cc:dd:ee:42.ipxe", nil))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes/"+node.ID, nil))
	var afterPXE core.NodeDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &afterPXE); err != nil {
		t.Fatal(err)
	}
	if afterPXE.NvUnlockStatus != "" || afterPXE.NvUnlockDetail != "" {
		t.Fatalf("expected stale unlock verdict cleared on PXE boot, got (%q, %q)", afterPXE.NvUnlockStatus, afterPXE.NvUnlockDetail)
	}
}
