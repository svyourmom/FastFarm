package dhcp

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- RenderConf ----------------------------------------------------------------

// resolvedFixture is the canonical happy-path Resolve outcome used by the
// renderer and service suites: enp2s0 gateway 10.77.0.1 on 10.77.0.0/24,
// pool .50–.250, upstream enp1s0.
func resolvedFixture() *Resolved {
	_, subnet, _ := net.ParseCIDR("10.77.0.0/24")
	return &Resolved{
		Interface:     "enp2s0",
		Subnet:        subnet,
		GatewayIP:     net.ParseIP("10.77.0.1").To4(),
		PoolStart:     net.ParseIP("10.77.0.50").To4(),
		PoolEnd:       net.ParseIP("10.77.0.250").To4(),
		UpstreamIface: "enp1s0",
		UpstreamIP:    net.ParseIP("192.168.1.10").To4(),
		DNSServers:    []string{"1.1.1.1", "8.8.8.8"},
	}
}

func TestRenderConfGolden(t *testing.T) {
	got := RenderConf(resolvedFixture(), 12*time.Hour, "/data/dhcp/dnsmasq.leases")
	want := `# FastFarm managed dnsmasq configuration (Head-Node Mode).
# Generated at every startup — do not edit; changes are overwritten.
# See docs/DHCP_GATEWAY.md. TFTP is intentionally NOT enabled here:
# FastFarm's embedded Go TFTP server (:69) keeps serving the bootloaders.

interface=enp2s0
bind-interfaces
except-interface=lo
listen-address=10.77.0.1
port=53

no-resolv
server=1.1.1.1
server=8.8.8.8

dhcp-range=10.77.0.50,10.77.0.250,255.255.255.0,12h
dhcp-option=option:router,10.77.0.1
dhcp-option=option:dns-server,10.77.0.1

dhcp-leasefile=/data/dhcp/dnsmasq.leases

dhcp-match=set:ipxe,175
dhcp-match=set:efi-x86-64,option:client-arch,7
dhcp-match=set:efi-x86-64,option:client-arch,9
dhcp-match=set:efi-arm64,option:client-arch,11
dhcp-boot=tag:ipxe,autoexec.ipxe,,10.77.0.1
dhcp-boot=tag:!ipxe,tag:efi-x86-64,ipxe-x86_64.efi,,10.77.0.1
dhcp-boot=tag:!ipxe,tag:efi-arm64,ipxe-arm64.efi,,10.77.0.1
dhcp-boot=undionly.kpxe,,10.77.0.1
`
	if got != want {
		t.Errorf("RenderConf mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderConfNoDNS(t *testing.T) {
	res := resolvedFixture()
	res.DNSServers = nil
	got := RenderConf(res, DefaultLeaseTime, "/data/dhcp/dnsmasq.leases")
	if strings.Contains(got, "no-resolv") || strings.Contains(got, "server=") {
		t.Errorf("expected no resolver lines when DNSServers is empty:\n%s", got)
	}
	if !strings.Contains(got, "dhcp-range=10.77.0.50,10.77.0.250,255.255.255.0,12h\n") {
		t.Errorf("expected default 12h lease rendering:\n%s", got)
	}
}

func TestRenderConfNeverEnablesTFTP(t *testing.T) {
	// Decision D2: the embedded Go TFTP server keeps UDP/69; dnsmasq must
	// never enable its own TFTP (docs/MIXED_ARCH_PXE.md §3).
	got := RenderConf(resolvedFixture(), DefaultLeaseTime, "/x")
	if strings.Contains(got, "enable-tftp") {
		t.Errorf("dnsmasq conf must not enable TFTP:\n%s", got)
	}
}

func TestRenderConfDeterministic(t *testing.T) {
	res := resolvedFixture()
	a := RenderConf(res, 90*time.Minute, "/data/dhcp/dnsmasq.leases")
	b := RenderConf(res, 90*time.Minute, "/data/dhcp/dnsmasq.leases")
	if a != b {
		t.Errorf("RenderConf is not deterministic")
	}
	if !strings.Contains(a, "90m") {
		t.Errorf("expected 90m lease rendering, got:\n%s", a)
	}
}

func TestMaskToNetmask(t *testing.T) {
	_, n24, _ := net.ParseCIDR("10.77.0.0/24")
	if got := maskToNetmask(n24.Mask); got != "255.255.255.0" {
		t.Errorf("4-byte mask: got %q", got)
	}
	// IPv4-mapped 16-byte mask (net.ParseIP(...).DefaultMask() shape).
	mapped := net.IPMask{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00}
	if got := maskToNetmask(mapped); got != "255.255.255.0" {
		t.Errorf("mapped mask: got %q", got)
	}
}

// --- WriteConf ------------------------------------------------------------------

func TestWriteConf(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "dhcp")
	path, err := WriteConf(dir, "interface=enp2s0\n")
	if err != nil {
		t.Fatalf("WriteConf: %v", err)
	}
	if path != filepath.Join(dir, ConfFileName) {
		t.Errorf("path = %q, want %q", path, filepath.Join(dir, ConfFileName))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "interface=enp2s0\n" {
		t.Errorf("content = %q", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Errorf("file mode = %o, want 644", perm)
	}
}

// --- processSpawner --------------------------------------------------------------

// writeScript creates an executable shell script and returns its path; the
// script stands in for the dnsmasq binary in hermetic spawner tests.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fakednsmasq")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("writing fake binary: %v", err)
	}
	return path
}

// syncBuffer is a race-safe io.Writer for asserting log forwarding.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestProcessSpawnerSuccess(t *testing.T) {
	bin := writeScript(t, "exec sleep 30\n")
	logs := &syncBuffer{}
	s := newProcessSpawner(bin, "/nonexistent.conf", logs, 30*time.Millisecond)

	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !s.Running() {
		t.Fatal("Running() = false after successful Start")
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if s.Running() {
		t.Fatal("Running() = true after Stop")
	}
	// Stop is idempotent.
	if err := s.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	// Stop before Start is safe.
	fresh := newProcessSpawner(bin, "/nonexistent.conf", logs, 0)
	if err := fresh.Stop(); err != nil {
		t.Fatalf("Stop on never-started spawner: %v", err)
	}
}

func TestProcessSpawnerForwardsLogs(t *testing.T) {
	bin := writeScript(t, "echo dnsmasq-line-one\nexec sleep 30\n")
	logs := &syncBuffer{}
	s := newProcessSpawner(bin, "/nonexistent.conf", logs, 100*time.Millisecond)
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = s.Stop()
	if !strings.Contains(logs.String(), "dnsmasq-line-one") {
		t.Errorf("dnsmasq output not forwarded to logs: %q", logs.String())
	}
}

func TestProcessSpawnerEarlyExit(t *testing.T) {
	// A config error (port 53 busy, bad directive) kills dnsmasq within
	// milliseconds; Start must surface it with the captured output tail.
	bin := writeScript(t, "echo 'dnsmasq: operation not permitted' >&2\nexit 1\n")
	logs := &syncBuffer{}
	s := newProcessSpawner(bin, "/nonexistent.conf", logs, 200*time.Millisecond)
	err := s.Start()
	if err == nil {
		t.Fatal("Start succeeded despite immediate exit")
	}
	if !strings.Contains(err.Error(), "exited immediately") {
		t.Errorf("error lacks early-exit marker: %v", err)
	}
	if !strings.Contains(err.Error(), "operation not permitted") {
		t.Errorf("error lacks output tail: %v", err)
	}
	if s.Running() {
		t.Error("Running() = true after early exit")
	}
}

func TestProcessSpawnerMissingBinary(t *testing.T) {
	s := newProcessSpawner("/nonexistent/path/dnsmasq-xyz", "/x", nil, 0)
	if err := s.Start(); err == nil {
		t.Fatal("Start succeeded with missing binary")
	} else if !strings.Contains(err.Error(), "starting dnsmasq") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTailWriter(t *testing.T) {
	w := &tailWriter{max: 8}
	if _, err := w.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if got := w.String(); got != "23456789" {
		t.Errorf("tail = %q, want %q", got, "23456789")
	}
	if _, err := w.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	if got := w.String(); got != "456789ab" {
		t.Errorf("tail = %q, want %q", got, "456789ab")
	}
}

// --- ParseLeases ------------------------------------------------------------------

func TestParseLeasesMissingFile(t *testing.T) {
	leases, err := ParseLeases(filepath.Join(t.TempDir(), "dnsmasq.leases"), time.Now())
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	if len(leases) != 0 {
		t.Errorf("got %d leases, want 0", len(leases))
	}
}

func TestParseLeases(t *testing.T) {
	now := time.Unix(1500000000, 0)
	// dnsmasq lease format: <expiry-unix> <mac> <ip> <hostname> <*|client-id>
	content := `# comment line

1893456000 aa:bb:cc:dd:ee:ff 10.77.0.51 * *
1000000000 11:22:33:44:55:66 10.77.0.52 expired-host *
garbage without enough fields
notanumber aa:bb:cc:dd:ee:01 10.77.0.53 bad *
1500000000 cc:cc:cc:cc:cc:cc 10.77.0.99 boundary *
2000000000 de:ad:be:ef:00:01 10.77.0.54 * 01:de:ad:be:ef:00:01
2100000000 02:02:02:02:02:02 10.77.0.55 client-name 01:02:02:02:02:02
`
	path := filepath.Join(t.TempDir(), LeaseFileName)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	leases, err := ParseLeases(path, now)
	if err != nil {
		t.Fatalf("ParseLeases: %v", err)
	}
	if len(leases) != 3 {
		t.Fatalf("got %d leases, want 3: %+v", len(leases), leases)
	}

	// File order preserved; expired, malformed, non-numeric and
	// exactly-now boundary entries skipped.
	first := leases[0]
	if first.MAC != "aa:bb:cc:dd:ee:ff" || first.IP != "10.77.0.51" ||
		first.Hostname != "" || !first.ExpiresAt.Equal(time.Unix(1893456000, 0)) {
		t.Errorf("lease[0] = %+v", first)
	}
	// "*" hostname (nameless lease) → empty; trailing client-id ignored.
	second := leases[1]
	if second.MAC != "de:ad:be:ef:00:01" || second.IP != "10.77.0.54" ||
		second.Hostname != "" || !second.ExpiresAt.Equal(time.Unix(2000000000, 0)) {
		t.Errorf("lease[1] = %+v", second)
	}
	// A named lease keeps its hostname.
	third := leases[2]
	if third.MAC != "02:02:02:02:02:02" || third.IP != "10.77.0.55" ||
		third.Hostname != "client-name" || !third.ExpiresAt.Equal(time.Unix(2100000000, 0)) {
		t.Errorf("lease[2] = %+v", third)
	}
}
