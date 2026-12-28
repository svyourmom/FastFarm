package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/builder"
	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/dhcp"
	"github.com/svyourmom/fastfarm/internal/store"
)

// kernelArgsForArch mirrors builder.defaultKernelArgsForArch (unexported):
// the per-arch console kernel args the built-in defaults are seeded with.
func kernelArgsForArch(t *testing.T, arch string) string {
	t.Helper()
	switch arch {
	case core.ArchX86_64:
		return "console=tty0 console=ttyS0,115200"
	case core.ArchARM64:
		return "console=tty0 console=ttyAMA0,115200"
	}
	t.Fatalf("unsupported arch %q", arch)
	return ""
}

// TestBannerMatchesGettingStartedDoc renders the banner with the doc's own
// placeholder values and compares it, line for line, against the fenced
// block in docs/GETTING_STARTED.md ("What Happens Automatically on
// Startup"). Any drift between the printed banner and the documented one
// fails here.
func TestBannerMatchesGettingStartedDoc(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "GETTING_STARTED.md"))
	if err != nil {
		t.Fatalf("read doc: %v", err)
	}

	// Extract the first fenced code block that starts with "FastFarm ready".
	lines := strings.Split(string(doc), "\n")
	var block []string
	inBlock := false
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if !inBlock {
			if trimmed == "```text" {
				inBlock = true
			}
			continue
		}
		if trimmed == "```" {
			break
		}
		// Strip the list indentation; internal alignment is significant and
		// must match the banner exactly.
		block = append(block, strings.TrimSpace(ln))
	}
	if len(block) == 0 {
		t.Fatal("no fenced block found in docs/GETTING_STARTED.md")
	}
	if block[0] != "FastFarm ready" {
		t.Fatalf("first fenced block is not the banner: %q", block[0])
	}
	want := strings.Join(block, "\n") + "\n"

	got := renderBanner("<detected-iface>", "<host-ip>", "8080")
	if got != want {
		t.Errorf("banner drifted from docs/GETTING_STARTED.md:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

// TestBannerSubstitution verifies the placeholders are filled from the
// detected interface, host IP, and configured port.
func TestBannerSubstitution(t *testing.T) {
	got := renderBanner("eth0", "192.168.1.10", "9090")
	for _, want := range []string{
		"Web UI:      http://192.168.1.10:9090  (no login required)",
		"Interface:   eth0 (192.168.1.10)",
		"TFTP:        udp://0.0.0.0:69 (next-server: 192.168.1.10)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("banner missing %q:\n%s", want, got)
		}
	}
}

// TestBannerHeadNodeMatchesDHCPGatewayDoc renders the Head-Node Mode banner
// with the doc's own example values (docs/DHCP_GATEWAY.md, "Startup Banner
// (Head-Node Mode)") and compares it, byte for byte, against the fenced
// block in the doc. Any drift between the printed banner and the documented
// one fails here — including the en dash in the pool range.
func TestBannerHeadNodeMatchesDHCPGatewayDoc(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "DHCP_GATEWAY.md"))
	if err != nil {
		t.Fatalf("read doc: %v", err)
	}
	lines := strings.Split(string(doc), "\n")
	var block []string
	inBlock := false
	for _, ln := range lines {
		if !inBlock {
			if ln == "FastFarm ready (Head-Node Mode)" {
				inBlock = true
				block = append(block, ln)
			}
			continue
		}
		if ln == "```" {
			break
		}
		block = append(block, ln)
	}
	if len(block) < 2 {
		t.Fatal("Head-Node banner block not found in docs/DHCP_GATEWAY.md")
	}
	want := strings.Join(block, "\n") + "\n"

	// The doc's example topology: management enp1s0 = 192.168.1.10,
	// cluster enp2s0 = 10.77.0.1/24, pool .50–.250, 12h leases, NAT on.
	_, subnet, err := net.ParseCIDR("10.77.0.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	res := &dhcp.Resolved{
		Interface:     "enp2s0",
		Subnet:        subnet,
		GatewayIP:     net.ParseIP("10.77.0.1"),
		PoolStart:     net.ParseIP("10.77.0.50"),
		PoolEnd:       net.ParseIP("10.77.0.250"),
		UpstreamIface: "enp1s0",
	}
	got := renderHeadNodeBanner("enp1s0", "192.168.1.10", "8080", res,
		dhcp.Config{LeaseTime: 12 * time.Hour, NAT: true})
	if got != want {
		t.Errorf("Head-Node banner drifted from docs/DHCP_GATEWAY.md:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

// TestBannerHeadNodeNATDisabled covers the airgapped variant: with
// FF_DHCP_NAT=false the NAT line reports the gateway as disabled instead of
// printing a masquerade direction.
func TestBannerHeadNodeNATDisabled(t *testing.T) {
	_, subnet, err := net.ParseCIDR("10.77.0.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	res := &dhcp.Resolved{
		Interface:     "enp2s0",
		Subnet:        subnet,
		GatewayIP:     net.ParseIP("10.77.0.1"),
		PoolStart:     net.ParseIP("10.77.0.50"),
		PoolEnd:       net.ParseIP("10.77.0.250"),
		UpstreamIface: "enp1s0",
	}
	got := renderHeadNodeBanner("enp1s0", "192.168.1.10", "8080", res,
		dhcp.Config{LeaseTime: dhcp.DefaultLeaseTime, NAT: false})
	if !strings.Contains(got, "NAT Gateway:  disabled (airgapped)") {
		t.Errorf("NAT-disabled banner missing airgapped line:\n%s", got)
	}
	if strings.Contains(got, "MASQUERADE") {
		t.Errorf("NAT-disabled banner must not mention MASQUERADE:\n%s", got)
	}
}

// TestLoadConfigDHCPDefaults verifies the FF_DHCP_* defaults: Head-Node Mode
// is off unless FF_DHCP_ENABLED is set, NAT defaults to true (when enabled),
// the lease time is 12h, and no interface/CIDR/pool/upstream/DNS values are
// invented (docs/DHCP_GATEWAY.md §4).
func TestLoadConfigDHCPDefaults(t *testing.T) {
	cfg := LoadConfig(func(string) string { return "" })
	if cfg.DHCP.Enabled {
		t.Error("DHCP.Enabled = true, want false (default-off)")
	}
	gw := cfg.DHCP.Gateway
	if gw.Interface != "" || gw.CIDR != "" || gw.RangeStart != "" || gw.RangeEnd != "" || gw.Upstream != "" {
		t.Errorf("DHCP gateway fields invented from empty env: %+v", gw)
	}
	if gw.LeaseTime != dhcp.DefaultLeaseTime {
		t.Errorf("LeaseTime = %v, want %v", gw.LeaseTime, dhcp.DefaultLeaseTime)
	}
	if !gw.NAT {
		t.Error("NAT = false, want true (default when enabled)")
	}
	if gw.AllowDefaultRoute || gw.SkipConflictCheck {
		t.Errorf("danger overrides defaulted on: %+v", gw)
	}
	if len(gw.DNSServers) != 0 {
		t.Errorf("DNSServers = %v, want empty (host resolv.conf fallback)", gw.DNSServers)
	}
	if gw.DataDir != DefaultDataDir {
		t.Errorf("DataDir = %q, want %q", gw.DataDir, DefaultDataDir)
	}
}

// TestLoadConfigDHCPOVERRIDES verifies every FF_DHCP_* variable is honored,
// including the NAT tri-state (unset → true, explicit false → false) and
// DataDir propagation from FF_DATA_DIR.
func TestLoadConfigDHCPOVERRIDES(t *testing.T) {
	env := map[string]string{
		"FF_DATA_DIR":                 "/var/lib/fastfarm",
		"FF_DHCP_ENABLED":             "true",
		"FF_DHCP_INTERFACE":           "enp2s0",
		"FF_DHCP_CIDR":                "10.77.0.1/24",
		"FF_DHCP_RANGE_START":         "10.77.0.70",
		"FF_DHCP_RANGE_END":           "10.77.0.200",
		"FF_DHCP_LEASE_TIME":          "1h30m",
		"FF_DHCP_NAT":                 "false",
		"FF_DHCP_UPSTREAM":            "enp1s0",
		"FF_DHCP_DNS":                 "1.1.1.1, 8.8.8.8 , ,9.9.9.9",
		"FF_DHCP_ALLOW_DEFAULT_ROUTE": "true",
		"FF_DHCP_SKIP_CONFLICT_CHECK": "1",
	}
	cfg := LoadConfig(func(k string) string { return env[k] })
	if !cfg.DHCP.Enabled {
		t.Fatal("DHCP.Enabled = false, want true")
	}
	gw := cfg.DHCP.Gateway
	if gw.Interface != "enp2s0" || gw.CIDR != "10.77.0.1/24" ||
		gw.RangeStart != "10.77.0.70" || gw.RangeEnd != "10.77.0.200" ||
		gw.Upstream != "enp1s0" {
		t.Errorf("string fields not applied: %+v", gw)
	}
	if gw.LeaseTime != 90*time.Minute {
		t.Errorf("LeaseTime = %v, want 1h30m", gw.LeaseTime)
	}
	if gw.NAT {
		t.Error("NAT = true, want false (explicit override)")
	}
	if !gw.AllowDefaultRoute || !gw.SkipConflictCheck {
		t.Errorf("danger overrides not applied: %+v", gw)
	}
	wantDNS := []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"}
	if len(gw.DNSServers) != len(wantDNS) {
		t.Fatalf("DNSServers = %v, want %v", gw.DNSServers, wantDNS)
	}
	for i, want := range wantDNS {
		if gw.DNSServers[i] != want {
			t.Errorf("DNSServers[%d] = %q, want %q", i, gw.DNSServers[i], want)
		}
	}
	if gw.DataDir != "/var/lib/fastfarm" {
		t.Errorf("DataDir = %q, want /var/lib/fastfarm", gw.DataDir)
	}
}

// TestLoadConfigDHCPTolerance verifies invalid FF_DHCP_* values never brick
// startup: a bad lease time or boolean logs a warning (captured by the test
// logger) and falls back to the documented default; FF_DHCP_ENABLED=0 keeps
// the gateway off.
func TestLoadConfigDHCPTolerance(t *testing.T) {
	env := map[string]string{
		"FF_DHCP_ENABLED":             "true",
		"FF_DHCP_LEASE_TIME":          "not-a-duration",
		"FF_DHCP_NAT":                 "maybe",
		"FF_DHCP_INTERFACE":           "eth9",
		"FF_DHCP_ALLOW_DEFAULT_ROUTE": "yes-please",
	}
	cfg := LoadConfig(func(k string) string { return env[k] })
	gw := cfg.DHCP.Gateway
	if gw.LeaseTime != dhcp.DefaultLeaseTime {
		t.Errorf("LeaseTime = %v, want default %v after invalid value", gw.LeaseTime, dhcp.DefaultLeaseTime)
	}
	if !gw.NAT {
		t.Error("NAT = false, want default true after invalid value")
	}
	if gw.AllowDefaultRoute {
		t.Error("AllowDefaultRoute = true, want default false after invalid value")
	}
	if gw.Interface != "eth9" {
		t.Errorf("Interface = %q, want eth9 (unrelated valid field)", gw.Interface)
	}

	off := LoadConfig(func(k string) string {
		if k == "FF_DHCP_ENABLED" {
			return "0"
		}
		return ""
	})
	if off.DHCP.Enabled {
		t.Error("DHCP.Enabled = true for FF_DHCP_ENABLED=0, want false")
	}
}

// TestLoadConfigDefaults covers the FF_* environment defaults and the derived
// data layout (docs/DESIGN_SPEC.md §8).
func TestLoadConfigDefaults(t *testing.T) {
	cfg := LoadConfig(func(string) string { return "" })
	if cfg.BindInterface != "" {
		t.Errorf("BindInterface = %q, want empty (auto-detect)", cfg.BindInterface)
	}
	if cfg.HTTPPort != DefaultHTTPPort {
		t.Errorf("HTTPPort = %q, want %q", cfg.HTTPPort, DefaultHTTPPort)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, DefaultDataDir)
	}
	if cfg.SSHPubkey != "" {
		t.Errorf("SSHPubkey = %q, want empty", cfg.SSHPubkey)
	}
	if cfg.LogRingLines != DefaultLogRingLines || cfg.LogBuildOutput != DefaultLogBuildOutput {
		t.Errorf("logging config = (%d, %q), want defaults (%d, %q)", cfg.LogRingLines, cfg.LogBuildOutput, DefaultLogRingLines, DefaultLogBuildOutput)
	}
	for _, tc := range []struct{ got, want string }{
		{cfg.DBPath, filepath.Join("/data", "db", "fastfarm.db")},
		{cfg.DiscoveryDir, filepath.Join("/data", "discovery")},
		{cfg.ImageDir, filepath.Join("/data", "images")},
		{cfg.BootloaderDir, filepath.Join("/data", "bootloaders")},
		{cfg.GitWorkDir, filepath.Join("/data", "gitsync")},
		{cfg.DefaultImgDir, filepath.Join("/data", "images", "default")},
	} {
		if tc.got != tc.want {
			t.Errorf("path = %q, want %q", tc.got, tc.want)
		}
	}
}

// TestLoadConfigEnvOverrides verifies every FF_* variable is honored.
func TestLoadConfigEnvOverrides(t *testing.T) {
	env := map[string]string{
		"FF_BIND_INTERFACE": "eth0",
		"FF_HTTP_PORT":      "9090",
		"FF_SSH_PUBKEY":     "ssh-ed25519 AAAA test",
		"FF_DATA_DIR":       "/var/lib/fastfarm",
	}
	cfg := LoadConfig(func(k string) string { return env[k] })
	if cfg.BindInterface != "eth0" || cfg.HTTPPort != "9090" ||
		cfg.SSHPubkey != env["FF_SSH_PUBKEY"] || cfg.DataDir != "/var/lib/fastfarm" {
		t.Fatalf("env not applied: %+v", cfg)
	}
	if cfg.DBPath != filepath.Join("/var/lib/fastfarm", "db", "fastfarm.db") {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
	if cfg.DefaultImgDir != filepath.Join("/var/lib/fastfarm", "images", "default") {
		t.Errorf("DefaultImgDir = %q", cfg.DefaultImgDir)
	}
}

func captureFastFarmLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func TestLoadConfigLoggingOverrides(t *testing.T) {
	cfg := LoadConfig(func(k string) string {
		switch k {
		case "FF_LOG_RING_LINES":
			return "4200"
		case "FF_LOG_BUILD_OUTPUT":
			return " ALWAYS "
		default:
			return ""
		}
	})
	if cfg.LogRingLines != 4200 || cfg.LogBuildOutput != LogBuildOutputAlways {
		t.Fatalf("logging config = (%d, %q), want (4200, always)", cfg.LogRingLines, cfg.LogBuildOutput)
	}
}

func TestParseLogRingLines(t *testing.T) {
	captureFastFarmLogs(t)
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"", DefaultLogRingLines},
		{"500", MinLogRingLines},
		{" 1200 ", 1200},
		{"5000", MaxLogRingLines},
		{"499", MinLogRingLines},
		{"5001", MaxLogRingLines},
		{"not-a-number", DefaultLogRingLines},
	} {
		if got := parseLogRingLines(tc.value); got != tc.want {
			t.Errorf("parseLogRingLines(%q) = %d, want %d", tc.value, got, tc.want)
		}
	}
}

