// Command fastfarm is the FastFarm appliance entrypoint (Track 2C): it wires
// the frozen ports (internal/core) to their real adapters — SQLite store,
// in-process event bus, embedded TFTP + health provider, git sync service,
// and the HTTP/SSE API server — prints the startup banner documented in
// docs/GETTING_STARTED.md, and shuts down gracefully on SIGINT/SIGTERM.
package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/svyourmom/fastfarm/internal/dhcp"
	"github.com/svyourmom/fastfarm/internal/logring"
)

// Config is the resolved FastFarm runtime configuration (docs/DESIGN_SPEC.md
// §8 environment variables and data layout).
type Config struct {
	// BindInterface is FF_BIND_INTERFACE ("" → auto-detect the primary LAN
	// interface via pxe.Detect).
	BindInterface string
	// HTTPPort is FF_HTTP_PORT (default "8080").
	HTTPPort string
	// SSHPubkey is FF_SSH_PUBKEY (optional; seeded into the ssh_pubkey
	// setting on first launch when the setting is still unset).
	SSHPubkey string
	// DataDir is FF_DATA_DIR (default "/data").
	DataDir string
	// BundlesDir is FF_BUNDLES_DIR: the prebuilt dual-arch bundle tree
	// shipped with the runtime image (default "/opt/fastfarm/bundles" when
	// present on disk, else "" → builder.EnsureDefaults falls back to the
	// host-arch build and the entrypoint falls back to Stage 3 discovery).
	BundlesDir string

	// LogRingLines is FF_LOG_RING_LINES, clamped to the supported 500..5000
	// range. LogBuildOutput is FF_LOG_BUILD_OUTPUT: failure or always.
	LogRingLines   int
	LogBuildOutput string

	// DHCP is the built-in DHCP/DNS/NAT gateway configuration (Head-Node
	// Mode, docs/DHCP_GATEWAY.md). The gateway service is only constructed
	// when DHCP.Enabled is true; the fields are parsed unconditionally so
	// LoadConfig tests can inspect them.
	DHCP DHCPConfig

	// Derived paths (docs/DESIGN_SPEC.md §8).
	DBPath         string // <data>/db/fastfarm.db
	DiscoveryDir   string // <data>/discovery
	ImageDir       string // <data>/images
	SourcesDir     string // <data>/sources
	BootloaderDir  string // <data>/bootloaders
	GitWorkDir     string // <data>/gitsync
	DefaultImgDir  string // <data>/images/default
	UnlockerDir    string // <data>/unlocker
	UnlockerBinDir string // FF_UNLOCKER_BIN_DIR (default /opt/fastfarm/unlocker when present)
}

// DHCPConfig is the FF_DHCP_* environment block (docs/DHCP_GATEWAY.md §4):
// the Head-Node Mode master switch plus the resolved internal/dhcp
// configuration. Enabled defaults to false — leaving every FF_DHCP_*
// variable unset guarantees zero DHCP, DNS, or firewall changes.
type DHCPConfig struct {
	// Enabled is FF_DHCP_ENABLED (master switch, default false).
	Enabled bool
	// Gateway is the internal/dhcp.Config (Interface, CIDR, pool, lease
	// time, NAT, upstream, DNS, danger overrides, DataDir).
	Gateway dhcp.Config
}

// DefaultDataDir is the FF_DATA_DIR default.
const DefaultDataDir = "/data"

// DefaultHTTPPort is the FF_HTTP_PORT default.
const DefaultHTTPPort = "8080"

// DefaultBundlesDir is the runtime-image location of the prebuilt dual-arch
// bundle tree (docs/PLANS/mixed-arch-pxe.md Track C).
const DefaultBundlesDir = "/opt/fastfarm/bundles"

const (
	// DefaultLogRingLines and the supported bounds match the log API ceiling.
	DefaultLogRingLines = logring.Capacity
	MinLogRingLines     = 500
	MaxLogRingLines     = 5000

	DefaultLogBuildOutput = "failure"
	LogBuildOutputAlways  = "always"
)

// LoadConfig reads the FastFarm environment variables and derives the data
// layout paths. getenv is injectable for tests (nil → os.Getenv).
func LoadConfig(getenv func(string) string) Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{
		BindInterface:  getenv("FF_BIND_INTERFACE"),
		HTTPPort:       getenv("FF_HTTP_PORT"),
		SSHPubkey:      getenv("FF_SSH_PUBKEY"),
		DataDir:        getenv("FF_DATA_DIR"),
		LogRingLines:   parseLogRingLines(getenv("FF_LOG_RING_LINES")),
		LogBuildOutput: parseLogBuildOutput(getenv("FF_LOG_BUILD_OUTPUT")),
	}
	if cfg.HTTPPort == "" {
		cfg.HTTPPort = DefaultHTTPPort
	}
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}
	cfg.BundlesDir = resolveBundlesDir(getenv("FF_BUNDLES_DIR"))
	cfg.DHCP = parseDHCPConfig(getenv, cfg.DataDir)
	cfg.DBPath = filepath.Join(cfg.DataDir, "db", "fastfarm.db")
	cfg.DiscoveryDir = filepath.Join(cfg.DataDir, "discovery")
	cfg.ImageDir = filepath.Join(cfg.DataDir, "images")
	cfg.SourcesDir = filepath.Join(cfg.DataDir, "sources")
	cfg.BootloaderDir = filepath.Join(cfg.DataDir, "bootloaders")
	cfg.GitWorkDir = filepath.Join(cfg.DataDir, "gitsync")
	cfg.DefaultImgDir = filepath.Join(cfg.ImageDir, "default")
	cfg.UnlockerDir = filepath.Join(cfg.DataDir, "unlocker")
	cfg.UnlockerBinDir = resolveUnlockerBinDir(getenv("FF_UNLOCKER_BIN_DIR"))
	return cfg
}

