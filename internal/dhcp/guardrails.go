package dhcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
)

// guardrails.go implements the five fail-closed safety guardrails of
// Head-Node Mode (docs/DHCP_GATEWAY.md §1, plan decision D5). Resolve runs
// them in a fixed order and returns a Resolved snapshot every later stage
// (CIDR assignment, NAT, dnsmasq, health) consumes — nothing here mutates
// the host, so the whole battery is unit-testable with fake seams.

// ConflictServer is a rogue DHCP server that answered the pre-flight
// DHCPDISCOVER probe on the cluster NIC.
type ConflictServer struct {
	IP  string // DHCPOFFER server identifier (option 54 / siaddr)
	MAC string // client hardware address echo, when present in the offer
}

// ConflictProber is the injectable surface for the 5-second pre-flight
// rogue-DHCP check (guardrail 4). The production implementation (probe_linux.go)
// opens an AF_PACKET SOCK_DGRAM socket bound strictly to iface so it works
// even on an unconfigured NIC; tests substitute fakes. Non-Linux builds fail
// closed (probe_stub.go).
type ConflictProber interface {
	// ProbeConflict sends one DHCPDISCOVER strictly out iface and waits up
	// to 5 seconds for a DHCPOFFER. It returns (nil, nil) when the wire is
	// quiet, the answering server when one responded, and an error when the
	// probe itself could not run (missing privileges, socket failure).
	ProbeConflict(ctx context.Context, iface string) (*ConflictServer, error)
}

// Inspector is the injectable surface for reading and assigning host
// interface addresses (decision D7). The production implementation shells
// out to `ip`; tests script canned output.
type Inspector interface {
	// DefaultRouteIface returns the interface carrying the host's default
	// route ("" when the host has none).
	DefaultRouteIface(ctx context.Context) (string, error)
	// IPv4Nets returns the IPv4 networks currently assigned to iface
	// (empty slice when the NIC has no address).
	IPv4Nets(ctx context.Context, iface string) ([]*net.IPNet, error)
	// EnsureAddr idempotently assigns cidr to iface (`ip addr replace` +
	// `ip link set up`).
	EnsureAddr(ctx context.Context, iface, cidr string) error
}

// CommandRunner is the injectable surface through which the gateway invokes
// external binaries (ip, iptables). It mirrors internal/builder.CommandRunner.
type CommandRunner interface {
	// Run executes name with args under ctx, discarding output.
	Run(ctx context.Context, name string, args ...string) error
	// Output executes name with args under ctx and returns combined
	// stdout+stderr output (partial output is still returned on failure).
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Compile-time assertion: the real runner satisfies the port.
var _ CommandRunner = ExecRunner{}

// ExecRunner is the production CommandRunner: it shells out via os/exec and
// kills the process when the context is cancelled. It holds no state and is
// safe for concurrent use. Mirrored from internal/builder rather than
// imported, keeping internal/dhcp free of cross-adapter dependencies (D7).
type ExecRunner struct{}

// Run implements CommandRunner.Run.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if err := cmd.Run(); err != nil {
		return commandError(name, args, err)
	}
	return nil
}

// Output implements CommandRunner.Output.
func (ExecRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, commandError(name, args, err)
	}
	return out, nil
}

// commandError renders a uniform, wrapped error so logs name the exact
// invocation that failed.
func commandError(name string, args []string, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("dhcp: required binary %q not found in PATH: %w", name, err)
	}
	return fmt.Errorf("dhcp: %s %s: %w", name, strings.Join(args, " "), err)
}

// Resolved is the outcome of a successful guardrail battery: every concrete
// value the gateway needs, frozen before the first host mutation.
type Resolved struct {
	// Interface is the cluster NIC (FF_DHCP_INTERFACE).
	Interface string
	// Subnet is the cluster subnet (from FF_DHCP_CIDR or the NIC's
	// existing IPv4).
	Subnet *net.IPNet
	// GatewayIP is the head node's cluster-NIC address (subnet base when
	// FF_DHCP_CIDR is set).
	GatewayIP net.IP
	// CIDR is the exact address/prefix to assign when FF_DHCP_CIDR was set
	// ("" when the existing NIC address is reused — no assignment needed).
	CIDR string
	// AssignCIDR reports whether EnsureAddr must run (FF_DHCP_CIDR set).
	AssignCIDR bool
	// PoolStart / PoolEnd are the validated DHCP pool bounds.
	PoolStart net.IP
	PoolEnd   net.IP
	// UpstreamIface / UpstreamIP are the NAT egress NIC and its IPv4.
	UpstreamIface string
	UpstreamIP    net.IP
	// DNSServers are the resolvers dnsmasq forwards to.
	DNSServers []string
}

