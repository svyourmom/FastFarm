package dhcp

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// --- recording CommandRunner ------------------------------------------------------

// recRunner records every invocation and can fail calls whose joined command
// contains a scripted substring. Output returns canned bytes.
type recRunner struct {
	calls   []string                  // "name arg1 arg2 ..." in order
	failOn  []string                  // substrings that make Run fail
	failErr func(joined string) error // custom error text (nil → default)
	output  []byte
	outErr  error
}

func (r *recRunner) Run(_ context.Context, name string, args ...string) error {
	joined := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, joined)
	for _, f := range r.failOn {
		if strings.Contains(joined, f) {
			if r.failErr != nil {
				return r.failErr(joined)
			}
			return errors.New("exit status 1: " + f)
		}
	}
	return nil
}

func (r *recRunner) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	joined := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, joined)
	return r.output, r.outErr
}

// --- ipInspector --------------------------------------------------------------------

func TestIPInspectorDefaultRouteIface(t *testing.T) {
	r := &recRunner{output: []byte("default via 192.168.1.1 dev enp1s0 proto dhcp metric 100 \n")}
	ip := ipInspector{runner: r}
	iface, err := ip.DefaultRouteIface(context.Background())
	if err != nil {
		t.Fatalf("DefaultRouteIface: %v", err)
	}
	if iface != "enp1s0" {
		t.Errorf("iface = %q, want enp1s0", iface)
	}
	if len(r.calls) != 1 || r.calls[0] != "ip route show default" {
		t.Errorf("calls = %q", r.calls)
	}
}

func TestIPInspectorDefaultRouteNone(t *testing.T) {
	ip := ipInspector{runner: &recRunner{output: nil}}
	iface, err := ip.DefaultRouteIface(context.Background())
	if err != nil || iface != "" {
		t.Errorf("got (%q, %v), want (\"\", nil)", iface, err)
	}
}

func TestIPInspectorDefaultRouteError(t *testing.T) {
	ip := ipInspector{runner: &recRunner{outErr: errors.New("boom")}}
	if _, err := ip.DefaultRouteIface(context.Background()); err == nil {
		t.Fatal("expected error propagation")
	}
}

func TestIPInspectorIPv4Nets(t *testing.T) {
	out := "1: enp2s0    inet 10.77.0.1/24 brd 10.77.0.255 scope global enp2s0\\       valid_lft forever preferred_lft forever\n" +
		"2: enp2s0    inet 169.254.7.7/16 brd 169.254.255.255 scope global secondary enp2s0\\       valid_lft forever preferred_lft forever\n"
	r := &recRunner{output: []byte(out)}
	ip := ipInspector{runner: r}
	nets, err := ip.IPv4Nets(context.Background(), "enp2s0")
	if err != nil {
		t.Fatalf("IPv4Nets: %v", err)
	}
	if len(nets) != 2 {
		t.Fatalf("got %d nets, want 2", len(nets))
	}
	// Host-address convention: .IP is the NIC address, not the masked
	// network; IPNet.String() renders it unmasked.
	if got := nets[0].IP.String(); got != "10.77.0.1" {
		t.Errorf("nets[0].IP = %q, want 10.77.0.1", got)
	}
	if got := nets[0].String(); got != "10.77.0.1/24" {
		t.Errorf("nets[0] = %q, want 10.77.0.1/24", got)
	}
	if got := nets[1].IP.String(); got != "169.254.7.7" {
		t.Errorf("nets[1].IP = %q, want 169.254.7.7", got)
	}
	if r.calls[0] != "ip -o -4 addr show dev enp2s0" {
		t.Errorf("calls = %q", r.calls)
	}
}

func TestIPInspectorIPv4NetsEmpty(t *testing.T) {
	ip := ipInspector{runner: &recRunner{output: nil}}
	nets, err := ip.IPv4Nets(context.Background(), "enp9s9")
	if err != nil || len(nets) != 0 {
		t.Errorf("got (%v, %v), want empty", nets, err)
	}
}

func TestIPInspectorEnsureAddr(t *testing.T) {
	r := &recRunner{}
	ip := ipInspector{runner: r}
	if err := ip.EnsureAddr(context.Background(), "enp2s0", "10.77.0.1/24"); err != nil {
		t.Fatalf("EnsureAddr: %v", err)
	}
	want := []string{
		"ip addr replace 10.77.0.1/24 dev enp2s0",
		"ip link set enp2s0 up",
	}
	if len(r.calls) != len(want) {
		t.Fatalf("calls = %q, want %q", r.calls, want)
	}
	for i := range want {
		if r.calls[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, r.calls[i], want[i])
		}
	}
}

func TestIPInspectorEnsureAddrFailure(t *testing.T) {
	r := &recRunner{failOn: []string{"addr replace"}}
	ip := ipInspector{runner: r}
	err := ip.EnsureAddr(context.Background(), "enp2s0", "10.77.0.1/24")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "assigning 10.77.0.1/24 to enp2s0") {
		t.Errorf("error lacks context: %v", err)
	}
	if len(r.calls) != 1 {
		t.Errorf("must not bring the interface up after a failed replace: %q", r.calls)
	}
}

