package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/plugins"
	"gopkg.in/yaml.v3"
)

// inventoryYAMLDocument is the portable, nodes-only inventory envelope. The
// YAML tags are also the strict parser contract: KnownFields rejects misspelled
// or unsupported keys instead of silently discarding operator intent.
type inventoryYAMLDocument struct {
	Version int                 `yaml:"version"`
	Nodes   []inventoryYAMLNode `yaml:"nodes"`
}

type inventoryYAMLNode struct {
	MAC         string            `yaml:"mac"`
	Hostname    string            `yaml:"hostname"`
	ManualTags  []string          `yaml:"manual_tags"`
	PinnedImage string            `yaml:"pinned_image"`
	Disabled    bool              `yaml:"disabled"`
	BMC         *inventoryYAMLBMC `yaml:"bmc"`
}

// inventoryYAMLBMC is kept separate from Node so passwords never become part
// of the normal node JSON representation.
type inventoryYAMLBMC struct {
	IP       string `yaml:"ip"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
}

// Export structs use omitempty deliberately. In particular, a password-free
// export has no bmc.password key, and an empty BMC object is omitted entirely.
type inventoryExportDocument struct {
	Version int                   `yaml:"version"`
	Nodes   []inventoryExportNode `yaml:"nodes"`
}

type inventoryExportNode struct {
	MAC         string              `yaml:"mac"`
	Hostname    string              `yaml:"hostname,omitempty"`
	ManualTags  []string            `yaml:"manual_tags,omitempty"`
	PinnedImage string              `yaml:"pinned_image,omitempty"`
	Disabled    bool                `yaml:"disabled"`
	BMC         *inventoryExportBMC `yaml:"bmc,omitempty"`
}

type inventoryExportBMC struct {
	IP       string `yaml:"ip,omitempty"`
	User     string `yaml:"user,omitempty"`
	Password string `yaml:"password,omitempty"`
}

type inventoryImportEntry struct {
	upsert      core.InventoryNodeUpsert
	existing    *core.Node
	image       *core.Image
	desiredTags []string
	pinnedName  string
	item        core.InventoryImportItemDTO
}

// handleExportInventory answers GET /api/v1/inventory/export with a stable,
// MAC-sorted YAML document. BMC passwords are opt-in because this endpoint is
// commonly used for Git backups and sharing.
func (s *Server) handleExportInventory(w http.ResponseWriter, r *http.Request) {
	includePasswords, ok := inventoryBoolQuery(r, "include_bmc_passwords", false)
	if !ok {
		writeError(w, http.StatusBadRequest, "include_bmc_passwords must be true or false")
		return
	}
	ctx := r.Context()
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	allTags, err := s.st.ListAllNodeTags(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}

	tagsByNode := make(map[string][]core.NodeTag, len(nodes))
	for _, tag := range allTags {
		tagsByNode[tag.NodeID] = append(tagsByNode[tag.NodeID], tag)
	}
	imageNames := make(map[string]string, len(images))
	for _, img := range images {
		imageNames[img.ID] = img.Name
	}

	sort.Slice(nodes, func(i, j int) bool { return nodes[i].MAC < nodes[j].MAC })
	doc := inventoryExportDocument{Version: 1, Nodes: make([]inventoryExportNode, 0, len(nodes))}
	for _, node := range nodes {
		out := inventoryExportNode{
			MAC:      node.MAC,
			Hostname: node.Hostname,
			Disabled: node.Status == core.StatusDisabled,
		}
		if node.PinnedImageID != "" {
			out.PinnedImage = imageNames[node.PinnedImageID]
		}
		if out.PinnedImage == "" {
			out.PinnedImage = node.PendingPinnedImage
		}
		for _, tag := range tagsByNode[node.ID] {
			if tag.Source == core.TagManual {
				out.ManualTags = append(out.ManualTags, tag.Tag)
			}
		}
		out.ManualTags = normalizeManualTags(out.ManualTags)
		sort.Strings(out.ManualTags)

		bmc := inventoryExportBMC{IP: node.BMCIP, User: node.BMCUser}
		if includePasswords {
			bmc.Password = node.BMCPassword
		}
		if bmc.IP != "" || bmc.User != "" || bmc.Password != "" {
			out.BMC = &bmc
		}
		doc.Nodes = append(doc.Nodes, out)
	}

	var buf bytes.Buffer
	buf.WriteString("# FastFarm Node Inventory Export\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		writeError(w, http.StatusInternalServerError, "encode inventory YAML: %v", err)
		return
	}
	if err := enc.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "encode inventory YAML: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="fastfarm-nodes.yaml"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// handleImportInventory answers POST /api/v1/inventory/import. Validation and
// preview are performed before ApplyInventoryImport; a dry run never writes to
// SQLite or enqueues a build.
func (s *Server) handleImportInventory(w http.ResponseWriter, r *http.Request) {
	dryRun, ok := inventoryBoolQuery(r, "dry_run", false)
	if !ok {
		writeError(w, http.StatusBadRequest, "dry_run must be true or false")
		return
	}
	result := newInventoryImportResult(dryRun)

	// Read through MaxBytesReader before decoding so oversized input is a
	// bounded 400 response rather than an unbounded YAML allocation.
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		result.Errors = append(result.Errors, core.InventoryImportIssueDTO{
			Field: "body", Message: "invalid YAML request body (maximum size is 4 MiB)",
		})
		writeJSON(w, http.StatusBadRequest, result)
		return
	}

	var doc inventoryYAMLDocument
	dec := yaml.NewDecoder(bytes.NewReader(body))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		result.Errors = append(result.Errors, core.InventoryImportIssueDTO{
			Field: "yaml", Message: inventoryYAMLDecodeMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, result)
		return
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		message := "inventory must contain exactly one YAML document"
		if err != nil {
			message = inventoryYAMLDecodeMessage(err)
		}
		result.Errors = append(result.Errors, core.InventoryImportIssueDTO{Field: "yaml", Message: message})
		writeJSON(w, http.StatusBadRequest, result)
		return
	}
	if doc.Version != 1 {
		result.Errors = append(result.Errors, core.InventoryImportIssueDTO{
			Field: "version", Message: fmt.Sprintf("unsupported inventory version %d; expected 1", doc.Version),
		})
		writeJSON(w, http.StatusBadRequest, result)
		return
	}

	entries, validationErrors := s.parseInventoryEntries(doc.Nodes)
	result.Errors = append(result.Errors, validationErrors...)
	if len(result.Errors) > 0 {
		writeJSON(w, http.StatusBadRequest, result)
		return
	}

	ctx := r.Context()
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	allTags, err := s.st.ListAllNodeTags(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}

	existingByMAC := make(map[string]*core.Node, len(nodes))
	for i := range nodes {
		existingByMAC[nodes[i].MAC] = &nodes[i]
	}
	tagsByNode := make(map[string][]core.NodeTag, len(nodes))
	for _, tag := range allTags {
		tagsByNode[tag.NodeID] = append(tagsByNode[tag.NodeID], tag)
	}
	imagesByName := make(map[string]core.Image, len(images))
	for _, img := range images {
		imagesByName[img.Name] = img
	}

	upserts := make([]core.InventoryNodeUpsert, 0, len(entries))
	buildImages := make(map[string]core.Image)
	for i := range entries {
		entry := &entries[i]
		entry.existing = existingByMAC[entry.upsert.MAC]
		entry.item = core.InventoryImportItemDTO{
			MAC: entry.upsert.MAC, Hostname: entry.upsert.Hostname,
			PinnedImage: entry.pinnedName,
		}

		var currentTags []core.NodeTag
		autoTags := make([]string, 0)
		autoSet := make(map[string]struct{})
		currentManual := make([]string, 0)
		if entry.existing != nil {
			currentTags = tagsByNode[entry.existing.ID]
			for _, tag := range currentTags {
				switch tag.Source {
				case core.TagAuto:
					autoTags = append(autoTags, tag.Tag)
					autoSet[tag.Tag] = struct{}{}
				default:
					currentManual = append(currentManual, tag.Tag)
				}
			}
		}
		desiredManual := make([]string, 0, len(entry.upsert.ManualTags))
		for _, tag := range entry.upsert.ManualTags {
			if _, collision := autoSet[tag]; collision {
				continue
			}
			desiredManual = append(desiredManual, tag)
		}
		entry.upsert.ManualTags = desiredManual
		entry.desiredTags = append(append([]string{}, autoTags...), desiredManual...)

		if entry.pinnedName != "" {
			if img, found := imagesByName[entry.pinnedName]; found {
				imgCopy := img
				entry.image = &imgCopy
				entry.upsert.PinnedImageID = img.ID
				entry.item.PinnedImage = img.Name
				if entry.existing != nil && entry.existing.Arch != "" && img.Arch != entry.existing.Arch {
					result.Warnings = append(result.Warnings, core.InventoryImportIssueDTO{
						MAC: entry.upsert.MAC, Field: "pinned_image",
						Message: fmt.Sprintf("image %q architecture %s does not match node architecture %s", img.Name, img.Arch, entry.existing.Arch),
					})
				}
			} else {
				entry.upsert.PendingPinnedImage = entry.pinnedName
				entry.item.PendingPin = true
				result.Warnings = append(result.Warnings, core.InventoryImportIssueDTO{
					MAC: entry.upsert.MAC, Field: "pinned_image",
					Message: fmt.Sprintf("image %q does not exist yet; pin saved as pending", entry.pinnedName),
				})
			}
		}

		action := "create"
		if entry.existing != nil {
			action = "unchanged"
			if inventoryNodeChanged(*entry.existing, entry.upsert, currentManual, desiredManual) {
				action = "update"
			}
		}
		entry.item.Action = action
		switch action {
		case "create":
			result.Created++
		case "update":
			result.Updated++
		default:
			result.Unchanged++
		}
		result.Nodes = append(result.Nodes, entry.item)
		upserts = append(upserts, entry.upsert)

		// A pin is an explicit demand even for a pre-seeded node (arch == "").
		// Otherwise use the same selector as Discovery/boot so tag changes can
		// request a pending image too. Disabled nodes do not create demand.
		if entry.upsert.Disabled {
			continue
		}
		arch := ""
		if entry.existing != nil {
			arch = entry.existing.Arch
		}
		desired, _, _, selected := core.SelectDesiredImage(entry.desiredTags, arch, images, entry.upsert.PinnedImageID)
		if selected && desired.BuildStatus == core.BuildPending && desired.Source != core.SourceBuiltin {
			if s.isForeignContainerfile(desired) {
				result.Warnings = append(result.Warnings, core.InventoryImportIssueDTO{
					MAC:   entry.upsert.MAC,
					Field: "builds_queued",
					Message: fmt.Sprintf("image %q is a %s Containerfile on a %s host and will not auto-build",
						desired.Name, desired.Arch, s.hostArch),
				})
			} else {
				buildImages[desired.Name] = desired
			}
		}
	}

	for name := range buildImages {
		result.BuildsQueued = append(result.BuildsQueued, name)
	}
	sort.Strings(result.BuildsQueued)

	previewBuilds := append([]string(nil), result.BuildsQueued...)
	if dryRun {
		writeJSON(w, http.StatusOK, result)
		return
	}

	// "Unchanged" is a real no-op: do not rewrite its row or replace its tag
	// rows merely because the document was applied again.
	applyUpserts := make([]core.InventoryNodeUpsert, 0, len(upserts))
	for i := range entries {
		if entries[i].item.Action != "unchanged" {
			applyUpserts = append(applyUpserts, upserts[i])
		}
	}
	var applied []core.Node
	if len(applyUpserts) > 0 {
		applied, err = s.st.ApplyInventoryImport(ctx, applyUpserts)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}

	// A dry run previews demanded builds. On apply, report only builds whose
	// queue demand succeeded (or was already satisfied); a missing, skipped, or
	// failed queue must not be presented as a successful enqueue.
	result.BuildsQueued = []string{}
	for _, name := range previewBuilds {
		img := buildImages[name]
		_, skipped, queueErr := s.ensureDesiredBuild(ctx, img, "inventory YAML import for "+name)
		if queueErr != nil {
			log.Printf("api: inventory import build %s: %v", name, queueErr)
			result.Warnings = append(result.Warnings, core.InventoryImportIssueDTO{
				Field: "builds_queued", Message: fmt.Sprintf("image %q could not be queued: %v", name, queueErr),
			})
			continue
		}
		if !skipped {
			result.BuildsQueued = append(result.BuildsQueued, name)
		}
	}

	actionByMAC := make(map[string]string, len(result.Nodes))
	for _, item := range result.Nodes {
		actionByMAC[item.MAC] = item.Action
	}
	for _, node := range applied {
		if actionByMAC[node.MAC] != "unchanged" {
			s.emitNodeHook(plugins.HookNodeUpdated, node)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func newInventoryImportResult(dryRun bool) core.InventoryImportResultDTO {
	return core.InventoryImportResultDTO{
		DryRun: dryRun, BuildsQueued: []string{}, Warnings: []core.InventoryImportIssueDTO{},
		Errors: []core.InventoryImportIssueDTO{}, Nodes: []core.InventoryImportItemDTO{},
	}
}

func inventoryBoolQuery(r *http.Request, key string, defaultValue bool) (bool, bool) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return defaultValue, true
	}
	switch raw {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func (s *Server) parseInventoryEntries(rawNodes []inventoryYAMLNode) ([]inventoryImportEntry, []core.InventoryImportIssueDTO) {
	entries := make([]inventoryImportEntry, 0, len(rawNodes))
	errorsOut := make([]core.InventoryImportIssueDTO, 0)
	seen := make(map[string]struct{}, len(rawNodes))
	for i, raw := range rawNodes {
		mac, valid := normalizeMAC(raw.MAC)
		if !valid {
			errorsOut = append(errorsOut, core.InventoryImportIssueDTO{
				MAC: raw.MAC, Field: "mac", Message: fmt.Sprintf("node %d has an invalid MAC address", i+1),
			})
			continue
		}
		if _, duplicate := seen[mac]; duplicate {
			errorsOut = append(errorsOut, core.InventoryImportIssueDTO{
				MAC: mac, Field: "mac", Message: "duplicate MAC address in inventory",
			})
			continue
		}
		seen[mac] = struct{}{}

		entry := inventoryImportEntry{
			upsert: core.InventoryNodeUpsert{
				MAC: mac, Hostname: raw.Hostname, ManualTags: normalizeManualTags(raw.ManualTags),
				Disabled: raw.Disabled,
			},
			pinnedName: strings.TrimSpace(raw.PinnedImage),
		}
		if raw.BMC != nil {
			entry.upsert.BMCIP = strings.TrimSpace(raw.BMC.IP)
			entry.upsert.BMCUser = strings.TrimSpace(raw.BMC.User)
			entry.upsert.BMCPassword = raw.BMC.Password
			entry.upsert.UpdateBMCPassword = raw.BMC.Password != ""
		}
		if entry.upsert.BMCIP != "" && !validBMCAddress(entry.upsert.BMCIP) {
			errorsOut = append(errorsOut, core.InventoryImportIssueDTO{
				MAC: mac, Field: "bmc.ip", Message: "BMC ip must be a valid IP address, hostname, or empty",
			})
			continue
		}
		entries = append(entries, entry)
	}
	return entries, errorsOut
}

func inventoryNodeChanged(existing core.Node, desired core.InventoryNodeUpsert, currentManual, desiredManual []string) bool {
	if existing.Hostname != desired.Hostname || existing.BMCIP != desired.BMCIP || existing.BMCUser != desired.BMCUser ||
		existing.PinnedImageID != desired.PinnedImageID || existing.PendingPinnedImage != desired.PendingPinnedImage {
		return true
	}
	if desired.UpdateBMCPassword && desired.BMCPassword != "" && existing.BMCPassword != desired.BMCPassword {
		return true
	}
	if !equalInventoryStrings(currentManual, desiredManual) {
		return true
	}
	if desired.Disabled {
		return existing.Status != core.StatusDisabled
	}
	if existing.Status == core.StatusDisabled {
		return true
	}
	return false
}

func equalInventoryStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aCopy := append([]string(nil), a...)
	bCopy := append([]string(nil), b...)
	sort.Strings(aCopy)
	sort.Strings(bCopy)
	for i := range aCopy {
		if aCopy[i] != bCopy[i] {
			return false
		}
	}
	return true
}

// validBMCAddress accepts IPv4/IPv6 addresses or RFC 1123 hostnames (matching
// docs/PLUGINS.md §3 and PATCH /api/v1/nodes/{id}) so exported BMC hostnames
// round-trip cleanly while rejecting whitespace, URLs, and malformed numeric
// IP-like strings such as "999.999.999.999".
func validBMCAddress(raw string) bool {
	if net.ParseIP(raw) != nil {
		return true
	}
	host := strings.TrimSuffix(raw, ".")
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	hasAlpha := false
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isDigit := c >= '0' && c <= '9'
			isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			if isAlpha {
				hasAlpha = true
			}
			if !isDigit && !isAlpha && c != '-' {
				return false
			}
			if (i == 0 || i == len(label)-1) && c == '-' {
				return false
			}
		}
	}
	return hasAlpha
}

func (s *Server) isForeignContainerfile(img core.Image) bool {
	if s.hostArch == "" || img.ContainerfilePath == "" || img.OCIRef != "" {
		return false
	}
	arch, ok := core.NormalizeArch(img.Arch)
	return ok && arch != s.hostArch
}

// inventoryYAMLDecodeMessage deliberately does not return yaml.v3's error
// text. Parser and type errors can quote arbitrary source scalars, including
// block scalars or escaped password keys that line-oriented redaction cannot
// reliably identify. A fixed schema/syntax category gives useful feedback
// without ever reflecting imported secrets in an HTTP response.
func inventoryYAMLDecodeMessage(err error) string {
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) {
		return "invalid YAML schema: unknown fields or incorrect value types"
	}
	return "invalid YAML syntax"
}
