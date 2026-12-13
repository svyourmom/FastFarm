package pxe

import (
	"net"
	"strings"
	"testing"
)

// fx builds an interface fixture with the given CIDR addresses. The IPNet
// carries the host address (like net.Interface.Addrs), not the network
// address returned by ParseCIDR.
func fx(t *testing.T, name string, flags net.Flags, cidrs ...string) IfaceSnapshot {
	t.Helper()
	sn := IfaceSnapshot{Name: name, Flags: flags}
	for _, c := range cidrs {
		ip, _, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatalf("fixture CIDR %q: %v", c, err)
		}
		_, mask, _ := net.ParseCIDR(c)
		sn.Addrs = append(sn.Addrs, &net.IPNet{IP: ip.To4(), Mask: mask.Mask})
	}
	return sn
}

const (
	upRunning = net.FlagUp | net.FlagRunning
	upOnly    = net.FlagUp   // up, no carrier
	isDown    = net.Flags(0) // administratively down
)

func enumOf(snaps ...IfaceSnapshot) Enumerator {
	return func() ([]IfaceSnapshot, error) { return snaps, nil }
}

func probeFixed(ip string) RouteProbe {
	return func() string { return ip }
}

func TestDetectOverrideWins(t *testing.T) {
	snaps := []IfaceSnapshot{
		fx(t, "eth0", upRunning, "10.0.0.5/24"),
		// Even a normally-skipped name is honored when explicitly requested.
		fx(t, "docker0", upRunning, "172.17.0.1/16"),
	}
	got, err := detect("docker0", enumOf(snaps...), probeFixed(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interface != "docker0" || got.IP != "172.17.0.1" || got.Source != "override" {
		t.Fatalf("override detection = %+v", got)
	}
}

func TestDetectOverrideNotFound(t *testing.T) {
	snaps := []IfaceSnapshot{fx(t, "eth0", upRunning, "10.0.0.5/24")}
	_, err := detect("eth9", enumOf(snaps...), probeFixed(""))
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

func TestDetectOverrideNoUsableIP(t *testing.T) {
	snaps := []IfaceSnapshot{fx(t, "eth0", upRunning, "169.254.10.10/16")}
	_, err := detect("eth0", enumOf(snaps...), probeFixed(""))
	if err == nil || !strings.Contains(err.Error(), "no usable IPv4") {
		t.Fatalf("expected no-usable-IPv4 error, got %v", err)
	}
}

func TestDetectSkipsVirtualInterfaces(t *testing.T) {
	snaps := []IfaceSnapshot{
		fx(t, "lo", upRunning, "127.0.0.1/8"),
		fx(t, "docker0", upRunning, "172.17.0.1/16"),
		fx(t, "docker_gwbridge", upRunning, "172.18.0.1/16"),
		fx(t, "veth4abc1", upRunning, "10.9.0.1/24"),
		fx(t, "br-11223344", upRunning, "10.8.0.1/24"),
		fx(t, "tailscale0", upRunning, "100.101.102.103/32"),
		fx(t, "eth0", upRunning, "192.168.1.50/24"),
	}
	got, err := detect("", enumOf(snaps...), probeFixed(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interface != "eth0" || got.IP != "192.168.1.50" {
		t.Fatalf("expected eth0/192.168.1.50, got %+v", got)
	}
}

func TestDetectSkipsDownInterfaces(t *testing.T) {
	snaps := []IfaceSnapshot{
		fx(t, "eth0", isDown, "192.168.1.50/24"),    // down
		fx(t, "eth1", upOnly, "192.168.2.50/24"),    // up, no carrier
		fx(t, "eth2", upRunning, "192.168.3.50/24"), // the real one
	}
	got, err := detect("", enumOf(snaps...), probeFixed(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interface != "eth2" {
		t.Fatalf("expected eth2, got %+v", got)
	}
}

func TestDetectSkipsZeroAndLinkLocalAddresses(t *testing.T) {
	snaps := []IfaceSnapshot{
		fx(t, "eth0", upRunning, "0.0.0.0/0"),
		fx(t, "eth1", upRunning, "169.254.7.7/16"),
		fx(t, "eth2", upRunning, "10.1.2.3/24", "169.254.9.9/16"),
	}
	got, err := detect("", enumOf(snaps...), probeFixed(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interface != "eth2" || got.IP != "10.1.2.3" {
		t.Fatalf("expected eth2/10.1.2.3, got %+v", got)
	}
}

func TestDetectPrefersPrivateAndDeterministic(t *testing.T) {
	// Public vs private: private wins.
	snaps := []IfaceSnapshot{
		fx(t, "eth0", upRunning, "203.0.113.9/24"),
		fx(t, "eth1", upRunning, "192.168.5.5/24"),
	}
	got, err := detect("", enumOf(snaps...), probeFixed(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interface != "eth1" {
		t.Fatalf("expected private eth1 to win, got %+v", got)
	}

	// Equal tier: name ascending, regardless of enumeration order.
	snaps = []IfaceSnapshot{
		fx(t, "eth9", upRunning, "10.0.9.9/24"),
		fx(t, "eth1", upRunning, "10.0.1.1/24"),
		fx(t, "eth5", upRunning, "10.0.5.5/24"),
	}
	for i := 0; i < 5; i++ {
		got, err = detect("", enumOf(snaps...), probeFixed(""))
		if err != nil {
			t.Fatal(err)
		}
		if got.Interface != "eth1" {
			t.Fatalf("run %d: expected deterministic eth1, got %+v", i, got)
		}
	}

	// Within one interface, the private address is chosen over a public one.
	snaps = []IfaceSnapshot{fx(t, "eth0", upRunning, "203.0.113.9/24", "10.2.3.4/24")}
	got, err = detect("", enumOf(snaps...), probeFixed(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.IP != "10.2.3.4" {
		t.Fatalf("expected private 10.2.3.4 on eth0, got %+v", got)
	}
}

func TestDetectRouteProbeWins(t *testing.T) {
	snaps := []IfaceSnapshot{
		fx(t, "eth0", upRunning, "10.0.0.5/24"),
		fx(t, "enp3s0", upRunning, "192.168.1.50/24"),
	}
	// The kernel sources default-route traffic from enp3s0 → that wins even
	// though eth0 enumerates first and both are private.
	got, err := detect("", enumOf(snaps...), probeFixed("192.168.1.50"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interface != "enp3s0" || got.IP != "192.168.1.50" {
		t.Fatalf("expected route-probe pick enp3s0, got %+v", got)
	}
}

func TestDetectNoIPv4Anywhere(t *testing.T) {
	snaps := []IfaceSnapshot{
		fx(t, "lo", upRunning, "127.0.0.1/8"),
		fx(t, "eth0", upRunning, "169.254.1.1/16"),
	}
	_, err := detect("", enumOf(snaps...), probeFixed(""))
	if err == nil || !strings.Contains(err.Error(), "no usable LAN interface") {
		t.Fatalf("expected no-interface error, got %v", err)
	}
}

func TestDetectIPv6OnlySkipped(t *testing.T) {
	_, ip6, err := net.ParseCIDR("fe80::1/64")
	if err != nil {
		t.Fatal(err)
	}
	snaps := []IfaceSnapshot{{Name: "eth0", Flags: upRunning, Addrs: []net.Addr{ip6}}}
	_, err = detect("", enumOf(snaps...), probeFixed(""))
	if err == nil {
		t.Fatal("IPv6-only interface must not be detected")
	}
}

func TestDetectEnumeratorError(t *testing.T) {
	boom := func() ([]IfaceSnapshot, error) { return nil, errBoom }
	_, err := detect("", boom, nil)
	if err == nil || !strings.Contains(err.Error(), "enumerate") {
		t.Fatalf("expected enumeration error wrap, got %v", err)
	}
}

var errBoom = boomErr("boom")

type boomErr string

func (e boomErr) Error() string { return string(e) }

func TestShouldSkipName(t *testing.T) {
	skip := []string{"lo", "docker0", "docker_gwbridge", "dockerx", "veth12", "br-abc", "tailscale0"}
	keep := []string{"eth0", "enp3s0", "wlp2s0", "bond0", "br0"} // br0 is not br-*
	for _, n := range skip {
		if !shouldSkipName(n) {
			t.Errorf("shouldSkipName(%q) = false, want true", n)
		}
	}
	for _, n := range keep {
		if shouldSkipName(n) {
			t.Errorf("shouldSkipName(%q) = true, want false", n)
		}
	}
}