func TestParseLogBuildOutput(t *testing.T) {
	logs := captureFastFarmLogs(t)
	for _, tc := range []struct {
		value string
		want  string
	}{
		{"", DefaultLogBuildOutput},
		{"failure", DefaultLogBuildOutput},
		{" ALWAYS ", LogBuildOutputAlways},
		{"verbose", DefaultLogBuildOutput},
	} {
		if got := parseLogBuildOutput(tc.value); got != tc.want {
			t.Errorf("parseLogBuildOutput(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
	if !strings.Contains(logs.String(), `invalid FF_LOG_BUILD_OUTPUT="verbose"; using "failure"`) {
		t.Errorf("invalid build output warning missing: %s", logs.String())
	}
}

func TestLogPrefixWriter(t *testing.T) {
	logs := captureFastFarmLogs(t)
	w := &logPrefixWriter{}
	if _, err := w.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != 0 {
		t.Fatalf("partial line logged too early: %q", logs.String())
	}
	_, _ = w.Write([]byte(" line\r\nsecond\nthird"))
	_, _ = w.Write([]byte(" line\n"))
	for _, want := range []string{"dhcp: first line", "dhcp: second", "dhcp: third line"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log output missing %q: %s", want, logs.String())
		}
	}
}

func TestLogPrefixWriterSanitizesControls(t *testing.T) {
	logs := captureFastFarmLogs(t)
	w := &logPrefixWriter{}
	_, _ = w.Write([]byte("safe\r\x1b[2J\napi: forged\nnext\x00line\n"))
	got := logs.String()
	for _, control := range []string{"\r", "\x1b", "\x00"} {
		if strings.Contains(got, control) {
			t.Errorf("DHCP log contains control character %q: %q", control, got)
		}
	}
	if strings.Contains(got, "\napi: forged") {
		t.Errorf("DHCP output forged an unprefixed log line: %q", got)
	}
	for _, want := range []string{"dhcp: safe[2J", "dhcp: api: forged", "dhcp: nextline"} {
		if !strings.Contains(got, want) {
			t.Errorf("DHCP log missing %q: %q", want, got)
		}
	}
}

func TestCommandLogSanitizesEarlyExitError(t *testing.T) {
	logs := captureFastFarmLogs(t)
	logf("fastfarm: %s", "dhcp: dnsmasq exited immediately: exit status 1 (output: bad\napi: forged)")
	got := logs.String()
	if strings.Contains(got, "\napi: forged") || strings.Contains(got, "\r") {
		t.Fatalf("early-exit error injected a log line: %q", got)
	}
	if !strings.Contains(got, "output: badapi: forged") {
		t.Fatalf("early-exit error missing sanitized output: %q", got)
	}
}

func TestValidPort(t *testing.T) {
	for _, ok := range []string{"1", "8080", "65535"} {
		if !validPort(ok) {
			t.Errorf("validPort(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "0", "-1", "65536", "abc", "80x0"} {
		if validPort(bad) {
			t.Errorf("validPort(%q) = true, want false", bad)
		}
	}
}

// TestEnsureDirs verifies the data layout directories are created (idempotent).
func TestEnsureDirs(t *testing.T) {
	root := t.TempDir()
	cfg := LoadConfig(func(k string) string {
		if k == "FF_DATA_DIR" {
			return root
		}
		return ""
	})
	for i := 0; i < 2; i++ { // idempotent
		if err := cfg.ensureDirs(); err != nil {
			t.Fatalf("ensureDirs: %v", err)
		}
	}
	for _, dir := range []string{
		filepath.Dir(cfg.DBPath),
		cfg.DiscoveryDir, cfg.ImageDir, cfg.BootloaderDir,
		cfg.GitWorkDir,
	} {
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Errorf("missing dir %s: %v", dir, err)
		}
	}
}

// TestBuilderWiring pins the real builder's startup contract (Track 2A
// landed): it satisfies core.ImageBuilder, and with no default source
// configured (the source ships with the runtime image in Wave 3A)
// EnsureDefault reports ErrNoDefaultSource so main.go can warn and
// continue instead of failing startup.
func TestBuilderWiring(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var b core.ImageBuilder = builder.New(st, builder.WithDataDir(t.TempDir()))

	if _, err := b.EnsureDefault(context.Background()); !errors.Is(err, builder.ErrNoDefaultSource) {
		t.Errorf("EnsureDefault err = %v, want ErrNoDefaultSource", err)
	}
}

// TestRegisterDefaultImage verifies the built-in default starter image is
// idempotently registered in SQLite and wins fallback selection for a matching
// discovered node.
func TestRegisterDefaultImage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	img := &core.Image{
		ID:          builder.DefaultImageID,
		Name:        builder.DefaultImageName,
		Arch:        "x86_64",
		BuildStatus: core.BuildReady,
		KernelPath:  "/data/images/default/vmlinuz",
		InitrdPath:  "/data/images/default/initrd.img",
		RootfsPath:  "/data/images/default/rootfs.squashfs",
		KernelArgs:  "console=tty0 console=ttyS0,115200",
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
	}

	// First registration inserts the row; second call is idempotent.
	for i := 0; i < 2; i++ {
		if err := registerDefaultImage(ctx, st, img); err != nil {
			t.Fatalf("call %d: registerDefaultImage: %v", i+1, err)
		}
	}

	ready, err := st.ListReadyImages(ctx)
	if err != nil {
		t.Fatalf("ListReadyImages: %v", err)
	}
	sel, _, reason, ok := core.SelectImage([]string{"#x86_64"}, "x86_64", ready, "")
	if !ok {
		t.Fatalf("SelectImage found no eligible image (ready=%+v)", ready)
	}
	if sel.ID != builder.DefaultImageID || reason != core.ReasonFallbackDefault || sel.Source != core.SourceBuiltin {
		t.Errorf("selected = %q (%q, source=%q), want %q (%q, source=%q)", sel.ID, reason, sel.Source, builder.DefaultImageID, core.ReasonFallbackDefault, core.SourceBuiltin)
	}
}

// TestRegisterDefaultImagesMultiArch verifies the mixed-arch Track B
// registration: both per-arch built-in rows (default-x86_64, default-arm64)
// register idempotently, and each is selected only for a node of its own
// arch (the selector matches arch exactly — no ArchAny sentinel).
func TestRegisterDefaultImagesMultiArch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	for i := 0; i < 2; i++ { // idempotent
		for _, arch := range core.SupportedArches {
			id := builder.DefaultImageIDForArch(arch)
			img := &core.Image{
				ID:          id,
				Name:        id,
				Arch:        arch,
				BuildStatus: core.BuildReady,
				KernelPath:  "/data/images/" + id + "/vmlinuz",
				InitrdPath:  "/data/images/" + id + "/initrd.img",
				RootfsPath:  "/data/images/" + id + "/rootfs.squashfs",
				KernelArgs:  kernelArgsForArch(t, arch),
				IsDefault:   true,
				Enabled:     true,
				Source:      core.SourceBuiltin,
			}
			if err := registerDefaultImage(ctx, st, img); err != nil {
				t.Fatalf("call %d: registerDefaultImage(%s): %v", i+1, id, err)
			}
		}
	}

	images, err := st.ListImages(ctx)
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	if len(images) != len(core.SupportedArches) {
		t.Fatalf("images = %d, want %d (%+v)", len(images), len(core.SupportedArches), images)
	}
	for _, arch := range core.SupportedArches {
		id := builder.DefaultImageIDForArch(arch)
		got, err := st.GetImageByID(ctx, id)
		if err != nil {
			t.Fatalf("GetImageByID(%s): %v", id, err)
		}
		if got.Arch != arch || got.KernelArgs != kernelArgsForArch(t, arch) ||
			!got.IsDefault || !got.Enabled || got.Source != core.SourceBuiltin {
			t.Errorf("image %s = %+v, want arch=%s kernel_args=%q default+enabled builtin",
				id, got, arch, kernelArgsForArch(t, arch))
		}
	}

	// Arch-exact selection: each node class picks its own built-in.
	ready, err := st.ListReadyImages(ctx)
	if err != nil {
		t.Fatalf("ListReadyImages: %v", err)
	}
	for _, arch := range core.SupportedArches {
		sel, _, reason, ok := core.SelectImage(nil, arch, ready, "")
		if !ok {
			t.Fatalf("SelectImage(arch=%s) found no eligible image", arch)
		}
		if sel.ID != builder.DefaultImageIDForArch(arch) || reason != core.ReasonFallbackDefault {
			t.Errorf("SelectImage(arch=%s) = %q (%q), want %q (%q)",
				arch, sel.ID, reason, builder.DefaultImageIDForArch(arch), core.ReasonFallbackDefault)
		}
	}
}

// newTestStore opens a fresh SQLite store for a cmd/fastfarm test.
func newTestStore(t *testing.T) core.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// TestMigrateLegacyDefaultImage verifies the mixed-arch Track B migration
// end to end: operator-editable settings move from the legacy "default"
// row onto the fresh default-<arch> successor, nodes pinned to or last
// booted from the legacy row are re-pointed, and the legacy row is deleted.
func TestMigrateLegacyDefaultImage(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	// Legacy row as pre-mixed-arch EnsureDefault would have registered it,
	// with operator tweaks on top.
	legacy, err := st.CreateImage(ctx, core.Image{
		ID:          builder.DefaultImageID,
		Name:        builder.DefaultImageName,
		Arch:        "x86_64",
		BuildStatus: core.BuildReady,
		KernelPath:  "/data/images/default/vmlinuz",
		InitrdPath:  "/data/images/default/initrd.img",
		RootfsPath:  "/data/images/default/rootfs.squashfs",
		KernelArgs:  "console=tty0 console=ttyS1,9600", // operator override
		Priority:    7,
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
		Tags:        []core.ImageTag{{Tag: "#nvme", Required: true}},
	})
	if err != nil {
		t.Fatalf("CreateImage legacy: %v", err)
	}

	// Successor exactly as registerDefaultImage creates it fresh.
	targetID := builder.DefaultImageIDForArch("x86_64")
	if _, err := st.CreateImage(ctx, core.Image{
		ID:          targetID,
		Name:        targetID,
		Arch:        "x86_64",
		BuildStatus: core.BuildReady,
		KernelPath:  "/data/images/" + targetID + "/vmlinuz",
		InitrdPath:  "/data/images/" + targetID + "/initrd.img",
		RootfsPath:  "/data/images/" + targetID + "/rootfs.squashfs",
		KernelArgs:  kernelArgsForArch(t, "x86_64"),
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
	}); err != nil {
		t.Fatalf("CreateImage successor: %v", err)
	}

	// Nodes: one pinned to the legacy row, one that last booted it, one
	// untouched.
	pinned, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:01", "", "x86_64")
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode: %v", err)
	}
	legacyID := builder.DefaultImageID
	if _, err := st.UpdateNode(ctx, pinned.ID, core.NodePatch{PinnedImageID: &legacyID}); err != nil {
		t.Fatalf("UpdateNode pin: %v", err)
	}
	booted, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:02", "", "x86_64")
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode: %v", err)
	}
	if _, err := st.UpdateNode(ctx, booted.ID, core.NodePatch{LastBootedID: &legacyID}); err != nil {
		t.Fatalf("UpdateNode last-booted: %v", err)
	}
	other, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:dd:ee:03", "", "arm64")
	if err != nil {
		t.Fatalf("UpsertDiscoveredNode: %v", err)
	}

	if err := migrateLegacyDefaultImage(ctx, st, map[string]bool{}); err != nil {
		t.Fatalf("migrateLegacyDefaultImage: %v", err)
	}

	// Legacy row gone (tags cascade with it).
	if _, err := st.GetImageByID(ctx, legacy.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("legacy row after migration = %v, want sql.ErrNoRows", err)
	}
	// Successor inherited the operator settings.
	got, err := st.GetImageByID(ctx, targetID)
	if err != nil {
		t.Fatalf("GetImageByID(%s): %v", targetID, err)
	}
	if got.KernelArgs != "console=tty0 console=ttyS1,9600" || got.Priority != 7 ||
		!got.IsDefault || !got.Enabled {
		t.Errorf("successor settings = %+v, want legacy operator values", got)
	}
	if len(got.Tags) != 1 || got.Tags[0].Tag != "#nvme" || !got.Tags[0].Required {
		t.Errorf("successor tags = %+v, want [#nvme required]", got.Tags)
	}
	// Nodes re-pointed at the successor; the untouched node stays clean.
	if n, _ := st.GetNodeByID(ctx, pinned.ID); n.PinnedImageID != targetID {
		t.Errorf("pinned node = %q, want %q", n.PinnedImageID, targetID)
	}
	if n, _ := st.GetNodeByID(ctx, booted.ID); n.LastBootedImageID != targetID {
		t.Errorf("booted node last_booted = %q, want %q", n.LastBootedImageID, targetID)
	}
	if n, _ := st.GetNodeByID(ctx, other.ID); n.PinnedImageID != "" || n.LastBootedImageID != "" {
		t.Errorf("untouched node mutated: %+v", n)
	}
}

