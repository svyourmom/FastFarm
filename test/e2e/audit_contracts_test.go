package e2e

// audit_contracts_test.go — Wave 3B contract audit part 2: the frozen Go wire
// contracts (internal/core/dto.go + types.go) vs their TypeScript mirrors
// (web/src/api/types.ts) and the list-endpoint envelope convention. Any field
// added, renamed, or re-optionalized on one side without the other fails the
// build. Live harness checks additionally pin the object envelopes on the
// wire and the raw-core.Node reply shape of POST /api/v1/nodes/{mac}/ready.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// TestGoDTOsMatchTypeScript compares json-tag names AND optionality
// (omitempty ⇔ TS `?`) for every DTO that has a TS mirror.
func TestGoDTOsMatchTypeScript(t *testing.T) {
	ts := parseTSInterfaces(t, filepath.Join(repoRoot(t), "web/src/api/types.ts"))

	cases := []struct {
		goValue    any
		tsName     string
		wantFields int // sanity: catches vacuous parses
	}{
		{core.NodeDTO{}, "NodeDTO", 35},
		{core.ImageDTO{}, "ImageDTO", 18},
		{core.PreviewRowDTO{}, "PreviewRowDTO", 12},
		{core.PatchNodeRequest{}, "PatchNodeRequest", 9},
		{core.InventoryImportResultDTO{}, "InventoryImportResultDTO", 8},
		{core.InventoryImportItemDTO{}, "InventoryImportItemDTO", 5},
		{core.InventoryImportIssueDTO{}, "InventoryImportIssueDTO", 3},
		{core.HardwareReport{}, "HardwareReport", 16},
		{core.PXEHealth{}, "PXEHealth", 20},
		{core.NodeListResponse{}, "NodeListResponse", 1},
		{core.GitRepoListResponse{}, "GitRepoListResponse", 1},
		{core.ErrorResponse{}, "ErrorResponse", 1},
		// Companion plugins (docs/PLUGINS.md, migration 005).
		{core.RegisterPluginRequest{}, "RegisterPluginRequest", 6},
		{core.PluginParamDTO{}, "PluginParamDTO", 7},
		{core.PluginCapabilityDTO{}, "PluginCapabilityDTO", 7},
		{core.PluginDTO{}, "PluginDTO", 8},
		{core.PluginListResponse{}, "PluginListResponse", 1},
		{core.PluginActionRequest{}, "PluginActionRequest", 3},
		{core.PluginActionResponse{}, "PluginActionResponse", 2},
		// Built-in DHCP gateway (docs/PLANS/builtin-dhcp-gateway.md Track 0):
		// embedded in PXEHealth under `dhcp`; no separate endpoint.
		{core.DHCPHealthDTO{}, "DHCPHealth", 15},
		{core.DHCPLeaseDTO{}, "DHCPLease", 4},
		// Clustering Slice A (docs/PLANS/kubernetes-clustering.md Track 0).
		{core.ClusterDTO{}, "ClusterDTO", 14},
		{core.ClusterNodeDTO{}, "ClusterNodeDTO", 6},
		{core.CreateClusterRequest{}, "CreateClusterRequest", 2},
		{core.UpdateClusterRequest{}, "UpdateClusterRequest", 3},
		{core.ClusterNodeRequest{}, "ClusterNodeRequest", 3},
		{core.ClusterAssignmentDTO{}, "ClusterAssignmentDTO", 5},
		{core.ClusterListResponse{}, "ClusterListResponse", 1},
		{core.ClusterNodesResponse{}, "ClusterNodesResponse", 1},
		// Clustering Slice B (docs/PLANS/kubernetes-gpu-operators.md Track 0).
		{core.ClusterAddonDTO{}, "ClusterAddonDTO", 9},
		{core.UpdateClusterAddonRequest{}, "UpdateClusterAddonRequest", 4},
		{core.AddonStatusReportDTO{}, "AddonStatusReportDTO", 4},
		{core.AddonStatusUpdateRequest{}, "AddonStatusUpdateRequest", 1},
		// Time management (docs/DESIGN_SPEC.md §9.8).
		{core.TimeSettingsDTO{}, "TimeSettingsDTO", 3},
		{core.UpdateTimeSettingsRequest{}, "UpdateTimeSettingsRequest", 3},
		{core.UpstreamNTPDTO{}, "UpstreamNTPDTO", 7},
		{core.NodeClockDTO{}, "NodeClockDTO", 12},
		{core.TimeDTO{}, "TimeDTO", 5},
		{core.TimeConfigDTO{}, "TimeConfigDTO", 4},
		// NVIDIA UEFI Unlocker (docs/PLANS/nv-uefi-unlocker.md, migration 009).
		{core.UnlockerConfigDTO{}, "UnlockerConfigDTO", 7},
		{core.UpdateUnlockerConfigRequest{}, "UpdateUnlockerConfigRequest", 7},
		{core.UnlockerFamilyStatusDTO{}, "UnlockerFamilyStatusDTO", 4},
		{core.UnlockerPrepareRequest{}, "UnlockerPrepareRequest", 2},
		{core.UnlockerStatusDTO{}, "UnlockerStatusDTO", 8},
	}
	for _, c := range cases {
		goFields := goJSONFields(c.goValue)
		if len(goFields) != c.wantFields {
			t.Errorf("%s: Go side has %d json fields, want %d — struct changed; re-audit",
				c.tsName, len(goFields), c.wantFields)
		}
		tsFields, ok := ts[c.tsName]
		if !ok {
			t.Errorf("web/src/api/types.ts no longer exports interface %s", c.tsName)
			continue
		}
		if len(tsFields) != len(goFields) {
			t.Errorf("%s: field count Go=%d TS=%d", c.tsName, len(goFields), len(tsFields))
		}
		for name, goOptional := range goFields {
			tsOptional, ok := tsFields[name]
			if !ok {
				t.Errorf("%s: Go field %q missing from TS interface", c.tsName, name)
				continue
			}
			if goOptional != tsOptional {
				t.Errorf("%s.%s: optionality drift Go omitempty=%v, TS optional=%v", c.tsName, name, goOptional, tsOptional)
			}
		}
		for name := range tsFields {
			if _, ok := goFields[name]; !ok {
				t.Errorf("%s: TS field %q missing from Go struct", c.tsName, name)
			}
		}
	}
}

