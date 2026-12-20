package dhcp

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- fakes --------------------------------------------------------------------------

// fakeSpawner scripts DnsmasqSpawner behavior. Fields are only touched from
// the test goroutine (Start/Close/Health are driven synchronously).
type fakeSpawner struct {
	startErr error
	stopErr  error
	running  bool
	starts   int
	stops    int
	confPath string
}

func (f *fakeSpawner) Start() error {
	f.starts++
	if f.startErr != nil {
		f.running = false
		return f.startErr
	}
	f.running = true
	return nil
}

func (f *fakeSpawner) Stop() error {
	f.stops++
	f.running = false
	return f.stopErr
}

func (f *fakeSpawner) Running() bool { return f.running }

// seqRunner wraps recRunner and appends every invocation to a shared event
// log so tests can assert the exact mutation order across seams.
type seqRunner struct {
	inner  *recRunner
	events *[]string
}

func (s *seqRunner) Run(ctx context.Context, name string, args ...string) error {
	err := s.inner.Run(ctx, name, args...)
	*s.events = append(*s.events, name+" "+strings.Join(args, " "))
	return err
}

func (s *seqRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.inner.Output(ctx, name, args...)
}

// seqInspector wraps an Inspector, logging EnsureAddr into the event log.
type seqInspector struct {
	inner  Inspector
	events *[]string
}

func (s *seqInspector) DefaultRouteIface(ctx context.Context) (string, error) {
	return s.inner.DefaultRouteIface(ctx)
}

func (s *seqInspector) IPv4Nets(ctx context.Context, iface string) ([]*net.IPNet, error) {
	return s.inner.IPv4Nets(ctx, iface)
}

func (s *seqInspector) EnsureAddr(ctx context.Context, iface, cidr string) error {
	*s.events = append(*s.events, "ensure:"+iface+" "+cidr)
	return s.inner.EnsureAddr(ctx, iface, cidr)
}

// fixedNow is the test clock: 2017-07-14T02:40:00Z, well before the
// fixture lease expiries and well after the expired ones.
var fixedNow = time.Unix(1500000000, 0)

// testCfg is the happy-path Head-Node config pointed at a temp DataDir.
func testCfg() Config {
	return Config{
		Interface: "enp2s0",
		CIDR:      "10.77.0.1/24",
		LeaseTime: DefaultLeaseTime,
		NAT:       true,
		DataDir:   "/data-unused", // overwritten by newTestService
	}
}

// newTestService wires a Service to fully scripted seams.
func newTestService(t *testing.T, cfg Config, sp *fakeSpawner, r *recRunner, insp *fakeInspector) (*Service, *[]string) {
	t.Helper()
	cfg.DataDir = t.TempDir()
	var events []string
	svc := New(cfg, Deps{
		Runner:    &seqRunner{inner: r, events: &events},
		Inspector: &seqInspector{inner: insp, events: &events},
		Prober:    &fakeProber{}, // quiet wire → guardrail 4 passes
		Spawn: func(confPath string, logs io.Writer) DnsmasqSpawner {
			sp.confPath = confPath
			events = append(events, "spawn")
			return sp
		},
		WriteIPForward: func() error {
			events = append(events, "ip_forward")
			return nil
		},
		Now: func() time.Time { return fixedNow },
	})
	return svc, &events
}

func happyNATSequence() []string {
	return []string{
		"ip_forward",
		"iptables -t nat -N FASTFARM_POSTROUTING",
		"iptables -t nat -F FASTFARM_POSTROUTING",
		"iptables -t nat -A FASTFARM_POSTROUTING -s 10.77.0.0/24 -o enp1s0 -j MASQUERADE",
		"iptables -t nat -D POSTROUTING -j FASTFARM_POSTROUTING",
		"iptables -t nat -I POSTROUTING -j FASTFARM_POSTROUTING",
		"iptables -t filter -N FASTFARM_FORWARD",
		"iptables -t filter -F FASTFARM_FORWARD",
		"iptables -t filter -A FASTFARM_FORWARD -i enp2s0 -o enp1s0 -j ACCEPT",
		"iptables -t filter -A FASTFARM_FORWARD -o enp2s0 -d 10.77.0.0/24 -j ACCEPT",
		"iptables -t filter -D FORWARD -j FASTFARM_FORWARD",
		"iptables -t filter -I FORWARD 1 -j FASTFARM_FORWARD",
	}
}

