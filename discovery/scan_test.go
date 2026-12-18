package discovery_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// writeFixture builds a mock /proc + /sys tree that scan.sh reads through its
// FIXTURE_ROOT hook. Values are chosen to exercise normalization (uppercase
// MAC, BOOTIF dash format), link-state detection, vendor summaries, and
// symlink-derived block transports.
func writeFixture(t *testing.T, root string) {
	t.Helper()
	w := func(rel, content string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// --- /proc
	w("proc/cmdline", "BOOTIF=01-52-54-00-AA-BB-01 console=ttyS0,115200\n")
	w("proc/sys/kernel/hostname", "node-42\n")
	w("proc/meminfo", "MemTotal:       131830208 kB\nMemFree:        65915104 kB\n")
	var cpu strings.Builder
	for i := range 4 {
		cpu.WriteString("processor\t: " + itoa(i) + "\n")
		cpu.WriteString("model name\t: Intel(R) Xeon(R) Platinum 8259C CPU @ 2.50GHz\n")
		cpu.WriteString("cpu cores\t: 2\n")
		cpu.WriteString("siblings\t: 4\n")
	}
	w("proc/cpuinfo", cpu.String())

	// --- DMI / SMBIOS
	w("sys/class/dmi/id/product_uuid", "1234abcd-56ef-7890-abcd-ef1234567890\n")
	w("sys/class/dmi/id/sys_vendor", "QEMU\n")
	w("sys/class/dmi/id/product_name", "Standard PC (Q35 + ICH9, 2009)\n")

	// --- NICs (eth0 deliberately uppercase to prove normalization)
	w("sys/class/net/lo/address", "00:00:00:00:00:00\n")
	w("sys/class/net/lo/carrier", "1\n")
	w("sys/class/net/eth0/address", "52:54:00:AA:BB:01\n")
	w("sys/class/net/eth0/speed", "1000\n")
	w("sys/class/net/eth0/carrier", "1\n")
	w("sys/class/net/eth0/operstate", "up\n")
	w("sys/class/net/eth1/address", "52:54:00:aa:bb:02\n")
	w("sys/class/net/eth1/carrier", "0\n")
	w("sys/class/net/eth1/operstate", "down\n")

	// --- PCI (NVIDIA GPU with subsystem + Mellanox HCA without)
	w("sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
	w("sys/bus/pci/devices/0000:01:00.0/device", "0x2330\n")
	w("sys/bus/pci/devices/0000:01:00.0/class", "0x0302\n")
	w("sys/bus/pci/devices/0000:01:00.0/subsystem_vendor", "0x10de\n")
	w("sys/bus/pci/devices/0000:01:00.0/subsystem_device", "0x1234\n")
	w("sys/bus/pci/devices/0000:02:00.0/vendor", "0x15b3\n")
	w("sys/bus/pci/devices/0000:02:00.0/device", "0x1014\n")
	w("sys/bus/pci/devices/0000:02:00.0/class", "0x0207\n")

	// --- Block devices: nvme (model beside symlink target) + sata + loop0
	// (loop0 must be filtered out). Symlink targets carry the transport hint
	// (nvme/ata path components) exactly like a real sysfs layout.
	w("sys/block/nvme0n1/size", "3907029168\n")
	w("sys/nvme0/nvme0n1/model", "Samsung SSD 970 EVO Plus 2TB\n")
	mustSymlink(t, filepath.Join(root, "sys/block/nvme0n1/device"),
		filepath.Join(root, "sys/nvme0/nvme0n1"))
	w("sys/block/sda/size", "3907029168\n")
	w("sys/ata1/host0/target0:0:0/0:0:0:0/block/sda/model", "ST2000NM001\n")
	mustSymlink(t, filepath.Join(root, "sys/block/sda/device"),
		filepath.Join(root, "sys/ata1/host0/target0:0:0/0:0:0:0/block/sda"))
	w("sys/block/loop0/size", "0\n")

	// --- Clock telemetry (§9.8): /etc through the FIXTURE_ROOT hook —
	// Debian-style timezone file + an adjtime declaring a UTC RTC.
	w("etc/timezone", "Etc/UTC\n")
	w("etc/adjtime", "0.0 0 0.0\n0\nUTC\n")
}

func mustSymlink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func itoa(i int) string {
	b, err := json.Marshal(i)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// requireLinux skips the test on non-Linux hosts. scan.sh is a POSIX-sh
// script written for Linux: it reads /proc and /sys through the FIXTURE_ROOT
// hook and relies on GNU-ish coreutils behavior (e.g. tr -d '\000-\037').
// Windows has no sh at all, and macOS coreutils semantics differ, so the
// fixture and real-system scans are only meaningful on Linux.
func requireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("scan.sh requires Linux (skipping on " + runtime.GOOS + ")")
	}
}

// runScan executes scan.sh with the given env and returns stdout.
func runScan(t *testing.T, env ...string) []byte {
	t.Helper()
	cmd := exec.Command("sh", "scan.sh")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("scan.sh failed: %v\nstdout: %s", err, out)
	}
	return out
}

