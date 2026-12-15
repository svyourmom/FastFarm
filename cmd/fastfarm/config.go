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

	// Derived paths (docs/DESIGN_SPEC.md §8).
	DBPath        string // <data>/db/fastfarm.db
	DiscoveryDir  string // <data>/discovery
	ImageDir      string // <data>/images
	SourcesDir    string // <data>/sources
	BootloaderDir string // <data>/bootloaders
	GitWorkDir    string // <data>/gitsync
	OCICacheDir   string // <data>/cache/oci
	DefaultImgDir string // <data>/images/default
}

// DefaultDataDir is the FF_DATA_DIR default.
const DefaultDataDir = "/data"

// DefaultHTTPPort is the FF_HTTP_PORT default.
const DefaultHTTPPort = "8080"

// DefaultBundlesDir is the runtime-image location of the prebuilt dual-arch
// bundle tree (docs/PLANS/mixed-arch-pxe.md Track C).
const DefaultBundlesDir = "/opt/fastfarm/bundles"

// LoadConfig reads the FastFarm environment variables and derives the data
// layout paths. getenv is injectable for tests (nil → os.Getenv).
func LoadConfig(getenv func(string) string) Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{
		BindInterface: getenv("FF_BIND_INTERFACE"),
		HTTPPort:      getenv("FF_HTTP_PORT"),
		SSHPubkey:     getenv("FF_SSH_PUBKEY"),
		DataDir:       getenv("FF_DATA_DIR"),
	}
	if cfg.HTTPPort == "" {
		cfg.HTTPPort = DefaultHTTPPort
	}
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}
	cfg.BundlesDir = resolveBundlesDir(getenv("FF_BUNDLES_DIR"))
	cfg.DBPath = filepath.Join(cfg.DataDir, "db", "fastfarm.db")
	cfg.DiscoveryDir = filepath.Join(cfg.DataDir, "discovery")
	cfg.ImageDir = filepath.Join(cfg.DataDir, "images")
	cfg.SourcesDir = filepath.Join(cfg.DataDir, "sources")
	cfg.BootloaderDir = filepath.Join(cfg.DataDir, "bootloaders")
	cfg.GitWorkDir = filepath.Join(cfg.DataDir, "gitsync")
	cfg.OCICacheDir = filepath.Join(cfg.DataDir, "cache", "oci")
	cfg.DefaultImgDir = filepath.Join(cfg.ImageDir, "default")
	return cfg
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
		c.OCICacheDir,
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
