package core

import (
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestClockSynced(t *testing.T) {
	cases := []struct {
		name string
		off  *int64
		want bool
	}{
		{"nil offset is never synced", nil, false},
		{"zero offset", ptr(int64(0)), true},
		{"+threshold boundary", ptr(int64(ClockSkewThresholdMS)), true},
		{"-threshold boundary", ptr(int64(-ClockSkewThresholdMS)), true},
		{"just beyond +threshold", ptr(int64(ClockSkewThresholdMS + 1)), false},
		{"just beyond -threshold", ptr(int64(-ClockSkewThresholdMS - 1)), false},
		{"one second plus jitter remains synced", ptr(int64(1200)), true},
		{"large drift", ptr(int64(-90000)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClockSynced(tc.off); got != tc.want {
				t.Errorf("%s: ClockSynced = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestClockIssues(t *testing.T) {
	utcRTC, localRTC := true, false
	cases := []struct {
		name      string
		offsetMS  *int64
		tz        string
		rtcUTC    *bool
		defaultTZ string
		want      []string // substrings; each must appear in exactly the issues reported
	}{
		{
			name: "healthy node", offsetMS: ptr(int64(10)), tz: "UTC",
			rtcUTC: &utcRTC, defaultTZ: "UTC", want: nil,
		},
		{
			name: "no telemetry is not an issue", offsetMS: nil, tz: "",
			rtcUTC: nil, defaultTZ: "", want: nil,
		},
		{
			name: "skew beyond threshold", offsetMS: ptr(int64(2500)), tz: "UTC",
			rtcUTC: &utcRTC, defaultTZ: "UTC",
			want: []string{"clock skew +2500ms exceeds ±2000ms"},
		},
		{
			name: "timezone drift", offsetMS: ptr(int64(0)), tz: "Europe/Berlin",
			rtcUTC: &utcRTC, defaultTZ: "UTC",
			want: []string{"timezone Europe/Berlin differs from cluster default UTC"},
		},
		{
			name: "local RTC with unknown node tz (OS assumed UTC)", offsetMS: ptr(int64(0)),
			tz: "", rtcUTC: &localRTC, defaultTZ: "",
			want: []string{"hardware RTC kept in local time"},
		},
		{
			name: "local RTC with UTC node tz", offsetMS: ptr(int64(0)),
			tz: "UTC", rtcUTC: &localRTC, defaultTZ: "",
			want: []string{"hardware RTC kept in local time"},
		},
		{
			name: "local RTC with UTC cluster default", offsetMS: ptr(int64(0)),
			tz: "Europe/Berlin", rtcUTC: &localRTC, defaultTZ: "UTC",
			want: []string{"timezone Europe/Berlin differs", "hardware RTC kept in local time"},
		},
		{
			name: "local RTC consistent with local OS timezone", offsetMS: ptr(int64(0)),
			tz: "Europe/Berlin", rtcUTC: &localRTC, defaultTZ: "Europe/Berlin",
			want: nil,
		},
		{
			name: "unknown RTC mode is not a discrepancy", offsetMS: ptr(int64(0)),
			tz: "", rtcUTC: nil, defaultTZ: "", want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClockIssues(tc.offsetMS, tc.tz, tc.rtcUTC, tc.defaultTZ)
			if len(got) != len(tc.want) {
				t.Fatalf("ClockIssues = %v, want %d issue(s) %v", got, len(tc.want), tc.want)
			}
			for _, sub := range tc.want {
				if !containsSub(got, sub) {
					t.Errorf("ClockIssues = %v, missing %q", got, sub)
				}
			}
		})
	}
}

func containsSub(issues []string, sub string) bool {
	for _, s := range issues {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestClockSkewWarning(t *testing.T) {
	if w := ClockSkewWarning(nil); w != "" {
		t.Errorf("warning for unreported node = %q, want \"\"", w)
	}
	if w := ClockSkewWarning(ptr(int64(-120))); w != "" {
		t.Errorf("warning for synced node = %q, want \"\"", w)
	}
	w := ClockSkewWarning(ptr(int64(3000)))
	if w == "" {
		t.Fatal("ClockSkewWarning(skewed) = \"\", want non-empty")
	}
	for _, sub := range []string{"+3000ms", "etcd quorum", "TLS certificate validation"} {
		if !strings.Contains(w, sub) {
			t.Errorf("warning %q missing %q", w, sub)
		}
	}
}