func TestScanShFixture(t *testing.T) {
	requireLinux(t)
	root := t.TempDir()
	writeFixture(t, root)

	out := runScan(t, "FIXTURE_ROOT="+root)

	var req core.CheckinRequest
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatalf("output does not unmarshal into core.CheckinRequest: %v\n%s", err, out)
	}

	// Primary MAC comes from the iPXE BOOTIF kernel arg (dash → colon, lower).
	if req.MAC != "52:54:00:aa:bb:01" {
		t.Errorf("MAC = %q, want %q", req.MAC, "52:54:00:aa:bb:01")
	}
	if req.Hostname != "node-42" {
		t.Errorf("Hostname = %q, want node-42", req.Hostname)
	}
	if req.SystemUUID != "1234abcd-56ef-7890-abcd-ef1234567890" {
		t.Errorf("SystemUUID = %q", req.SystemUUID)
	}
	if req.Manufacturer != "QEMU" || req.ProductName != "Standard PC (Q35 + ICH9, 2009)" {
		t.Errorf("DMI = %q / %q", req.Manufacturer, req.ProductName)
	}
	if req.Arch == "" {
		t.Error("Arch is empty")
	}
	if req.CPUModel != "Intel(R) Xeon(R) Platinum 8259C CPU @ 2.50GHz" {
		t.Errorf("CPUModel = %q", req.CPUModel)
	}
	if req.CPUCores != 2 || req.CPUThreads != 4 {
		t.Errorf("cores/threads = %d/%d, want 2/4", req.CPUCores, req.CPUThreads)
	}
	// 131830208 kB / 1024 = 128740 MiB (integer division).
	if req.MemoryMiB != 128740 {
		t.Errorf("MemoryMiB = %d, want 128740", req.MemoryMiB)
	}

	wantNICs := []core.NICReport{
		{Name: "eth0", MAC: "52:54:00:aa:bb:01", SpeedMbps: 1000, LinkUp: true},
		{Name: "eth1", MAC: "52:54:00:aa:bb:02", SpeedMbps: 0, LinkUp: false},
	}
	if !reflect.DeepEqual(req.NICs, wantNICs) {
		t.Errorf("NICs = %+v, want %+v", req.NICs, wantNICs)
	}

	wantPCI := []core.PCIDevice{
		{VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302",
			Summary: "NVIDIA 0x2330", Subsystem: "0x10de 0x1234"},
		{VendorID: "0x15b3", DeviceID: "0x1014", Class: "0x0207",
			Summary: "Mellanox 0x1014"},
	}
	if !reflect.DeepEqual(req.PCIDevices, wantPCI) {
		t.Errorf("PCIDevices = %+v, want %+v", req.PCIDevices, wantPCI)
	}

	wantBlocks := []core.BlockDevice{
		{Name: "nvme0n1", SizeBytes: 3907029168 * 512, Transport: "nvme",
			Model: "Samsung SSD 970 EVO Plus 2TB"},
		{Name: "sda", SizeBytes: 3907029168 * 512, Transport: "sata",
			Model: "ST2000NM001"},
	}
	if !reflect.DeepEqual(req.BlockDevices, wantBlocks) {
		t.Errorf("BlockDevices = %+v, want %+v", req.BlockDevices, wantBlocks)
	}

	// Clock telemetry (§9.8): the fixture declares Etc/UTC via
	// /etc/timezone and a UTC RTC via /etc/adjtime; NodeTimeMS comes from
	// the host clock and must be usable on any Linux test host.
	if req.ClockTZ != "Etc/UTC" {
		t.Errorf("ClockTZ = %q, want Etc/UTC", req.ClockTZ)
	}
	if req.RTCUtc == nil || !*req.RTCUtc {
		t.Errorf("RTCUtc = %v, want true (adjtime UTC)", req.RTCUtc)
	}
	if req.NodeTimeMS <= 0 {
		t.Errorf("NodeTimeMS = %d, want > 0", req.NodeTimeMS)
	}
}

