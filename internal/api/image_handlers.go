package api

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/svyourmom/fastfarm/internal/builder"
	"github.com/svyourmom/fastfarm/internal/core"
)

// handleListImages answers GET /api/v1/images.
func (s *Server) handleListImages(w http.ResponseWriter, r *http.Request) {
	images, err := s.st.ListImages(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	dtos := make([]core.ImageDTO, 0, len(images))
	for _, img := range images {
		dtos = append(dtos, s.imageDTO(img))
	}
	writeJSON(w, http.StatusOK, core.ImageListResponse{Images: dtos})
}

// handleCreateImage answers POST /api/v1/images. Exactly one of oci_ref or
// containerfile must be provided (the UI enforces the same rule). Inline
// Containerfile content is staged at <sourcesDir>/<id>/Containerfile and the
// stored path points there; a plain path value is stored verbatim.
func (s *Server) handleCreateImage(w http.ResponseWriter, r *http.Request) {
	var req core.CreateImageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	hasOCI, hasCF := strings.TrimSpace(req.OCIRef) != "", strings.TrimSpace(req.Containerfile) != ""
	if hasOCI == hasCF {
		writeError(w, http.StatusBadRequest, "exactly one of oci_ref or containerfile is required")
		return
	}

	enabled := true // CreateImageRequest default; the store does not default it.
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	arch := strings.TrimSpace(req.Arch)
	if arch == "" {
		arch = "x86_64"
	}

	img := core.Image{
		Name:       strings.TrimSpace(req.Name),
		Arch:       arch,
		OCIRef:     strings.TrimSpace(req.OCIRef),
		KernelArgs: req.KernelArgs,
		Priority:   req.Priority,
		IsDefault:  req.IsDefault,
		Enabled:    enabled,
		Source:     core.SourceUI,
	}
	for _, t := range req.Tags {
		img.Tags = append(img.Tags, core.ImageTag{Tag: t.Tag, Required: t.Required})
	}

	created, err := s.st.CreateImage(r.Context(), img)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "image name %q already exists", img.Name)
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}

	// Stage / record the Containerfile source.
	if hasCF {
		path, err := s.stageContainerfile(created.ID, req.Containerfile)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		updated, err := s.st.UpdateImage(r.Context(), created.ID, core.ImagePatch{ContainerfilePath: &path})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		created = updated
	}

	if err := s.resolvePendingPinsAndQueue(r.Context(), *created); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusCreated, s.imageDTO(*created))
}

// handleUpdateImage answers PATCH /api/v1/images/{id}. A non-nil Tags slice
// replaces the full tag set; a non-nil Containerfile re-stages inline content
// or stores a path ("" clears). An image may not carry both an oci_ref and a
// Containerfile source: a patch that would leave both set (in the merged
// row state) is rejected with 400.
func (s *Server) handleUpdateImage(w http.ResponseWriter, r *http.Request) {
	var req core.UpdateImageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	existing, err := s.st.GetImageByID(ctx, id)
	if notFound(w, err) {
		return
	}

	// Merge the patch over the stored row and enforce the exactly-one-source
	// rule (docs/CUSTOM_IMAGES.md §2): an image is built from either an OCI
	// reference or a Containerfile, never both.
	mergedOCIRef := existing.OCIRef
	if req.OCIRef != nil {
		mergedOCIRef = *req.OCIRef
	}
	mergedContainerfile := existing.ContainerfilePath
	if req.Containerfile != nil {
		mergedContainerfile = *req.Containerfile
	}
	if strings.TrimSpace(mergedOCIRef) != "" && strings.TrimSpace(mergedContainerfile) != "" {
		writeError(w, http.StatusBadRequest,
			"image cannot have both oci_ref and containerfile; clear one source first")
		return
	}

	patch := core.ImagePatch{
		Name:       req.Name,
		Arch:       req.Arch,
		OCIRef:     req.OCIRef,
		KernelArgs: req.KernelArgs,
		Priority:   req.Priority,
		IsDefault:  req.IsDefault,
		Enabled:    req.Enabled,
	}
	if req.Containerfile != nil {
		path, err := s.stageContainerfile(id, *req.Containerfile)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		patch.ContainerfilePath = &path
	}
	if req.Tags != nil {
		tags := make([]core.ImageTag, 0, len(req.Tags))
		for _, t := range req.Tags {
			tags = append(tags, core.ImageTag{Tag: t.Tag, Required: t.Required})
		}
		patch.Tags = tags
	}

	updated, err := s.st.UpdateImage(ctx, id, patch)
	if notFound(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if updated.Name != existing.Name {
		if err := s.resolvePendingPinsAndQueue(ctx, *updated); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, s.imageDTO(*updated))
}

// handleDeleteImage answers DELETE /api/v1/images/{id}. Builtin images
// (source == "builtin", i.e. the default starter image) are protected and
// rejected with 409 Conflict.
func (s *Server) handleDeleteImage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	img, err := s.st.GetImageByID(ctx, id)
	if notFound(w, err) {
		return
	}
	if img.Source == core.SourceBuiltin {
		writeError(w, http.StatusConflict, "builtin image %q cannot be deleted", img.Name)
		return
	}
	if err := s.st.DeleteImage(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// Drop the row's on-disk footprint with it. Best effort for both: a
	// leftover directory must not fail the delete.
	//   - <sourcesDir>/<id>: the staged build sources. The image can never
	//     be rebuilt, so the staged Containerfile is dead weight (and stale
	//     credentials would be a liability).
	//   - <imageDir>/<id>: the published build artifacts. The builder swaps
	//     each build in here and the row's artifact paths point inside it,
	//     so without this the squashfs/kernel/initrd of a deleted image stay
	//     on disk forever. Operator-set artifact paths that point outside
	//     imageDir are deliberately left alone.
	_ = os.RemoveAll(filepath.Join(s.sourcesDir, id))
	_ = os.RemoveAll(filepath.Join(s.imageDir, id))
	w.WriteHeader(http.StatusNoContent)
}

// handleBuildImage answers POST /api/v1/images/{id}/build through the shared
// FIFO queue. An idle request is claimed synchronously and returns building;
// a busy request returns 202 with build_queued while preserving a ready row's
// existing artifacts until its turn begins.
func (s *Server) handleBuildImage(w http.ResponseWriter, r *http.Request) {
	if s.buildQueue == nil {
		writeError(w, http.StatusNotImplemented, "image builder not wired")
		return
	}
	img, queued, err := s.buildQueue.EnqueueManual(r.Context(), r.PathValue("id"))
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "not found")
		case errors.Is(err, builder.ErrBuiltinImage), errors.Is(err, builder.ErrAlreadyBuilding):
			writeError(w, http.StatusConflict, "%v", err)
		case errors.Is(err, builder.ErrQueueClosed):
			writeError(w, http.StatusServiceUnavailable, "%v", err)
		default:
			writeError(w, http.StatusInternalServerError, "%v", err)
		}
		return
	}
	dto := s.imageDTO(*img)
	dto.BuildQueued = queued
	writeJSON(w, http.StatusAccepted, dto)
}

