package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// TestGetTimeRelayMode covers GET /api/v1/time with no upstream NTP
// configured: FastFarm's own clock is the cluster time source (relay mode),
// and the per-node clock table carries the skew / timezone / RTC
// discrepancy issues computed against the cluster default (§9.8).
func TestGetTimeRelayMode(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	fixed := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newTestServer(t, st, bus, WithNow(func() time.Time { return fixed }))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()

	skewed := seedNode(t, st, "aa:bb:cc:00:00:01")
	if err := st.MarkClockState(ctx, skewed.MAC, ptr(int64(2500)), "Europe/Berlin", ptr(false)); err != nil {
		t.Fatalf("mark clock state: %v", err)
	}
	setRebootFlagForTest(t, st, skewed.ID, true)
	healthy := seedNode(t, st, "aa:bb:cc:00:00:02")
	if err := st.MarkClockState(ctx, healthy.MAC, ptr(int64(40)), "UTC", ptr(true)); err != nil {
		t.Fatalf("mark clock state: %v", err)
	}
	seedNode(t, st, "aa:bb:cc:00:00:03") // never reported telemetry
	withinWindow := seedNode(t, st, "aa:bb:cc:00:00:04")
	if err := st.MarkClockState(ctx, withinWindow.MAC, ptr(int64(-1200)), "UTC", ptr(true)); err != nil {
		t.Fatalf("mark within-window clock state: %v", err)
	}

	if err := st.SetSetting(ctx, core.SettingTimeDefaultTz, "UTC"); err != nil {
		t.Fatalf("set default tz: %v", err)
	}

	w := request(t, ts, http.MethodGet, "/api/v1/time", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/time = %d: %s", w.Code, w.Body.String())
	}
	dto := decode[core.TimeDTO](t, w)

	if !dto.Relay {
		t.Error("relay = false, want true (no upstream configured)")
	}
	if len(dto.Upstream) != 0 {
		t.Errorf("upstream = %+v, want empty in relay mode", dto.Upstream)
	}
	if !dto.ServerTime.Equal(fixed) {
		t.Errorf("server_time = %v, want %v", dto.ServerTime, fixed)
	}
	if dto.Settings.DefaultTZ != "UTC" || dto.Settings.RTCSync || len(dto.Settings.NtpServers) != 0 {
		t.Errorf("settings = %+v, want default_tz UTC, rtc_sync off, no servers", dto.Settings)
	}

	byMAC := make(map[string]core.NodeClockDTO, len(dto.Nodes))
	for _, row := range dto.Nodes {
		byMAC[row.MAC] = row
	}

	skewRow := byMAC["aa:bb:cc:00:00:01"]
	if !skewRow.Reported || skewRow.Synced || skewRow.OffsetMS == nil || *skewRow.OffsetMS != 2500 {
		t.Errorf("skewed row = %+v, want reported/unsynced/+2500ms", skewRow)
	}
	if !skewRow.RebootRequested {
		t.Error("skewed row omitted reboot_requested=true")
	}
	// Skew + timezone drift + local RTC under a UTC cluster default.
	if len(skewRow.Issues) != 3 {
		t.Errorf("skewed issues = %v, want 3 (skew, timezone, RTC)", skewRow.Issues)
	} else {
		joined := strings.Join(skewRow.Issues, " | ")
		for _, sub := range []string{"clock skew +2500ms", "timezone Europe/Berlin differs", "local time"} {
			if !strings.Contains(joined, sub) {
				t.Errorf("skewed issues %q missing %q", joined, sub)
			}
		}
	}

	healthyRow := byMAC["aa:bb:cc:00:00:02"]
	if !healthyRow.Reported || !healthyRow.Synced || len(healthyRow.Issues) != 0 {
		t.Errorf("healthy row = %+v (issues %v), want reported/synced/no issues",
			healthyRow, healthyRow.Issues)
	}

	quietRow := byMAC["aa:bb:cc:00:00:03"]
	if quietRow.Reported || quietRow.Synced || quietRow.OffsetMS != nil || len(quietRow.Issues) != 0 {
		t.Errorf("quiet row = %+v, want unreported/unsynced/no issues", quietRow)
	}

	withinWindowRow := byMAC["aa:bb:cc:00:00:04"]
	if !withinWindowRow.Reported || !withinWindowRow.Synced || len(withinWindowRow.Issues) != 0 {
		t.Errorf("within-window row = %+v (issues %v), want reported/synced/no issues", withinWindowRow, withinWindowRow.Issues)
	}
	if !strings.Contains(w.Body.String(), `"reboot_requested":true`) {
		t.Errorf("GET /api/v1/time did not expose reboot_requested: %s", w.Body.String())
	}
}