// --- Start ordering -------------------------------------------------------------------

func TestServiceStartOrder(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	insp := happyInspector() // defRoute enp1s0 @ 192.168.1.10
	svc, events := newTestService(t, testCfg(), sp, r, insp)

	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	want := append([]string{"ensure:enp2s0 10.77.0.1/24"}, happyNATSequence()...)
	want = append(want, "spawn")
	got := *events
	if len(got) != len(want) {
		t.Fatalf("got %d events, want %d:\n%q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if sp.starts != 1 {
		t.Errorf("spawner started %d times", sp.starts)
	}
	if !sp.running {
		t.Error("spawner not running after Start")
	}
}

func TestServiceStartReuseExistingAddress(t *testing.T) {
	// No FF_DHCP_CIDR: the NIC's existing 10.77.0.1/24 is reused — no
	// EnsureAddr call, NAT still keys off the masked subnet.
	cfg := testCfg()
	cfg.CIDR = ""
	sp := &fakeSpawner{}
	r := &recRunner{}
	insp := happyInspector()
	insp.ifaces["enp2s0"] = []*net.IPNet{mustNet("10.77.0.1/24")}
	svc, _ := newTestService(t, cfg, sp, r, insp)

	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(insp.ensured) != 0 {
		t.Errorf("EnsureAddr must not run when reusing the NIC address: %q", insp.ensured)
	}
	var masq string
	for _, c := range r.calls {
		if strings.Contains(c, "MASQUERADE") {
			masq = c
		}
	}
	if !strings.Contains(masq, "-s 10.77.0.0/24") {
		t.Errorf("MASQUERADE must key off the masked subnet, got %q", masq)
	}
}

func TestServiceNATDisabled(t *testing.T) {
	cfg := testCfg()
	cfg.NAT = false
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, events := newTestService(t, cfg, sp, r, happyInspector())

	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for _, e := range *events {
		if strings.Contains(e, "iptables") || e == "ip_forward" {
			t.Fatalf("NAT off must not touch iptables/ip_forward: %q", *events)
		}
	}
	h := svc.Health()
	if h.NATEnabled || h.NATStatus != "disabled" {
		t.Errorf("health NAT = (%v, %q), want (false, \"disabled\")", h.NATEnabled, h.NATStatus)
	}
}

func TestServiceGuardrailFailureMutatesNothing(t *testing.T) {
	cfg := testCfg()
	cfg.Interface = "" // guardrail 1
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, events := newTestService(t, cfg, sp, r, happyInspector())

	err := svc.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "FF_DHCP_INTERFACE is required") {
		t.Fatalf("Start err = %v", err)
	}
	if len(*events) != 0 {
		t.Errorf("guardrail failure must not mutate anything: %q", *events)
	}
	if sp.starts != 0 {
		t.Error("spawner must not start after a guardrail failure")
	}
}

func TestServiceOverlapRefusalMutatesNothing(t *testing.T) {
	cfg := testCfg()
	cfg.CIDR = "192.168.1.1/24" // overlaps upstream enp1s0 192.168.1.10/24
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, events := newTestService(t, cfg, sp, r, happyInspector())

	err := svc.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "overlaps upstream enp1s0") {
		t.Fatalf("Start err = %v", err)
	}
	if len(*events) != 0 {
		t.Errorf("overlap refusal must not mutate anything: %q", *events)
	}
}