// handleImageLogs answers GET /api/v1/images/{id}/logs.
func (s *Server) handleImageLogs(w http.ResponseWriter, r *http.Request) {
	img, err := s.st.GetImageByID(r.Context(), r.PathValue("id"))
	if notFound(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, core.ImageLogsDTO{
		ImageID:     img.ID,
		BuildStatus: img.BuildStatus,
		Log:         img.BuildLog,
		UpdatedAt:   &img.UpdatedAt,
	})
}

// stageContainerfile resolves a CreateImageRequest/UpdateImageRequest
// containerfile value to a stored path. Inline content (multi-line, or a
// leading FROM instruction — the UI posts textarea content) is written to
// <sourcesDir>/<imageID>/Containerfile; anything else is treated as a path and
// returned verbatim ("" clears the source). Staging under sourcesDir — not
// imageDir — keeps the source alive across builds: the builder's artifact
// swap owns imageDir/<id> and may replace it wholesale.
func (s *Server) stageContainerfile(imageID, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if !isInlineContainerfile(trimmed) {
		return trimmed, nil
	}
	dir := filepath.Join(s.sourcesDir, imageID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "Containerfile")
	if err := os.WriteFile(path, []byte(trimmed+"\n"), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// isInlineContainerfile reports whether v looks like Containerfile content
// rather than a filesystem path.
func isInlineContainerfile(v string) bool {
	if strings.Contains(v, "\n") {
		return true
	}
	upper := strings.ToUpper(strings.TrimSpace(v))
	return strings.HasPrefix(upper, "FROM ")
}

// imageDTO renders the frozen wire shape (artifact paths intentionally
// excluded — nodes fetch assets via GET /assets/{image_id}/{file}).
func imageDTO(img core.Image) core.ImageDTO {
	dto := core.ImageDTO{
		ID:          img.ID,
		Name:        img.Name,
		Arch:        img.Arch,
		Source:      img.Source,
		GitCommit:   img.GitCommit,
		BuiltCommit: img.BuiltCommit,
		UpdateAvailable: img.Source == core.SourceGit && img.BuildStatus == core.BuildReady &&
			img.GitCommit != "" && img.BuiltCommit != "" && img.GitCommit != img.BuiltCommit,
		OCIRef:            img.OCIRef,
		ContainerfilePath: img.ContainerfilePath,
		BuildStatus:       img.BuildStatus,
		KernelArgs:        img.KernelArgs,
		Priority:          img.Priority,
		IsDefault:         img.IsDefault,
		IsDiagnostics:     img.IsDiagnostics,
		Enabled:           img.Enabled,
		UpdatedAt:         img.UpdatedAt,
		Tags:              []core.ImageTagDTO{},
	}
	for _, t := range img.Tags {
		dto.Tags = append(dto.Tags, core.ImageTagDTO{Tag: t.Tag, Required: t.Required})
	}
	return dto
}

// imageDTO renders the queue's computed, in-memory waiting state alongside
// the persisted image row.
func (s *Server) imageDTO(img core.Image) core.ImageDTO {
	dto := imageDTO(img)
	if s.buildQueue != nil {
		dto.BuildQueued = s.buildQueue.IsQueued(img.ID)
	}
	return dto
}

// isUniqueViolation detects SQLite UNIQUE constraint failures (duplicate image
// names) without importing a SQLite driver into the API package.
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