// TestMigrateLegacyDefaultImageExistingSuccessorWins verifies that when the
// successor row already existed before this launch (preExisted), operator
// edits on it are NOT overwritten by the legacy values — but the legacy row
// is still deleted and nodes are still re-pointed.
func TestMigrateLegacyDefaultImageExistingSuccessorWins(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	if _, err := st.CreateImage(ctx, core.Image{
		ID:          builder.DefaultImageID,
		Name:        builder.DefaultImageName,
		Arch:        "arm64",
		BuildStatus: core.BuildReady,
		KernelArgs:  "console=tty0 console=ttyAMA0,115200 legacy",
		Priority:    3,
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
	}); err != nil {
		t.Fatalf("CreateImage legacy: %v", err)
	}
	targetID := builder.DefaultImageIDForArch("arm64")
	if _, err := st.CreateImage(ctx, core.Image{
		ID:          targetID,
		Name:        targetID,
		Arch:        "arm64",
		BuildStatus: core.BuildReady,
		KernelArgs:  kernelArgsForArch(t, "arm64"),
		Priority:    99,
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
	}); err != nil {
		t.Fatalf("CreateImage successor: %v", err)
	}

	// Successor pre-existed this launch's registration → settings win.
	if err := migrateLegacyDefaultImage(ctx, st, map[string]bool{targetID: true}); err != nil {
		t.Fatalf("migrateLegacyDefaultImage: %v", err)
	}
	got, err := st.GetImageByID(ctx, targetID)
	if err != nil {
		t.Fatalf("GetImageByID(%s): %v", targetID, err)
	}
	if got.KernelArgs != kernelArgsForArch(t, "arm64") || got.Priority != 99 {
		t.Errorf("successor settings overwritten: %+v", got)
	}
	if _, err := st.GetImageByID(ctx, builder.DefaultImageID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("legacy row after migration = %v, want sql.ErrNoRows", err)
	}
}

