package dhcp

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// service.go is the Head-Node Mode orchestrator: it runs the guardrail
// battery (guardrails.go), assigns the cluster NIC address, raises the
// dedicated NAT chains, supervises the managed dnsmasq subprocess
// (dnsmasq.go), and reports everything through core.DHCPHealthProvider —
// embedded in the PXE health payload under the `dhcp` key (there is no
// separate /api/v1/dhcp endpoint).

// Service is the built-in DHCP/DNS/NAT gateway. A Service only exists when
// FF_DHCP_ENABLED=true; Start() failure is fatal for the process (cmd/fastfarm
// exits), so Health() normally reports "active".
type Service struct {
	cfg            Config
	runner         CommandRunner
	insp           Inspector
	prober         ConflictProber
	logs           io.Writer
	spawnFn        func(confPath string, logs io.Writer) DnsmasqSpawner
	writeIPForward func() error
	now            func() time.Time

	res   *Resolved // frozen guardrail outcome (nil before a successful Start)
	spawn DnsmasqSpawner
	nat   *natController

	mu     sync.Mutex
	closed bool
}

// Deps carries the injectable seams (decision D7). Every nil field falls
// back to its production implementation, so cmd/fastfarm can build the whole
// gateway from a Config alone while tests script each seam.
type Deps struct {
	// Runner executes ip/iptables invocations (nil → ExecRunner{}).
	Runner CommandRunner
	// Inspector reads and assigns interface addresses (nil → ipInspector
	// over Runner).
	Inspector Inspector
	// Prober runs the guardrail-4 conflict check (nil → defaultProber():
	// SO_BINDTODEVICE probe on Linux, fail-closed stub elsewhere).
	Prober ConflictProber
	// Logs receives every dnsmasq output line (cmd/fastfarm passes the
	// logring; nil → io.Discard).
	Logs io.Writer
	// Spawn builds the dnsmasq supervisor for the given config path
	// (nil → the production processSpawner running the dnsmasq binary).
	Spawn func(confPath string, logs io.Writer) DnsmasqSpawner
	// WriteIPForward overrides the /proc/sys/net/ipv4/ip_forward write during
	// NAT setup (nil → the real privileged write; tests script it so the NAT
	// lifecycle runs unprivileged).
	WriteIPForward func() error
	// Now backs lease-expiry filtering (nil → time.Now).
	Now func() time.Time
}

