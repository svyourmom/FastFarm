package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// handleListGitRepos answers GET /api/v1/git/repos.
func (s *Server) handleListGitRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.st.ListGitRepos(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, core.GitRepoListResponse{Repos: repos})
}

// handleCreateGitRepo answers POST /api/v1/git/repos. The store applies the
// defaults (branch "main", poll interval 300s) for empty fields.
func (s *Server) handleCreateGitRepo(w http.ResponseWriter, r *http.Request) {
	var req core.CreateGitRepoRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}
	repo, err := s.st.CreateGitRepo(r.Context(), core.GitRepo{
		URL:             strings.TrimSpace(req.URL),
		Branch:          strings.TrimSpace(req.Branch),
		PollIntervalSec: req.PollIntervalSec,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusCreated, repo)
}

// handleDeleteGitRepo answers DELETE /api/v1/git/repos/{id}: removes the repo
// record (204) or 404s when the id is unknown.
func (s *Server) handleDeleteGitRepo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := s.st.GetGitRepoByID(ctx, id); notFound(w, err) {
		return
	}
	if err := s.st.DeleteGitRepo(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Deleted concurrently between the lookup and the delete.
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSyncGitRepos answers POST /api/v1/git/sync: triggers a sync of every
// connected repo (best effort — gitsync already records per-repo failures on
// the repo row and publishes an error event), then returns the refreshed repo
// list, which is the response shape web/src/api/client.ts expects.
func (s *Server) handleSyncGitRepos(w http.ResponseWriter, r *http.Request) {
	if s.gitSync == nil {
		writeError(w, http.StatusNotImplemented, "git sync not wired")
		return
	}
	repos, err := s.st.ListGitRepos(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	for _, repo := range repos {
		// Best effort: Sync records repo.LastError and publishes EventError
		// itself; one repo's failure must not block the others.
		_ = s.gitSync.Sync(r.Context(), repo.ID)
	}
	fresh, err := s.st.ListGitRepos(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, core.GitRepoListResponse{Repos: fresh})
}