func TestServiceDnsmasqFailureRollsBackNAT(t *testing.T) {
	sp := &fakeSpawner{startErr: errors.New("dnsmasq: bad directive")}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())

	err := svc.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "dnsmasq: bad directive") {
		t.Fatalf("Start err = %v", err)
	}
	// The NAT chains were raised, then rolled back: the 6 teardown
	// commands follow the 11 iptables setup commands (ip_forward is
	// logged to the event log, not the runner).
	calls := r.calls
	natSetup := happyNATSequence()[1:] // drop the ip_forward entry
	if len(calls) != len(natSetup)+6 {
		t.Fatalf("expected %d setup + 6 teardown calls, got %d:\n%q", len(natSetup), len(calls), calls)
	}
	tail := calls[len(calls)-6:]
	wantTail := []string{
		"iptables -t nat -D POSTROUTING -j FASTFARM_POSTROUTING",
		"iptables -t filter -D FORWARD -j FASTFARM_FORWARD",
		"iptables -t nat -F FASTFARM_POSTROUTING",
		"iptables -t nat -X FASTFARM_POSTROUTING",
		"iptables -t filter -F FASTFARM_FORWARD",
		"iptables -t filter -X FASTFARM_FORWARD",
	}
	for i := range wantTail {
		if tail[i] != wantTail[i] {
			t.Errorf("teardown[%d] = %q, want %q", i, tail[i], wantTail[i])
		}
	}
	// Health reflects the failure without panicking.
	h := svc.Health()
	if h.Status != "error" || h.Error == "" {
		t.Errorf("health after failed start = %+v", h)
	}
	if h.NATStatus != "error" {
		t.Errorf("NATStatus = %q, want error (enabled but rolled back)", h.NATStatus)
	}
}

// --- Close ------------------------------------------------------------------------------

func TestServiceCloseStopsEverything(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.calls = nil

	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if sp.stops != 1 {
		t.Errorf("spawner stopped %d times", sp.stops)
	}
	if sp.running {
		t.Error("spawner still running after Close")
	}
	want := []string{
		"iptables -t nat -D POSTROUTING -j FASTFARM_POSTROUTING",
		"iptables -t filter -D FORWARD -j FASTFARM_FORWARD",
		"iptables -t nat -F FASTFARM_POSTROUTING",
		"iptables -t nat -X FASTFARM_POSTROUTING",
		"iptables -t filter -F FASTFARM_FORWARD",
		"iptables -t filter -X FASTFARM_FORWARD",
	}
	if len(r.calls) != len(want) {
		t.Fatalf("Close issued %d commands, want %d:\n%q", len(r.calls), len(want), r.calls)
	}
	for i := range want {
		if r.calls[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, r.calls[i], want[i])
		}
	}
}

func TestServiceCloseIdempotent(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	n := len(r.calls)
	if err := svc.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if len(r.calls) != n || sp.stops != 1 {
		t.Errorf("second Close must be a no-op: %d new calls, %d stops", len(r.calls)-n, sp.stops)
	}
}

func TestServiceCloseBeforeStart(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	if err := svc.Close(); err != nil {
		t.Fatalf("Close before Start: %v", err)
	}
	if len(r.calls) != 0 || sp.stops != 0 {
		t.Errorf("Close before Start must be a no-op: %q, %d stops", r.calls, sp.stops)
	}
}

// --- Info / ClusterIP --------------------------------------------------------------------

func TestServiceInfoAndClusterIP(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())

	if svc.Info() != nil || svc.ClusterIP() != "" {
		t.Fatal("Info/ClusterIP must be empty before Start")
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	res := svc.Info()
	if res == nil {
		t.Fatal("Info() = nil after Start")
	}
	if res.Interface != "enp2s0" || res.GatewayIP.String() != "10.77.0.1" {
		t.Errorf("Info = %+v", res)
	}
	if res.Subnet.String() != "10.77.0.0/24" {
		t.Errorf("Subnet = %q, want network form 10.77.0.0/24", res.Subnet.String())
	}
	if svc.ClusterIP() != "10.77.0.1" {
		t.Errorf("ClusterIP = %q", svc.ClusterIP())
	}
}

// --- Health ---------------------------------------------------------------------------------

