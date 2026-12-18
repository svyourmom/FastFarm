package dhcp

import (
	"encoding/binary"
	"net"
	"testing"
)

func TestBuildDHCPDiscover(t *testing.T) {
	pkt := buildDHCPDiscover()
	if len(pkt) != 244 {
		t.Fatalf("len = %d, want 244", len(pkt))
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
