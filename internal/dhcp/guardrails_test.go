package dhcp

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

// --- fakes ---------------------------------------------------------------------

type fakeInspector struct {
	defRoute   string
	defRouteEr error
	ifaces     map[string][]*net.IPNet // iface → IPv4 nets
	addrEr     error
	ensured    []string // recorded "iface cidr" assignments
}

func (f *fakeInspector) DefaultRouteIface(context.Context) (string, error) {
	return f.defRoute, f.defRouteEr
}

func (f *fakeInspector) IPv4Nets(_ context.Context, iface string) ([]*net.IPNet, error) {
	return f.ifaces[iface], f.addrEr
}

func (f *fakeInspector) EnsureAddr(_ context.Context, iface, cidr string) error {
	f.ensured = append(f.ensured, iface+" "+cidr)
	return nil
}

type fakeProber struct {
	conflict *ConflictServer
	err      error
	calls    int
}

func (f *fakeProber) ProbeConflict(context.Context, string) (*ConflictServer, error) {
	f.calls++
	return f.conflict, f.err
}

// mustNet builds the IPNet the way the production Inspector does: .IP holds
// the host address (net.Interface.Addrs convention), not the masked network.
func mustNet(cidr string) *net.IPNet {
	ip, n, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	n.IP = ip.To4()
	return n
}

// happyCfg is the canonical Head-Node setup: enp2s0 cluster NIC on
// 10.77.0.1/24, enp1s0 upstream carrying the default route.
func happyCfg() Config {
	return Config{
		Interface: "enp2s0",
		CIDR:      "10.77.0.1/24",
		LeaseTime: DefaultLeaseTime,
		NAT:       true,
		DataDir:   "/data",
	}
}

func happyInspector() *fakeInspector {
	return &fakeInspector{
		defRoute: "enp1s0",
		ifaces: map[string][]*net.IPNet{
			"enp1s0": {mustNet("192.168.1.10/24")},
		},
	}
}

// --- guardrail tests -----------------------------------------------------------

func TestResolveHappyPath(t *testing.T) {
	prober := &fakeProber{}
	res, err := Resolve(context.Background(), happyCfg(), happyInspector(), prober)
	if err != nil {
		t.Fatal(err)
	}
	if res.Interface != "enp2s0" {
		t.Fatalf("Interface = %q", res.Interface)
	}
	if res.Subnet.String() != "10.77.0.0/24" {
		t.Fatalf("Subnet = %s", res.Subnet)
	}
	if res.GatewayIP.String() != "10.77.0.1" {
		t.Fatalf("GatewayIP = %s", res.GatewayIP)
	}
	if !res.AssignCIDR || res.CIDR != "10.77.0.1/24" {
		t.Fatalf("AssignCIDR/CIDR = %v/%q", res.AssignCIDR, res.CIDR)
	}
	if res.PoolStart.String() != "10.77.0.50" || res.PoolEnd.String() != "10.77.0.250" {
		t.Fatalf("pool = %s–%s", res.PoolStart, res.PoolEnd)
	}
	if res.UpstreamIface != "enp1s0" || res.UpstreamIP.String() != "192.168.1.10" {
		t.Fatalf("upstream = %s/%s", res.UpstreamIface, res.UpstreamIP)
	}
	if prober.calls != 1 {
		t.Fatalf("prober calls = %d, want 1", prober.calls)
	}
}

func TestResolveInterfaceRequired(t *testing.T) {
	cfg := happyCfg()
	cfg.Interface = ""
	_, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || err.Error() != "FF_DHCP_INTERFACE is required when FF_DHCP_ENABLED=true" {
		t.Fatalf("err = %v, want the exact required-interface message", err)
	}
}

func TestResolveDefaultRouteRefusal(t *testing.T) {
	cfg := happyCfg()
	cfg.Interface = "enp1s0" // the default-route NIC
	insp := happyInspector()
	_, err := Resolve(context.Background(), cfg, insp, &fakeProber{})
	if err == nil || err.Error() != "refusing to run DHCP on default-route interface enp1s0" {
		t.Fatalf("err = %v, want the exact default-route refusal", err)
	}
	// The danger override lifts the refusal for the documented single-NIC
	// airgapped-switch case (NAT off: there is no separate upstream NIC).
	cfg.AllowDefaultRoute = true
	cfg.NAT = false
	cfg.CIDR = "10.99.0.1/24"
	if _, err := Resolve(context.Background(), cfg, insp, &fakeProber{}); err != nil {
		t.Fatalf("AllowDefaultRoute should lift the refusal: %v", err)
	}
}

func TestResolveUpstreamExplicit(t *testing.T) {
	cfg := happyCfg()
	cfg.Upstream = "eth0" // explicit wins over the default route
	insp := happyInspector()
	insp.ifaces["eth0"] = []*net.IPNet{mustNet("172.16.0.5/16")}
	res, err := Resolve(context.Background(), cfg, insp, &fakeProber{})
	if err != nil {
		t.Fatal(err)
	}
	if res.UpstreamIface != "eth0" || res.UpstreamIP.String() != "172.16.0.5" {
		t.Fatalf("upstream = %s/%s, want eth0/172.16.0.5", res.UpstreamIface, res.UpstreamIP)
	}
}