// TestUpdateTimeSettings covers PATCH /api/v1/time: server trimming and
// dedup, timezone validation against tzdata (400 on unknown zones, stored
// settings untouched), nil-field no-ops, and clearing back to relay mode.
func TestUpdateTimeSettings(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)

	// Empty PATCH echoes the defaults: no upstream, no default tz, RTC off.
	w := request(t, ts, http.MethodPatch, "/api/v1/time", core.UpdateTimeSettingsRequest{})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d: %s", w.Code, w.Body.String())
	}
	set := decode[core.TimeSettingsDTO](t, w)
	if len(set.NtpServers) != 0 || set.DefaultTZ != "" || set.RTCSync {
		t.Errorf("default settings = %+v, want empty/off", set)
	}

	// Servers are trimmed and deduplicated; tz + RTC switch persist.
	servers := []string{"10.0.0.9", " 10.0.0.9 ", "", "10.0.0.53"}
	tz := "Europe/Berlin"
	rtcOn := true
	w = request(t, ts, http.MethodPatch, "/api/v1/time", core.UpdateTimeSettingsRequest{
		NtpServers: &servers, DefaultTZ: &tz, RTCSync: &rtcOn,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d: %s", w.Code, w.Body.String())
	}
	set = decode[core.TimeSettingsDTO](t, w)
	if len(set.NtpServers) != 2 || set.NtpServers[0] != "10.0.0.9" || set.NtpServers[1] != "10.0.0.53" {
		t.Errorf("ntp_servers = %v, want [10.0.0.9 10.0.0.53] (trimmed, deduped)", set.NtpServers)
	}
	if set.DefaultTZ != "Europe/Berlin" || !set.RTCSync {
		t.Errorf("settings = %+v, want default_tz Europe/Berlin + rtc_sync on", set)
	}

	// Persisted across requests: a nil-field PATCH echoes the stored settings.
	w = request(t, ts, http.MethodPatch, "/api/v1/time", core.UpdateTimeSettingsRequest{})
	set = decode[core.TimeSettingsDTO](t, w)
	if len(set.NtpServers) != 2 || set.DefaultTZ != "Europe/Berlin" || !set.RTCSync {
		t.Errorf("re-read settings = %+v, want the values stored above", set)
	}

	// Unknown timezone → 400, stored settings untouched.
	bad := "Mars/Olympus_Mons"
	w = request(t, ts, http.MethodPatch, "/api/v1/time", core.UpdateTimeSettingsRequest{DefaultTZ: &bad})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PATCH invalid tz = %d, want 400 (%s)", w.Code, w.Body.String())
	}
	w = request(t, ts, http.MethodPatch, "/api/v1/time", core.UpdateTimeSettingsRequest{})
	set = decode[core.TimeSettingsDTO](t, w)
	if set.DefaultTZ != "Europe/Berlin" {
		t.Errorf("default_tz after rejected PATCH = %q, want Europe/Berlin", set.DefaultTZ)
	}

	// Clearing: empty server list replaces the upstream (back to relay mode),
	// empty tz clears the default, RTC switch off.
	empty := []string{}
	tzClear := ""
	rtcOff := false
	w = request(t, ts, http.MethodPatch, "/api/v1/time", core.UpdateTimeSettingsRequest{
		NtpServers: &empty, DefaultTZ: &tzClear, RTCSync: &rtcOff,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH clear = %d: %s", w.Code, w.Body.String())
	}
	set = decode[core.TimeSettingsDTO](t, w)
	if set.NtpServers == nil || len(set.NtpServers) != 0 {
		t.Errorf("ntp_servers after clear = %v, want empty non-nil list", set.NtpServers)
	}
	if set.DefaultTZ != "" || set.RTCSync {
		t.Errorf("settings after clear = %+v, want tz \"\" + rtc off", set)
	}
}

