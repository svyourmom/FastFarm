package core

import "fmt"

// ClockSynced reports whether a node's reported clock offset is within
// ClockSkewThresholdMS. A nil offset (the node never reported telemetry) is
// NOT synced — absence of data is not evidence of a good clock.
func ClockSynced(offsetMS *int64) bool {
	if offsetMS == nil {
		return false
	}
	off := *offsetMS
	return off <= ClockSkewThresholdMS && off >= -ClockSkewThresholdMS
}

// ClockIssues reports the time-management problems detected for one node
// (docs/DESIGN_SPEC.md §9.8): significant clock skew against the FastFarm
// UTC reference clock, timezone drift from the cluster default, and the
// classic UTC-vs-local RTC mismatch (clock jumps on reboot). defaultTZ ""
// disables the timezone comparison (no cluster default configured).
func ClockIssues(offsetMS *int64, tz string, rtcUTC *bool, defaultTZ string) []string {
	var issues []string
	if offsetMS != nil && !ClockSynced(offsetMS) {
		issues = append(issues, fmt.Sprintf("clock skew %+dms exceeds ±%dms", *offsetMS, ClockSkewThresholdMS))
	}
	if defaultTZ != "" && tz != "" && tz != defaultTZ {
		issues = append(issues, fmt.Sprintf("timezone %s differs from cluster default %s", tz, defaultTZ))
	}
	// A local-time RTC is only a discrepancy when the OS runs UTC: with a
	// matching local timezone the RTC assumption is consistent. An unknown
	// node timezone counts as UTC when the cluster default is UTC (the
	// FastFarm convention for stateless boot images).
	if rtcUTC != nil && !*rtcUTC && (tz == "" || tz == "UTC" || defaultTZ == "UTC") {
		issues = append(issues, "hardware RTC kept in local time while the OS runs UTC — clock may jump on reboot")
	}
	return issues
}

// ClockSkewWarning returns the K8s clock-skew preflight warning for a node's
// reported clock offset (docs/DESIGN_SPEC.md §9.2), or "" when the node is
// synced or has never reported telemetry. Operators see it before
// bootstrapping: significant drift can disrupt etcd quorum and TLS
// certificate validation.
func ClockSkewWarning(offsetMS *int64) string {
	if offsetMS == nil || ClockSynced(offsetMS) {
		return ""
	}
	return fmt.Sprintf("node clock is %+dms off the FastFarm UTC reference — "+
		"significant skew may disrupt etcd quorum or TLS certificate validation", *offsetMS)
}
