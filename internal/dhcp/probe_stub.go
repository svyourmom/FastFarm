//go:build !linux

package dhcp

// probe_stub.go fails closed on non-Linux hosts: the guardrail-4 probe needs
// SO_BINDTODEVICE (Linux-only), so Head-Node Mode refuses to start there
// unless the operator explicitly opts out with FF_DHCP_SKIP_CONFLICT_CHECK.
// This keeps `go build`/`go test` green on macOS/Windows dev machines while
// never silently skipping the safety check.

import (
	"context"
	"errors"
)

// failClosedProber is the non-Linux ConflictProber stub.
type failClosedProber struct{}

// Compile-time contract check.
var _ ConflictProber = failClosedProber{}

// ErrNoProbe renders the fail-closed message (exported shape: the text is
// user-facing startup output).
var ErrNoProbe = errors.New("conflict probe requires Linux (SO_BINDTODEVICE); set FF_DHCP_SKIP_CONFLICT_CHECK=true to bypass")

// ProbeConflict implements ConflictProber, always failing closed.
func (failClosedProber) ProbeConflict(ctx context.Context, iface string) (*ConflictServer, error) {
	return nil, ErrNoProbe
}

// defaultProber returns the fail-closed stub on non-Linux platforms.
func defaultProber() ConflictProber { return failClosedProber{} }