func TestScanShFixtureOverrides(t *testing.T) {
	requireLinux(t)
	root := t.TempDir()
	writeFixture(t, root)

	// FF_BOOT_MAC wins over BOOTIF; NIC MACs stay normalized regardless.
	out := runScan(t, "FIXTURE_ROOT="+root, "FF_BOOT_MAC=DE:AD:BE:EF:00:01")
	var req core.CheckinRequest
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	if req.MAC != "de:ad:be:ef:00:01" {
		t.Errorf("MAC = %q, want de:ad:be:ef:00:01", req.MAC)
	}
}

func TestScanShEmptyFixtureDegrades(t *testing.T) {
	// An empty fixture root (no NICs, no cpuinfo, no DMI) must still emit
	// valid JSON with zero values — discovery must never hard-fail.
	requireLinux(t)
	root := t.TempDir()
	out := runScan(t, "FIXTURE_ROOT="+root)

	var req core.CheckinRequest
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatalf("empty fixture produced invalid JSON: %v\n%s", err, out)
	}
	if req.MAC != "" || len(req.NICs) != 0 || len(req.PCIDevices) != 0 ||
		len(req.BlockDevices) != 0 || req.MemoryMiB != 0 || req.CPUThreads != 0 {
		t.Errorf("expected zero-valued report, got %+v", req)
	}
	// No /etc at all: timezone and RTC mode stay unknown (fields omitted).
	if req.ClockTZ != "" || req.RTCUtc != nil {
		t.Errorf("ClockTZ/RTCUtc = %q/%v, want \"\"/nil", req.ClockTZ, req.RTCUtc)
	}
}

// TestScanShClockTelemetrySources exercises the §9.8 telemetry fallbacks:
// the /etc/localtime symlink when /etc/timezone is absent, a LOCAL adjtime,
// and the unknown (omitted) fields when no /etc data exists at all.
func TestScanShClockTelemetrySources(t *testing.T) {
	requireLinux(t)

	// localtime symlink fallback + LOCAL RTC.
	root := t.TempDir()
	writeFixture(t, root)
	if err := os.Remove(filepath.Join(root, "etc/timezone")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(root, "etc/localtime"),
		filepath.Join(root, "usr/share/zoneinfo/Europe/Berlin"))
	if err := os.WriteFile(filepath.Join(root, "etc/adjtime"),
		[]byte("0.0 0 0.0\n0\nLOCAL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runScan(t, "FIXTURE_ROOT="+root)
	var req core.CheckinRequest
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatalf("output does not unmarshal: %v\n%s", err, out)
	}
	if req.ClockTZ != "Europe/Berlin" {
		t.Errorf("ClockTZ = %q, want Europe/Berlin (localtime symlink)", req.ClockTZ)
	}
	if req.RTCUtc == nil || *req.RTCUtc {
		t.Errorf("RTCUtc = %v, want false (adjtime LOCAL)", req.RTCUtc)
	}
}

// TestScanShRealSystem smoke-runs scan.sh against the host's real /proc and
// /sys (no fixture) and requires a contract-valid report.
func TestScanShRealSystem(t *testing.T) {
	requireLinux(t)
	out := runScan(t)
	var req core.CheckinRequest
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatalf("real-system scan produced invalid JSON: %v\n%s", err, out)
	}
	if req.Arch == "" {
		t.Error("Arch is empty")
	}
	if req.MemoryMiB <= 0 {
		t.Errorf("MemoryMiB = %d, want > 0", req.MemoryMiB)
	}
	if req.CPUThreads < 1 {
		t.Errorf("CPUThreads = %d, want >= 1", req.CPUThreads)
	}
	if req.CPUCores < 1 {
		t.Errorf("CPUCores = %d, want >= 1", req.CPUCores)
	}
}
