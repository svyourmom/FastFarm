package pxe

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// fakeTFTP is a TFTPListener fake for health aggregation tests.
type fakeTFTP struct {
	state   core.ServiceState
	addr    string
	lastErr string
	served  int64
	errored int64
	errs    []core.RecentError
}

func (f *fakeTFTP) State() core.ServiceState         { return f.state }
func (f *fakeTFTP) Addr() string                     { return f.addr }
func (f *fakeTFTP) LastError() string                { return f.lastErr }
func (f *fakeTFTP) RequestsServed() int64            { return f.served }
func (f *fakeTFTP) RequestsErrored() int64           { return f.errored }
func (f *fakeTFTP) RecentErrors() []core.RecentError { return f.errs }

// staging builds a directory tree for asset-readiness tests. It returns
// the bootloader, discovery, and legacy default-image dirs plus the image
// root (<base>/images) that HealthConfig.ImageDir points at.
func staging(t *testing.T) (bootloaders, discovery, defImage, imageRoot string) {
	t.Helper()
	base := t.TempDir()
	bootloaders = filepath.Join(base, "bootloaders")
	discovery = filepath.Join(base, "discovery")
	defImage = filepath.Join(base, "images", "default")
	imageRoot = filepath.Join(base, "images")
	for _, d := range []string{bootloaders, discovery, defImage} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bootloaders, discovery, defImage, imageRoot
}

