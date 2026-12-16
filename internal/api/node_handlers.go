package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// handleListNodes answers GET /api/v1/nodes: node summaries (no hardware
// report) for the inventory table.
func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.st.ListNodes(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	dtos := make([]core.NodeDTO, 0, len(nodes))
	for _, n := range nodes {
		dto, err := s.nodeDTO(r.Context(), n, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		dtos = append(dtos, dto)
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

	patch := core.NodePatch{Hostname: req.Hostname, PinnedImageID: req.PinnedImageID}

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
	if err := s.st.DeleteNode(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// nodeDTO renders a node row plus its tag sets, image references, and
// (optionally) the latest hardware report.
func (s *Server) nodeDTO(ctx context.Context, n core.Node, withHardware bool) (core.NodeDTO, error) {
	dto := core.NodeDTO{
		ID:                n.ID,
		MAC:               n.MAC,
		Hostname:          n.Hostname,
		Status:            n.Status,
		Arch:              n.Arch,
		IPAddress:         n.IPAddress,
		SystemUUID:        n.SystemUUID,
		PinnedImageID:     n.PinnedImageID,
		LastBootedImageID: n.LastBootedImageID,
		ClusterID:         n.ClusterID,
		ClusterRole:       n.ClusterRole,
		K8sNode:           n.K8sNode,
		K8sReady:          n.K8sReady,
		LastSeenAt:        n.LastSeenAt,
		CreatedAt:         n.CreatedAt,
		Tags:              []string{},
		AutoTags:          []string{},
		ManualTags:        []string{},
	}
	tags, err := s.st.ListNodeTags(ctx, n.ID)
	if err != nil {
		return dto, err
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
		if img, err := s.st.GetImageByID(ctx, n.PinnedImageID); err == nil {
			dto.PinnedImageName = img.Name
		}
	}
	if n.LastBootedImageID != "" {
		if img, err := s.st.GetImageByID(ctx, n.LastBootedImageID); err == nil {
			dto.LastBootedImageName = img.Name
		}
	}
	if withHardware {
		if report, err := s.st.LatestHardwareReport(ctx, n.ID); err == nil {
			dto.Hardware = report
		}
	}
	return dto, nil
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
