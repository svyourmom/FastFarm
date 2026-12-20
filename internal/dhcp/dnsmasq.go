package dhcp

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// dnsmasq.go owns everything around the managed dnsmasq subprocess
// (decision D2): the deterministic configuration renderer (RFC 4578 Option 93
// mixed-arch rules matching docs/MIXED_ARCH_PXE.md §3 and the live snippet in
// web/src/pages/PxePage.tsx), process supervision with log forwarding to the
// logring, and the persistent lease-file parser.

// earlyExitDelay is how long Start() waits after spawning dnsmasq before
// declaring success: a config error (port 53 busy, bad directive) kills
// dnsmasq within milliseconds, and surfacing it here turns a silent failure
// into a fatal startup error (docs/DHCP_GATEWAY.md §7).
const earlyExitDelay = 300 * time.Millisecond

// stopGrace is how long Stop() waits for a SIGTERM-graceful dnsmasq to flush
// its lease file before resorting to SIGKILL.
const stopGrace = 5 * time.Second

// tailLimit bounds the output buffer kept for early-exit error diagnostics.
const tailLimit = 4096

// RenderConf renders the complete dnsmasq configuration for a resolved
// gateway. Output is deterministic (fixed section order, no timestamps) so
// tests can compare it byte-for-byte. TFTP is deliberately NOT enabled:
// FastFarm's embedded Go TFTP server keeps UDP/69 so every RRQ/OACK stays in
// the Live PXE Activity Feed and /logs (decision D2).
func RenderConf(res *Resolved, leaseTime time.Duration, leaseFile string) string {
	var b strings.Builder
	b.WriteString("# FastFarm managed dnsmasq configuration (Head-Node Mode).\n")
	b.WriteString("# Generated at every startup — do not edit; changes are overwritten.\n")
	b.WriteString("# See docs/DHCP_GATEWAY.md. TFTP is intentionally NOT enabled here:\n")
	b.WriteString("# FastFarm's embedded Go TFTP server (:69) keeps serving the bootloaders.\n")
	b.WriteString("\n")

	// Binding (guardrail 5): strict interface pinning; never touches the
	// management/upstream NIC or host systemd-resolved (127.0.0.53:53).
	fmt.Fprintf(&b, "interface=%s\n", res.Interface)
	b.WriteString("bind-interfaces\n")
	b.WriteString("except-interface=lo\n")
	fmt.Fprintf(&b, "listen-address=%s\n", res.GatewayIP)
	b.WriteString("port=53\n")
	b.WriteString("\n")

	// DNS forwarding: explicit upstream resolvers when configured; with none,
	// dnsmasq falls back to its default (host resolv.conf) behaviour.
	if len(res.DNSServers) > 0 {
		b.WriteString("no-resolv\n")
		for _, s := range res.DNSServers {
			fmt.Fprintf(&b, "server=%s\n", s)
		}
		b.WriteString("\n")
	}

	// DHCPv4 pool + per-client options: gateway and DNS both point at the
	// head node's cluster-NIC address.
	fmt.Fprintf(&b, "dhcp-range=%s,%s,%s,%s\n",
		res.PoolStart, res.PoolEnd, maskToNetmask(res.Subnet.Mask), FormatLeaseTime(leaseTime))
	fmt.Fprintf(&b, "dhcp-option=option:router,%s\n", res.GatewayIP)
	fmt.Fprintf(&b, "dhcp-option=option:dns-server,%s\n", res.GatewayIP)
	b.WriteString("\n")

	// Persistent leases (docs/DHCP_GATEWAY.md §4: /data/dhcp/dnsmasq.leases).
	fmt.Fprintf(&b, "dhcp-leasefile=%s\n", leaseFile)
	b.WriteString("\n")

	// RFC 4578 Option 93 mixed-arch PXE + Option 175 iPXE loop-breaker
	// (docs/MIXED_ARCH_PXE.md §3). Legacy BIOS undionly.kpxe does NOT auto-load
	// autoexec.ipxe from TFTP the way UEFI ipxe.efi does; handing autoexec.ipxe
	// to any client carrying Option 175 breaks the infinite chainload loop on
	// Legacy BIOS while keeping the tagged rules mutually exclusive. The
	// dhcp-boot server address (4th field) is the cluster NIC IP so PXE
	// clients TFTP to the head node, never the upstream NIC (decision D4).
	b.WriteString("dhcp-match=set:ipxe,175\n")
	b.WriteString("dhcp-match=set:efi-x86-64,option:client-arch,7\n")
	b.WriteString("dhcp-match=set:efi-x86-64,option:client-arch,9\n")
	b.WriteString("dhcp-match=set:efi-arm64,option:client-arch,11\n")
	fmt.Fprintf(&b, "dhcp-boot=tag:ipxe,%s,,%s\n", BootfileAutoexec, res.GatewayIP)
	fmt.Fprintf(&b, "dhcp-boot=tag:!ipxe,tag:efi-x86-64,%s,,%s\n", BootfileUEFIX86, res.GatewayIP)
	fmt.Fprintf(&b, "dhcp-boot=tag:!ipxe,tag:efi-arm64,%s,,%s\n", BootfileUEFIARM, res.GatewayIP)
	fmt.Fprintf(&b, "dhcp-boot=%s,,%s\n", BootfileBIOS, res.GatewayIP)
	return b.String()
}