// Resolve runs the guardrail battery in the frozen order and returns the
// resolved gateway configuration. Order (plan Track A):
//
//  1. interface required (FF_DHCP_INTERFACE non-empty)
//  2. default-route refusal (unless FF_DHCP_ALLOW_DEFAULT_ROUTE)
//  3. upstream resolution (explicit FF_DHCP_UPSTREAM or default-route NIC;
//     must differ from the DHCP interface when NAT is on)
//  4. cluster IP resolution (FF_DHCP_CIDR or the NIC's existing IPv4)
//  5. subnet overlap refusal (cluster subnet vs every upstream IPv4)
//  6. range validation (defaults .50–.250 for /24; bounds inside subnet,
//     ordered, ≠ gateway)
//  7. conflict probe (5 s DHCPDISCOVER, unless FF_DHCP_SKIP_CONFLICT_CHECK)
//
// The exact error strings for 1, 2, 5 and 7 are user-facing (they appear in
// docs/DHCP_GATEWAY.md §7 troubleshooting) and must not change.
func Resolve(ctx context.Context, cfg Config, insp Inspector, prober ConflictProber) (*Resolved, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	// 1. Explicit interface required — never auto-detected.
	if cfg.Interface == "" {
		return nil, errors.New("FF_DHCP_INTERFACE is required when FF_DHCP_ENABLED=true")
	}

	// 2. Default-route refusal.
	defRoute, err := insp.DefaultRouteIface(ctx)
	if err != nil {
		return nil, fmt.Errorf("dhcp: reading default route: %w", err)
	}
	if defRoute != "" && defRoute == cfg.Interface && !cfg.AllowDefaultRoute {
		return nil, fmt.Errorf("refusing to run DHCP on default-route interface %s", cfg.Interface)
	}

	// 3. Upstream resolution (optional when NAT is off on a truly airgapped
	// host with no default route).
	upstreamIface, err := resolveUpstream(ctx, cfg, insp, defRoute)
	if err != nil {
		return nil, err
	}
	var (
		upstreamIP net.IP
		upNets     []*net.IPNet
	)
	if upstreamIface != "" {
		upNets, err = insp.IPv4Nets(ctx, upstreamIface)
		if err != nil {
			return nil, fmt.Errorf("dhcp: reading addresses on %s: %w", upstreamIface, err)
		}
		if len(upNets) > 0 {
			upstreamIP = upNets[0].IP
		}
	}

	// 4. Cluster IP resolution.
	res, err := resolveClusterIP(ctx, cfg, insp)
	if err != nil {
		return nil, err
	}
	res.UpstreamIface = upstreamIface
	res.UpstreamIP = upstreamIP

	// 5. Subnet overlap refusal (only meaningful when upstream has an IPv4;
	// with NAT off an address-less upstream is allowed).
	if len(upNets) > 0 {
		for _, up := range upNets {
			if networksOverlap(res.Subnet, up) {
				return nil, fmt.Errorf("cluster subnet %s overlaps upstream %s", res.Subnet, upstreamIface)
			}
		}
	} else if cfg.NAT {
		return nil, fmt.Errorf("dhcp: upstream interface %s has no IPv4 address (required when FF_DHCP_NAT=true)", upstreamIface)
	}

	// 6. Range validation.
	if err := resolveRange(cfg, res); err != nil {
		return nil, err
	}

	// 7. Pre-flight rogue-DHCP conflict probe.
	if !cfg.SkipConflictCheck {
		conflict, err := prober.ProbeConflict(ctx, cfg.Interface)
		if err != nil {
			return nil, fmt.Errorf("dhcp: conflict probe on %s: %w", cfg.Interface, err)
		}
		if conflict != nil {
			return nil, fmt.Errorf("existing DHCP server detected on %s (server=%s)", cfg.Interface, conflict.IP)
		}
	}

	res.DNSServers = cfg.DNSServers
	return res, nil
}