// TestImageListEnvelopeInline covers the one list envelope with no named TS
// interface: client.ts inlines `request<{ images: ImageDTO[] }>` while Go
// names it core.ImageListResponse.
func TestImageListEnvelopeInline(t *testing.T) {
	fields := goJSONFields(core.ImageListResponse{})
	if len(fields) != 1 {
		t.Fatalf("ImageListResponse has %d fields, want 1 (images)", len(fields))
	}
	if optional, ok := fields["images"]; !ok || optional {
		t.Errorf("ImageListResponse fields = %v, want exactly one required \"images\"", fields)
	}
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "web/src/api/client.ts"))
	if err != nil {
		t.Fatalf("read client.ts: %v", err)
	}
	if !strings.Contains(string(src), "request<{ images: ImageDTO[] }>") {
		t.Error("client.ts no longer inlines the { images: ImageDTO[] } envelope for GET /images")
	}
}

// TestCheckinRequestFlattensHardwareReport pins the promoted-JSON contract:
// the POST /api/v1/checkin body IS a HardwareReport at the top level (no
// wrapper key), because core.CheckinRequest embeds core.HardwareReport.
func TestCheckinRequestFlattensHardwareReport(t *testing.T) {
	rt := reflect.TypeOf(core.CheckinRequest{})
	if rt.NumField() != 1 {
		t.Fatalf("CheckinRequest has %d fields, want exactly 1 (embedded HardwareReport)", rt.NumField())
	}
	f := rt.Field(0)
	if !f.Anonymous || f.Type != reflect.TypeOf(core.HardwareReport{}) {
		t.Fatalf("CheckinRequest field 0 = %s (anonymous=%v), want embedded core.HardwareReport", f.Type, f.Anonymous)
	}

	// Wire-level: the marshaled key sets must be identical.
	ck, err := json.Marshal(core.CheckinRequest{})
	if err != nil {
		t.Fatalf("marshal CheckinRequest: %v", err)
	}
	hr, err := json.Marshal(core.HardwareReport{})
	if err != nil {
		t.Fatalf("marshal HardwareReport: %v", err)
	}
	if !sameKeySet(ck, hr) {
		t.Errorf("checkin body keys drifted from HardwareReport:\ncheckin: %s\nreport:  %s", ck, hr)
	}
}

// TestListEndpointsReturnObjectEnvelopes is the live half of the envelope
// convention (dto.go header comment): list endpoints answer with objects,
// never bare arrays, so pagination can be added without a breaking change.
func TestListEndpointsReturnObjectEnvelopes(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct{ path, key string }{
		{"/api/v1/nodes", "nodes"},
		{"/api/v1/images", "images"},
		{"/api/v1/git/repos", "repos"},
	} {
		resp, body := h.req(http.MethodGet, c.path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", c.path, resp.StatusCode)
			continue
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Errorf("GET %s: body is not a JSON object: %v", c.path, err)
			continue
		}
		raw, ok := envelope[c.key]
		if !ok {
			t.Errorf("GET %s: envelope missing %q key (got %s)", c.path, c.key, body)
			continue
		}
		if len(raw) == 0 || raw[0] != '[' {
			t.Errorf("GET %s: %q is not a JSON array: %s", c.path, c.key, raw)
		}
		if len(envelope) != 1 {
			t.Errorf("GET %s: envelope has %d keys, want exactly 1 (%q)", c.path, len(envelope), c.key)
		}
	}
}

