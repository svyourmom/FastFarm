package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func i64(v int64) *int64 { return &v }
func bl(v bool) *bool    { return &v }

func TestMarkClockState(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mustUpsert(t, s, "aa:bb:cc:dd:ee:01")

	// A freshly discovered node reports no clock telemetry (NULL columns).
	n, err := s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.ClockOffsetMS != nil || n.ClockTZ != "" || n.RTCUtc != nil {
		t.Errorf("fresh node clock state = %v/%q/%v, want nil/\"\"/nil",
			n.ClockOffsetMS, n.ClockTZ, n.RTCUtc)
	}

	// Telemetry round-trips (MAC matching is case-insensitive via normalizeMAC).
	if err := s.MarkClockState(ctx, "AA:BB:CC:DD:EE:01", i64(1234), "Europe/Berlin", bl(true)); err != nil {
		t.Fatalf("MarkClockState: %v", err)
	}
	n, err = s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.ClockOffsetMS == nil || *n.ClockOffsetMS != 1234 {
		t.Errorf("ClockOffsetMS = %v, want 1234", n.ClockOffsetMS)
	}
	if n.ClockTZ != "Europe/Berlin" {
		t.Errorf("ClockTZ = %q, want Europe/Berlin", n.ClockTZ)
	}
	if n.RTCUtc == nil || !*n.RTCUtc {
		t.Errorf("RTCUtc = %v, want true", n.RTCUtc)
	}

	// Negative offsets and a false RTC round-trip too.
	if err := s.MarkClockState(ctx, "aa:bb:cc:dd:ee:01", i64(-250), "", bl(false)); err != nil {
		t.Fatalf("MarkClockState(negative): %v", err)
	}
	n, err = s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.ClockOffsetMS == nil || *n.ClockOffsetMS != -250 {
		t.Errorf("ClockOffsetMS = %v, want -250", n.ClockOffsetMS)
	}
	if n.RTCUtc == nil || *n.RTCUtc {
		t.Errorf("RTCUtc = %v, want false", n.RTCUtc)
	}

	// Clearing writes NULL/empty — "unknown" never masquerades as "in sync".
	if err := s.MarkClockState(ctx, "aa:bb:cc:dd:ee:01", nil, "", nil); err != nil {
		t.Fatalf("MarkClockState(clear): %v", err)
	}
	n, err = s.GetNodeByMAC(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	if n.ClockOffsetMS != nil || n.ClockTZ != "" || n.RTCUtc != nil {
		t.Errorf("clock state after clear = %v/%q/%v, want nil/\"\"/nil",
			n.ClockOffsetMS, n.ClockTZ, n.RTCUtc)
	}

	// Unknown MAC.
	if err := s.MarkClockState(ctx, "aa:bb:cc:dd:ee:99", i64(1), "UTC", bl(true)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("MarkClockState unknown: err = %v, want sql.ErrNoRows", err)
	}
}