// resolveUpstream picks the NAT egress NIC: explicit FF_DHCP_UPSTREAM wins,
// else the host's default-route interface. When NAT is on the upstream must
// differ from the DHCP interface (a single NIC cannot masquerade to itself).
func resolveUpstream(ctx context.Context, cfg Config, insp Inspector, defRoute string) (string, error) {
	iface := cfg.Upstream
	if iface == "" {
		iface = defRoute
	}
	if iface == "" {
		if !cfg.NAT {
			return "", nil // airgapped lab with no default route and NAT off
		}
		return "", errors.New("dhcp: cannot resolve upstream interface: host has no default route (set FF_DHCP_UPSTREAM)")
	}
	if cfg.NAT && iface == cfg.Interface {
		return "", fmt.Errorf("dhcp: FF_DHCP_UPSTREAM (%s) must differ from FF_DHCP_INTERFACE when FF_DHCP_NAT=true", iface)
	}
	return iface, nil
}

// resolveClusterIP derives the cluster subnet + gateway from FF_DHCP_CIDR
// (assignment required) or from the NIC's existing IPv4 (reuse).
func resolveClusterIP(ctx context.Context, cfg Config, insp Inspector) (*Resolved, error) {
	res := &Resolved{Interface: cfg.Interface}
	if cfg.CIDR != "" {
		ip, subnet, err := net.ParseCIDR(cfg.CIDR)
		if err != nil {
			return nil, fmt.Errorf("dhcp: invalid FF_DHCP_CIDR %q: %w", cfg.CIDR, err)
		}
		v4 := ip.To4()
		if v4 == nil {
			return nil, fmt.Errorf("dhcp: FF_DHCP_CIDR %q is not IPv4", cfg.CIDR)
		}
		res.Subnet = subnet
		res.GatewayIP = v4
		res.CIDR = cfg.CIDR
		res.AssignCIDR = true
		return res, nil
	}
	nets, err := insp.IPv4Nets(ctx, cfg.Interface)
	if err != nil {
		return nil, fmt.Errorf("dhcp: reading addresses on %s: %w", cfg.Interface, err)
	}
	if len(nets) == 0 {
		return nil, fmt.Errorf("dhcp: interface %s has no IPv4 address; set FF_DHCP_CIDR (e.g. 10.77.0.1/24)", cfg.Interface)
	}
	// IPv4Nets carries the host address in .IP (net.Interface.Addrs
	// convention): the gateway is that address, the cluster subnet is its
	// masked network form.
	res.Subnet = &net.IPNet{IP: nets[0].IP.Mask(nets[0].Mask), Mask: nets[0].Mask}
	res.GatewayIP = nets[0].IP.To4()
	return res, nil
}

// resolveRange fills the pool bounds: the configured FF_DHCP_RANGE_START/END
// when both are set (validated), else DefaultPool's subnet .50–.250 default.
func resolveRange(cfg Config, res *Resolved) error {
	var (
		start, end net.IP
		err        error
	)
	if cfg.RangeStart != "" || cfg.RangeEnd != "" {
		if cfg.RangeStart == "" || cfg.RangeEnd == "" {
			return errors.New("dhcp: FF_DHCP_RANGE_START and FF_DHCP_RANGE_END must be set together")
		}
		start = net.ParseIP(cfg.RangeStart).To4()
		if start == nil {
			return fmt.Errorf("dhcp: invalid FF_DHCP_RANGE_START %q", cfg.RangeStart)
		}
		end = net.ParseIP(cfg.RangeEnd).To4()
		if end == nil {
			return fmt.Errorf("dhcp: invalid FF_DHCP_RANGE_END %q", cfg.RangeEnd)
		}
	} else {
		start, end, err = DefaultPool(res.Subnet)
		if err != nil {
			return err
		}
	}
	if err := validateRange(start, end, res.GatewayIP, res.Subnet); err != nil {
		return err
	}
	res.PoolStart, res.PoolEnd = start, end
	return nil
}
