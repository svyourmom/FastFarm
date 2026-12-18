package dhcp

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
)

// probe_packet.go holds the pure RFC 2131 DHCPDISCOVER builder and DHCPOFFER
// parser used by the Linux conflict probe (probe_linux.go). Keeping the packet
// codecs OS-independent lets unit tests run on both macOS and Linux.

const dhcpMagicCookie = 0x63825363

// buildDHCPDiscover renders a minimal RFC 2131 BOOTP/DHCP DISCOVER:
// op=1 (BOOTREQUEST), htype=1 (Ethernet), hlen=6, BROADCAST flag (0x8000 so
// servers broadcast DHCPOFFER back even on an unconfigured NIC), random xid,
// random locally-administered chaddr, magic cookie at bytes 236–239, option
// 53=1 (DISCOVER) at 240–242, and end marker (255) at 243.
func buildDHCPDiscover() []byte {
	pkt := make([]byte, 244)
	pkt[0] = 1     // BOOTREQUEST
	pkt[1] = 1     // htype: ethernet
	pkt[2] = 6     // hlen
	pkt[10] = 0x80 // flags: BROADCAST (0x8000 big-endian)
	var xid [4]byte
	_, _ = rand.Read(xid[:])
	copy(pkt[4:8], xid[:])
	// chaddr: random MAC with the locally-administered bit set so the probe
	// never impersonates a real vendor MAC.
	var mac [6]byte
	_, _ = rand.Read(mac[:])
	mac[0] = (mac[0] | 0x02) & 0xfe
	copy(pkt[28:34], mac[:])

	binary.BigEndian.PutUint32(pkt[236:240], dhcpMagicCookie)
	pkt[240] = 53 // option: DHCP Message Type
	pkt[241] = 1
	pkt[242] = 1   // DISCOVER
	pkt[243] = 255 // end
	return pkt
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