// --- natController --------------------------------------------------------------------

// newTestNAT builds a controller wired to a recording runner and a scripted
// ip_forward write (the real write needs root).
func newTestNAT(r *recRunner) (*natController, *[]string) {
	var fwd []string
	n := &natController{
		runner:        r,
		clusterCIDR:   "10.77.0.0/24",
		clusterIface:  "enp2s0",
		upstreamIface: "enp1s0",
		writeIPForward: func() error {
			fwd = append(fwd, "ip_forward")
			return nil
		},
	}
	return n, &fwd
}

func TestNatControllerSetupSequence(t *testing.T) {
	r := &recRunner{}
	n, _ := newTestNAT(r)
	if err := n.Setup(context.Background()); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	want := []string{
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
	if len(r.calls) != len(want) {
		t.Fatalf("got %d calls, want %d:\n%q", len(r.calls), len(want), r.calls)
	}
	for i := range want {
		if r.calls[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, r.calls[i], want[i])
		}
	}
	if !n.Active() {
		t.Error("Active() = false after Setup")
	}
}

func TestNatControllerSetupToleratesExistingChains(t *testing.T) {
	// Second boot: -N fails with the real iptables "already exists" error
	// (orphaned chain from a crashed previous run); Setup must flush and
	// continue to success.
	r := &recRunner{
		failOn: []string{"-N FASTFARM_POSTROUTING", "-N FASTFARM_FORWARD"},
		failErr: func(joined string) error {
			return errors.New("iptables v1.8.7 (nf_tables): " + joined + ": Chain already exists")
		},
	}
	n, _ := newTestNAT(r)
	if err := n.Setup(context.Background()); err != nil {
		t.Fatalf("Setup with existing chains: %v", err)
	}
	if !n.Active() {
		t.Error("Active() = false")
	}
	// Both chains were still flushed despite the tolerated -N failure.
	var flushes int
	for _, c := range r.calls {
		if strings.Contains(c, " -F FASTFARM_") {
			flushes++
		}
	}
	if flushes != 2 {
		t.Errorf("expected 2 chain flushes, got %d (%q)", flushes, r.calls)
	}
}

func TestNatControllerSetupIPForwardFailure(t *testing.T) {
	r := &recRunner{}
	n := &natController{
		runner:         r,
		clusterCIDR:    "10.77.0.0/24",
		clusterIface:   "enp2s0",
		upstreamIface:  "enp1s0",
		writeIPForward: func() error { return errors.New("permission denied") },
	}
	if err := n.Setup(context.Background()); err == nil {
		t.Fatal("expected ip_forward failure to abort Setup")
	}
	if len(r.calls) != 0 {
		t.Errorf("no iptables call may run before ip_forward succeeds: %q", r.calls)
	}
	if n.Active() {
		t.Error("Active() = true after failed Setup")
	}
}

func TestNatControllerSetupIptablesFailure(t *testing.T) {
	r := &recRunner{failOn: []string{"-j MASQUERADE"}}
	n, _ := newTestNAT(r)
	if err := n.Setup(context.Background()); err == nil {
		t.Fatal("expected MASQUERADE failure")
	}
	if n.Active() {
		t.Error("Active() = true after failed Setup")
	}
}

func TestNatControllerTearDownSequence(t *testing.T) {
	r := &recRunner{}
	n, _ := newTestNAT(r)
	if err := n.Setup(context.Background()); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	r.calls = nil // isolate the teardown calls
	n.TearDown(context.Background())
	want := []string{
		"iptables -t nat -D POSTROUTING -j FASTFARM_POSTROUTING",
		"iptables -t filter -D FORWARD -j FASTFARM_FORWARD",
		"iptables -t nat -F FASTFARM_POSTROUTING",
		"iptables -t nat -X FASTFARM_POSTROUTING",
		"iptables -t filter -F FASTFARM_FORWARD",
		"iptables -t filter -X FASTFARM_FORWARD",
	}
	if len(r.calls) != len(want) {
		t.Fatalf("got %d calls, want %d:\n%q", len(r.calls), len(want), r.calls)
	}
	for i := range want {
		if r.calls[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, r.calls[i], want[i])
		}
	}
	if n.Active() {
		t.Error("Active() = true after TearDown")
	}
}

func TestNatControllerTearDownBestEffort(t *testing.T) {
	// Every teardown step fails (e.g. chain already gone): TearDown must
	// still attempt all steps and never panic or report.
	r := &recRunner{failOn: []string{"iptables"}}
	n, _ := newTestNAT(r)
	n.TearDown(context.Background())
	if len(r.calls) != 6 {
		t.Errorf("expected all 6 teardown attempts, got %d: %q", len(r.calls), r.calls)
	}
	if n.Active() {
		t.Error("Active() = true after TearDown")
	}
}

func TestNatControllerTearDownWithoutSetup(t *testing.T) {
	r := &recRunner{}
	n, _ := newTestNAT(r)
	n.TearDown(context.Background()) // must be safe on a never-setup controller
	if len(r.calls) != 6 {
		t.Errorf("teardown still attempts removal, got %q", r.calls)
	}
}
