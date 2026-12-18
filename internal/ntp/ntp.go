// Package ntp implements the minimal SNTP client backing the Time page's
// upstream sync status (docs/DESIGN_SPEC.md §9.8). FastFarm is not an NTP
// server and never serves time itself; it only probes the operator-configured
// upstream sources so operators can see whether the cluster's time source of
// truth is actually reachable, and how far its clock drifts from FastFarm's.
package ntp

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"time"
)

// Result is one successful SNTP exchange with an upstream server.
type Result struct {
	Stratum  int
	OffsetMS int64 // server clock − client clock (positive: server is ahead)
	RTTMS    int64
	At       time.Time // when the exchange completed (UTC)
}

const (
	defaultPort = "123"
	// queryTimeout caps every exchange; callers may shorten it further via
	// the context deadline.
	queryTimeout = 5 * time.Second
	// epochDelta is the seconds between the NTP era (1900-01-01) and the
	// Unix era (1970-01-01).
	epochDelta = 2208988800
)

// Query performs one SNTP v3 client exchange against addr (host or
// host:port; the port defaults to 123) and returns the clock offset and
// round-trip estimate. The exchange is bounded by ctx and by queryTimeout.
// Unreachable servers, unusable responses (stratum 0/16, missing originate
// echo) and era-garbage timestamps are errors — the caller decides how to
// surface them (the Time page shows them as "not synced" rows).
func Query(ctx context.Context, addr string) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, queryTimeout)
		defer cancel()
	}

	host, port := splitHostPort(addr)
	if host == "" {
		return Result{}, fmt.Errorf("ntp: empty address")
	}
	target := net.JoinHostPort(host, port)

	dialer := net.Dialer{Timeout: queryTimeout}
	conn, err := dialer.DialContext(ctx, "udp", target)
	if err != nil {
		return Result{}, fmt.Errorf("ntp: dial %s: %w", target, err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(queryTimeout)); err != nil {
		return Result{}, fmt.Errorf("ntp: deadline %s: %w", target, err)
	}

	var req [48]byte
	req[0] = 0x23 // LI=0 (no leap warning), VN=3, Mode=3 (client)
	t1 := time.Now()
	// Originate timestamp (bytes 24–31): our send time, echoed by the
	// server. Transmit timestamp (bytes 40–47): same, per RFC 4330 §4.
	setNTPTime(req[24:32], t1)
	setNTPTime(req[40:48], t1)
	if _, err := conn.Write(req[:]); err != nil {
		return Result{}, fmt.Errorf("ntp: write %s: %w", target, err)
	}

	var resp [48]byte
	if _, err := conn.Read(resp[:]); err != nil {
		return Result{}, fmt.Errorf("ntp: read %s: %w", target, err)
	}
	t4 := time.Now()

	// LI/VN/mode sanity: mode must be 4 (server).
	mode := resp[0] & 0x07
	if mode != 4 {
		return Result{}, fmt.Errorf("ntp: %s: unexpected mode %d (want 4)", target, mode)
	}
	stratum := int(resp[1])
	if stratum == 0 || stratum >= 16 {
		return Result{}, fmt.Errorf("ntp: %s: unusable stratum %d (kiss-o-death or unsynchronized)", target, stratum)
	}

	t1r, ok1 := ntpTime(resp[24:32])
	t2, ok2 := ntpTime(resp[32:40])
	t3, ok3 := ntpTime(resp[40:48])
	if !ok1 || !ok2 || !ok3 {
		return Result{}, fmt.Errorf("ntp: %s: garbage timestamps (era rollover?)", target)
	}
	if t1r.IsZero() {
		return Result{}, fmt.Errorf("ntp: %s: server did not echo the originate timestamp", target)
	}

	// Offset = ((T2−T1) + (T3−T4)) / 2 — server clock minus client clock.
	// RTT = (T4−T1) − (T3−T2) — network delay estimate.
	offset := (t2.Sub(t1r) + t3.Sub(t4)) / 2
	rtt := t4.Sub(t1r) - t3.Sub(t2)
	if rtt < 0 {
		rtt = 0
	}
	if offsetAbs(offset) > 24*time.Hour {
		return Result{}, fmt.Errorf("ntp: %s: implausible offset %s (clock garbage)", target, offset)
	}

	return Result{
		Stratum:  stratum,
		OffsetMS: offset.Milliseconds(),
		RTTMS:    rtt.Milliseconds(),
		At:       t4.UTC(),
	}, nil
}

// splitHostPort splits addr into host and port, defaulting the port to 123.
// Bare IPv6 literals (no port) are handled by net.JoinHostPort at the call
// site.
func splitHostPort(addr string) (string, string) {
	addr = strings.TrimSpace(addr)
	if h, p, err := net.SplitHostPort(addr); err == nil {
		if p == "" {
			p = defaultPort
		}
		return h, p
	}
	return addr, defaultPort
}

// setNTPTime writes t into dst (8 bytes) as NTP seconds-since-1900 plus a
// 32-bit fraction.
func setNTPTime(dst []byte, t time.Time) {
	sec := t.Unix() + epochDelta
	if sec < 0 {
		sec = 0
	}
	frac := t.Nanosecond()
	// nanos → 32-bit fraction of a second, rounded.
	f := uint32((uint64(frac)*(1<<32) + 5e8) / 1e9)
	binary.BigEndian.PutUint32(dst[0:4], uint32(sec))
	binary.BigEndian.PutUint32(dst[4:8], f)
}

// ntpTime reads an NTP 64-bit timestamp into a time.Time (era-0
// interpretation: 1900–2036). ok is false only for the zero timestamp,
// which servers use for "never". Era-2 rollover garbage parses to a
// plausible-looking 1900–2036 time here; Query's offset sanity bound is
// what actually rejects those responses.
func ntpTime(src []byte) (time.Time, bool) {
	sec := int64(binary.BigEndian.Uint32(src[0:4]))
	frac := binary.BigEndian.Uint32(src[4:8])
	if sec == 0 && frac == 0 {
		return time.Time{}, false
	}
	nanos := int64(uint64(frac) * 1e9 / (1 << 32))
	return time.Unix(sec-epochDelta, nanos).UTC(), true
}

func offsetAbs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