func touch(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHealthFullAggregation(t *testing.T) {
	bootloaders, discovery, defImage, imageRoot := staging(t)
	// Stage every mixed-arch asset: all four bootloader names, per-arch
	// discovery dirs plus the flat host-arch alias, and per-arch default
	// image dirs plus the legacy default dir.
	touch(t,
		filepath.Join(bootloaders, "undionly.kpxe"),
		filepath.Join(bootloaders, "ipxe.efi"),
		filepath.Join(bootloaders, "ipxe-x86_64.efi"),
		filepath.Join(bootloaders, "ipxe-arm64.efi"),
		filepath.Join(discovery, "vmlinuz"),
		filepath.Join(discovery, "initrd.img"),
	)
	for _, arch := range core.SupportedArches {
		touch(t,
			filepath.Join(discovery, arch, "vmlinuz"),
			filepath.Join(discovery, arch, "initrd.img"),
			filepath.Join(imageRoot, "default-"+arch, "vmlinuz"),
			filepath.Join(imageRoot, "default-"+arch, "initrd.img"),
			filepath.Join(imageRoot, "default-"+arch, "rootfs.squashfs"),
		)
	}
	touch(t,
		filepath.Join(defImage, "vmlinuz"),
		filepath.Join(defImage, "initrd.img"),
		filepath.Join(defImage, "rootfs.squashfs"),
	)

	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	tftp := &fakeTFTP{
		state:   core.StateListening,
		addr:    "0.0.0.0:69",
		served:  5,
		errored: 1,
		errs: []core.RecentError{
			{Time: base.Add(-time.Minute), Message: "tftp: file not found: old.bin"},
		},
	}

	h := NewHealthProvider(HealthConfig{
		Interface:       "enp3s0",
		IPAddress:       "192.168.1.50",
		TFTP:            tftp,
		HTTP:            func() core.ServiceStatus { return core.ServiceStatus{State: core.StateReachable, Addr: "0.0.0.0:8080"} },
		BootloaderDir:   bootloaders,
		DiscoveryDir:    discovery,
		DefaultImageDir: defImage,
		ImageDir:        imageRoot,
		Counters: func() core.PXECounters {
			return core.PXECounters{IPXEScriptsServed: 3, Checkins: 1, ReadyCallbacks: 2}
		},
	})
	h.now = func() time.Time { return base }
	h.RecordError("http: boot script render failed for aa:bb:cc:dd:ee:ff")

	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if hp.Interface != "enp3s0" || hp.IPAddress != "192.168.1.50" {
		t.Errorf("interface/IP = %q/%q", hp.Interface, hp.IPAddress)
	}
	if hp.TFTP.State != core.StateListening || hp.TFTP.Addr != "0.0.0.0:69" {
		t.Errorf("TFTP status = %+v", hp.TFTP)
	}
	if hp.HTTP.State != core.StateReachable || hp.HTTP.Addr != "0.0.0.0:8080" {
		t.Errorf("HTTP status = %+v", hp.HTTP)
	}
	if hp.BootloadersBIOS != "ready" || hp.BootloadersUEFI != "ready" {
		t.Errorf("bootloaders = %q/%q, want ready/ready", hp.BootloadersBIOS, hp.BootloadersUEFI)
	}
	if hp.DiscoveryOS != core.AssetReady {
		t.Errorf("DiscoveryOS = %q, want ready", hp.DiscoveryOS)
	}
	if hp.DefaultImage != core.AssetReady {
		t.Errorf("DefaultImage = %q, want ready", hp.DefaultImage)
	}
	wantCounters := core.PXECounters{TFTPRequests: 6, IPXEScriptsServed: 3, Checkins: 1, ReadyCallbacks: 2}
	if hp.Counters != wantCounters {
		t.Errorf("counters = %+v, want %+v", hp.Counters, wantCounters)
	}
	if hp.Option66 != "192.168.1.50" {
		t.Errorf("Option66 = %q", hp.Option66)
	}
	if hp.Option67UEFI != "ipxe.efi" || hp.Option67BIOS != "undionly.kpxe" {
		t.Errorf("Option67 = %q/%q", hp.Option67UEFI, hp.Option67BIOS)
	}
	if hp.Option67UEFIX86_64 != "ipxe-x86_64.efi" || hp.Option67UEFIARM64 != "ipxe-arm64.efi" {
		t.Errorf("Option67 per-arch = %q/%q", hp.Option67UEFIX86_64, hp.Option67UEFIARM64)
	}
	if hp.BootloadersUEFIX86_64 != "ready" || hp.BootloadersUEFIARM64 != "ready" {
		t.Errorf("per-arch bootloaders = %q/%q, want ready/ready", hp.BootloadersUEFIX86_64, hp.BootloadersUEFIARM64)
	}
	for _, arch := range core.SupportedArches {
		if got := hp.DiscoveryOSByArch[arch]; got != core.AssetReady {
			t.Errorf("DiscoveryOSByArch[%s] = %q, want ready", arch, got)
		}
		if got := hp.DefaultImageByArch[arch]; got != core.AssetReady {
			t.Errorf("DefaultImageByArch[%s] = %q, want ready", arch, got)
		}
	}
	// Recent errors: merged, newest first.
	if len(hp.RecentErrors) != 2 {
		t.Fatalf("RecentErrors = %+v, want 2 entries", hp.RecentErrors)
	}
	if hp.RecentErrors[0].Message != "http: boot script render failed for aa:bb:cc:dd:ee:ff" {
		t.Errorf("newest error first: %+v", hp.RecentErrors)
	}
	if !hp.RecentErrors[0].Time.After(hp.RecentErrors[1].Time) {
		t.Errorf("errors not sorted newest first: %+v", hp.RecentErrors)
	}
}

func TestHealthMissingAndPreparingStates(t *testing.T) {
	bootloaders, discovery, defImage, imageRoot := staging(t)
	// Bootloaders: only BIOS staged.
	touch(t, filepath.Join(bootloaders, "undionly.kpxe"))
	// Discovery OS: missing entirely.
	if err := os.RemoveAll(discovery); err != nil {
		t.Fatal(err)
	}
	// Default image: legacy dir exists, artifacts partial → preparing.
	// No per-arch dirs are staged, so the host arch reports through the
	// legacy fallback and the other arch is missing.
	touch(t, filepath.Join(defImage, "vmlinuz"))

	h := NewHealthProvider(HealthConfig{
		BootloaderDir:   bootloaders,
		DiscoveryDir:    discovery,
		DefaultImageDir: defImage,
		ImageDir:        imageRoot,
	})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hp.BootloadersBIOS != "ready" {
		t.Errorf("BootloadersBIOS = %q, want ready", hp.BootloadersBIOS)
	}
	if hp.BootloadersUEFI != "missing" {
		t.Errorf("BootloadersUEFI = %q, want missing", hp.BootloadersUEFI)
	}
	if hp.BootloadersUEFIX86_64 != "missing" || hp.BootloadersUEFIARM64 != "missing" {
		t.Errorf("per-arch bootloaders = %q/%q, want missing/missing", hp.BootloadersUEFIX86_64, hp.BootloadersUEFIARM64)
	}
	if hp.DiscoveryOS != core.AssetMissing {
		t.Errorf("DiscoveryOS = %q, want missing", hp.DiscoveryOS)
	}
	if hp.DefaultImage != core.AssetPreparing {
		t.Errorf("DefaultImage = %q, want preparing", hp.DefaultImage)
	}
	// Per-arch: discovery gone everywhere; the default image is preparing
	// only for the host arch (legacy fallback), missing for the other.
	for _, arch := range core.SupportedArches {
		if got := hp.DiscoveryOSByArch[arch]; got != core.AssetMissing {
			t.Errorf("DiscoveryOSByArch[%s] = %q, want missing", arch, got)
		}
	}
	if got := hp.DefaultImageByArch[core.HostArch()]; got != core.AssetPreparing {
		t.Errorf("DefaultImageByArch[%s] = %q, want preparing (legacy fallback)", core.HostArch(), got)
	}
	for _, arch := range core.SupportedArches {
		if arch == core.HostArch() {
			continue
		}
		if got := hp.DefaultImageByArch[arch]; got != core.AssetMissing {
			t.Errorf("DefaultImageByArch[%s] = %q, want missing (legacy dir is host-arch only)", arch, got)
		}
	}
	// Nil TFTP/HTTP degrade to stopped; counters zero; Option 66 empty.
	if hp.TFTP.State != core.StateStopped || hp.HTTP.State != core.StateStopped {
		t.Errorf("nil deps should report stopped: tftp=%+v http=%+v", hp.TFTP, hp.HTTP)
	}
	if hp.Counters != (core.PXECounters{}) {
		t.Errorf("counters = %+v, want zero", hp.Counters)
	}
	if hp.Option66 != "" {
		t.Errorf("Option66 = %q, want empty", hp.Option66)
	}
	if hp.RecentErrors == nil || len(hp.RecentErrors) != 0 {
		t.Errorf("RecentErrors = %+v, want empty non-nil slice", hp.RecentErrors)
	}
}

func TestHealthDefaultImageMissingDir(t *testing.T) {
	base := t.TempDir()
	h := NewHealthProvider(HealthConfig{
		DefaultImageDir: filepath.Join(base, "nope"),
		ImageDir:        filepath.Join(base, "images"),
	})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hp.DefaultImage != core.AssetMissing {
		t.Errorf("DefaultImage = %q, want missing", hp.DefaultImage)
	}
	for _, arch := range core.SupportedArches {
		if got := hp.DefaultImageByArch[arch]; got != core.AssetMissing {
			t.Errorf("DefaultImageByArch[%s] = %q, want missing", arch, got)
		}
	}
}

// TestHealthPerArchFallbackAndAggregation covers the mixed-arch readiness
// rules (docs/PLANS/mixed-arch-pxe.md Track B): a pre-mixed-arch layout
// (flat discovery + legacy default dir, no per-arch dirs) reports the host
// arch ready through the fallbacks and never leaks the flat/legacy assets
// onto the other arch; per-arch dirs with mixed completeness aggregate as
// ready > preparing > missing.
func TestHealthPerArchFallbackAndAggregation(t *testing.T) {
	base := t.TempDir()
	bootloaders := filepath.Join(base, "bootloaders")
	discovery := filepath.Join(base, "discovery")
	imageRoot := filepath.Join(base, "images")
	legacyDefault := filepath.Join(imageRoot, "default")
	if err := os.MkdirAll(bootloaders, 0o755); err != nil {
		t.Fatal(err)
	}

	// Pre-mixed-arch layout: flat discovery + legacy default, nothing per-arch.
	touch(t,
		filepath.Join(discovery, "vmlinuz"),
		filepath.Join(discovery, "initrd.img"),
		filepath.Join(legacyDefault, "vmlinuz"),
		filepath.Join(legacyDefault, "initrd.img"),
		filepath.Join(legacyDefault, "rootfs.squashfs"),
	)

	h := NewHealthProvider(HealthConfig{
		BootloaderDir:   bootloaders,
		DiscoveryDir:    discovery,
		DefaultImageDir: legacyDefault,
		ImageDir:        imageRoot,
	})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Host arch resolves through the flat/legacy fallbacks; the aggregate
	// stays ready; the other arch never inherits the host's assets.
	other := ""
	for _, arch := range core.SupportedArches {
		if arch != core.HostArch() {
			other = arch
		}
	}
	if got := hp.DiscoveryOSByArch[core.HostArch()]; got != core.AssetReady {
		t.Errorf("DiscoveryOSByArch[%s] = %q, want ready (flat fallback)", core.HostArch(), got)
	}
	if got := hp.DiscoveryOSByArch[other]; got != core.AssetMissing {
		t.Errorf("DiscoveryOSByArch[%s] = %q, want missing (flat alias is host-arch only)", other, got)
	}
	if got := hp.DefaultImageByArch[core.HostArch()]; got != core.AssetReady {
		t.Errorf("DefaultImageByArch[%s] = %q, want ready (legacy fallback)", core.HostArch(), got)
	}
	if got := hp.DefaultImageByArch[other]; got != core.AssetMissing {
		t.Errorf("DefaultImageByArch[%s] = %q, want missing (legacy dir is host-arch only)", other, got)
	}
	if hp.DiscoveryOS != core.AssetReady || hp.DefaultImage != core.AssetReady {
		t.Errorf("aggregates = %q/%q, want ready/ready", hp.DiscoveryOS, hp.DefaultImage)
	}

	// Now stage one complete and one partial per-arch pair: the host arch
	// per-arch dir (partial) shadows its legacy fallback, the other arch
	// has nothing, so the aggregate degrades to preparing (no arch ready,
	// one dir mid-flight) while the maps report the details.
	touch(t,
		filepath.Join(discovery, core.HostArch(), "vmlinuz"),
		filepath.Join(discovery, core.HostArch(), "initrd.img"),
		filepath.Join(imageRoot, "default-"+core.HostArch(), "vmlinuz"),
	)
	hp, err = h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := hp.DefaultImageByArch[core.HostArch()]; got != core.AssetPreparing {
		t.Errorf("DefaultImageByArch[%s] = %q, want preparing (per-arch dir shadows legacy, partial)", core.HostArch(), got)
	}
	if got := hp.DefaultImageByArch[other]; got != core.AssetMissing {
		t.Errorf("DefaultImageByArch[%s] = %q, want missing", other, got)
	}
	if hp.DefaultImage != core.AssetPreparing {
		t.Errorf("DefaultImage = %q, want preparing (no arch ready, one dir mid-flight)", hp.DefaultImage)
	}
	if got := hp.DiscoveryOSByArch[core.HostArch()]; got != core.AssetReady {
		t.Errorf("DiscoveryOSByArch[%s] = %q, want ready (per-arch dir complete)", core.HostArch(), got)
	}
	if hp.DiscoveryOS != core.AssetReady {
		t.Errorf("DiscoveryOS = %q, want ready (host per-arch dir complete)", hp.DiscoveryOS)
	}
}

// TestHealthEmptyDiscoveryDirIsMissing pins that an existing-but-empty
// DiscoveryDir (which cmd/fastfarm's ensureDirs always creates on startup)
// reports AssetMissing rather than AssetPreparing — Discovery OS staging is
// synchronous in entrypoint.sh, never async-prepared.
func TestHealthEmptyDiscoveryDirIsMissing(t *testing.T) {
	bootloaders, discovery, defImage, imageRoot := staging(t)
	h := NewHealthProvider(HealthConfig{
		BootloaderDir:   bootloaders,
		DiscoveryDir:    discovery, // exists and is empty
		DefaultImageDir: defImage,
		ImageDir:        imageRoot,
	})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hp.DiscoveryOS != core.AssetMissing {
		t.Errorf("DiscoveryOS = %q, want missing for empty discovery dir", hp.DiscoveryOS)
	}
	for _, arch := range core.SupportedArches {
		if got := hp.DiscoveryOSByArch[arch]; got != core.AssetMissing {
			t.Errorf("DiscoveryOSByArch[%s] = %q, want missing for empty discovery dir", arch, got)
		}
	}
}

func TestHealthConflictSurfaced(t *testing.T) {
	tftp := &fakeTFTP{
		state:   core.StateConflict,
		addr:    "",
		lastErr: "listen udp :69: bind: address already in use (port conflict — another service holds UDP 69)",
	}
	h := NewHealthProvider(HealthConfig{TFTP: tftp})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hp.TFTP.State != core.StateConflict {
		t.Errorf("TFTP state = %q, want conflict", hp.TFTP.State)
	}
	if hp.TFTP.Error == "" {
		t.Error("conflict detail missing from TFTP status")
	}
}

func TestHealthRecentErrorsBounded(t *testing.T) {
	h := NewHealthProvider(HealthConfig{})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return base }
	for i := 0; i < maxHealthErrors+10; i++ {
		h.RecordError("err")
	}
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hp.RecentErrors) != maxHealthErrors {
		t.Fatalf("RecentErrors len = %d, want %d", len(hp.RecentErrors), maxHealthErrors)
	}
}

