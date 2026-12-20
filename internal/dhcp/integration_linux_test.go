//go:build linux && integration

package dhcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// integration_linux_test.go exercises Head-Node Mode against the real Linux
// kernel, iproute2, iptables, and dnsmasq binaries inside a disposable
// network namespace (docs/PLANS/ci-heavy-e2e.md Track A).
//
// Run on Linux as root inside an isolated netns:
//
//	sudo unshare -n env FF_RUN_NETNS_TESTS=1 \
//	    go test -v -race -tags=integration ./internal/dhcp/...

func requireNetnsEnv(t *testing.T) {
	t.Helper()
	if os.Getenv("FF_RUN_NETNS_TESTS") != "1" {
		t.Skip("set FF_RUN_NETNS_TESTS=1 inside `sudo unshare -n` to run real Linux netns tests")
	}
	if os.Geteuid() != 0 {
		t.Skip("must run as root inside an isolated network namespace")
	}
	for _, bin := range []string{"ip", "iptables", "iptables-save", "dnsmasq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("required binary %q not found in PATH: %v", bin, err)
		}
	}
	// A fresh `unshare -n` starts with loopback DOWN.
	mustRunCmd(t, "ip", "link", "set", "lo", "up")
}

func mustRunCmd(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("command failed: %s %s: %v\noutput:\n%s", name, strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func bestEffortCmd(name string, args ...string) {
	_ = exec.Command(name, args...).Run()
}

// setupVeth creates a connected veth pair (a <-> b) and brings both ends UP,
// registering deletion on test cleanup.
func setupVeth(t *testing.T, a, b string) {
	t.Helper()
	bestEffortCmd("ip", "link", "del", a)
	mustRunCmd(t, "ip", "link", "add", a, "type", "veth", "peer", "name", b)
	mustRunCmd(t, "ip", "link", "set", a, "up")
	mustRunCmd(t, "ip", "link", "set", b, "up")
	t.Cleanup(func() {
		bestEffortCmd("ip", "link", "del", a)
	})
}

// setupUpstream creates wan0 (10.99.0.2/24) <-> wan1 (10.99.0.1/24) with a
// default route pointing out wan0.
func setupUpstream(t *testing.T) {
	t.Helper()
	setupVeth(t, "wan0", "wan1")
	mustRunCmd(t, "ip", "addr", "replace", "10.99.0.2/24", "dev", "wan0")
	mustRunCmd(t, "ip", "addr", "replace", "10.99.0.1/24", "dev", "wan1")
	mustRunCmd(t, "ip", "route", "replace", "default", "via", "10.99.0.1", "dev", "wan0")
	t.Cleanup(func() {
		bestEffortCmd("ip", "route", "del", "default")
	})
}

func iptablesSave(t *testing.T) string {
	t.Helper()
	return mustRunCmd(t, "iptables-save")
}

func TestNetns_HeadNodeLifecycle_UnconfiguredNIC(t *testing.T) {
	requireNetnsEnv(t)
	setupUpstream(t)
	// Cluster NIC intentionally has NO IPv4 address yet: FastFarm must run
	// its full guardrail battery (including the pre-flight conflict probe,
	// plan D7), assign FF_DHCP_CIDR, raise NAT chains, start dnsmasq, and
	// tear everything down cleanly on Close().
	setupVeth(t, "cl0", "cl1")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var logs syncBuffer
	svc := New(Config{
		Interface: "cl0",
		CIDR:      "10.77.0.1/24",
		LeaseTime: DefaultLeaseTime,
		NAT:       true,
		DataDir:   t.TempDir(),
	}, Deps{Logs: &logs})

	if err := svc.Start(ctx); err != nil {
		t.Fatalf("Service.Start failed on unconfigured NIC cl0: %v\nlogs:\n%s", err, logs.String())
	}
	t.Cleanup(func() { _ = svc.Close() })

	// 1. Verify CIDR was assigned to cl0.
	addrs := mustRunCmd(t, "ip", "-4", "addr", "show", "dev", "cl0")
	if !strings.Contains(addrs, "10.77.0.1/24") {
		t.Fatalf("expected 10.77.0.1/24 on cl0, got:\n%s", addrs)
	}

	// 2. Verify Health() snapshot matches active 2-NIC Head-Node Mode.
	h := svc.Health()
	if !h.Enabled || h.Status != "active" {
		t.Fatalf("expected active DHCP health, got %+v\nlogs:\n%s", h, logs.String())
	}
	if !h.NATEnabled || h.NATStatus != "active" {
		t.Fatalf("expected active NAT health, got %+v", h)
	}
	if h.UpstreamIface != "wan0" || h.UpstreamIP != "10.99.0.2" {
		t.Fatalf("expected upstream wan0 (10.99.0.2), got %s (%s)", h.UpstreamIface, h.UpstreamIP)
	}

	// 3. Verify real iptables chains and ip_forward.
	ipFwd, err := os.ReadFile(ipForwardPath)
	if err != nil {
		t.Fatalf("read %s: %v", ipForwardPath, err)
	}
	if strings.TrimSpace(string(ipFwd)) != "1" {
		t.Fatalf("expected ip_forward=1, got %q", strings.TrimSpace(string(ipFwd)))
	}
	rules := iptablesSave(t)
	for _, want := range []string{NatChainName, FwdChainName, "MASQUERADE"} {
		if !strings.Contains(rules, want) {
			t.Fatalf("expected %q in iptables-save, got:\n%s", want, rules)
		}
	}

	// 4. Verify Close() stops dnsmasq and tears down all FASTFARM_* chains.
	if err := svc.Close(); err != nil {
		t.Fatalf("Service.Close failed: %v", err)
	}
	after := iptablesSave(t)
	for _, gone := range []string{NatChainName, FwdChainName} {
		if strings.Contains(after, gone) {
			t.Fatalf("expected %q removed from iptables-save after Close, got:\n%s", gone, after)
		}
	}
}

func TestNetns_RogueDHCPConflictAborts(t *testing.T) {
	requireNetnsEnv(t)
	setupUpstream(t)
	setupVeth(t, "cl0", "cl1")

	// Start a real competing DHCP server on the peer end of the cluster link.
	mustRunCmd(t, "ip", "addr", "replace", "10.77.0.254/24", "dev", "cl1")
	rogueDir := t.TempDir()
	rogueCmd := exec.Command("dnsmasq",
		"--keep-in-foreground",
		"--no-daemon",
		"--conf-file=/dev/null",
		"--port=0",
		"--interface=cl1",
		"--bind-interfaces",
		"--dhcp-range=10.77.0.100,10.77.0.150,12h",
		"--dhcp-leasefile="+filepath.Join(rogueDir, "rogue.leases"),
		"--pid-file=",
		"--log-facility=-",
	)
	var rogueLogs syncBuffer
	rogueCmd.Stdout = &rogueLogs
	rogueCmd.Stderr = &rogueLogs
	if err := rogueCmd.Start(); err != nil {
		t.Fatalf("start rogue dnsmasq: %v", err)
	}
	t.Cleanup(func() {
		if rogueCmd.Process != nil {
			_ = rogueCmd.Process.Kill()
			_ = rogueCmd.Wait()
		}
	})
	// Give rogue dnsmasq a brief moment to bind UDP/67 on cl1.
	time.Sleep(300 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var logs syncBuffer
	svc := New(Config{
		Interface: "cl0",
		CIDR:      "10.77.0.1/24",
		LeaseTime: DefaultLeaseTime,
		NAT:       true,
		DataDir:   t.TempDir(),
	}, Deps{Logs: &logs})

	err := svc.Start(ctx)
	if err == nil {
		_ = svc.Close()
		t.Fatalf("expected rogue DHCP conflict error, but Service.Start succeeded!\nrogue logs:\n%s\nfastfarm logs:\n%s", rogueLogs.String(), logs.String())
	}
	if !strings.Contains(err.Error(), "existing DHCP server detected on cl0") || !strings.Contains(err.Error(), "10.77.0.254") {
		t.Fatalf("expected conflict error naming cl0 and 10.77.0.254, got: %v\nrogue logs:\n%s", err, rogueLogs.String())
	}

	// Guardrail failure must leave zero FASTFARM_* iptables chains behind.
	rules := iptablesSave(t)
	for _, gone := range []string{NatChainName, FwdChainName} {
		if strings.Contains(rules, gone) {
			t.Fatalf("expected zero %q rules after failed Start, got:\n%s", gone, rules)
		}
	}
}

func TestNetns_AirgappedMode_NoDefaultRoute(t *testing.T) {
	requireNetnsEnv(t)
	// Ensure no default route exists in this netns.
	bestEffortCmd("ip", "route", "del", "default")
	setupVeth(t, "cl0", "cl1")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var logs syncBuffer
	svc := New(Config{
		Interface: "cl0",
		CIDR:      "10.77.0.1/24",
		LeaseTime: DefaultLeaseTime,
		NAT:       false,
		DataDir:   t.TempDir(),
	}, Deps{Logs: &logs})

	if err := svc.Start(ctx); err != nil {
		t.Fatalf("airgapped Service.Start failed: %v\nlogs:\n%s", err, logs.String())
	}
	t.Cleanup(func() { _ = svc.Close() })

	h := svc.Health()
	if h.Status != "active" || h.NATEnabled || h.NATStatus != "disabled" {
		t.Fatalf("unexpected airgapped health: %+v", h)
	}
	rules := iptablesSave(t)
	for _, gone := range []string{NatChainName, FwdChainName} {
		if strings.Contains(rules, gone) {
			t.Fatalf("airgapped mode must not install %q, got:\n%s", gone, rules)
		}
	}
}

func TestNetns_DefaultRouteRefusal(t *testing.T) {
	requireNetnsEnv(t)
	setupUpstream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	svc := New(Config{
		Interface: "wan0",
		CIDR:      "10.77.0.1/24",
		LeaseTime: DefaultLeaseTime,
		NAT:       false,
		DataDir:   t.TempDir(),
	}, Deps{})

	err := svc.Start(ctx)
	if err == nil {
		_ = svc.Close()
		t.Fatalf("expected default-route refusal on wan0, got nil")
	}
	if !strings.Contains(err.Error(), "refusing to run DHCP on default-route interface wan0") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNetns_DnsmasqOption93Bootfiles(t *testing.T) {
	requireNetnsEnv(t)
	bestEffortCmd("ip", "route", "del", "default")
	setupVeth(t, "cl0", "cl1")
	// Give cl1 a non-pool peer address so UDP broadcast socket sendto works
	// reliably on the client side of the test veth.
	mustRunCmd(t, "ip", "addr", "replace", "10.77.0.2/24", "dev", "cl1")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var logs syncBuffer
	svc := New(Config{
		Interface:         "cl0",
		CIDR:              "10.77.0.1/24",
		LeaseTime:         DefaultLeaseTime,
		NAT:               false,
		SkipConflictCheck: true,
		DataDir:           t.TempDir(),
	}, Deps{Logs: &logs})

	if err := svc.Start(ctx); err != nil {
		t.Fatalf("Service.Start failed: %v\nlogs:\n%s", err, logs.String())
	}
	t.Cleanup(func() { _ = svc.Close() })

	// Give dnsmasq a brief moment to settle its UDP/67 listener.
	time.Sleep(250 * time.Millisecond)

	cases := []struct {
		name     string
		archCode uint16
		withIPXE bool
		wantFile string
	}{
		{name: "x86_64_EFI_BC_7", archCode: 7, withIPXE: false, wantFile: "ipxe-x86_64.efi"},
		{name: "x86_64_EFI_9", archCode: 9, withIPXE: false, wantFile: "ipxe-x86_64.efi"},
		{name: "arm64_EFI_11", archCode: 11, withIPXE: false, wantFile: "ipxe-arm64.efi"},
		{name: "legacy_BIOS_0", archCode: 0, withIPXE: false, wantFile: "undionly.kpxe"},
		{name: "legacy_BIOS_in_iPXE_opt175", archCode: 0, withIPXE: true, wantFile: "autoexec.ipxe"},
		{name: "x86_64_EFI_in_iPXE_opt175", archCode: 7, withIPXE: true, wantFile: "autoexec.ipxe"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bootfile, siaddr := probeOption93Offer(t, "cl1", tc.archCode, tc.withIPXE)
			if bootfile != tc.wantFile {
				t.Fatalf("arch=%d ipxe=%t: got bootfile %q, want %q (dnsmasq logs:\n%s)",
					tc.archCode, tc.withIPXE, bootfile, tc.wantFile, logs.String())
			}
			if siaddr != "10.77.0.1" {
				t.Fatalf("arch=%d ipxe=%t: got siaddr %q, want 10.77.0.1", tc.archCode, tc.withIPXE, siaddr)
			}
		})
	}
}

// probeOption93Offer sends one DHCPDISCOVER carrying RFC 4578 Option 93
// (Client System Architecture Type) and optionally Option 175 (iPXE) out iface
// and parses the bootfile and siaddr from dnsmasq's DHCPOFFER.
func probeOption93Offer(t *testing.T, iface string, archCode uint16, withIPXE bool) (bootfile, siaddr string) {
	t.Helper()

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 68})
	if err != nil {
		t.Fatalf("listen UDP/68 on %s: %v", iface, err)
	}
	defer conn.Close()

	if err := bindToDeviceTest(conn, iface); err != nil {
		t.Fatalf("bindToDevice %s: %v", iface, err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}

	var xid [4]byte
	_, _ = rand.Read(xid[:])
	var mac [6]byte
	_, _ = rand.Read(mac[:])
	mac[0] = (mac[0] | 0x02) & 0xfe // locally-administered unicast

	pkt := make([]byte, 300)
	pkt[0] = 1 // BOOTREQUEST
	pkt[1] = 1 // Ethernet
	pkt[2] = 6 // MAC length
	copy(pkt[4:8], xid[:])
	pkt[10] = 0x80 // BROADCAST flag so dnsmasq replies to 255.255.255.255:68
	copy(pkt[28:34], mac[:])
	// RFC 2131 magic cookie at 236..239.
	pkt[236], pkt[237], pkt[238], pkt[239] = 99, 130, 83, 99
	// Options starting at 240:
	//   53 (Message Type) = 1 (DISCOVER)
	//   93 (Client System Arch, RFC 4578) = big-endian uint16(archCode)
	//   175 (iPXE encapsulated options, when withIPXE) = suboption 19 (HTTP=1)
	//   55 (Parameter Request List) = 66, 67
	//   255 (END)
	o := 240
	pkt[o], pkt[o+1], pkt[o+2] = 53, 1, 1
	o += 3
	pkt[o], pkt[o+1] = 93, 2
	binary.BigEndian.PutUint16(pkt[o+2:o+4], archCode)
	o += 4
	if withIPXE {
		// Option 175 len 3: sub-option 19 (http), len 1, value 1.
		pkt[o], pkt[o+1], pkt[o+2], pkt[o+3], pkt[o+4] = 175, 3, 19, 1, 1
		o += 5
	}
	pkt[o], pkt[o+1], pkt[o+2], pkt[o+3] = 55, 2, 66, 67
	o += 4
	pkt[o] = 255

	if _, err := conn.WriteTo(pkt, &net.UDPAddr{IP: net.IPv4bcast, Port: 67}); err != nil {
		t.Fatalf("send DHCPDISCOVER (arch=%d ipxe=%t): %v", archCode, withIPXE, err)
	}

	buf := make([]byte, 1500)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("waiting for DHCPOFFER (arch=%d ipxe=%t): %v", archCode, withIPXE, err)
		}
		if n < 240 || buf[0] != 2 || !bytes.Equal(buf[4:8], xid[:]) {
			continue
		}
		siaddr = net.IPv4(buf[20], buf[21], buf[22], buf[23]).String()
		// Legacy BOOTP file field is bytes 108..235 (NUL-terminated).
		fileField := buf[108:236]
		if idx := bytes.IndexByte(fileField, 0); idx >= 0 {
			fileField = fileField[:idx]
		}
		bootfile = string(fileField)

		// Also check DHCP Option 67 (Bootfile Name) in case dnsmasq uses it.
		if bytes.Equal(buf[236:240], []byte{99, 130, 83, 99}) {
			for i := 240; i < n; {
				code := buf[i]
				if code == 255 {
					break
				}
				if code == 0 {
					i++
					continue
				}
				if i+1 >= n {
					break
				}
				l := int(buf[i+1])
				if i+2+l > n {
					break
				}
				if code == 67 && l > 0 {
					bootfile = string(buf[i+2 : i+2+l])
				}
				i += 2 + l
			}
		}
		return bootfile, siaddr
	}
}

func bindToDeviceTest(conn *net.UDPConn, iface string) error {
	name := append([]byte(iface), 0)
	var errno error
	sc, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	if err := sc.Control(func(fd uintptr) {
		_, _, sysErr := syscall.Syscall6(syscall.SYS_SETSOCKOPT,
			fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE,
			uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)), 0)
		if sysErr != 0 {
			errno = sysErr
			return
		}
		errno = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
	}); err != nil {
		return err
	}
	return errno
}
