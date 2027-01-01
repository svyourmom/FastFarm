package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/pxe"
	"github.com/svyourmom/fastfarm/internal/unlocker"
)

// loadUnlockerConfig reads the global nv-uefi-unlocker configuration from the
// SQLite settings table, falling back to safe defaults for unset keys.
func (s *Server) loadUnlockerConfig(ctx context.Context) (core.UnlockerConfigDTO, error) {
	cfg := unlocker.DefaultConfig()
	get := func(key string) (string, error) {
		return s.st.GetSetting(ctx, key)
	}
	if v, err := get(core.SettingNvUnlockerMode); err != nil {
		return cfg, err
	} else if v != "" {
		cfg.Mode = v
	}
	if v, err := get(core.SettingNvUnlockerCountdownSec); err != nil {
		return cfg, err
	} else if v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 30 {
			cfg.CountdownSec = n
		}
	}
	if v, err := get(core.SettingNvUnlockerReconnect); err != nil {
		return cfg, err
	} else if v != "" {
		cfg.Reconnect = v
	}
	if v, err := get(core.SettingNvUnlockerQuadro); err != nil {
		return cfg, err
	} else if v != "" {
		cfg.Quadro = strings.EqualFold(v, "true") || v == "1"
	}
	if v, err := get(core.SettingNvUnlockerFailPolicy); err != nil {
		return cfg, err
	} else if v != "" {
		cfg.FailPolicy = v
	}
	if v, err := get(core.SettingNvUnlockerTu10xPayload); err != nil {
		return cfg, err
	} else if v != "" {
		cfg.Tu10xPayload = v
	}
	if v, err := get(core.SettingNvUnlockerExtraTxINI); err != nil {
		return cfg, err
	} else {
		cfg.ExtraTxINI = v
	}
	return cfg, nil
}

func (s *Server) saveUnlockerConfig(ctx context.Context, cfg core.UnlockerConfigDTO) error {
	pairs := [][2]string{
		{core.SettingNvUnlockerMode, cfg.Mode},
		{core.SettingNvUnlockerCountdownSec, strconv.Itoa(cfg.CountdownSec)},
		{core.SettingNvUnlockerReconnect, cfg.Reconnect},
		{core.SettingNvUnlockerQuadro, strconv.FormatBool(cfg.Quadro)},
		{core.SettingNvUnlockerFailPolicy, cfg.FailPolicy},
		{core.SettingNvUnlockerTu10xPayload, cfg.Tu10xPayload},
		{core.SettingNvUnlockerExtraTxINI, cfg.ExtraTxINI},
	}
	for _, kv := range pairs {
		if err := s.st.SetSetting(ctx, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// countEligibleUnlockerNodes counts registered x86_64 nodes whose latest
// HardwareReport contains at least one supported NVIDIA unlocker GPU family.
func (s *Server) countEligibleUnlockerNodes(ctx context.Context) int {
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		return 0
	}
	n := 0
	for _, node := range nodes {
		if node.Arch != core.ArchX86_64 {
			continue
		}
		report, err := s.st.LatestHardwareReport(ctx, node.ID)
		if err != nil || report == nil {
			continue
		}
		if len(unlocker.DetectFamilies(*report)) > 0 {
			n++
		}
	}
	return n
}

// handleGetUnlocker answers GET /api/v1/unlocker.
func (s *Server) handleGetUnlocker(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.loadUnlockerConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	eligible := s.countEligibleUnlockerNodes(r.Context())
	if s.unlocker == nil {
		fams := make([]core.UnlockerFamilyStatusDTO, 0, len(unlocker.AllFamilies))
		for _, f := range unlocker.AllFamilies {
			fams = append(fams, core.UnlockerFamilyStatusDTO{
				Family:       f,
				Ready:        false,
				MissingFiles: unlocker.FilesForFamily(f),
			})
		}
		writeJSON(w, http.StatusOK, core.UnlockerStatusDTO{
			Available:     false,
			Version:       unlocker.DefaultUpstreamVersion,
			Families:      fams,
			Config:        cfg,
			EligibleNodes: eligible,
		})
		return
	}
	writeJSON(w, http.StatusOK, s.unlocker.Status(cfg, eligible))
}

// handleUpdateUnlocker answers PATCH /api/v1/unlocker.
func (s *Server) handleUpdateUnlocker(w http.ResponseWriter, r *http.Request) {
	var req core.UpdateUnlockerConfigRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	cfg, err := s.loadUnlockerConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if req.Mode != nil {
		cfg.Mode = strings.ToLower(strings.TrimSpace(*req.Mode))
	}
	if req.CountdownSec != nil {
		cfg.CountdownSec = *req.CountdownSec
	}
	if req.Reconnect != nil {
		cfg.Reconnect = strings.ToLower(strings.TrimSpace(*req.Reconnect))
	}
	if req.Quadro != nil {
		cfg.Quadro = *req.Quadro
	}
	if req.FailPolicy != nil {
		cfg.FailPolicy = strings.ToLower(strings.TrimSpace(*req.FailPolicy))
	}
	if req.Tu10xPayload != nil {
		cfg.Tu10xPayload = strings.ToLower(strings.TrimSpace(*req.Tu10xPayload))
	}
	if req.ExtraTxINI != nil {
		cfg.ExtraTxINI = *req.ExtraTxINI
	}
	if err := unlocker.ValidateConfig(cfg); err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if err := s.saveUnlockerConfig(ctx, cfg); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	logf("unlocker: config updated (mode=%s countdown=%ds reconnect=%s quadro=%t fail_policy=%s tu10x_payload=%s)",
		cfg.Mode, cfg.CountdownSec, cfg.Reconnect, cfg.Quadro, cfg.FailPolicy, cfg.Tu10xPayload)
	s.handleGetUnlocker(w, r)
}

// handlePrepareUnlocker answers POST /api/v1/unlocker/prepare.
func (s *Server) handlePrepareUnlocker(w http.ResponseWriter, r *http.Request) {
	if s.unlocker == nil {
		writeError(w, http.StatusNotImplemented, "nv-uefi-unlocker manager not wired")
		return
	}
	var req core.UnlockerPrepareRequest
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &req) {
			return
		}
	}
	cfg, err := s.loadUnlockerConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	families, err := s.unlocker.StartPrepare(req, cfg.Tu10xPayload)
	if err != nil {
		switch {
		case errors.Is(err, unlocker.ErrPrepareInProgress):
			writeError(w, http.StatusConflict, "%v", err)
		case errors.Is(err, unlocker.ErrToolchainUnavailable):
			writeError(w, http.StatusServiceUnavailable, "%v", err)
		default:
			writeError(w, http.StatusBadRequest, "%v", err)
		}
		return
	}
	logf("unlocker: queued asset preparation for families [%s]", strings.Join(families, ","))
	writeJSON(w, http.StatusAccepted, s.unlocker.Status(cfg, s.countEligibleUnlockerNodes(r.Context())))
}

