package dhcp

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
)

// probe_packet.go holds the pure RFC 2131 DHCPDISCOVER builder, DHCPOFFER
// parser, and RFC 791/768 IPv4+UDP packet framing used by the Linux AF_PACKET
// conflict probe (probe_linux.go). Keeping the packet codecs OS-independent
// lets unit tests verify every header byte and checksum on both macOS and
// Linux.

const (
	dhcpMagicCookie = 0x63825363
	// minDHCPPacketLen is the RFC 1542 §2.1 minimum BOOTP/DHCP payload length
	// (236-byte header + 64-byte vendor/options area). Many hardware routers
	// drop packets shorter than 300 bytes.
	minDHCPPacketLen = 300
)

// buildDHCPDiscover renders a minimal 300-byte RFC 2131/1542 DHCPDISCOVER:
// op=1 (BOOTREQUEST), htype=1 (Ethernet), hlen=6, BROADCAST flag (0x8000 so
// servers broadcast DHCPOFFER back even on an unconfigured NIC), random xid,
// chaddr set to hwAddr (or a random locally-administered MAC when empty),
// magic cookie at bytes 236–239, option 53=1 (DISCOVER) at 240–242, and end
// marker (255) at 243, zero-padded to 300 bytes.
func buildDHCPDiscover(hwAddr net.HardwareAddr) []byte {
	pkt := make([]byte, minDHCPPacketLen)
	pkt[0] = 1     // BOOTREQUEST
	pkt[1] = 1     // htype: ethernet
	pkt[2] = 6     // hlen
	pkt[10] = 0x80 // flags: BROADCAST (0x8000 big-endian)
	var xid [4]byte
	_, _ = rand.Read(xid[:])
	copy(pkt[4:8], xid[:])

	if len(hwAddr) >= 6 {
		copy(pkt[28:34], hwAddr[:6])
	} else {
		var mac [6]byte
		_, _ = rand.Read(mac[:])
		mac[0] = (mac[0] | 0x02) & 0xfe // locally-administered unicast
		copy(pkt[28:34], mac[:])
	}

	binary.BigEndian.PutUint32(pkt[236:240], dhcpMagicCookie)
	pkt[240] = 53 // option: DHCP Message Type
	pkt[241] = 1
	pkt[242] = 1   // DISCOVER
	pkt[243] = 255 // end
	return pkt
}

// wrapIPv4UDP wraps a UDP payload in a complete 20-byte IPv4 header + 8-byte
// UDP header with valid RFC 791 (IPv4) and RFC 768 (UDP) checksums. Used by
// the AF_PACKET SOCK_DGRAM probe so Linux sends a genuine 0.0.0.0:68 ->
// 255.255.255.255:67 DHCPDISCOVER even when the cluster NIC has no IPv4
// address assigned yet.
func wrapIPv4UDP(srcIP, dstIP [4]byte, srcPort, dstPort uint16, payload []byte) []byte {
	udpLen := 8 + len(payload)
	totalLen := 20 + udpLen
	pkt := make([]byte, totalLen)

	// IPv4 header (20 bytes, IHL=5).
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64 // TTL
	pkt[9] = 17 // UDP
	copy(pkt[12:16], srcIP[:])
	copy(pkt[16:20], dstIP[:])
	binary.BigEndian.PutUint16(pkt[10:12], internetChecksum(pkt[:20]))

	// UDP header (8 bytes) + payload.
	udp := pkt[20:]
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(udpLen))
	copy(udp[8:], payload)
	binary.BigEndian.PutUint16(udp[6:8], udpChecksum(srcIP, dstIP, udp))
	return pkt
}

// extractDHCPFromIPv4UDP inspects a raw IPv4 packet received on an AF_PACKET
// SOCK_DGRAM socket and returns its UDP payload when the packet is a valid
// IPv4 UDP datagram from port 67 (DHCP server) to port 68 (DHCP client).
func extractDHCPFromIPv4UDP(ipPkt []byte) ([]byte, bool) {
	if len(ipPkt) < 28 {
		return nil, false
	}
	if ipPkt[0]>>4 != 4 {
		return nil, false
	}
	ihl := int(ipPkt[0]&0x0f) * 4
	if ihl < 20 || len(ipPkt) < ihl+8 {
		return nil, false
	}
	if ipPkt[9] != 17 { // UDP only
		return nil, false
	}
	totalLen := int(binary.BigEndian.Uint16(ipPkt[2:4]))
	if totalLen < ihl+8 || totalLen > len(ipPkt) {
		return nil, false
	}
	udp := ipPkt[ihl:totalLen]
	srcPort := binary.BigEndian.Uint16(udp[0:2])
	dstPort := binary.BigEndian.Uint16(udp[2:4])
	if srcPort != 67 || dstPort != 68 {
		return nil, false
	}
	udpLen := int(binary.BigEndian.Uint16(udp[4:6]))
	if udpLen < 8 || udpLen > len(udp) {
		return nil, false
	}
	return udp[8:udpLen], true
}

func internetChecksum(data []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(data); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(data[i : i+2]))
	}
	if len(data)%2 == 1 {
		sum += uint32(data[len(data)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

func udpChecksum(srcIP, dstIP [4]byte, udpSegment []byte) uint16 {
	var sum uint32
	sum += uint32(binary.BigEndian.Uint16(srcIP[0:2]))
	sum += uint32(binary.BigEndian.Uint16(srcIP[2:4]))
	sum += uint32(binary.BigEndian.Uint16(dstIP[0:2]))
	sum += uint32(binary.BigEndian.Uint16(dstIP[2:4]))
	sum += 17 // UDP protocol
	sum += uint32(len(udpSegment))

	for i := 0; i+1 < len(udpSegment); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(udpSegment[i : i+2]))
	}
	if len(udpSegment)%2 == 1 {
		sum += uint32(udpSegment[len(udpSegment)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	csum := ^uint16(sum)
	if csum == 0 {
		// RFC 768: a computed zero checksum is transmitted as all ones (0xffff).
		return 0xffff
	}
	return csum
}

// parseDHCPOffer reports whether buf is a DHCPOFFER (op=2, option 53 = 2)
// and extracts the answering server's IP (option 54, falling back to the
// BOOTP siaddr) plus the chaddr MAC echo when present.
func parseDHCPOffer(buf []byte) (*ConflictServer, bool) {
	if len(buf) < 241 || buf[0] != 2 { // not a BOOTREPLY (or truncated)
		return nil, false
	}
	if binary.BigEndian.Uint32(buf[236:240]) != dhcpMagicCookie {
		return nil, false
	}
	// siaddr (BOOTP header bytes 20–23) is the fallback server address.
	srvIP := net.IP(make([]byte, 4))
	copy(srvIP, buf[20:24])

	// Walk the options (starting at byte 240, immediately after the magic cookie)
	// looking for the message type and server identifier.
	msgType := 0
	for off := 240; off < len(buf); {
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