// TestMigrateLegacyDefaultImageNoMigration covers the leave-the-row-alone
// paths: no legacy row, non-builtin source, unsupported legacy arch, and a
// legacy row whose successor is not registered. All must be no-ops.
func TestMigrateLegacyDefaultImageNoMigration(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		seed   func(t *testing.T, st core.Store)
		keep   string // image ID that must survive
		keepID string
	}{
		{
			name: "no legacy row",
			seed: func(t *testing.T, st core.Store) {},
			keep: "", keepID: "",
		},
		{
			name: "non-builtin source",
			seed: func(t *testing.T, st core.Store) {
				seedImageRow(t, st, core.Image{ID: "default", Name: "default", Arch: "x86_64", Source: core.SourceUI})
			},
			keep: "default", keepID: "default",
		},
		{
			name: "unsupported legacy arch",
			seed: func(t *testing.T, st core.Store) {
				seedImageRow(t, st, core.Image{ID: "default", Name: "default", Arch: "i386", Source: core.SourceBuiltin})
			},
			keep: "default", keepID: "default",
		},
		{
			name: "successor not registered",
			seed: func(t *testing.T, st core.Store) {
				seedImageRow(t, st, core.Image{ID: "default", Name: "default", Arch: "x86_64", Source: core.SourceBuiltin})
			},
			keep: "default", keepID: "default",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStore(t)
			tc.seed(t, st)
			if err := migrateLegacyDefaultImage(ctx, st, map[string]bool{}); err != nil {
				t.Fatalf("migrateLegacyDefaultImage: %v", err)
			}
			if tc.keep != "" {
				if _, err := st.GetImageByID(ctx, tc.keepID); err != nil {
					t.Errorf("row %q should have been left in place: %v", tc.keepID, err)
				}
			}
		})
	}
}