func TestResolveUpstreamNoDefaultRoute(t *testing.T) {
	cfg := happyCfg()
	insp := happyInspector()
	insp.defRoute = "" // no default route, no explicit FF_DHCP_UPSTREAM
	_, err := Resolve(context.Background(), cfg, insp, &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "cannot resolve upstream interface") {
		t.Fatalf("err = %v, want the cannot-resolve-upstream error", err)
	}
	// Airgapped mode (NAT=false): no default route is allowed.
	cfg.NAT = false
	res, err := Resolve(context.Background(), cfg, insp, &fakeProber{})
	if err != nil {
		t.Fatalf("airgap NAT=false with no default route should succeed: %v", err)
	}
	if res.UpstreamIface != "" {
		t.Fatalf("UpstreamIface = %q, want empty", res.UpstreamIface)
	}
}

func TestResolveUpstreamSameIfaceWithNAT(t *testing.T) {
	cfg := happyCfg()
	cfg.Upstream = "enp2s0" // same as the DHCP interface
	_, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "must differ from FF_DHCP_INTERFACE") {
		t.Fatalf("err = %v, want the same-interface refusal", err)
	}
	// NAT off: sharing the interface is legal (routed/bridged deployments).
	cfg.NAT = false
	if _, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{}); err != nil {
		t.Fatalf("NAT off should allow a shared interface: %v", err)
	}
}

func TestResolveNATRequiresUpstreamIPv4(t *testing.T) {
	cfg := happyCfg()
	insp := happyInspector()
	insp.ifaces["enp1s0"] = nil // upstream exists but has no address
	_, err := Resolve(context.Background(), cfg, insp, &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "has no IPv4 address") {
		t.Fatalf("err = %v, want the no-IPv4 error", err)
	}
	// NAT off: an address-less upstream is allowed.
	cfg.NAT = false
	if _, err := Resolve(context.Background(), cfg, insp, &fakeProber{}); err != nil {
		t.Fatalf("NAT off should allow an address-less upstream: %v", err)
	}
}

func TestResolveClusterIPReuse(t *testing.T) {
	cfg := happyCfg()
	cfg.CIDR = "" // reuse the NIC's existing address
	insp := happyInspector()
	insp.ifaces["enp2s0"] = []*net.IPNet{mustNet("10.77.0.7/24")}
	res, err := Resolve(context.Background(), cfg, insp, &fakeProber{})
	if err != nil {
		t.Fatal(err)
	}
	if res.AssignCIDR || res.CIDR != "" {
		t.Fatalf("AssignCIDR/CIDR = %v/%q, want false/\"\"", res.AssignCIDR, res.CIDR)
	}
	if res.Subnet.String() != "10.77.0.0/24" || res.GatewayIP.String() != "10.77.0.7" {
		t.Fatalf("subnet/gateway = %s/%s", res.Subnet, res.GatewayIP)
	}
}

func TestResolveClusterIPNoAddress(t *testing.T) {
	cfg := happyCfg()
	cfg.CIDR = ""
	_, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "set FF_DHCP_CIDR") {
		t.Fatalf("err = %v, want the set-FF_DHCP_CIDR hint", err)
	}
}

func TestResolveOverlapRefusal(t *testing.T) {
	cfg := happyCfg()
	cfg.CIDR = "192.168.1.1/24" // same subnet as the upstream NIC
	_, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	want := "cluster subnet 192.168.1.0/24 overlaps upstream enp1s0"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want the exact overlap message %q", err, want)
	}
}

func TestResolveRangePairRequired(t *testing.T) {
	cfg := happyCfg()
	cfg.RangeStart = "10.77.0.60" // END missing
	_, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Fatalf("err = %v, want the pair-required error", err)
	}
}

func TestResolveRangeValidation(t *testing.T) {
	cfg := happyCfg()
	cfg.RangeStart, cfg.RangeEnd = "10.77.0.200", "10.77.0.100" // inverted
	_, err := Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "must not exceed") {
		t.Fatalf("err = %v, want the ordering error", err)
	}

	cfg.RangeStart, cfg.RangeEnd = "10.77.0.1", "10.77.0.250" // starts on the gateway
	_, err = Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "gateway IP") {
		t.Fatalf("err = %v, want the gateway-IP error", err)
	}

	cfg.RangeStart, cfg.RangeEnd = "192.168.9.50", "192.168.9.250" // outside subnet
	_, err = Resolve(context.Background(), cfg, happyInspector(), &fakeProber{})
	if err == nil || !strings.Contains(err.Error(), "outside cluster subnet") {
		t.Fatalf("err = %v, want the outside-subnet error", err)
	}
}

func TestResolveConflictProbe(t *testing.T) {
	prober := &fakeProber{conflict: &ConflictServer{IP: "10.77.0.2", MAC: "aa:bb:cc:dd:ee:ff"}}
	_, err := Resolve(context.Background(), happyCfg(), happyInspector(), prober)
	want := "existing DHCP server detected on enp2s0 (server=10.77.0.2)"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want the exact conflict message %q", err, want)
	}
}

func TestResolveConflictProbeSkipped(t *testing.T) {
	cfg := happyCfg()
	cfg.SkipConflictCheck = true
	prober := &fakeProber{conflict: &ConflictServer{IP: "10.77.0.2"}}
	if _, err := Resolve(context.Background(), cfg, happyInspector(), prober); err != nil {
		t.Fatalf("SkipConflictCheck should bypass the probe: %v", err)
	}
	if prober.calls != 0 {
		t.Fatalf("prober calls = %d, want 0", prober.calls)
	}
}

func TestResolveProbeErrorFailsClosed(t *testing.T) {
	prober := &fakeProber{err: errors.New("socket: permission denied")}
	_, err := Resolve(context.Background(), happyCfg(), happyInspector(), prober)
	if err == nil || !strings.Contains(err.Error(), "conflict probe") {
		t.Fatalf("err = %v, want the wrapped probe error", err)
	}
}
