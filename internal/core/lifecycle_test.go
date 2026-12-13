package core

import (
	"errors"
	"strings"
	"testing"
)

// TestCanTransitionMatrix exercises every combination of the six declared
// statuses plus unknown strings, locking in the full MVP transition table:
//
//	discovering → booting → online ⇄ offline (+ booting → offline sweep)
//	online → booting (fast re-boot, Wave 3.5 boot-chain)
//	any MVP state → disabled (operator)
//	disabled → discovering (operator re-enable)
//	warning / unknown → always rejected (v2-reserved / invalid)
func TestCanTransitionMatrix(t *testing.T) {
	// want maps "from->to" to the expected result for MVP statuses.
	want := map[NodeStatus]map[NodeStatus]bool{
		StatusDiscovering: {
			StatusDiscovering: false, // no-op
			StatusBooting:     true,
			StatusOnline:      false,
			StatusOffline:     false, // sweeper never touches discovering nodes
			StatusDisabled:    true,  // operator override from any state
			StatusWarning:     false, // v2-reserved
		},
		StatusBooting: {
			StatusDiscovering: false,
			StatusBooting:     false,
			StatusOnline:      true, // ready callback / heartbeat
			StatusOffline:     true, // heartbeat silence (>90s sweeper)
			StatusDisabled:    true,
			StatusWarning:     false,
		},
		StatusOnline: {
			StatusDiscovering: false,
			StatusBooting:     true, // fast re-boot: PXE again while online
			StatusOnline:      false,
			StatusOffline:     true,
			StatusDisabled:    true,
			StatusWarning:     false,
		},
		StatusOffline: {
			StatusDiscovering: false,
			StatusBooting:     true, // known node PXE-boots again
			StatusOnline:      true, // heartbeat resumes (⇄)
			StatusOffline:     false,
			StatusDisabled:    true,
			StatusWarning:     false,
		},
		StatusDisabled: {
			StatusDiscovering: true, // operator re-enable re-enters the flow
			StatusBooting:     false,
			StatusOnline:      false,
			StatusOffline:     false,
			StatusDisabled:    false, // no-op
			StatusWarning:     false,
		},
		StatusWarning: {
			// v2-reserved: MVP lifecycle rejects every transition in/out.
			StatusDiscovering: false,
			StatusBooting:     false,
			StatusOnline:      false,
			StatusOffline:     false,
			StatusDisabled:    false,
			StatusWarning:     false,
		},
	}

	states := []NodeStatus{
		StatusDiscovering, StatusBooting, StatusOnline,
		StatusOffline, StatusDisabled, StatusWarning,
	}
	for _, from := range states {
		for _, to := range states {
			t.Run(string(from)+"->"+string(to), func(t *testing.T) {
				got := CanTransition(from, to)
				if got != want[from][to] {
					t.Fatalf("CanTransition(%q, %q) = %v, want %v", from, to, got, want[from][to])
				}
			})
		}
	}

	// Unknown / empty statuses are rejected on both sides.
	unknown := NodeStatus("rebooting")
	for _, to := range states {
		if CanTransition(unknown, to) {
			t.Fatalf("CanTransition(%q, %q) = true, want false for unknown from", unknown, to)
		}
		if CanTransition(to, unknown) {
			t.Fatalf("CanTransition(%q, %q) = true, want false for unknown to", to, unknown)
		}
	}
	if CanTransition("", "") {
		t.Fatal(`CanTransition("", "") = true, want false`)
	}
}