// New builds a Service from cfg and deps without touching the host; call
// Start to run the guardrails and bring the gateway up.
func New(cfg Config, deps Deps) *Service {
	if deps.Logs == nil {
		deps.Logs = io.Discard
	}
	if deps.Spawn == nil {
		deps.Spawn = func(confPath string, logs io.Writer) DnsmasqSpawner {
			return newProcessSpawner("dnsmasq", confPath, logs, 0)
		}
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	s := &Service{cfg: cfg, logs: deps.Logs, spawnFn: deps.Spawn, writeIPForward: deps.WriteIPForward, now: deps.Now}
	if deps.Runner != nil {
		s.runner = deps.Runner
	} else {
		s.runner = ExecRunner{}
	}
	if deps.Inspector != nil {
		s.insp = deps.Inspector
	} else {
		s.insp = ipInspector{runner: s.runner}
	}
	if deps.Prober != nil {
		s.prober = deps.Prober
	} else {
		s.prober = defaultProber()
	}
	return s
}

// Compile-time contract check: Service implements the frozen health port.
var _ core.DHCPHealthProvider = (*Service)(nil)

// confDir is <DataDir>/dhcp (docs/DHCP_GATEWAY.md §4).
func (s *Service) confDir() string { return filepath.Join(s.cfg.DataDir, dhcpDir) }

// leaseFilePath is the persistent dnsmasq lease file.
func (s *Service) leaseFilePath() string { return filepath.Join(s.confDir(), LeaseFileName) }

// Start runs the guardrail battery and brings the gateway up, in the frozen
// order: resolve (guardrails) → CIDR assignment → NAT chains → conf render +
// dnsmasq spawn. Any failure after the NAT chains are up rolls them back
// best-effort; the cluster NIC address and ip_forward are host state FastFarm
// deliberately leaves in place (idempotently re-asserted next start).
func (s *Service) Start(ctx context.Context) error {
	res, err := Resolve(ctx, s.cfg, s.insp, s.prober)
	if err != nil {
		return err // guardrail failure: nothing has been mutated yet
	}
	s.mu.Lock()
	s.res = res
	s.mu.Unlock()

	// Decision D3: assign FF_DHCP_CIDR when configured (idempotent replace).
	if res.AssignCIDR {
		if err := s.insp.EnsureAddr(ctx, res.Interface, res.CIDR); err != nil {
			return err
		}
	}

	// Decision D6: ip_forward + dedicated NAT chains (before dnsmasq so a
	// dnsmasq failure can roll them back).
	if s.cfg.NAT {
		nat := &natController{
			runner:         s.runner,
			clusterCIDR:    res.Subnet.String(),
			clusterIface:   res.Interface,
			upstreamIface:  res.UpstreamIface,
			writeIPForward: s.writeIPForward,
		}
		if err := nat.Setup(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		s.nat = nat
		s.mu.Unlock()
	}

	// Render the config and spawn dnsmasq (decision D2).
	conf := RenderConf(res, s.cfg.LeaseTime, s.leaseFilePath())
	confPath, err := WriteConf(s.confDir(), conf)
	if err != nil {
		s.rollbackNAT(context.Background())
		return err
	}
	spawn := s.spawnFn(confPath, s.logs)
	if err := spawn.Start(); err != nil {
		s.rollbackNAT(context.Background())
		return err
	}

	s.mu.Lock()
	s.spawn = spawn
	s.mu.Unlock()
	return nil
}

// Close tears the gateway down: stops dnsmasq (graceful SIGTERM so it flushes
// its lease file) and removes the dedicated NAT chains. It never removes the
// cluster NIC address and never resets ip_forward. Idempotent.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	spawn := s.spawn
	s.mu.Unlock()

	var firstErr error
	if spawn != nil {
		if err := spawn.Stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.rollbackNAT(ctx)
	return firstErr
}

// rollbackNAT tears the NAT chains down best-effort (used on post-NAT Start
// failures and by Close).
func (s *Service) rollbackNAT(ctx context.Context) {
	s.mu.Lock()
	nat := s.nat
	s.nat = nil
	s.mu.Unlock()
	if nat != nil {
		nat.TearDown(ctx)
	}
}

// Info returns the frozen guardrail outcome (nil before a successful Start).
// cmd/fastfarm uses it for the Head-Node startup banner and to route the PXE
// next-server / FF_SERVER to the cluster NIC IP (decision D4).
func (s *Service) Info() *Resolved {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.res
}

// ClusterIP returns the head node's cluster-NIC address as a string ("" when
// the gateway has not started successfully).
func (s *Service) ClusterIP() string {
	s.mu.Lock()
	res := s.res
	s.mu.Unlock()
	if res == nil || res.GatewayIP == nil {
		return ""
	}
	return res.GatewayIP.String()
}

// Health implements core.DHCPHealthProvider. It never blocks on subprocess
// I/O: the spawner state is an in-memory flag and leases come from a plain
// file read. A dnsmasq that died after startup downgrades the status to
// "error" instead of failing the whole health endpoint.
func (s *Service) Health() *core.DHCPHealthDTO {
	s.mu.Lock()
	res, spawn, nat := s.res, s.spawn, s.nat
	s.mu.Unlock()

	d := &core.DHCPHealthDTO{
		Enabled:    true,
		LeaseTime:  FormatLeaseTime(s.cfg.LeaseTime),
		NATEnabled: s.cfg.NAT,
	}
	if res != nil {
		d.Interface = res.Interface
		d.CIDR = cidrString(res.GatewayIP, res.Subnet)
		d.RangeStart = res.PoolStart.String()
		d.RangeEnd = res.PoolEnd.String()
		d.UpstreamIface = res.UpstreamIface
		if res.UpstreamIP != nil {
			d.UpstreamIP = res.UpstreamIP.String()
		}
		d.DNSAddress = res.GatewayIP.String() + ":53"
	}

	if spawn != nil && spawn.Running() {
		d.Status = "active"
	} else {
		d.Status = "error"
		d.Error = "dnsmasq process is not running"
	}

	switch {
	case !s.cfg.NAT:
		d.NATStatus = "disabled"
	case nat != nil && nat.Active():
		d.NATStatus = "active"
	default:
		d.NATStatus = "error"
	}

	if leases, err := ParseLeases(s.leaseFilePath(), s.now()); err == nil {
		d.LeaseCount = len(leases)
		d.Leases = leases
	}
	return d
}

// cidrString renders "<ip>/<prefix>" (e.g. 10.77.0.1/24) from the gateway
// address and the subnet mask.
func cidrString(ip net.IP, subnet *net.IPNet) string {
	if ip == nil || subnet == nil {
		return ""
	}
	ones, _ := subnet.Mask.Size()
	return fmt.Sprintf("%s/%d", ip, ones)
}
