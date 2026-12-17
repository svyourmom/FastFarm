package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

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
		dtos = append(dtos, imageDTO(img))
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

	writeJSON(w, http.StatusCreated, imageDTO(*created))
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
	writeJSON(w, http.StatusOK, imageDTO(*updated))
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

// handleBuildImage answers POST /api/v1/images/{id}/build: flips the image to
// building, answers 202 with the updated DTO immediately, and runs the build
// in the background (surviving client disconnects) with log lines streamed as
// build events on the bus.
func (s *Server) handleBuildImage(w http.ResponseWriter, r *http.Request) {
	if s.builder == nil {
		writeError(w, http.StatusNotImplemented, "image builder not wired")
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	img, err := s.st.GetImageByID(ctx, id)
	if notFound(w, err) {
		return
	}
	// Builtin images are built by the appliance itself (EnsureDefault runs
	// the bundled Containerfile on startup); an operator-triggered build of
	// the builtin row would race that managed build and its artifacts are
	// not operator-editable.
	if img.Source == core.SourceBuiltin {
		writeError(w, http.StatusConflict, "builtin image %q cannot be built manually", img.Name)
		return
	}
	if img.BuildStatus == core.BuildBuilding {
		writeError(w, http.StatusConflict, "image %s is already building", img.Name)
		return
	}

	// Claim the build atomically. The pre-check above is only a cheap fast
	// path: two concurrent requests can both pass it, so the store's
	// conditional UPDATE (WHERE build_status <> 'building') is what actually
	// guarantees a single build per image.
	updated, claimed, err := s.st.ClaimImageBuild(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if !claimed {
		// Lost the race: a concurrent request claimed the build first.
		writeError(w, http.StatusConflict, "image %s is already building", img.Name)
		return
	}
	writeJSON(w, http.StatusAccepted, imageDTO(*updated))

	// The build outlives the request: WithoutCancel keeps the context alive
	// after the handler returns; cancellation is then the server shutdown's
	// job (cmd/fastfarm drains on SIGINT/SIGTERM).
	buildCtx := context.WithoutCancel(r.Context())
	go s.runBuild(buildCtx, *updated)
}

// runBuild drives one background build: streams onLog lines as build events,
// then records ready (success) or failed + an error event.
func (s *Server) runBuild(ctx context.Context, img core.Image) {
	onLog := func(line string) {
		s.publish(core.Event{
			Type:    core.EventBuild,
			Time:    s.now(),
			Image:   img.Name,
			Message: line,
		})
	}
	err := s.builder.Build(ctx, img, onLog)
	if err != nil {
		failed := core.BuildFailed
		if _, uerr := s.st.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &failed}); uerr != nil {
			// Best effort: the row may be gone (image deleted mid-build).
			_ = uerr
		}
		s.publish(core.Event{
			Type:    core.EventError,
			Time:    s.now(),
			Image:   img.Name,
			Message: fmt.Sprintf("build of %s failed: %v", img.Name, err),
		})
		return
	}
	// Success: ensure the row ends up ready (the builder may already have set
	// it; only patch when it is not).
	current, err := s.st.GetImageByID(ctx, img.ID)
	if err != nil || current.BuildStatus == core.BuildReady {
		return
	}
	ready := core.BuildReady
	_, _ = s.st.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &ready})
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
		ID:                img.ID,
		Name:              img.Name,
		Arch:              img.Arch,
		Source:            img.Source,
		GitCommit:         img.GitCommit,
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

// isUniqueViolation detects SQLite UNIQUE constraint failures (duplicate image
// names) without importing a SQLite driver into the API package.
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
