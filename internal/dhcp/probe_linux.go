//go:build linux

package dhcp

// probe_linux.go implements the guardrail-4 pre-flight rogue-DHCP check using
// an AF_PACKET SOCK_DGRAM socket bound strictly to FF_DHCP_INTERFACE.
//
// Why AF_PACKET instead of AF_INET UDP: Linux's IPv4 input path
// (ip_route_input_slow) silently drops incoming 255.255.255.255 broadcasts on
// any interface with no IPv4 address assigned yet (in_dev->ifa_list == NULL)
// before they ever reach an AF_INET UDP socket — and on TX, AF_INET picks an
// IP from another NIC (e.g. wan0) instead of 0.0.0.0. Because Head-Node Mode
// runs Guardrail 4 BEFORE assigning FF_DHCP_CIDR, AF_PACKET is the only way
// to reliably detect a rogue DHCP server on an unconfigured cluster NIC.
//
// Uses only stdlib net + syscall (zero new dependencies); requires CAP_NET_RAW.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
)

// probeTimeout is the guardrail-4 window (docs/DHCP_GATEWAY.md §1.4).
// 5 seconds clears dnsmasq's default 3-second ICMP ping-before-offer check
// (PING_WAIT=3) and UniFi/ISC DHCP "Ping Conflict Detection" with headroom,
// while still exiting immediately the millisecond a DHCPOFFER arrives.
const probeTimeout = 5 * time.Second

// socketProbe is the production ConflictProber.
type socketProbe struct{}

// Compile-time contract check.
var _ ConflictProber = socketProbe{}

// htons converts a host-order uint16 (like ETH_P_IP = 0x0800) to network byte
// order for AF_PACKET socket/sockaddr arguments.
func htons(v uint16) uint16 {
	return (v<<8)&0xff00 | v>>8
}

// ProbeConflict implements ConflictProber: open an AF_PACKET SOCK_DGRAM socket
// bound strictly to iface, broadcast a 0.0.0.0:68 -> 255.255.255.255:67
// DHCPDISCOVER, and listen up to probeTimeout for any DHCPOFFER on the wire.
// (nil, nil) means the wire is quiet.
func (socketProbe) ProbeConflict(ctx context.Context, iface string) (*ConflictServer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("looking up interface %s: %w", iface, err)
	}

	proto := htons(syscall.ETH_P_IP)
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM, int(proto))
	if err != nil {
		return nil, fmt.Errorf("AF_PACKET socket on %s: %w (need CAP_NET_RAW)", iface, err)
	}
	defer syscall.Close(fd)

	bindAddr := &syscall.SockaddrLinklayer{
		Protocol: proto,
		Ifindex:  ifi.Index,
	}
	if err := syscall.Bind(fd, bindAddr); err != nil {
		return nil, fmt.Errorf("binding AF_PACKET to %s: %w", iface, err)
	}

	// Send one RFC 2131/1542 DHCPDISCOVER from 0.0.0.0:68 -> 255.255.255.255:67
	// to Ethernet broadcast ff:ff:ff:ff:ff:ff on iface.
	discover := buildDHCPDiscover(ifi.HardwareAddr)
	ipPkt := wrapIPv4UDP([4]byte{0, 0, 0, 0}, [4]byte{255, 255, 255, 255}, 68, 67, discover)
	dst := &syscall.SockaddrLinklayer{
		Protocol: proto,
		Ifindex:  ifi.Index,
		Halen:    6,
		Addr:     [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}
	if err := syscall.Sendto(fd, ipPkt, 0, dst); err != nil {
		return nil, fmt.Errorf("sending DHCPDISCOVER on %s: %w", iface, err)
	}

	// Poll in 200ms slices until probeTimeout expires or ctx is cancelled.
	tv := syscall.Timeval{Usec: 200_000}
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		return nil, fmt.Errorf("setting SO_RCVTIMEO: %w", err)
	}

	deadline := time.Now().Add(probeTimeout)
	buf := make([]byte, 2048)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, from, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, fmt.Errorf("reading AF_PACKET on %s: %w", iface, err)
		}
		if sll, ok := from.(*syscall.SockaddrLinklayer); ok && sll.Pkttype == syscall.PACKET_OUTGOING {
			continue
		}
		udpPayload, ok := extractDHCPFromIPv4UDP(buf[:n])
		if !ok {
			continue
		}
		if srv, ok := parseDHCPOffer(udpPayload); ok {
			return srv, nil
		}
	}
	return nil, nil // quiet wire → no conflict
}

// defaultProber returns the production AF_PACKET probe (Linux).
func defaultProber() ConflictProber { return socketProbe{} }