// maskToNetmask renders an IPNet mask as dotted-quad (dnsmasq's dhcp-range
// netmask argument): 0xffffff00 → "255.255.255.0".
func maskToNetmask(m net.IPMask) string {
	if len(m) == 16 { // IPv4-mapped IPv6 mask: low 4 bytes are the mask.
		m = m[12:]
	}
	return fmt.Sprintf("%d.%d.%d.%d", m[0], m[1], m[2], m[3])
}

// WriteConf writes the rendered config to <dir>/<ConfFileName> (0644),
// creating dir when needed.
func WriteConf(dir, content string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("dhcp: creating %s: %w", dir, err)
	}
	path := filepath.Join(dir, ConfFileName)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("dhcp: writing %s: %w", path, err)
	}
	return path, nil
}

// DnsmasqSpawner is the injectable supervision surface (decision D7). The
// production implementation is processSpawner; tests substitute fakes that
// script success, immediate exit, or crash-after-start.
type DnsmasqSpawner interface {
	// Start spawns dnsmasq in the foreground and waits earlyExitDelay to
	// catch immediate config failures. It returns a non-nil error only when
	// the process could not start or died within the detection window.
	Start() error
	// Stop terminates the process (SIGTERM, then SIGKILL after stopGrace)
	// and reaps it. Idempotent; safe to call when never started.
	Stop() error
	// Running reports whether the process is currently alive.
	Running() bool
}

// Compile-time contract check.
var _ DnsmasqSpawner = (*processSpawner)(nil)

// processSpawner is the production DnsmasqSpawner: it runs
// `dnsmasq --keep-in-foreground --conf-file=<path>` and forwards all output
// to the logring (via io.Writer) while keeping a bounded tail for error
// diagnostics.
type processSpawner struct {
	bin       string
	confPath  string
	logs      io.Writer
	earlyExit time.Duration

	mu    sync.Mutex
	cmd   *exec.Cmd
	done  chan error
	alive bool
}

// newProcessSpawner builds a spawner for the given binary and config file.
// logs receives every dnsmasq stdout/stderr line (cmd/fastfarm passes the
// logring); earlyExit overrides the detection delay when non-zero (tests).
func newProcessSpawner(bin, confPath string, logs io.Writer, earlyExit time.Duration) *processSpawner {
	if earlyExit <= 0 {
		earlyExit = earlyExitDelay
	}
	return &processSpawner{bin: bin, confPath: confPath, logs: logs, earlyExit: earlyExit}
}

// Start implements DnsmasqSpawner.Start.
func (s *processSpawner) Start() error {
	cmd := exec.Command(s.bin, "--keep-in-foreground", "--conf-file="+s.confPath)
	tail := &tailWriter{max: tailLimit}
	cmd.Stdout = io.MultiWriter(s.logs, tail)
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("dhcp: starting dnsmasq: %w", err)
	}
	done := make(chan error, 1)
	s.mu.Lock()
	s.cmd, s.done, s.alive = cmd, done, true
	s.mu.Unlock()

	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.alive = false
		s.mu.Unlock()
		done <- err
	}()

	select {
	case err := <-done:
		// Died within the detection window — almost always a config error
		// (port 53 busy, bad directive). Surface the captured tail.
		return fmt.Errorf("dhcp: dnsmasq exited immediately: %w (output: %s)", err, strings.TrimSpace(tail.String()))
	case <-time.After(s.earlyExit):
		return nil
	}
}

// Stop implements DnsmasqSpawner.Stop: SIGTERM (dnsmasq flushes its lease
// file on graceful shutdown), SIGKILL after stopGrace.
func (s *processSpawner) Stop() error {
	s.mu.Lock()
	cmd, done := s.cmd, s.done
	s.cmd, s.alive = nil, false
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return nil
	case <-time.After(stopGrace):
		_ = cmd.Process.Kill()
		<-done
		return nil
	}
}

// Running implements DnsmasqSpawner.Running.
func (s *processSpawner) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive
}

// tailWriter keeps the last max bytes written to it (for early-exit error
// diagnostics) without unbounded growth.
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.max {
		w.buf = w.buf[len(w.buf)-w.max:]
	}
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}

// ParseLeases reads the persistent dnsmasq lease file and returns the active
// (unexpired) leases in file order. Line format (dnsmasq man):
//
//	<expiry-unix> <mac> <ip> <hostname> <*|client-id>
//
// Expired entries and malformed lines are skipped; a missing file (no lease
// handed out yet) yields an empty slice with no error.
func ParseLeases(path string, now time.Time) ([]core.DHCPLeaseDTO, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var leases []core.DHCPLeaseDTO
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		expiry, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			continue
		}
		expiresAt := time.Unix(expiry, 0)
		if !expiresAt.After(now) {
			continue // expired lease
		}
		hostname := f[3]
		if hostname == "*" {
			hostname = "" // dnsmasq writes "*" for nameless leases
		}
		leases = append(leases, core.DHCPLeaseDTO{
			MAC:       f[1],
			IP:        f[2],
			Hostname:  hostname,
			ExpiresAt: expiresAt,
		})
	}
	return leases, nil
}