// TestReadyRepliesWithRawNodeNotDTO pins a subtle frozen contract: handleReady
// answers with the raw core.Node row (writeJSON(w, 200, node)), NOT a NodeDTO.
// The DTO-only tag fields must be absent while the node columns are present.
func TestReadyRepliesWithRawNodeNotDTO(t *testing.T) {
	h := newHarness(t)
	const mac = "aa:bb:cc:dd:ee:f0"

	// Minimal fixture: one ready, enabled, #nvme-tagged image plus a matching
	// NVMe block device in the report, so checkin assigns it (an unassigned
	// checkin leaves the node "discovering", and discovering → online is an
	// illegal transition — the 409 below would then be correct behavior).
	seedAuditImage(t, h, "img-audit-ready", "audit-ready", core.TagNVMe)
	report := core.HardwareReport{
		MAC: mac, Arch: "x86_64", CPUModel: "audit", CPUCores: 4, CPUThreads: 8, MemoryMiB: 8192,
		BlockDevices: []core.BlockDevice{{Name: "nvme0n1", SizeBytes: 1000000000000, Transport: "nvme", Model: "audit"}},
	}
	var ck core.CheckinResponse
	if resp := h.postJSON("/api/v1/checkin", core.CheckinRequest{HardwareReport: report}, &ck); resp.StatusCode != http.StatusOK {
		t.Fatalf("checkin: status = %d", resp.StatusCode)
	}

	resp, body := h.req(http.MethodPost, "/api/v1/nodes/"+mac+"/ready", map[string]any{
		"ip": "127.0.0.1", "image": "",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ready: status = %d, body = %s", resp.StatusCode, body)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("ready reply is not a JSON object: %v", err)
	}
	for _, key := range []string{"id", "mac", "status", "arch", "created_at"} {
		if _, ok := wire[key]; !ok {
			t.Errorf("ready reply missing core.Node field %q (got keys: %v)", key, keysOf(wire))
		}
	}
	for _, dtoOnly := range []string{"auto_tags", "manual_tags", "tags", "hardware"} {
		if _, ok := wire[dtoOnly]; ok {
			t.Errorf("ready reply contains NodeDTO-only field %q — handleReady must answer with the raw core.Node, not a NodeDTO", dtoOnly)
		}
	}
	if string(wire["status"]) != `"online"` {
		t.Errorf("ready reply status = %s, want \"online\"", wire["status"])
	}
}

// --- helpers ------------------------------------------------------------------

// seedAuditImage creates a minimal ready/enabled image carrying one tag
// (no assets staged — checkin only builds URLs, it never stats the disk).
func seedAuditImage(t *testing.T, h *harness, id, name, tag string) {
	t.Helper()
	_, err := h.st.CreateImage(context.Background(), core.Image{
		ID: id, Name: name, Arch: "x86_64", Source: core.SourceUI,
		BuildStatus: core.BuildReady, Enabled: true,
		Tags: []core.ImageTag{{ImageID: id, Tag: tag}},
	})
	if err != nil {
		t.Fatalf("CreateImage(%s): %v", id, err)
	}
}

// goJSONFields maps json tag names → optional (omitempty) for a struct.
func goJSONFields(v any) map[string]bool {
	out := map[string]bool{}
	rt := reflect.TypeOf(v)
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.Anonymous {
			continue // promoted fields are audited where they matter (CheckinRequest)
		}
		tag, ok := f.Tag.Lookup("json")
		if !ok || tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		out[name] = strings.Contains(opts, "omitempty")
	}
	return out
}

var tsInterfaceRe = regexp.MustCompile(`^export interface ([A-Za-z0-9_]+) \{`)

// parseTSInterfaces maps `export interface NAME { member?: type; ... }`
// blocks to member → optional. Comment lines and blanks are ignored.
func parseTSInterfaces(t *testing.T, path string) map[string]map[string]bool {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	memberRe := regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(\?)?:`)
	out := map[string]map[string]bool{}
	var cur map[string]bool
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if cur == nil {
			if m := tsInterfaceRe.FindStringSubmatch(trimmed); m != nil {
				cur = map[string]bool{}
				out[m[1]] = cur
			}
			continue
		}
		if trimmed == "}" {
			cur = nil
			continue
		}
		if m := memberRe.FindStringSubmatch(trimmed); m != nil {
			cur[m[1]] = m[2] == "?"
		}
	}
	return out
}

// sameKeySet compares the top-level JSON object key sets of two payloads.
func sameKeySet(a, b []byte) bool {
	ka, kb := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if err := json.Unmarshal(a, &ka); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &kb); err != nil {
		return false
	}
	if len(ka) != len(kb) {
		return false
	}
	for k := range ka {
		if _, ok := kb[k]; !ok {
			return false
		}
	}
	return true
}

func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
