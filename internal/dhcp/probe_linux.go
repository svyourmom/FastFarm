//go:build linux

package dhcp

// probe_linux.go implements the guardrail-4 pre-flight rogue-DHCP check: one
// DHCPDISCOVER sent strictly out FF_DHCP_INTERFACE (SO_BINDTODEVICE) from
// local port 68, with a 2-second deadline waiting for any DHCPOFFER on the
// wire. Uses only stdlib net + syscall (zero new module dependencies);
// requires CAP_NET_RAW (the runtime container grants NET_RAW).

import (
	"context"
	"crypto/rand"
	"encoding/binary"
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
		}
	}); err != nil {
		return err
	}
	return errno
}

// buildDHCPDiscover renders a minimal RFC 2131 BOOTP/DHCP DISCOVER:
// op=1, htype=1, hlen=6, random xid, random locally-administered chaddr,
// option 53=1 and the magic cookie + end marker.
func buildDHCPDiscover() []byte {
	pkt := make([]byte, 240) // BOOTP header; options follow the cookie
	pkt[0] = 1               // BOOTREQUEST
	pkt[1] = 1               // htype: ethernet
	pkt[2] = 6               // hlen
	var xid [4]byte
	_, _ = rand.Read(xid[:])
	copy(pkt[4:8], xid[:])
	// chaddr: random MAC with the locally-administered bit set so the probe
	// never impersonates a real vendor MAC.
	var mac [6]byte
	_, _ = rand.Read(mac[:])
	mac[0] = (mac[0] | 0x02) & 0xfe
	copy(pkt[28:34], mac[:])

	off := 240
	binary.BigEndian.PutUint32(pkt[off:off+4], 0x63825363) // magic cookie
	off += 4
	pkt[off] = 53 // option: DHCP Message Type
	pkt[off+1] = 1
	pkt[off+2] = 1 // DISCOVER
	off += 3
	pkt[off] = 255 // end
	return pkt[:off+1]
}

// parseDHCPOffer reports whether buf is a DHCPOFFER (op=2, option 53 = 2)
// and extracts the answering server's IP (option 54, falling back to the
// BOOTP siaddr) plus the chaddr MAC echo when present.
func parseDHCPOffer(buf []byte) (*ConflictServer, bool) {
	if len(buf) < 244 || buf[0] != 2 { // not a BOOTREPLY (or truncated)
		return nil, false
	}
	if binary.BigEndian.Uint32(buf[236:240]) != 0x63825363 {
		return nil, false
	}
	// siaddr (BOOTP header bytes 20–23) is the fallback server address.
	srvIP := net.IP(make([]byte, 4))
	copy(srvIP, buf[20:24])

	// Walk the options looking for the message type and server identifier.
	msgType := 0
	for off := 244; off < len(buf); {
		opt := buf[off]
		switch {
		case opt == 255: // end
			off = len(buf)
			continue
		case opt == 0: // pad
			off++
			continue
		case off+2 > len(buf):
			return nil, false
		}
		l := int(buf[off+1])
		if off+2+l > len(buf) {
			return nil, false
		}
		switch opt {
		case 53: // DHCP Message Type
			if l >= 1 {
				msgType = int(buf[off+2])
			}
		case 54: // Server Identifier
			if l >= 4 {
				srvIP = net.IP(append([]byte(nil), buf[off+2:off+6]...))
			}
		}
		off += 2 + l
	}
	if msgType != 2 { // only DHCPOFFER counts as a conflict
		return nil, false
	}

	// Echo the chaddr (header bytes 28–33) as the conflicting client's MAC
	// when non-zero — pure diagnostics for the startup log.
	var mac string
	for i := 28; i < 34; i++ {
		if buf[i] != 0 {
			mac = fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x",
				buf[28], buf[29], buf[30], buf[31], buf[32], buf[33])
			break
		}
	}
	return &ConflictServer{IP: srvIP.String(), MAC: mac}, true
}
