package dhcp

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
)

// nat.go owns the host-level network mutations of Head-Node Mode: the
// FF_DHCP_CIDR interface assignment (decision D3), the ip_forward toggle, and
// the dedicated FASTFARM_POSTROUTING / FASTFARM_FORWARD iptables chains
// (decision D6). Chains are created idempotently at every boot (flushing any
// orphaned rules from a crashed previous run) and torn down cleanly on
// container stop without touching Docker's or the host's own rules.

// Dedicated chain names (plan decision D6; docs/DHCP_GATEWAY.md §1.5).
const (
	NatChainName = "FASTFARM_POSTROUTING" // nat table: MASQUERADE cluster → upstream
	FwdChainName = "FASTFARM_FORWARD"     // filter table: cluster ↔ upstream ACCEPT
)

// ipForwardPath is the kernel switch NAT masquerade depends on.
const ipForwardPath = "/proc/sys/net/ipv4/ip_forward"

// ipInspector is the production Inspector: it shells out to `ip` via the
// injectable CommandRunner (decision D7).
type ipInspector struct{ runner CommandRunner }

// Compile-time contract check.
var _ Inspector = ipInspector{}

// DefaultRouteIface implements Inspector: parses `ip route show default`
// for the first "dev <iface>" token. "" (no error) when the host has no
// default route.
func (ip ipInspector) DefaultRouteIface(ctx context.Context) (string, error) {
	out, err := ip.runner.Output(ctx, "ip", "route", "show", "default")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(out))
	for i, f := range fields {
		if f == "dev" && i+1 < len(fields) {
			return fields[i+1], nil
		}
	}
	return "", nil
}

// IPv4Nets implements Inspector: parses `ip -o -4 addr show dev <iface>`
// lines of the shape "2: enp2s0 inet 10.77.0.1/24 brd …". Following the
// net.Interface.Addrs convention, each returned IPNet carries the host
// address in .IP (not the masked network); callers that need the network
// form mask it explicitly.
func (ip ipInspector) IPv4Nets(ctx context.Context, iface string) ([]*net.IPNet, error) {
	out, err := ip.runner.Output(ctx, "ip", "-o", "-4", "addr", "show", "dev", iface)
	if err != nil {
		return nil, err
	}
	var nets []*net.IPNet
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		for i, f := range fields {
			if f == "inet" && i+1 < len(fields) {
				if hostIP, n, err := net.ParseCIDR(fields[i+1]); err == nil {
					// net.ParseCIDR masks n.IP to the network address;
					// restore the host address so callers can read the
					// NIC's actual IP (gateway/upstream) off n.IP.
					n.IP = hostIP.To4()
					nets = append(nets, n)
				}
				break
			}
		}
	}
	return nets, nil
}

// EnsureAddr implements Inspector: `ip addr replace <cidr> dev <iface>` +
// `ip link set <iface> up` (idempotent — replace overwrites a stale address
// left by the host network manager, docs/DHCP_GATEWAY.md §3.3).
func (ip ipInspector) EnsureAddr(ctx context.Context, iface, cidr string) error {
	if err := ip.runner.Run(ctx, "ip", "addr", "replace", cidr, "dev", iface); err != nil {
		return fmt.Errorf("dhcp: assigning %s to %s: %w", cidr, iface, err)
	}
	if err := ip.runner.Run(ctx, "ip", "link", "set", iface, "up"); err != nil {
		return fmt.Errorf("dhcp: bringing %s up: %w", iface, err)
	}
	return nil
}

// natController manages the ip_forward toggle and the dedicated chains.
// clusterCIDR is the network-form subnet (e.g. "10.77.0.0/24").
type natController struct {
	runner        CommandRunner
	clusterCIDR   string
	clusterIface  string
	upstreamIface string
	// writeIPForward overrides the /proc write in tests (nil → real write).
	writeIPForward func() error
	active         bool
}

