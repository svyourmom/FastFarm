package core

import (
	"errors"
	"fmt"
)

// MVP node lifecycle (docs/DESIGN_SPEC.md §3, docs/WORK_PLAN.md §4 Track 1A):
//
//	discovering → booting → online ⇄ offline
//
// plus an operator-set disabled state that is valid from any MVP state;
// disabled nodes leave the normal flow and only an operator re-enable
// (→ discovering) can move them back into it.
//
// StatusWarning is v2-reserved: every transition involving it is rejected by
// this file (see NodeStatus.ValidMVP in types.go).
//
// All functions here are pure: no I/O, no store access. Callers (API/lifecycle
// track, sweeper, boot handlers) apply transitions through Store.UpdateNode /
// MarkHeartbeat / MarkOfflineBefore and use these rules to validate them.
//
// Design notes:
//   - Same-state transitions are not transitions (CanTransition returns
//     false); callers should treat a requested no-op as a no-op success
//     (e.g. re-arming last_seen_at on an already-online node).
//   - online → booting is legal (fast re-boot, Wave 3.5 boot-chain): a node
//     that PXE-boots again while still online is interrupted directly
//     instead of waiting for the 90s sweeper to mark it offline first; the
//     sweeper-driven path (online → offline → booting) stays legal too.
//     Boot handlers gate every move through CanTransition, so flipping this
//     edge is what enables direct interruption.
//   - discovering → offline is invalid: the sweeper only marks online/booting
//     nodes (Store.MarkOfflineBefore), and a node that never checks in simply
//     stays discovering.

// Sentinel errors returned (wrapped) by ValidateTransition.
var (
	// ErrUnknownStatus indicates a status string that is not a recognized
	// NodeStatus (neither MVP nor v2-reserved).
	ErrUnknownStatus = errors.New("core: unknown node status")

	// ErrWarningReserved indicates the v2-reserved "warning" status was
	// offered to MVP lifecycle logic; MVP code must never produce it.
	ErrWarningReserved = errors.New(`core: node status "warning" is reserved for v2 diagnostics boots`)

	// ErrInvalidTransition indicates a from → to move that the MVP lifecycle
	// does not allow.
	ErrInvalidTransition = errors.New("core: invalid node status transition")
)

// mvpStatusOrder is the canonical deterministic ordering of MVP states used
// by NextStatuses.
var mvpStatusOrder = []NodeStatus{
	StatusDiscovering,
	StatusBooting,
	StatusOnline,
	StatusOffline,
	StatusDisabled,
}

// CanTransition reports whether a node may move from one status to another
// under the MVP lifecycle rules.
//
// It returns false for any transition involving a non-MVP status: unknown
// strings and the v2-reserved StatusWarning are always rejected.
func CanTransition(from, to NodeStatus) bool {
	if !from.ValidMVP() || !to.ValidMVP() {
		return false
	}
	if from == to {
		return false // no-op, not a transition
	}
	// Operator-set disabled is valid from any other MVP state.
	if to == StatusDisabled {
		return true
	}
	// Disabled nodes leave the normal flow: only an operator re-enable
	// (→ discovering) moves them back into it.
	if from == StatusDisabled {
		return to == StatusDiscovering
	}
	switch from {
	case StatusDiscovering:
		// Unknown MAC PXE-boots into the Discovery OS; after checkin and
		// image assignment the node moves to booting.
		return to == StatusBooting
	case StatusBooting:
		// Ready callback/heartbeat → online; heartbeat silence (>90s, the
		// sweeper) → offline.
		return to == StatusOnline || to == StatusOffline
	case StatusOnline:
		// Heartbeat silence → offline (the ⇄ half of online ⇄ offline);
		// a fast re-boot (PXE again while still online) moves straight to
		// booting — the boot handlers interrupt the node directly instead
		// of waiting for the sweeper.
		return to == StatusOffline || to == StatusBooting
	case StatusOffline:
		// Heartbeat resumes → online; node PXE-boots again → booting.
		return to == StatusOnline || to == StatusBooting
	}
	return false
}

// ValidateTransition is the error-returning twin of CanTransition, intended
// for API handlers that must report why a status change was rejected. It
// wraps one of ErrUnknownStatus, ErrWarningReserved, or ErrInvalidTransition
// (inspect with errors.Is).
func ValidateTransition(from, to NodeStatus) error {
	if !from.Valid() && !to.Valid() {
		return fmt.Errorf("%w: %q and %q", ErrUnknownStatus, string(from), string(to))
	}
	if !from.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownStatus, string(from))
	}
	if !to.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownStatus, string(to))
	}
	if from == StatusWarning || to == StatusWarning {
		return fmt.Errorf("%w: %s → %s", ErrWarningReserved, from, to)
	}
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %s → %s", ErrInvalidTransition, from, to)
	}
	return nil
}

// NextStatuses returns the deterministic, canonically ordered list of MVP
// statuses the node may transition to from the given status. It returns an
// empty slice for non-MVP or unknown statuses (including StatusWarning).
func NextStatuses(from NodeStatus) []NodeStatus {
	out := make([]NodeStatus, 0, len(mvpStatusOrder))
	for _, s := range mvpStatusOrder {
		if CanTransition(from, s) {
			out = append(out, s)
		}
	}
	return out
}