// seedImageRow inserts a minimal image row for migration edge-case tests.
func seedImageRow(t *testing.T, st core.Store, img core.Image) {
	t.Helper()
	if img.BuildStatus == "" {
		img.BuildStatus = core.BuildReady
	}
	if _, err := st.CreateImage(context.Background(), img); err != nil {
		t.Fatalf("CreateImage(%s): %v", img.ID, err)
	}
}

// TestResolveBundlesDir verifies the FF_BUNDLES_DIR resolution (mixed-arch
// Track B): an explicit env value wins, the runtime-image default is used
// when present on disk, and a bare checkout resolves to "" so
// EnsureDefaults falls back to the host-arch build.
func TestResolveBundlesDir(t *testing.T) {
	orig := statDir
	t.Cleanup(func() { statDir = orig })

	t.Run("env wins over disk default", func(t *testing.T) {
		statDir = func(string) bool { return true }
		if got := resolveBundlesDir("/custom/bundles"); got != "/custom/bundles" {
			t.Errorf("resolveBundlesDir = %q, want /custom/bundles", got)
		}
	})
	t.Run("disk default when env unset", func(t *testing.T) {
		statDir = func(dir string) bool { return dir == DefaultBundlesDir }
		if got := resolveBundlesDir(""); got != DefaultBundlesDir {
			t.Errorf("resolveBundlesDir = %q, want %q", got, DefaultBundlesDir)
		}
	})
	t.Run("empty on bare checkout", func(t *testing.T) {
		statDir = func(string) bool { return false }
		if got := resolveBundlesDir(""); got != "" {
			t.Errorf("resolveBundlesDir = %q, want empty", got)
		}
	})
	t.Run("LoadConfig wires it", func(t *testing.T) {
		statDir = func(string) bool { return false }
		cfg := LoadConfig(func(k string) string {
			if k == "FF_BUNDLES_DIR" {
				return "/opt/bundles"
			}
			return ""
		})
		if cfg.BundlesDir != "/opt/bundles" {
			t.Errorf("cfg.BundlesDir = %q, want /opt/bundles", cfg.BundlesDir)
		}
	})
}