func TestValidateTransition(t *testing.T) {
	tests := []struct {
		name     string
		from     NodeStatus
		to       NodeStatus
		wantErr  error // nil = expect success; else errors.Is target
		contains string
	}{
		{name: "valid discovering to booting", from: StatusDiscovering, to: StatusBooting},
		{name: "valid booting to online", from: StatusBooting, to: StatusOnline},
		{name: "valid booting to offline", from: StatusBooting, to: StatusOffline},
		{name: "valid online to offline", from: StatusOnline, to: StatusOffline},
		{name: "valid online to booting (fast re-boot)", from: StatusOnline, to: StatusBooting},
		{name: "valid offline to online", from: StatusOffline, to: StatusOnline},
		{name: "valid offline to booting", from: StatusOffline, to: StatusBooting},
		{name: "valid any to disabled", from: StatusOnline, to: StatusDisabled},
		{name: "valid disabled re-enable", from: StatusDisabled, to: StatusDiscovering},

		{name: "invalid discovering to offline", from: StatusDiscovering, to: StatusOffline, wantErr: ErrInvalidTransition},
		{name: "invalid disabled to online", from: StatusDisabled, to: StatusOnline, wantErr: ErrInvalidTransition},
		{name: "no-op same state", from: StatusOnline, to: StatusOnline, wantErr: ErrInvalidTransition},

		{name: "warning target rejected", from: StatusBooting, to: StatusWarning, wantErr: ErrWarningReserved, contains: "warning"},
		{name: "warning source rejected", from: StatusWarning, to: StatusOnline, wantErr: ErrWarningReserved},
		{name: "warning to warning rejected", from: StatusWarning, to: StatusWarning, wantErr: ErrWarningReserved},

		{name: "unknown from rejected", from: NodeStatus("rebooting"), to: StatusOnline, wantErr: ErrUnknownStatus},
		{name: "unknown to rejected", from: StatusOnline, to: NodeStatus("rebooting"), wantErr: ErrUnknownStatus},
		{name: "empty statuses rejected", from: "", to: "", wantErr: ErrUnknownStatus},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTransition(tt.from, tt.to)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateTransition(%q, %q) = %v, want nil", tt.from, tt.to, err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ValidateTransition(%q, %q) = %v, want errors.Is %v", tt.from, tt.to, err, tt.wantErr)
			}
			if tt.contains != "" && !strings.Contains(err.Error(), tt.contains) {
				t.Fatalf("error %q does not mention %q", err.Error(), tt.contains)
			}
		})
	}
}

func TestNextStatuses(t *testing.T) {
	tests := []struct {
		from NodeStatus
		want []NodeStatus
	}{
		{StatusDiscovering, []NodeStatus{StatusBooting, StatusDisabled}},
		{StatusBooting, []NodeStatus{StatusOnline, StatusOffline, StatusDisabled}},
		{StatusOnline, []NodeStatus{StatusBooting, StatusOffline, StatusDisabled}},
		{StatusOffline, []NodeStatus{StatusBooting, StatusOnline, StatusDisabled}},
		{StatusDisabled, []NodeStatus{StatusDiscovering}},
		{StatusWarning, []NodeStatus{}}, // v2-reserved: nothing exposed
		{NodeStatus("rebooting"), []NodeStatus{}},
	}
	for _, tt := range tests {
		t.Run(string(tt.from), func(t *testing.T) {
			got := NextStatuses(tt.from)
			if len(got) != len(tt.want) {
				t.Fatalf("NextStatuses(%q) = %v, want %v", tt.from, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("NextStatuses(%q) = %v, want %v", tt.from, got, tt.want)
				}
			}
		})
	}
}

// TestNodeStatusValidity covers the frozen types.go helpers the lifecycle
// code relies on (they live in the same package, so they count toward the
// package coverage gate).
func TestNodeStatusValidity(t *testing.T) {
	valid := []NodeStatus{
		StatusDiscovering, StatusBooting, StatusOnline,
		StatusOffline, StatusDisabled, StatusWarning,
	}
	for _, s := range valid {
		if !s.Valid() {
			t.Errorf("Valid(%q) = false, want true", s)
		}
	}
	for _, s := range valid {
		wantMVP := s != StatusWarning
		if got := s.ValidMVP(); got != wantMVP {
			t.Errorf("ValidMVP(%q) = %v, want %v", s, got, wantMVP)
		}
	}
	for _, s := range []NodeStatus{"", "rebooting", "Warning", "ONLINE"} {
		if s.Valid() {
			t.Errorf("Valid(%q) = true, want false", s)
		}
		if s.ValidMVP() {
			t.Errorf("ValidMVP(%q) = true, want false", s)
		}
	}
}