// handleUnlockerINI answers GET /boot/{mac}/unlocker.ini with the rendered
// UTF-8 \tx.ini for the requesting node.
func (s *Server) handleUnlockerINI(w http.ResponseWriter, r *http.Request) {
	mac, ok := normalizeMAC(r.PathValue("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", r.PathValue("mac"))
		return
	}
	ctx := r.Context()
	node, err := s.st.GetNodeByMAC(ctx, mac)
	if notFound(w, err) {
		return
	}
	cfg, err := s.loadUnlockerConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	rendered, _, err := unlocker.RenderTxINI(node.MAC, cfg, node.UnlockerTxINI)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "render tx.ini for %s: %v", node.MAC, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprint(w, rendered)
}

// resolveNodeUnlocker determines whether node should run the pre-boot
// nv-uefi-unlocker step on this PXE image boot and returns the iPXE params.
func (s *Server) resolveNodeUnlocker(ctx context.Context, node *core.Node, base string) *pxe.UnlockerParams {
	if s.unlocker == nil || node == nil || node.Arch != core.ArchX86_64 {
		return nil
	}
	cfg, err := s.loadUnlockerConfig(ctx)
	if err != nil || cfg.Mode == unlocker.ModeOff {
		return nil
	}
	tags := s.nodeTagsOf(ctx, node.ID)
	hasOptIn := false
	for _, t := range tags {
		if t == core.NoNvUnlockTag {
			return nil
		}
		if t == core.NvUnlockTag {
			hasOptIn = true
		}
	}
	if cfg.Mode == unlocker.ModeTagged && !hasOptIn {
		return nil
	}
	if cfg.Mode != unlocker.ModeTagged && cfg.Mode != unlocker.ModeAll {
		return nil
	}
	report, err := s.st.LatestHardwareReport(ctx, node.ID)
	if err != nil || report == nil {
		return nil
	}
	families := unlocker.DetectFamilies(*report)
	if len(families) == 0 {
		return nil
	}
	if !s.unlocker.FamiliesReady(families) {
		logf("unlocker: node %s opted in for families [%s] but staged assets are incomplete — skipping unlock",
			node.MAC, strings.Join(families, ","))
		return nil
	}
	_, cmpGen3, err := unlocker.RenderTxINI(node.MAC, cfg, node.UnlockerTxINI)
	if err != nil {
		logf("unlocker: node %s tx.ini render error (%v) — skipping unlock", node.MAC, err)
		return nil
	}
	return &pxe.UnlockerParams{
		BaseURL:     base,
		TxINIPath:   "/boot/" + node.MAC + "/unlocker.ini",
		AssetPrefix: "/assets/unlocker",
		Families:    families,
		AssetFiles:  unlocker.BootFilesForFamilies(families, cmpGen3),
		FailHalt:    cfg.FailPolicy == unlocker.FailPolicyHalt,
	}
}