// Setup applies everything idempotently: ip_forward=1, then the MASQUERADE
// and FORWARD rules in the dedicated chains, each chain flushed first so a
// crashed previous run's orphaned rules cannot accumulate (plan §5 risk
// table). The FORWARD jump is inserted at position 1 so it is evaluated
// above Docker's FORWARD-policy-DROP machinery.
func (n *natController) Setup(ctx context.Context) error {
	if err := n.enableIPForward(); err != nil {
		return err
	}
	// nat table: dedicated MASQUERADE chain + jump from POSTROUTING.
	if err := n.ensureChain(ctx, "nat", NatChainName); err != nil {
		return err
	}
	if err := n.run(ctx, "iptables", "-t", "nat", "-A", NatChainName,
		"-s", n.clusterCIDR, "-o", n.upstreamIface, "-j", "MASQUERADE"); err != nil {
		return err
	}
	n.deleteJump(ctx, "nat", "POSTROUTING", NatChainName) // ignore: may not exist
	if err := n.run(ctx, "iptables", "-t", "nat", "-I", "POSTROUTING", "-j", NatChainName); err != nil {
		return err
	}
	// filter table: dedicated FORWARD chain. Egress (cluster → upstream) and
	// return/ingress (upstream → cluster, which also powers the §5 Option-B
	// laptop static-route access) both ACCEPT.
	if err := n.ensureChain(ctx, "filter", FwdChainName); err != nil {
		return err
	}
	if err := n.run(ctx, "iptables", "-t", "filter", "-A", FwdChainName,
		"-i", n.clusterIface, "-o", n.upstreamIface, "-j", "ACCEPT"); err != nil {
		return err
	}
	if err := n.run(ctx, "iptables", "-t", "filter", "-A", FwdChainName,
		"-o", n.clusterIface, "-d", n.clusterCIDR, "-j", "ACCEPT"); err != nil {
		return err
	}
	n.deleteJump(ctx, "filter", "FORWARD", FwdChainName) // ignore: may not exist
	if err := n.run(ctx, "iptables", "-t", "filter", "-I", "FORWARD", "1", "-j", FwdChainName); err != nil {
		return err
	}
	n.active = true
	return nil
}

// TearDown removes the jump rules, flushes, and deletes the dedicated
// chains — best-effort, in that order, so a partial failure still removes
// what it can. It never removes the cluster NIC address and never resets
// ip_forward (the address is idempotently re-asserted on the next start;
// ip_forward is host-wide state FastFarm must not own).
func (n *natController) TearDown(ctx context.Context) {
	n.deleteJump(ctx, "nat", "POSTROUTING", NatChainName)
	n.deleteJump(ctx, "filter", "FORWARD", FwdChainName)
	n.deleteChain(ctx, "nat", NatChainName)
	n.deleteChain(ctx, "filter", FwdChainName)
	n.active = false
}

// Active reports whether the chains are currently in place.
func (n *natController) Active() bool { return n.active }

// enableIPForward turns on kernel IPv4 forwarding (required for masquerade).
func (n *natController) enableIPForward() error {
	if n.writeIPForward != nil {
		return n.writeIPForward()
	}
	if err := os.WriteFile(ipForwardPath, []byte("1\n"), 0o644); err != nil {
		return fmt.Errorf("dhcp: enabling net.ipv4.ip_forward: %w", err)
	}
	return nil
}

// ensureChain creates the chain if absent and flushes it (idempotent; the
// -N "already exists" error is the expected second-boot path).
func (n *natController) ensureChain(ctx context.Context, table, chain string) error {
	if err := n.runner.Run(ctx, "iptables", "-t", table, "-N", chain); err != nil &&
		!strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("dhcp: creating iptables chain %s/%s: %w", table, chain, err)
	}
	return n.runner.Run(ctx, "iptables", "-t", table, "-F", chain)
}

// deleteJump removes a chain's jump rule (best-effort: the rule may not
// exist on first boot).
func (n *natController) deleteJump(ctx context.Context, table, parent, chain string) {
	_ = n.runner.Run(ctx, "iptables", "-t", table, "-D", parent, "-j", chain)
}

// deleteChain flushes and deletes a dedicated chain (best-effort).
func (n *natController) deleteChain(ctx context.Context, table, chain string) {
	_ = n.runner.Run(ctx, "iptables", "-t", table, "-F", chain)
	_ = n.runner.Run(ctx, "iptables", "-t", table, "-X", chain)
}

// run executes an iptables invocation, wrapping failures with context.
func (n *natController) run(ctx context.Context, name string, args ...string) error {
	if err := n.runner.Run(ctx, name, args...); err != nil {
		return fmt.Errorf("dhcp: iptables %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