func TestHealthCanceledContext(t *testing.T) {
	h := NewHealthProvider(HealthConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Health(ctx); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

// fakeDHCPProvider is a core.DHCPHealthProvider fake for the Head-Node Mode
// health-embedding test.
type fakeDHCPProvider struct {
	dto *core.DHCPHealthDTO
}

func (f *fakeDHCPProvider) Health() *core.DHCPHealthDTO { return f.dto }

// TestHealthEmbedsDHCPWhenConfigured verifies that when a DHCP provider is
// wired (FF_DHCP_ENABLED=true), its DTO is embedded verbatim under the dhcp
// key of the PXE health payload (docs/DHCP_GATEWAY.md).
func TestHealthEmbedsDHCPWhenConfigured(t *testing.T) {
	want := &core.DHCPHealthDTO{
		Enabled:    true,
		Status:     "active",
		Interface:  "enp2s0",
		CIDR:       "10.77.0.1/24",
		RangeStart: "10.77.0.50",
		RangeEnd:   "10.77.0.250",
		LeaseTime:  "12h",
		NATEnabled: true,
		NATStatus:  "active",
		DNSAddress: "10.77.0.1:53",
		LeaseCount: 2,
	}
	h := NewHealthProvider(HealthConfig{DHCP: &fakeDHCPProvider{dto: want}})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if hp.DHCP != want {
		t.Fatalf("DHCP = %+v, want the provider's DTO pointer", hp.DHCP)
	}
}

// TestHealthOmitsDHCPWhenDisabled verifies the default-off contract: with no
// DHCP provider configured (FF_DHCP_ENABLED=false), the dhcp key stays nil so
// it is omitted from the JSON payload and the response is byte-identical to
// the pre-gateway shape.
func TestHealthOmitsDHCPWhenDisabled(t *testing.T) {
	h := NewHealthProvider(HealthConfig{})
	hp, err := h.Health(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if hp.DHCP != nil {
		t.Fatalf("DHCP = %+v, want nil when the gateway is disabled", hp.DHCP)
	}
}
