package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/plugins"
	"github.com/svyourmom/fastfarm/internal/unlocker"
)

// handleListNodes answers GET /api/v1/nodes: node summaries (no hardware
// report) for the inventory table. Tags and image names are batch-fetched
// (three queries total) rather than one pair of lookups per node.
func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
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
	tagsByNode := make(map[string][]core.NodeTag, len(nodes))
	for _, t := range allTags {
		tagsByNode[t.NodeID] = append(tagsByNode[t.NodeID], t)
	}
	images, err := s.st.ListImages(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	imageNames := make(map[string]string, len(images))
	for _, img := range images {
		imageNames[img.ID] = img.Name
	}
	dtos := make([]core.NodeDTO, 0, len(nodes))
	for _, n := range nodes {
		dtos = append(dtos, renderNodeDTO(n, tagsByNode[n.ID], imageNames))
	}
	writeJSON(w, http.StatusOK, core.NodeListResponse{Nodes: dtos})
}

// handleGetNode answers GET /api/v1/nodes/{id}: the full node record
// including the latest hardware report.
func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	node, err := s.st.GetNodeByID(r.Context(), r.PathValue("id"))
	if notFound(w, err) {
		return
	}
	dto, err := s.nodeDTO(r.Context(), *node, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePatchNode answers PATCH /api/v1/nodes/{id}: hostname, status
// (lifecycle-validated), pinned image, and manual tags.
//
// Status semantics:
//   - same status          → no-op success (idempotent UI retry);
//   - ErrUnknownStatus /
//     ErrWarningReserved   → 400;
//   - ErrInvalidTransition → 409 (the UI surfaces the lifecycle message);
//   - legal transition     → applied.
func (s *Server) handlePatchNode(w http.ResponseWriter, r *http.Request) {
	var req core.PatchNodeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	node, err := s.st.GetNodeByID(ctx, id)
	if notFound(w, err) {
		return
	}

	patch := core.NodePatch{
		Hostname:           req.Hostname,
		PinnedImageID:      req.PinnedImageID,
		PendingPinnedImage: req.PendingPinnedImage,
		BMCIP:              req.BMCIP,
		BMCUser:            req.BMCUser,
		BMCPassword:        req.BMCPassword,
		UnlockerTxINI:      req.UnlockerTxINI,
	}
	if req.UnlockerTxINI != nil {
		if err := unlocker.ValidateExtraTxINI(*req.UnlockerTxINI, true); err != nil {
			writeError(w, http.StatusBadRequest, "%v", err)
			return
		}
	}
	if req.PinnedImageID != nil && req.PendingPinnedImage == nil {
		clearPending := ""
		patch.PendingPinnedImage = &clearPending
	}

	if req.Status != nil {
		target := *req.Status
		if !target.Valid() {
			writeError(w, http.StatusBadRequest, "unknown node status %q", target)
			return
		}
		if target == node.Status {
			// Same-state patch: no-op success (idempotent).
		} else if err := core.ValidateTransition(node.Status, target); err != nil {
			switch {
			case errors.Is(err, core.ErrInvalidTransition):
				writeError(w, http.StatusConflict, "%v", err)
			default: // ErrUnknownStatus, ErrWarningReserved
				writeError(w, http.StatusBadRequest, "%v", err)
			}
			return
		}
		patch.Status = req.Status
	}

	updated, err := s.st.UpdateNode(ctx, id, patch)
	if notFound(w, err) {
		return
	}

	if req.ManualTags != nil {
		normalized := normalizeManualTags(*req.ManualTags)
		// node_tags has PRIMARY KEY (node_id, tag): a tag exists at most once
		// per node, so manual tags colliding with existing auto tags are
		// dropped — the tag stays effective through its auto row. (Store
		// SetManualTags would otherwise fail the insert with a constraint
		// violation.)
		if current, err := s.st.ListNodeTags(ctx, id); err == nil {
			auto := make(map[string]struct{}, len(current))
			for _, t := range current {
				if t.Source == core.TagAuto {
					auto[t.Tag] = struct{}{}
				}
			}
			filtered := make([]string, 0, len(normalized))
			for _, t := range normalized {
				if _, isAuto := auto[t]; !isAuto {
					filtered = append(filtered, t)
				}
			}
			normalized = filtered
		}
		if err := s.st.SetManualTags(ctx, id, normalized); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}

	if (req.PinnedImageID != nil || req.ManualTags != nil) && updated.Status != core.StatusDisabled {
		if err := s.ensureNodeDemand(ctx, *updated, "node pin or manual tags changed"); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}

	s.emitNodeHook(plugins.HookNodeUpdated, *updated)
	dto, err := s.nodeDTO(ctx, *updated, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleRequestNodeReboot queues a one-shot soft in-band OS reboot for an
// online node. The next ready heartbeat consumes and returns the request; this
// is deliberately separate from out-of-band BMC/IPMI plugin power actions.
func (s *Server) handleRequestNodeReboot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	node, err := s.st.GetNodeByID(ctx, id)
	if notFound(w, err) {
		return
	}
	if node.Status != core.StatusOnline {
		writeError(w, http.StatusConflict, "in-band reboot requires an online node (current status: %s)", node.Status)
		return
	}
	requested := true
	updated, err := s.st.UpdateNode(ctx, id, core.NodePatch{RebootRequested: &requested})
	if notFound(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	msg := "in-band reboot requested for " + node.MAC + " (will execute on next heartbeat)"
	logf("boot: %s", msg)
	s.publish(core.Event{
		Type:    core.EventBoot,
		Time:    s.now(),
		NodeID:  node.ID,
		MAC:     node.MAC,
		Message: msg,
	})
	dto, err := s.nodeDTO(ctx, *updated, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleCancelNodeReboot idempotently cancels a queued in-band reboot before
// the next heartbeat consumes it.
func (s *Server) handleCancelNodeReboot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	node, err := s.st.GetNodeByID(ctx, id)
	if notFound(w, err) {
		return
	}
	requested := false
	updated, err := s.st.UpdateNode(ctx, id, core.NodePatch{RebootRequested: &requested})
	if notFound(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if node.RebootRequested {
		logf("boot: canceled in-band reboot request for %s", node.MAC)
	}
	dto, err := s.nodeDTO(ctx, *updated, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleDeleteNode answers DELETE /api/v1/nodes/{id}: removes the node (and
// cascaded reports/tags) so the next PXE boot re-runs Discovery.
func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	node, err := s.st.GetNodeByID(ctx, id)
	if notFound(w, err) {
		return
	}
	// Capture tags before DeleteNode cascades their rows. The worker still
	// resolves image names asynchronously; only the tag snapshot is needed here
	// because those rows no longer exist by delivery time.
	var deletedTags []string
	if s.plugins != nil {
		if tags, tagErr := s.st.ListNodeTags(ctx, id); tagErr == nil {
			deletedTags = make([]string, 0, len(tags))
			for _, tag := range tags {
				deletedTags = append(deletedTags, tag.Tag)
			}
		}
	}
	if err := s.st.DeleteNode(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.clearNodeLogState(node.MAC)
	if deletedTags != nil {
		s.plugins.EmitNodeHookWithTags(plugins.HookNodeDeleted, *node, deletedTags)
	} else {
		s.emitNodeHook(plugins.HookNodeDeleted, *node)
	}
	w.WriteHeader(http.StatusNoContent)
}

// nodeDTO renders a single node row: it fetches the node's tags and image
// names from the store, then delegates to renderNodeDTO. The list view uses
// the batched path in handleListNodes instead.
func (s *Server) nodeDTO(ctx context.Context, n core.Node, withHardware bool) (core.NodeDTO, error) {
	tags, err := s.st.ListNodeTags(ctx, n.ID)
	if err != nil {
		return core.NodeDTO{}, err
	}
	imageNames := make(map[string]string, 2)
	if n.PinnedImageID != "" {
		if img, err := s.st.GetImageByID(ctx, n.PinnedImageID); err == nil {
			imageNames[img.ID] = img.Name
		}
	}
	if n.LastBootedImageID != "" && n.LastBootedImageID != n.PinnedImageID {
		if img, err := s.st.GetImageByID(ctx, n.LastBootedImageID); err == nil {
			imageNames[img.ID] = img.Name
		}
	}
	dto := renderNodeDTO(n, tags, imageNames)
	if withHardware {
		if report, err := s.st.LatestHardwareReport(ctx, n.ID); err == nil && report != nil {
			dto.Hardware = report
			if n.Arch == core.ArchX86_64 {
				dto.UnlockerFamilies = unlocker.DetectFamilies(*report)
			}
		}
	}
	return dto, nil
}

// renderNodeDTO renders a node row plus its tag rows and an id→name image
// lookup into a DTO. It performs no store calls: callers supply the tag rows
// (batched list views) or fetch them per node (single-node views). Missing
// image ids simply leave the name fields empty.
func renderNodeDTO(n core.Node, tags []core.NodeTag, imageNames map[string]string) core.NodeDTO {
	dto := core.NodeDTO{
		ID:                 n.ID,
		MAC:                n.MAC,
		Hostname:           n.Hostname,
		Status:             n.Status,
		RebootRequested:    n.RebootRequested,
		Arch:               n.Arch,
		IPAddress:          n.IPAddress,
		BMCIP:              n.BMCIP,
		BMCUser:            n.BMCUser,
		HasBMCPassword:     n.BMCPassword != "",
		SystemUUID:         n.SystemUUID,
		PinnedImageID:      n.PinnedImageID,
		PendingPinnedImage: n.PendingPinnedImage,
		LastBootedImageID:  n.LastBootedImageID,
		ClusterID:          n.ClusterID,
		ClusterRole:        n.ClusterRole,
		K8sNode:            n.K8sNode,
		K8sReady:           n.K8sReady,
		ClockOffsetMS:      n.ClockOffsetMS,
		ClockTZ:            n.ClockTZ,
		RTCUtc:             n.RTCUtc,
		UnlockerTxINI:      n.UnlockerTxINI,
		NvUnlockStatus:     n.NvUnlockStatus,
		NvUnlockDetail:     n.NvUnlockDetail,
		LastSeenAt:         n.LastSeenAt,
		CreatedAt:          n.CreatedAt,
		Tags:               []string{},
		AutoTags:           []string{},
		ManualTags:         []string{},
	}
	for _, t := range tags {
		switch t.Source {
		case core.TagAuto:
			dto.AutoTags = append(dto.AutoTags, t.Tag)
		default:
			dto.ManualTags = append(dto.ManualTags, t.Tag)
		}
	}
	// Wire tags: auto first, then manual (deduplicated).
	seen := make(map[string]struct{}, len(tags))
	for _, t := range dto.AutoTags {
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			dto.Tags = append(dto.Tags, t)
		}
	}
	for _, t := range dto.ManualTags {
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			dto.Tags = append(dto.Tags, t)
		}
	}

	if n.PinnedImageID != "" {
		if name, ok := imageNames[n.PinnedImageID]; ok {
			dto.PinnedImageName = name
		}
	}
	if n.LastBootedImageID != "" {
		if name, ok := imageNames[n.LastBootedImageID]; ok {
			dto.LastBootedImageName = name
		}
	}
	return dto
}

// normalizeManualTags trims, lowercases, and #-prefixes operator tags,
// dropping empties and duplicates (docs/DESIGN_SPEC.md §4 tag normalization).
func normalizeManualTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if !strings.HasPrefix(t, "#") {
			t = "#" + t
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}
