package ntp

import (
	"context"
	"net"
	"testing"
	"time"
)

// fakeServer listens on an ephemeral 127.0.0.1 UDP port and answers every
// request with a well-formed SNTP server reply whose receive/transmit
// timestamps are the test clock shifted by offset, so the offset/RTT math is
// verifiable within a few milliseconds.
func fakeServer(t *testing.T, offset time.Duration, stratum byte) string {
	t.Helper()
	addr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	pc, err := net.ListenUDP("udp", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		buf := make([]byte, 64)
		for {
			n, remote, err := pc.ReadFromUDP(buf)
			if err != nil {
				return // closed by the test cleanup
			}
			if n < 48 {
				continue
			}
			var resp [48]byte
			resp[0] = 0x24 // LI=0, VN=3, Mode=4 (server)
			resp[1] = stratum
			copy(resp[24:32], buf[24:32]) // echo the client's originate timestamp
			recv := time.Now().Add(offset)
			setNTPTime(resp[32:40], recv)                       // T2
			setNTPTime(resp[40:48], recv.Add(time.Millisecond)) // T3 (server sent 1ms after receiving)
			_, _ = pc.WriteToUDP(resp[:], remote)
		}
	}()
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().String()
}

func TestQueryOffsetAndRTT(t *testing.T) {
	// Server clock 250ms ahead of the client: expect a positive ~250ms
	// offset (the fake server's artificial 1ms T2→T3 gap adds ≤1ms).
	addr := fakeServer(t, 250*time.Millisecond, 2)
	res, err := Query(context.Background(), addr)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.Stratum != 2 {
		t.Errorf("stratum = %d, want 2", res.Stratum)
	}
	if res.OffsetMS < 245 || res.OffsetMS > 255 {
		t.Errorf("offset = %dms, want ~250ms", res.OffsetMS)
	}
	if res.RTTMS < 0 || res.RTTMS > 5000 {
		t.Errorf("rtt = %dms, want a small non-negative value", res.RTTMS)
	}
	if res.At.IsZero() {
		t.Error("At is zero")
	}
}

func TestQueryNegativeOffset(t *testing.T) {
	// Server clock 1.5s behind the client: negative offset.
	addr := fakeServer(t, -1500*time.Millisecond, 3)
	res, err := Query(context.Background(), addr)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.OffsetMS > -1495 || res.OffsetMS < -1505 {
		t.Errorf("offset = %dms, want ~-1500ms", res.OffsetMS)
	}
}

func TestQueryHostOnlyDefaultsTo123(t *testing.T) {
	// splitHostPort must keep the default port for bare hosts; the query
	// itself is exercised against the fake server via host:port below.
	host, port := splitHostPort("pool.ntp.org")
	if host != "pool.ntp.org" || port != "123" {
		t.Errorf("splitHostPort(pool.ntp.org) = %q, %q", host, port)
	}
	host, port = splitHostPort("10.0.0.1:2345")
	if host != "10.0.0.1" || port != "2345" {
		t.Errorf("splitHostPort(10.0.0.1:2345) = %q, %q", host, port)
	}
}

func TestQueryUnreachable(t *testing.T) {
	// Bind an ephemeral port, then close it: the address is free, so the
	// UDP dial itself succeeds but the write/read gets ICMP port-unreachable
	// (or at minimum never gets a reply) — either way Query must error out
	// quickly rather than hang.
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := pc.LocalAddr().String()
	_ = pc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Query(ctx, addr); err == nil {
		t.Fatal("Query to a closed port: want error, got nil")
	}
}

func TestQueryKissODeath(t *testing.T) {
	// Stratum 16 = kiss-o-death / unsynchronized: must be rejected, not
	// reported as a (meaningless) successful sync.
	addr := fakeServer(t, 0, 16)
	if _, err := Query(context.Background(), addr); err == nil {
		t.Fatal("Query to stratum-16 server: want error, got nil")
	}
}

func TestQueryContextDeadline(t *testing.T) {
	// A context that is already expired must fail fast without dialing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Query(ctx, "127.0.0.1:1"); err == nil {
		t.Fatal("Query with expired context: want error, got nil")
	}
}

func TestNTPTimeRoundTrip(t *testing.T) {
	in := time.Date(2026, 12, 17, 12, 34, 56, 123456700, time.UTC)
	var buf [8]byte
	setNTPTime(buf[:], in)
	out, ok := ntpTime(buf[:])
	if !ok {
		t.Fatal("ntpTime: ok = false")
	}
	if d := out.Sub(in); d > time.Millisecond || d < -time.Millisecond {
		t.Errorf("round trip drift = %s, want < 1ms", d)
	}
}

func TestNTPTimeZeroAndGarbage(t *testing.T) {
	if _, ok := ntpTime(make([]byte, 8)); ok {
		t.Error("zero timestamp: ok = true, want false")
	}
}

func TestQueryImplausibleOffset(t *testing.T) {
	// A server whose clock is wildly off (era-2 rollover garbage looks
	// like this from era-0 parsing) must be rejected by the sanity bound
	// instead of reported as a successful sync.
	addr := fakeServer(t, 48*time.Hour, 2)
	if _, err := Query(context.Background(), addr); err == nil {
		t.Fatal("Query to wildly-skewed server: want error, got nil")
	}
}
