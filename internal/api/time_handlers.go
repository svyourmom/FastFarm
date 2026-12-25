package api

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/ntp"
)

// Time management handlers (docs/DESIGN_SPEC.md §9.8): the cluster time
// source of truth, upstream NTP sync status, the stateless NTP/RTC-sync
// settings, and the per-node clock table.

// ntpCacheTTL bounds upstream SNTP probes: GET /api/v1/time re-probes each
// configured server at most this often, so UI polling never blocks on a dead
// NTP host (a dead host costs one probeTimeout per TTL, not per request).
const (
	ntpCacheTTL  = 60 * time.Second
	probeTimeout = 2 * time.Second
)

// timeSettings reads the three §9.8 settings from the key/value store.
// Setting reads are single-row lookups; an error is a real store failure and
// is surfaced by the callers (same posture as handleGetSettings).
func (s *Server) timeSettings(ctx context.Context) (core.TimeSettingsDTO, error) {
	var dto core.TimeSettingsDTO
	servers, err := s.st.GetSetting(ctx, core.SettingTimeNtpServers)
	if err != nil {
		return dto, err
	}
	for _, part := range strings.Split(servers, ",") {
		if p := strings.TrimSpace(part); p != "" {
			dto.NtpServers = append(dto.NtpServers, p)
		}
	}
	if dto.NtpServers == nil {
		dto.NtpServers = []string{}
	}
	tz, err := s.st.GetSetting(ctx, core.SettingTimeDefaultTz)
	if err != nil {
		return dto, err
	}
	dto.DefaultTZ = tz
	rtc, err := s.st.GetSetting(ctx, core.SettingTimeRtcSync)
	if err != nil {
		return dto, err
	}
	dto.RTCSync = rtc == "on"
	return dto, nil
}