// TestNodeTimeConfig covers the node-facing GET /api/v1/nodes/{mac}/time-config:
// 404 for unknown MACs, empty defaults (non-destructive by default), the
// #rtc-sync tag scope, and the global setting covering every node.
func TestNodeTimeConfig(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	fixed := time.Date(2026, 12, 17, 12, 0, 0, 123456789, time.UTC)
	srv := newTestServer(t, st, bus, WithNow(func() time.Time { return fixed }))
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()

	plain := seedNode(t, st, "aa:bb:cc:00:00:01")
	tagged := seedNode(t, st, "aa:bb:cc:00:00:02")

	// Unknown MAC → 404 (mirrors the node-facing trust model).
	if w := request(t, ts, http.MethodGet, "/api/v1/nodes/aa:bb:cc:00:00:99/time-config", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown MAC = %d, want 404 (%s)", w.Code, w.Body.String())
	}

	// Defaults: nothing to apply, RTC sync off.
	w := request(t, ts, http.MethodGet, "/api/v1/nodes/"+plain.MAC+"/time-config", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET time-config = %d: %s", w.Code, w.Body.String())
	}
	cfg := decode[core.TimeConfigDTO](t, w)
	if len(cfg.NtpServers) != 0 || cfg.DefaultTZ != "" || cfg.RTCSync {
		t.Errorf("default config = %+v, want empty/off", cfg)
	}
	if cfg.ServerTimeMS != fixed.UnixMilli() {
		t.Errorf("server_time_ms = %d, want %d", cfg.ServerTimeMS, fixed.UnixMilli())
	}

	// Tag scope: #rtc-sync opts one node in while the global switch stays off.
	if err := st.SetManualTags(ctx, tagged.ID, []string{core.RtcSyncTag}); err != nil {
		t.Fatalf("set manual tags: %v", err)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/"+tagged.MAC+"/time-config", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET time-config (tagged) = %d: %s", w.Code, w.Body.String())
	}
	cfg = decode[core.TimeConfigDTO](t, w)
	if !cfg.RTCSync {
		t.Error("tagged node rtc_sync = false, want true (#rtc-sync tag scope)")
	}
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/"+plain.MAC+"/time-config", nil)
	cfg = decode[core.TimeConfigDTO](t, w)
	if cfg.RTCSync {
		t.Error("untagged node rtc_sync = true, want false")
	}

	// Global setting covers every node and carries the upstream config.
	if err := st.SetSetting(ctx, core.SettingTimeNtpServers, "10.0.0.9,10.0.0.53"); err != nil {
		t.Fatalf("set ntp servers: %v", err)
	}
	if err := st.SetSetting(ctx, core.SettingTimeDefaultTz, "Europe/Berlin"); err != nil {
		t.Fatalf("set default tz: %v", err)
	}
	if err := st.SetSetting(ctx, core.SettingTimeRtcSync, "on"); err != nil {
		t.Fatalf("set rtc sync: %v", err)
	}
	w = request(t, ts, http.MethodGet, "/api/v1/nodes/"+plain.MAC+"/time-config", nil)
	cfg = decode[core.TimeConfigDTO](t, w)
	if len(cfg.NtpServers) != 2 || cfg.NtpServers[0] != "10.0.0.9" || cfg.NtpServers[1] != "10.0.0.53" {
		t.Errorf("ntp_servers = %v, want [10.0.0.9 10.0.0.53]", cfg.NtpServers)
	}
	if cfg.DefaultTZ != "Europe/Berlin" || !cfg.RTCSync {
		t.Errorf("config = %+v, want default_tz Europe/Berlin + rtc_sync true", cfg)
	}
	if cfg.ServerTimeMS != fixed.UnixMilli() {
		t.Errorf("server_time_ms with upstream config = %d, want %d", cfg.ServerTimeMS, fixed.UnixMilli())
	}
}
