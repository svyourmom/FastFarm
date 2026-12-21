package api

import (
	"errors"
	"net/http"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/plugins"
)

// handleRegisterPlugin answers POST /api/v1/plugins/register. Registration is
// also the plugin heartbeat, so a repeated manifest refreshes LastSeenAt.
func (s *Server) handleRegisterPlugin(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusNotImplemented, "plugin service not wired")
		return
	}
	var req core.RegisterPluginRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	dto, err := s.plugins.Register(r.Context(), req)
	if err != nil {
		writePluginError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleListPlugins answers GET /api/v1/plugins with liveness computed by the
// plugin service at read time.
func (s *Server) handleListPlugins(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusNotImplemented, "plugin service not wired")
		return
	}
	list, err := s.plugins.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, core.PluginListResponse{Plugins: list})
}

// handleDeletePlugin answers DELETE /api/v1/plugins/{name}.
func (s *Server) handleDeletePlugin(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusNotImplemented, "plugin service not wired")
		return
	}
	if err := s.plugins.Delete(r.Context(), r.PathValue("name")); err != nil {
		writePluginError(w, err, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handlePluginAction answers POST /api/v1/plugins/{name}/actions/{capability}.
// Companion HTTP responses (including 4xx/5xx) are relayed verbatim. Errors
// raised before or during the proxy exchange use FastFarm's JSON error envelope.
func (s *Server) handlePluginAction(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusNotImplemented, "plugin service not wired")
		return
	}
	var req core.PluginActionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	status, body, err := s.plugins.ProxyAction(
		r.Context(), r.PathValue("name"), r.PathValue("capability"), req,
	)
	if err != nil {
		writePluginError(w, err, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writePluginError maps the plugin service's sentinel failures to the public
// HTTP contract. The fallback preserves statuses already assigned by the
// service for storage or context-construction failures.
func writePluginError(w http.ResponseWriter, err error, fallback int) {
	status := fallback
	switch {
	case errors.Is(err, plugins.ErrBadRequest), errors.Is(err, plugins.ErrBMCRequired):
		status = http.StatusBadRequest
	case errors.Is(err, plugins.ErrPluginNotFound),
		errors.Is(err, plugins.ErrCapabilityNotFound),
		errors.Is(err, plugins.ErrNodeNotFound):
		status = http.StatusNotFound
	case errors.Is(err, plugins.ErrPluginOffline):
		status = http.StatusConflict
	case errors.Is(err, plugins.ErrActionTimeout):
		status = http.StatusGatewayTimeout
	case errors.Is(err, plugins.ErrBadGateway):
		status = http.StatusBadGateway
	default:
		if status < 400 || status > 599 {
			status = http.StatusInternalServerError
		}
	}
	writeError(w, status, "%v", err)
}

// emitNodeHook and emitImageHook keep lifecycle integration nil-safe when the
// optional plugin service is not configured.
func (s *Server) emitNodeHook(event string, node core.Node) {
	if s.plugins != nil {
		s.plugins.EmitNodeHook(event, node)
	}
}

func (s *Server) emitImageHook(event string, img core.Image) {
	if s.plugins != nil {
		s.plugins.EmitImageHook(event, img)
	}
}