func resolveUnlockerBinDir(env string) string {
	if s := strings.TrimSpace(env); s != "" {
		return s
	}
	const def = "/opt/fastfarm/unlocker"
	if st, err := os.Stat(def); err == nil && st.IsDir() {
		return def
	}
	return ""
}

// parseLogRingLines resolves FF_LOG_RING_LINES. Malformed values retain the
// default; integer values outside the API-supported range are clamped.
func parseLogRingLines(value string) int {
	if value == "" {
		return DefaultLogRingLines
	}
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		logf("fastfarm: warning: invalid FF_LOG_RING_LINES=%q; using %d", value, DefaultLogRingLines)
		return DefaultLogRingLines
	}
	if n < MinLogRingLines {
		logf("fastfarm: warning: FF_LOG_RING_LINES=%d below %d; clamping to %d", n, MinLogRingLines, MinLogRingLines)
		return MinLogRingLines
	}
	if n > MaxLogRingLines {
		logf("fastfarm: warning: FF_LOG_RING_LINES=%d above %d; clamping to %d", n, MaxLogRingLines, MaxLogRingLines)
		return MaxLogRingLines
	}
	return n
}

// parseLogBuildOutput resolves FF_LOG_BUILD_OUTPUT without changing the
// builder's failure-only default unless the operator explicitly opts in.
func parseLogBuildOutput(value string) string {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case "", "failure":
		return DefaultLogBuildOutput
	case LogBuildOutputAlways:
		return LogBuildOutputAlways
	default:
		logf("fastfarm: warning: invalid FF_LOG_BUILD_OUTPUT=%q; using %q", value, DefaultLogBuildOutput)
		return DefaultLogBuildOutput
	}
}

// statDir reports whether dir exists as a directory. Indirect so tests can
// override it: the default bundles dir is an absolute runtime-image path
// that unit tests cannot create.
var statDir = func(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// resolveBundlesDir picks the prebuilt bundle tree (docs/PLANS/mixed-arch-
// pxe.md Track B): an explicit FF_BUNDLES_DIR wins; otherwise the
// runtime-image default when present on disk; else "" (bare checkout →
// builder.EnsureDefaults falls back to the host-arch build).
func resolveBundlesDir(envVal string) string {
	if envVal != "" {
		return envVal
	}
	if statDir(DefaultBundlesDir) {
		return DefaultBundlesDir
	}
	return ""
}

// ensureDirs creates the data layout directories (idempotent).
func (c Config) ensureDirs() error {
	for _, dir := range []string{
		filepath.Dir(c.DBPath),
		c.DiscoveryDir,
		c.ImageDir,
		c.SourcesDir,
		c.BootloaderDir,
		c.GitWorkDir,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// validPort reports whether port is a usable TCP port string.
func validPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

// parseDHCPConfig reads the FF_DHCP_* environment block (docs/DHCP_GATEWAY.md
// §4). Booleans use the strconv.ParseBool vocabulary ("true"/"false"/"1"/"0",
// case-insensitive); invalid values log a warning and keep the documented
// default. Unset FF_DHCP_DNS leaves DNSServers empty, which dnsmasq resolves
// from the host /etc/resolv.conf (internal/dhcp/dnsmasq.go).
func parseDHCPConfig(getenv func(string) string, dataDir string) DHCPConfig {
	gw := dhcp.Config{
		Interface:         getenv("FF_DHCP_INTERFACE"),
		CIDR:              getenv("FF_DHCP_CIDR"),
		RangeStart:        getenv("FF_DHCP_RANGE_START"),
		RangeEnd:          getenv("FF_DHCP_RANGE_END"),
		LeaseTime:         dhcp.DefaultLeaseTime,
		NAT:               envBool(getenv, "FF_DHCP_NAT", true),
		Upstream:          getenv("FF_DHCP_UPSTREAM"),
		AllowDefaultRoute: envBool(getenv, "FF_DHCP_ALLOW_DEFAULT_ROUTE", false),
		SkipConflictCheck: envBool(getenv, "FF_DHCP_SKIP_CONFLICT_CHECK", false),
		DataDir:           dataDir,
	}
	if v := getenv("FF_DHCP_LEASE_TIME"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			logf("fastfarm: warning: invalid FF_DHCP_LEASE_TIME %q; using %s", v, dhcp.DefaultLeaseTime)
		} else {
			gw.LeaseTime = d
		}
	}
	if v := getenv("FF_DHCP_DNS"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				gw.DNSServers = append(gw.DNSServers, s)
			}
		}
	}
	return DHCPConfig{
		Enabled: envBool(getenv, "FF_DHCP_ENABLED", false),
		Gateway: gw,
	}
}

// envBool reads a boolean environment variable with a documented default.
// ParseBool covers "1"/"t"/"T"/"TRUE"/"true"/"True" etc.; anything else logs
// a warning and returns the default instead of failing startup — Head-Node
// Mode is opt-in, but a typo in an override must not brick the appliance.
func envBool(getenv func(string) string, key string, def bool) bool {
	v := getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		logf("fastfarm: warning: invalid %s=%q; using %t", key, v, def)
		return def
	}
	return b
}
