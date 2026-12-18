//go:build linux

package dhcp

// probe_linux.go implements the guardrail-4 pre-flight rogue-DHCP check: one
// DHCPDISCOVER sent strictly out FF_DHCP_INTERFACE (SO_BINDTODEVICE) from
// local port 68, with a 2-second deadline waiting for any DHCPOFFER on the
// wire. Uses only stdlib net + syscall (zero new module dependencies);
// requires CAP_NET_RAW (the runtime container grants NET_RAW).

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"time"
	"unsafe"
)

// probeTimeout is the guardrail-4 window: "FastFarm transmits a 2-second
// DHCPDISCOVER probe" (docs/DHCP_GATEWAY.md §1.4).
const probeTimeout = 2 * time.Second

// socketProbe is the production ConflictProber.
type socketProbe struct{}

// Compile-time contract check.
var _ ConflictProber = socketProbe{}

// ProbeConflict implements ConflictProber: bind :68, pin to iface with
// SO_BINDTODEVICE, broadcast a DHCPDISCOVER, and parse any DHCPOFFER received
// before the deadline. (nil, nil) means the wire is quiet.
func (socketProbe) ProbeConflict(ctx context.Context, iface string) (*ConflictServer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 68})
	if err != nil {
		// Another local process already holds UDP/68 — that is itself a
		// conflict FastFarm must not race.
		return nil, fmt.Errorf("cannot bind UDP/68 on the host: %w", err)
	}
	defer conn.Close()

	if err := bindToDevice(conn, iface); err != nil {
		return nil, err
	}
	if err := conn.SetReadDeadline(time.Now().Add(probeTimeout)); err != nil {
		return nil, err
	}

	// Broadcast the DISCOVER. Source 0.0.0.0 is legal DHCP (a PXE ROM boots
	// with no address yet); SO_BINDTODEVICE forces the egress NIC.
	discover := buildDHCPDiscover()
	bcast := &net.UDPAddr{IP: net.IPv4bcast, Port: 67}
	if _, err := conn.WriteTo(discover, bcast); err != nil {
		return nil, fmt.Errorf("sending DHCPDISCOVER: %w", err)
	}

	buf := make([]byte, 1500)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil, nil // quiet wire → no conflict
			}
			return nil, err
		}
		if srv, ok := parseDHCPOffer(buf[:n]); ok {
			return srv, nil
		}
		// Any other packet (stray broadcast, NAK, etc.) — keep waiting
		// until the deadline.
	}
}

// defaultProber returns the production SO_BINDTODEVICE probe (Linux).
func defaultProber() ConflictProber { return socketProbe{} }

// bindToDevice pins an open socket to iface via SO_BINDTODEVICE (requires
// CAP_NET_RAW). The option value must be NUL-terminated.
func bindToDevice(conn *net.UDPConn, iface string) error {
	name := append([]byte(iface), 0)
	var errno error
	sc, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	if err := sc.Control(func(fd uintptr) {
		_, _, sysErr := syscall.Syscall6(syscall.SYS_SETSOCKOPT,
			fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE,
			uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)), 0)
		if sysErr != 0 {
			errno = fmt.Errorf("SO_BINDTODEVICE %s: %w (need CAP_NET_RAW)", iface, sysErr)
			return
		}
		if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1); err != nil {
			errno = fmt.Errorf("SO_BROADCAST: %w", err)
		}
	}); err != nil {
		return err
	}
	return errno
}
