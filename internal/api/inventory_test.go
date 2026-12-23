package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func inventoryYAMLRequest(t *testing.T, ts *httptest.Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return rawRequest(t, ts, http.MethodPost, path, body, map[string]string{"Content-Type": "application/yaml"})
}

func TestInventoryExportDeterministicAndPasswordOptIn(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()
	img := createReadyImage(t, st, "ready-image", nil)
	if _, err := st.ApplyInventoryImport(ctx, []core.InventoryNodeUpsert{
		{MAC: "BB-BB-BB-BB-BB-BB", Hostname: "second", ManualTags: []string{"Zulu", "#alpha"}, PinnedImageID: img.ID, BMCIP: "192.0.2.20", BMCUser: "root", BMCPassword: "secret", UpdateBMCPassword: true},
		{MAC: "aa:bb:cc:dd:ee:01", Hostname: "first", PendingPinnedImage: "future-image"},
	}); err != nil {
		t.Fatal(err)
	}

	w := request(t, ts, http.MethodGet, "/api/v1/inventory/export", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("export: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/yaml; charset=utf-8" {
		t.Errorf("content type = %q", got)
	}
	if got := w.Header().Get("Content-Disposition"); got != `attachment; filename="fastfarm-nodes.yaml"` {
		t.Errorf("content disposition = %q", got)
	}
	body := w.Body.String()
	if !strings.HasPrefix(body, "# FastFarm Node Inventory Export\n") {
		t.Errorf("missing export header: %q", body)
	}
	if strings.Contains(body, "password:") || strings.Contains(body, "secret") {
		t.Errorf("default export disclosed a BMC password: %s", body)
	}
	if strings.Index(body, "aa:bb:cc:dd:ee:01") > strings.Index(body, "bb:bb:bb:bb:bb:bb") {
		t.Errorf("nodes are not MAC sorted: %s", body)
	}
	for _, want := range []string{"pinned_image: ready-image", "pinned_image: future-image", "#alpha", "#zulu"} {
		if !strings.Contains(body, want) {
			t.Errorf("export missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "#nvidia") {
		t.Errorf("export included auto tags: %s", body)
	}

	withPassword := request(t, ts, http.MethodGet, "/api/v1/inventory/export?include_bmc_passwords=true", nil)
	if withPassword.Code != http.StatusOK || !strings.Contains(withPassword.Body.String(), "password: secret") {
		t.Errorf("password opt-in export = %d %s", withPassword.Code, withPassword.Body.String())
	}
	again := request(t, ts, http.MethodGet, "/api/v1/inventory/export", nil)
	if again.Body.String() != body {
		t.Errorf("export is not deterministic:\nfirst:\n%s\nsecond:\n%s", body, again.Body.String())
	}
}

func TestInventoryImportRejectsInvalidDocumentsWithoutWrites(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "unknown field", body: "version: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:01\n    pinned_images: [typo]\n"},
		{name: "duplicate normalized MAC", body: "version: 1\nnodes:\n  - mac: AA-BB-CC-DD-EE-01\n  - mac: aa:bb:cc:dd:ee:01\n"},
		{name: "bad MAC", body: "version: 1\nnodes:\n  - mac: not-a-mac\n"},
		{name: "version", body: "version: 2\nnodes: []\n"},
		{name: "BMC invalid whitespace", body: "version: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:01\n    bmc:\n      ip: \"192.0.2.1 extra\"\n"},
		{name: "BMC invalid numeric IP", body: "version: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:01\n    bmc:\n      ip: 999.999.999.999\n"},
		{name: "BMC URL scheme rejected", body: "version: 1\nnodes:\n  - mac: aa:bb:cc:dd:ee:01\n    bmc:\n      ip: \"https://idrac-01.lab\"\n"},
		{name: "multiple documents", body: "version: 1\nnodes: []\n---\nversion: 1\nnodes: []\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := openTestStore(t)
			srv := newTestServer(t, st, newTestBus(t))
			ts := newTestAPIServer(t, srv)
			// Invalid applies must be just as non-destructive as invalid previews.
			w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", tt.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}
			result := decode[core.InventoryImportResultDTO](t, w)
			if len(result.Errors) == 0 {
				t.Errorf("validation errors missing: %+v", result)
			}
			nodes, err := st.ListNodes(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != 0 {
				t.Errorf("invalid import wrote nodes: %+v", nodes)
			}
		})
	}
}

func TestInventoryImportDryRunApplyAndPasswordPreservation(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()
	pending := createImage(t, st, core.Image{Name: "pending-image", Arch: core.ArchX86_64, BuildStatus: core.BuildPending, Enabled: true, OCIRef: "example.invalid/pending:latest"})
	existing, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:10", "uuid-old", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	hostname := "old-host"
	bmcIP := "192.0.2.1"
	bmcUser := "old-user"
	bmcPassword := "keep-secret"
	if _, err := st.UpdateNode(ctx, existing.ID, core.NodePatch{Hostname: &hostname, BMCIP: &bmcIP, BMCUser: &bmcUser, BMCPassword: &bmcPassword}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetManualTags(ctx, existing.ID, []string{"#old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:11", "", core.ArchX86_64); err != nil {
		t.Fatal(err)
	}

	document := `version: 1
nodes:
  - mac: AA-BB-CC-DD-EE-10
    hostname: new-host
    manual_tags: [Rack-A, "#K8S", rack-a]
    pinned_image: pending-image
    bmc:
      ip: 192.0.2.10
      user: root
  - mac: aa:bb:cc:dd:ee:12
    hostname: preseeded
    manual_tags: ["#Operators"]
    pinned_image: future-image
    disabled: true
    bmc:
      ip: 192.0.2.12
      user: admin
      password: new-secret
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=true", document)
	if w.Code != http.StatusOK {
		t.Fatalf("dry run: %d %s", w.Code, w.Body.String())
	}
	preview := decode[core.InventoryImportResultDTO](t, w)
	if preview.Created != 1 || preview.Updated != 1 || preview.Unchanged != 0 || !preview.DryRun {
		t.Errorf("preview counts = %+v", preview)
	}
	if len(preview.Warnings) != 1 || !strings.Contains(preview.Warnings[0].Message, "future-image") {
		t.Errorf("preview warnings = %+v", preview.Warnings)
	}
	if len(preview.BuildsQueued) != 1 || preview.BuildsQueued[0] != pending.Name {
		t.Errorf("preview builds = %v, want %s", preview.BuildsQueued, pending.Name)
	}
	before, _ := st.GetNodeByID(ctx, existing.ID)
	if before.Hostname != "old-host" || before.BMCPassword != "keep-secret" {
		t.Errorf("dry run modified existing node: %+v", before)
	}
	if _, err := st.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:12"); err == nil {
		t.Error("dry run created the new node")
	}

	w = inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	applied := decode[core.InventoryImportResultDTO](t, w)
	if applied.DryRun || applied.Created != 1 || applied.Updated != 1 {
		t.Errorf("apply result = %+v", applied)
	}
	updated, err := st.GetNodeByID(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Hostname != "new-host" || updated.BMCIP != "192.0.2.10" || updated.BMCUser != "root" || updated.BMCPassword != "keep-secret" {
		t.Errorf("updated operator fields/password = %+v", updated)
	}
	if updated.PinnedImageID != pending.ID || updated.PendingPinnedImage != "" {
		t.Errorf("known pin = id %q pending %q", updated.PinnedImageID, updated.PendingPinnedImage)
	}
	tags, err := st.ListNodeTags(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || tags[0].Tag != "#k8s" || tags[1].Tag != "#rack-a" {
		t.Errorf("normalized manual tags = %+v", tags)
	}
	preseeded, err := st.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:12")
	if err != nil {
		t.Fatal(err)
	}
	if preseeded.Arch != "" || preseeded.LastSeenAt != nil || preseeded.Status != core.StatusDisabled || preseeded.PendingPinnedImage != "future-image" || preseeded.BMCPassword != "new-secret" {
		t.Errorf("pre-seeded row = %+v", preseeded)
	}
	if _, err := st.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:11"); err != nil {
		t.Errorf("omitted node was deleted: %v", err)
	}

	w = inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=true", document)
	if w.Code != http.StatusOK {
		t.Fatalf("second dry run: %d %s", w.Code, w.Body.String())
	}
	unchanged := decode[core.InventoryImportResultDTO](t, w)
	if unchanged.Unchanged != 2 || unchanged.Created != 0 || unchanged.Updated != 0 {
		t.Errorf("idempotent preview = %+v", unchanged)
	}
}

func TestInventoryImportBlankPasswordPreservesExistingSecret(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()
	node, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:13", "uuid-password", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	password := "keep-blank-secret"
	if _, err := st.UpdateNode(ctx, node.ID, core.NodePatch{BMCPassword: &password}); err != nil {
		t.Fatal(err)
	}
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:13
    hostname: blank-password
    bmc:
      ip: 192.0.2.13
      user: root
      password: ""
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("blank-password import: %d %s", w.Code, w.Body.String())
	}
	updated, err := st.GetNodeByID(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Hostname != "blank-password" || updated.BMCPassword != password {
		t.Errorf("blank password did not preserve secret: %+v", updated)
	}
}

func TestInventoryPreseededDiscoveryPreservesImportedFields(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	stageDiscoveryBundle(t, srv, core.ArchX86_64)
	ts := newTestAPIServer(t, srv)
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:20
    hostname: imported-host
    manual_tags: ["#Operators"]
    pinned_image: not-created-yet
    bmc:
      ip: 192.0.2.20
      user: root
      password: secret
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	const mac = "aa:bb:cc:dd:ee:20"
	w = request(t, ts, http.MethodGet, "/boot/"+mac+".ipxe?arch=x86_64", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/assets/discovery-x86_64/vmlinuz") {
		t.Fatalf("pre-seeded Discovery script = %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac))
	if w.Code != http.StatusOK {
		t.Fatalf("checkin: %d %s", w.Code, w.Body.String())
	}
	node, err := st.GetNodeByMAC(context.Background(), mac)
	if err != nil {
		t.Fatal(err)
	}
	if node.Arch != core.ArchX86_64 || node.SystemUUID != "uuid-1234" || node.LastSeenAt == nil {
		t.Errorf("Discovery hardware fields not filled: %+v", node)
	}
	if node.Hostname != "imported-host" || node.BMCIP != "192.0.2.20" || node.BMCUser != "root" || node.BMCPassword != "secret" || node.PendingPinnedImage != "not-created-yet" {
		t.Errorf("Discovery changed imported operator fields: %+v", node)
	}
	tags, err := st.ListNodeTags(context.Background(), node.ID)
	if err != nil {
		t.Fatal(err)
	}
	manual := make(map[string]bool)
	auto := make(map[string]bool)
	for _, tag := range tags {
		if tag.Source == core.TagManual {
			manual[tag.Tag] = true
		} else {
			auto[tag.Tag] = true
		}
	}
	if !manual["#operators"] || !auto["#nvidia"] {
		t.Errorf("tags after Discovery = %+v", tags)
	}
}

func TestInventoryPendingPinResolvesOnImageCreateAndRename(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	build := newOndemandTestBuilder()
	srv := newTestServer(t, st, bus, WithBuilder(build), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)
	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:30
    pinned_image: created-later
  - mac: aa:bb:cc:dd:ee:31
    pinned_image: renamed-later
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPost, "/api/v1/images", map[string]any{
		"name": "created-later", "arch": core.ArchX86_64, "oci_ref": "example.invalid/created-later:latest",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create image: %d %s", w.Code, w.Body.String())
	}
	created := decode[core.ImageDTO](t, w)
	node, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:dd:ee:30")
	if err != nil {
		t.Fatal(err)
	}
	if node.PinnedImageID != created.ID || node.PendingPinnedImage != "" {
		t.Errorf("create did not resolve pending pin: %+v", node)
	}
	waitForBuild(t, build, created.ID)

	old := createImage(t, st, core.Image{Name: "old-name", Arch: core.ArchX86_64, BuildStatus: core.BuildPending, Enabled: true, OCIRef: "example.invalid/old:latest"})
	newName := "renamed-later"
	w = request(t, ts, http.MethodPatch, "/api/v1/images/"+old.ID, map[string]any{"name": newName})
	if w.Code != http.StatusOK {
		t.Fatalf("rename image: %d %s", w.Code, w.Body.String())
	}
	renamedNode, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:dd:ee:31")
	if err != nil {
		t.Fatal(err)
	}
	if renamedNode.PinnedImageID != old.ID || renamedNode.PendingPinnedImage != "" {
		t.Errorf("rename did not resolve pending pin: %+v", renamedNode)
	}
	waitForBuild(t, build, old.ID)
}

func TestInventoryImportBodyLimit(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	body := "version: 1\nnodes: []\n# " + strings.Repeat("x", maxRequestBody)
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=true", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("oversized import status = %d, want 400", w.Code)
	}
}

func TestInventoryNodeDTOAndPatchClearPendingPin(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	if _, err := st.ApplyInventoryImport(context.Background(), []core.InventoryNodeUpsert{{MAC: "aa:bb:cc:dd:ee:40", PendingPinnedImage: "future"}}); err != nil {
		t.Fatal(err)
	}
	node, err := st.GetNodeByMAC(context.Background(), "aa:bb:cc:dd:ee:40")
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, ts, http.MethodGet, "/api/v1/nodes/"+node.ID, nil)
	if w.Code != http.StatusOK || decode[core.NodeDTO](t, w).PendingPinnedImage != "future" {
		t.Errorf("node DTO = %d %s", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPatch, "/api/v1/nodes/"+node.ID, map[string]any{"pending_pinned_image": ""})
	if w.Code != http.StatusOK {
		t.Fatalf("clear pending pin: %d %s", w.Code, w.Body.String())
	}
	node, _ = st.GetNodeByMAC(context.Background(), node.MAC)
	if node.PendingPinnedImage != "" {
		t.Errorf("pending pin was not cleared: %+v", node)
	}
}

func TestInventoryBMCHostnameRoundTrip(t *testing.T) {
	st := openTestStore(t)
	srv := newTestServer(t, st, newTestBus(t))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()
	node, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:41", "uuid-bmc-host", core.ArchX86_64)
	if err != nil {
		t.Fatal(err)
	}
	bmcHost := "idrac-gpu01.oob.lab"
	bmcUser := "admin"
	if _, err := st.UpdateNode(ctx, node.ID, core.NodePatch{BMCIP: &bmcHost, BMCUser: &bmcUser}); err != nil {
		t.Fatal(err)
	}

	exp := request(t, ts, http.MethodGet, "/api/v1/inventory/export", nil)
	if exp.Code != http.StatusOK {
		t.Fatalf("export: %d %s", exp.Code, exp.Body.String())
	}
	if !strings.Contains(exp.Body.String(), "ip: "+bmcHost) {
		t.Fatalf("exported YAML missing BMC hostname %q:\n%s", bmcHost, exp.Body.String())
	}

	// Wipe and re-import the exact exported YAML to confirm hostname round-trip.
	if err := st.DeleteNode(ctx, node.ID); err != nil {
		t.Fatal(err)
	}
	imp := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", exp.Body.String())
	if imp.Code != http.StatusOK {
		t.Fatalf("re-import hostname export: %d %s", imp.Code, imp.Body.String())
	}
	reimported, err := st.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:41")
	if err != nil {
		t.Fatal(err)
	}
	if reimported.BMCIP != bmcHost || reimported.BMCUser != bmcUser {
		t.Errorf("re-imported BMC = (%q, %q), want (%q, %q)", reimported.BMCIP, reimported.BMCUser, bmcHost, bmcUser)
	}
}

func TestInventoryDryRunSkipsBuiltinAndForeignContainerfileBuilds(t *testing.T) {
	st := openTestStore(t)
	builder := newOndemandTestBuilder()
	srv := newTestServer(t, st, newTestBus(t), WithBuilder(builder), WithHostArch(core.ArchX86_64))
	ts := newTestAPIServer(t, srv)

	createImage(t, st, core.Image{
		Name: "builtin-pending", Arch: core.ArchX86_64, BuildStatus: core.BuildPending,
		Enabled: true, Source: core.SourceBuiltin, OCIRef: "example.invalid/builtin:latest",
	})
	createImage(t, st, core.Image{
		Name: "foreign-cf-pending", Arch: core.ArchARM64, BuildStatus: core.BuildPending,
		Enabled: true, Source: core.SourceGit, ContainerfilePath: "/repo/arm64/Containerfile",
	})
	createImage(t, st, core.Image{
		Name: "foreign-oci-pending", Arch: core.ArchARM64, BuildStatus: core.BuildPending,
		Enabled: true, Source: core.SourceGit, OCIRef: "example.invalid/arm64-oci:latest",
	})

	document := `version: 1
nodes:
  - mac: aa:bb:cc:dd:ee:42
    pinned_image: builtin-pending
  - mac: aa:bb:cc:dd:ee:43
    pinned_image: foreign-cf-pending
  - mac: aa:bb:cc:dd:ee:44
    pinned_image: foreign-oci-pending
`
	w := inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=true", document)
	if w.Code != http.StatusOK {
		t.Fatalf("dry run: %d %s", w.Code, w.Body.String())
	}
	preview := decode[core.InventoryImportResultDTO](t, w)
	if len(preview.BuildsQueued) != 1 || preview.BuildsQueued[0] != "foreign-oci-pending" {
		t.Errorf("dry run BuildsQueued = %v, want [foreign-oci-pending]", preview.BuildsQueued)
	}
	var sawForeignWarn bool
	for _, warn := range preview.Warnings {
		if warn.MAC == "aa:bb:cc:dd:ee:43" && strings.Contains(warn.Message, "foreign-cf-pending") {
			sawForeignWarn = true
		}
	}
	if !sawForeignWarn {
		t.Errorf("expected foreign Containerfile warning in preview, got %+v", preview.Warnings)
	}

	w = inventoryYAMLRequest(t, ts, "/api/v1/inventory/import?dry_run=false", document)
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	applied := decode[core.InventoryImportResultDTO](t, w)
	if len(applied.BuildsQueued) != 1 || applied.BuildsQueued[0] != "foreign-oci-pending" {
		t.Errorf("apply BuildsQueued = %v, want [foreign-oci-pending] (matching dry run)", applied.BuildsQueued)
	}
}
