package dhcp

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
)

func TestBuildDHCPDiscover(t *testing.T) {
	pkt := buildDHCPDiscover(nil)
	if len(pkt) != minDHCPPacketLen {
		t.Fatalf("len = %d, want %d", len(pkt), minDHCPPacketLen)
	}
	if pkt[0] != 1 || pkt[1] != 1 || pkt[2] != 6 {
		t.Fatalf("BOOTP header op/htype/hlen = %d/%d/%d, want 1/1/6", pkt[0], pkt[1], pkt[2])
	}
	if binary.BigEndian.Uint16(pkt[10:12]) != 0x8000 {
		t.Fatalf("flags = 0x%04x, want 0x8000 (BROADCAST)", binary.BigEndian.Uint16(pkt[10:12]))
	}
	if pkt[28]&0x02 == 0 || pkt[28]&0x01 != 0 {
		t.Fatalf("chaddr[0] = 0x%02x, want locally-administered unicast", pkt[28])
	}
	if got := binary.BigEndian.Uint32(pkt[236:240]); got != dhcpMagicCookie {
		t.Fatalf("magic cookie at 236..240 = 0x%08x, want 0x%08x", got, dhcpMagicCookie)
	}
	if pkt[240] != 53 || pkt[241] != 1 || pkt[242] != 1 || pkt[243] != 255 {
		t.Fatalf("options = %v, want [53 1 1 255]", pkt[240:244])
	}

	// Explicit NIC hardware address is embedded in chaddr so even routers
	// that ignore the BROADCAST flag unicast offers back to the probing NIC.
	hw := net.HardwareAddr{0x52, 0x54, 0x00, 0x11, 0x22, 0x33}
	pktHW := buildDHCPDiscover(hw)
	if !bytes.Equal(pktHW[28:34], hw) {
		t.Fatalf("chaddr = %x, want %x", pktHW[28:34], hw)
	}
}

func TestWrapAndExtractIPv4UDP(t *testing.T) {
	payload := buildDHCPDiscover(net.HardwareAddr{0x02, 0x11, 0x22, 0x33, 0x44, 0x55})
	// Server-to-client reply (67 -> 68) must round-trip cleanly.
	ipPkt := wrapIPv4UDP([4]byte{10, 77, 0, 254}, [4]byte{255, 255, 255, 255}, 67, 68, payload)
	if got := internetChecksum(ipPkt[:20]); got != 0 {
		t.Fatalf("IPv4 header checksum verification failed: got 0x%04x, want 0", got)
	}
	extracted, ok := extractDHCPFromIPv4UDP(ipPkt)
	if !ok {
		t.Fatal("extractDHCPFromIPv4UDP rejected valid 67->68 UDP packet")
	}
	if !bytes.Equal(extracted, payload) {
		t.Fatal("extracted UDP payload does not match original")
	}

	// Client-to-server packet (68 -> 67) must be ignored by extractDHCPFromIPv4UDP.
	clientPkt := wrapIPv4UDP([4]byte{0, 0, 0, 0}, [4]byte{255, 255, 255, 255}, 68, 67, payload)
	if got := internetChecksum(clientPkt[:20]); got != 0 {
		t.Fatalf("client IPv4 header checksum failed: got 0x%04x, want 0", got)
	}
	if _, ok := extractDHCPFromIPv4UDP(clientPkt); ok {
		t.Fatal("expected 68->67 client packet to be ignored by extractDHCPFromIPv4UDP")
	}

	// Non-UDP IPv4 packet (e.g. TCP proto=6) and truncated slices are ignored.
	tcpPkt := append([]byte(nil), ipPkt...)
	tcpPkt[9] = 6
	if _, ok := extractDHCPFromIPv4UDP(tcpPkt); ok {
		t.Fatal("expected non-UDP packet to be ignored")
	}
	if _, ok := extractDHCPFromIPv4UDP(ipPkt[:10]); ok {
		t.Fatal("expected truncated packet to be ignored")
	}
}

func TestParseDHCPOffer(t *testing.T) {
	makeReply := func(siaddr string, chaddr []byte, opts ...byte) []byte {
		buf := make([]byte, 240+len(opts))
		buf[0] = 2 // BOOTREPLY
		if ip := net.ParseIP(siaddr).To4(); ip != nil {
			copy(buf[20:24], ip)
		}
		copy(buf[28:34], chaddr)
		binary.BigEndian.PutUint32(buf[236:240], dhcpMagicCookie)
		copy(buf[240:], opts)
		return buf
	}

	// Standard DHCPOFFER with Option 53 right at byte 240 + Option 54 Server ID.
	offer := makeReply("192.168.1.99", []byte{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xee},
		53, 1, 2, // DHCPOFFER
		54, 4, 192, 168, 1, 1, // Server Identifier overrides siaddr
		255,
	)
	srv, ok := parseDHCPOffer(offer)
	if !ok {
		t.Fatal("expected valid DHCPOFFER to parse")
	}
	if srv.IP != "192.168.1.1" || srv.MAC != "02:aa:bb:cc:dd:ee" {
		t.Fatalf("got %+v, want IP=192.168.1.1 MAC=02:aa:bb:cc:dd:ee", srv)
	}

	// DHCPOFFER without Option 54 falls back to siaddr.
	fallback := makeReply("10.0.0.1", nil, 53, 1, 2, 255)
	srv, ok = parseDHCPOffer(fallback)
	if !ok || srv.IP != "10.0.0.1" {
		t.Fatalf("siaddr fallback: ok=%v srv=%+v, want ok=true IP=10.0.0.1", ok, srv)
	}

	// DHCPACK (type 5) is ignored, not treated as DHCPOFFER.
	ack := makeReply("192.168.1.1", nil, 53, 1, 5, 255)
	if _, ok := parseDHCPOffer(ack); ok {
		t.Fatal("DHCPACK must not be reported as DHCPOFFER")
	}

	// Truncated packet is rejected cleanly.
	if _, ok := parseDHCPOffer(make([]byte, 100)); ok {
		t.Fatal("truncated packet must be rejected")
	}
}