func TestServiceHealthActive(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// One active lease + one expired entry in the persistent lease file.
	leaseFile := filepath.Join(svc.confDir(), LeaseFileName)
	content := "1893456000 aa:bb:cc:dd:ee:ff 10.77.0.51 node01 *\n" +
		"1000000000 11:22:33:44:55:66 10.77.0.52 gone *\n"
	if err := os.WriteFile(leaseFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	h := svc.Health()
	if h == nil {
		t.Fatal("Health() = nil")
	}
	if !h.Enabled || h.Status != "active" {
		t.Errorf("enabled/status = (%v, %q)", h.Enabled, h.Status)
	}
	if h.Interface != "enp2s0" || h.CIDR != "10.77.0.1/24" {
		t.Errorf("interface/cidr = (%q, %q)", h.Interface, h.CIDR)
	}
	if h.RangeStart != "10.77.0.50" || h.RangeEnd != "10.77.0.250" {
		t.Errorf("range = (%q, %q)", h.RangeStart, h.RangeEnd)
	}
	if h.LeaseTime != "12h" {
		t.Errorf("lease_time = %q", h.LeaseTime)
	}
	if !h.NATEnabled || h.NATStatus != "active" {
		t.Errorf("nat = (%v, %q)", h.NATEnabled, h.NATStatus)
	}
	if h.UpstreamIface != "enp1s0" || h.UpstreamIP != "192.168.1.10" {
		t.Errorf("upstream = (%q, %q)", h.UpstreamIface, h.UpstreamIP)
	}
	if h.DNSAddress != "10.77.0.1:53" {
		t.Errorf("dns_address = %q", h.DNSAddress)
	}
	if h.LeaseCount != 1 || len(h.Leases) != 1 {
		t.Fatalf("leases = (%d, %+v), want 1", h.LeaseCount, h.Leases)
	}
	if h.Leases[0].MAC != "aa:bb:cc:dd:ee:ff" || h.Leases[0].Hostname != "node01" {
		t.Errorf("lease[0] = %+v", h.Leases[0])
	}
}

func TestServiceHealthBeforeStart(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	h := svc.Health()
	if h.Status != "error" || h.Error == "" {
		t.Errorf("health before Start = %+v", h)
	}
	if h.Interface != "" || h.CIDR != "" {
		t.Errorf("health before Start must not fabricate values: %+v", h)
	}
}

func TestServiceHealthDnsmasqDiesAfterStart(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	sp.running = false // simulate a crash after startup
	h := svc.Health()
	if h.Status != "error" || h.Error == "" {
		t.Errorf("health after crash = %+v", h)
	}
}

// --- conf output ---------------------------------------------------------------------------

func TestServiceWritesConf(t *testing.T) {
	sp := &fakeSpawner{}
	r := &recRunner{}
	svc, _ := newTestService(t, testCfg(), sp, r, happyInspector())
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	data, err := os.ReadFile(sp.confPath)
	if err != nil {
		t.Fatalf("reading conf: %v", err)
	}
	conf := string(data)
	for _, want := range []string{
		"interface=enp2s0\n",
		"listen-address=10.77.0.1\n",
		"dhcp-range=10.77.0.50,10.77.0.250,255.255.255.0,12h\n",
		"dhcp-match=set:ipxe,175\n",
		"dhcp-boot=tag:ipxe,autoexec.ipxe,,10.77.0.1\n",
		"dhcp-boot=tag:!ipxe,tag:efi-x86-64,ipxe-x86_64.efi,,10.77.0.1\n",
		"dhcp-boot=tag:!ipxe,tag:efi-arm64,ipxe-arm64.efi,,10.77.0.1\n",
		"dhcp-boot=undionly.kpxe,,10.77.0.1\n",
		"dhcp-leasefile=" + filepath.Join(svc.confDir(), LeaseFileName) + "\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("conf missing %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "enable-tftp") {
		t.Error("conf must not enable dnsmasq's TFTP (decision D2)")
	}
}