// upstreamStatus probes (with a short-lived cache) each configured upstream
// NTP server and returns one row per server for the TimeDTO. An empty list
// means relay mode: FastFarm's own clock is the cluster time source.
func (s *Server) upstreamStatus(ctx context.Context, servers []string) []core.UpstreamNTPDTO {
	out := make([]core.UpstreamNTPDTO, 0, len(servers))
	now := s.now()
	for _, srv := range servers {
		row := core.UpstreamNTPDTO{Server: srv}
		s.ntpMu.Lock()
		cached, ok := s.ntpCache[srv]
		s.ntpMu.Unlock()
		if ok && cached.LastCheck != nil && now.Sub(*cached.LastCheck) < ntpCacheTTL {
			out = append(out, cached)
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		res, err := ntp.Query(probeCtx, srv)
		cancel()
		if err != nil {
			row.Error = err.Error()
			log.Printf("time: ntp probe %s: %v", srv, err)
		} else {
			row.Synced = true
			row.Stratum = res.Stratum
			row.OffsetMS = res.OffsetMS
			row.RTTMS = res.RTTMS
		}
		row.LastCheck = &now
		s.ntpMu.Lock()
		if s.ntpCache == nil {
			s.ntpCache = make(map[string]core.UpstreamNTPDTO)
		}
		s.ntpCache[srv] = row
		s.ntpMu.Unlock()
		out = append(out, row)
	}
	return out
}

// captureClock records the clock telemetry of a Discovery checkin or ready
// heartbeat (docs/DESIGN_SPEC.md §9.8): the server computes the skew against
// its own UTC reference clock and persists offset/tz/RTC via MarkClockState.
// Best effort, mirroring the k8s-state capture in handleReady — a write
// error is logged, never fails the boot flow. Agents from before time
// management (no timestamp, no tz, no RTC flag) are skipped entirely so
// their rows keep whatever telemetry they had.
func (s *Server) captureClock(ctx context.Context, mac string, nodeTimeMS int64, tz string, rtcUTC *bool) {
	if nodeTimeMS == 0 && tz == "" && rtcUTC == nil {
		return
	}
	var offsetMS *int64
	if nodeTimeMS > 0 {
		off := nodeTimeMS - s.now().UnixMilli()
		offsetMS = &off
	}
	if err := s.st.MarkClockState(ctx, mac, offsetMS, tz, rtcUTC); err != nil {
		log.Printf("time: mark clock state for %s: %v", mac, err)
	}
}

// handleGetTime answers GET /api/v1/time (docs/DESIGN_SPEC.md §9.8):
// FastFarm's UTC reference clock, the upstream NTP sync status (or relay
// mode when no upstream is configured), the stateless settings, and one
// clock-table row per node with skew/sync state and tz/RTC discrepancy
// issues.
func (s *Server) handleGetTime(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	settings, err := s.timeSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	nodes, err := s.st.ListNodes(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	dto := core.TimeDTO{
		ServerTime: s.now().UTC(),
		Relay:      len(settings.NtpServers) == 0,
		Upstream:   s.upstreamStatus(ctx, settings.NtpServers),
		Settings:   settings,
		Nodes:      make([]core.NodeClockDTO, 0, len(nodes)),
	}
	for _, n := range nodes {
		row := core.NodeClockDTO{
			ID:              n.ID,
			MAC:             n.MAC,
			Hostname:        n.Hostname,
			Status:          n.Status,
			RebootRequested: n.RebootRequested,
			Reported:        n.ClockOffsetMS != nil,
			OffsetMS:        n.ClockOffsetMS,
			TZ:              n.ClockTZ,
			RTCUtc:          n.RTCUtc,
			Synced:          core.ClockSynced(n.ClockOffsetMS),
			Issues:          core.ClockIssues(n.ClockOffsetMS, n.ClockTZ, n.RTCUtc, settings.DefaultTZ),
			LastSeenAt:      n.LastSeenAt,
		}
		if row.Issues == nil {
			row.Issues = []string{}
		}
		dto.Nodes = append(dto.Nodes, row)
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleUpdateTime answers PATCH /api/v1/time: the stateless NTP settings
// (upstream servers, default timezone) and the global opt-in hardware RTC
// sync switch. Nil fields are left unchanged; the full updated settings are
// echoed back. Timezone names are validated against the server's tzdata —
// an unknown zone is a 400, never a silently dead boot-time setting.
func (s *Server) handleUpdateTime(w http.ResponseWriter, r *http.Request) {
	var req core.UpdateTimeSettingsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	if req.NtpServers != nil {
		cleaned := make([]string, 0, len(*req.NtpServers))
		seen := make(map[string]struct{}, len(*req.NtpServers))
		for _, srv := range *req.NtpServers {
			srv = strings.TrimSpace(srv)
			if srv == "" {
				continue
			}
			if _, dup := seen[srv]; dup {
				continue
			}
			seen[srv] = struct{}{}
			cleaned = append(cleaned, srv)
		}
		if err := s.st.SetSetting(ctx, core.SettingTimeNtpServers, strings.Join(cleaned, ",")); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		// The probe cache is keyed by server name; drop entries for servers
		// that are no longer configured so re-adding one probes fresh.
		s.ntpMu.Lock()
		for name := range s.ntpCache {
			if _, still := seen[name]; !still {
				delete(s.ntpCache, name)
			}
		}
		s.ntpMu.Unlock()
	}
	if req.DefaultTZ != nil {
		tz := strings.TrimSpace(*req.DefaultTZ)
		if tz != "" {
			if _, err := time.LoadLocation(tz); err != nil {
				writeError(w, http.StatusBadRequest, "invalid timezone %q", tz)
				return
			}
		}
		if err := s.st.SetSetting(ctx, core.SettingTimeDefaultTz, tz); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}
	if req.RTCSync != nil {
		val := "off"
		if *req.RTCSync {
			val = "on"
		}
		if err := s.st.SetSetting(ctx, core.SettingTimeRtcSync, val); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}
	settings, err := s.timeSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// handleNodeTimeConfig answers GET /api/v1/nodes/{mac}/time-config: the
// node-facing time configuration agents apply ephemerally in RAM on boot
// (upstream NTP sources, default timezone) plus the per-node RTC-sync
// decision — the global opt-in setting OR a #rtc-sync tag on the node
// (docs/DESIGN_SPEC.md §9.8 "scoped per node/#tag"). 404 for unknown MACs,
// mirroring handleClusterConfig's node-facing trust model.
func (s *Server) handleNodeTimeConfig(w http.ResponseWriter, r *http.Request) {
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
	settings, err := s.timeSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	cfg := core.TimeConfigDTO{
		NtpServers:   settings.NtpServers,
		DefaultTZ:    settings.DefaultTZ,
		RTCSync:      settings.RTCSync,
		ServerTimeMS: s.now().UnixMilli(),
	}
	if !cfg.RTCSync {
		// Tag scope: a #rtc-sync manual tag opts this node in even while
		// the global switch is off.
		for _, tag := range s.nodeTagsOf(ctx, node.ID) {
			if tag == core.RtcSyncTag {
				cfg.RTCSync = true
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, cfg)
}
