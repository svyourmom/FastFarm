package pxe

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// health.go aggregates listener states, the detected interface/IP, staged
// boot assets, request counters, and recent errors into the core.PXEHealth
// payload (GET /api/v1/pxe/health + the Web UI health bar; docs/UI_LAYOUT.md
// §4.4). It implements core.PXEHealthProvider.
//
// Dependencies are injected so Wave 2C can construct the provider with real
// objects (TFTP *Server, staged asset dirs, API counters) while unit tests
// use fakes: nothing here enumerates interfaces or binds sockets.

const (
	// Default data-dir locations (docs/DESIGN_SPEC.md §8).
	DefaultBootloaderDir = "/data/bootloaders"
	DefaultDiscoveryDir  = "/data/discovery"
	DefaultImageDir      = "/data/images/default"
	// DefaultImagesRoot is the parent of every image artifact directory
	// (<root>/default-<arch>/…); per-arch DefaultImageByArch readiness
	// checks look here (mixed-arch Track B).
	DefaultImagesRoot        = "/data/images"
	BootloaderBIOSName       = "undionly.kpxe"
	BootloaderUEFIName       = "ipxe.efi"
	BootloaderUEFIX86_64Name = "ipxe-x86_64.efi" // Option 93 = 7 or 9
	BootloaderUEFIARM64Name  = "ipxe-arm64.efi"  // Option 93 = 11
	discoveryKernelName      = "vmlinuz"
	discoveryInitrdName      = "initrd.img"
	defaultImageRootfsName   = "rootfs.squashfs"

	// maxHealthErrors bounds the merged recent-error list in the payload.
	maxHealthErrors = 20
)

// TFTPListener is the TFTP server surface consumed by HealthProvider.
// *Server satisfies it; tests substitute fakes.
type TFTPListener interface {
	State() core.ServiceState
	Addr() string
	LastError() string
	RequestsServed() int64
	RequestsErrored() int64
	RecentErrors() []core.RecentError
}

// HealthConfig configures a HealthProvider. Zero values get documented
// defaults; nil TFTP/HTTP/Counters degrade to stopped/zero states rather
// than failing.
type HealthConfig struct {
	// Interface and IPAddress are the detected (or FF_BIND_INTERFACE
	// override) binding target; Option 66 reports IPAddress.
	Interface string
	IPAddress string

	// TFTP is the embedded TFTP server (nil → stopped).
	TFTP TFTPListener
	// HTTP reports the HTTP boot/API server's status. It may be provided
	// statically by the caller or probe live server info. Nil → stopped.
	HTTP func() core.ServiceStatus

	// BootloaderDir holds the staged undionly.kpxe / ipxe.efi files
	// (default DefaultBootloaderDir).
	BootloaderDir string
	// DiscoveryDir holds the Discovery OS vmlinuz + initrd.img
	// (default /data/discovery).
	DiscoveryDir string
	// DefaultImageDir holds the default starter image artifacts
	// (default /data/images/default).
	DefaultImageDir string
	// ImageDir is the root of all per-arch default image directories
	// (<ImageDir>/default-<arch>/…). Per-arch DefaultImageByArch
	// readiness checks look here (default DefaultImagesRoot).
	ImageDir string

	// Counters provides the non-TFTP counters (iPXE scripts served,
	// checkins, ready callbacks) from the API track. TFTPRequests is
	// overwritten from the TFTP listener when one is configured.
	// Nil → zeros.
	Counters func() core.PXECounters

	// DHCP is the built-in gateway health provider (Head-Node Mode,
	// docs/DHCP_GATEWAY.md). Its Health() result is embedded under the
	// `dhcp` key of the payload. Nil (FF_DHCP_ENABLED=false, the default)
	// omits the key entirely — the payload stays byte-identical to the
	// pre-gateway shape.
	DHCP core.DHCPHealthProvider
}

// HealthProvider aggregates PXE health into core.PXEHealth.
type HealthProvider struct {
	cfg HealthConfig

	mu   sync.Mutex
	errs []core.RecentError // own ring (RecordError), oldest first
	now  func() time.Time   // injectable for tests
}

// compile-time contract check: HealthProvider implements the frozen port.
var _ core.PXEHealthProvider = (*HealthProvider)(nil)

// NewHealthProvider builds a HealthProvider, applying defaults for unset
// config fields.
func NewHealthProvider(cfg HealthConfig) *HealthProvider {
	if cfg.BootloaderDir == "" {
		cfg.BootloaderDir = DefaultBootloaderDir
	}
	if cfg.DiscoveryDir == "" {
		cfg.DiscoveryDir = DefaultDiscoveryDir
	}
	if cfg.DefaultImageDir == "" {
		cfg.DefaultImageDir = DefaultImageDir
	}
	if cfg.ImageDir == "" {
		cfg.ImageDir = DefaultImagesRoot
	}
	return &HealthProvider{cfg: cfg, now: time.Now}
}

// RecordError appends an error line to the provider's bounded recent-error
// ring (shown under "Recent Errors" on the PXE page). Safe for concurrent
// use. TFTP's own errors are merged in at Health() time from the listener.
func (h *HealthProvider) RecordError(msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.errs = append(h.errs, core.RecentError{Time: h.now(), Message: msg})
	if len(h.errs) > maxHealthErrors {
		h.errs = h.errs[len(h.errs)-maxHealthErrors:]
	}
}

// Health implements core.PXEHealthProvider. It never fails for missing
// assets or stopped listeners — those are reported in the payload — so the
// health endpoint always answers.
func (h *HealthProvider) Health(ctx context.Context) (*core.PXEHealth, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	hp := &core.PXEHealth{
		Interface:             h.cfg.Interface,
		IPAddress:             h.cfg.IPAddress,
		TFTP:                  h.tftpStatus(),
		HTTP:                  h.httpStatus(),
		BootloadersBIOS:       stagedStatus(h.cfg.BootloaderDir, BootloaderBIOSName),
		BootloadersUEFI:       stagedStatus(h.cfg.BootloaderDir, BootloaderUEFIName),
		Option66:              h.cfg.IPAddress,
		Option67UEFI:          BootloaderUEFIName,
		Option67BIOS:          BootloaderBIOSName,
		Option67UEFIX86_64:    BootloaderUEFIX86_64Name,
		Option67UEFIARM64:     BootloaderUEFIARM64Name,
		BootloadersUEFIX86_64: stagedStatus(h.cfg.BootloaderDir, BootloaderUEFIX86_64Name),
		BootloadersUEFIARM64:  stagedStatus(h.cfg.BootloaderDir, BootloaderUEFIARM64Name),
		RecentErrors:          []core.RecentError{},
	}
	// Mixed-arch aggregates (docs/PLANS/mixed-arch-pxe.md Track B): the
	// legacy discovery_os / default_image fields stay accurate across the
	// per-arch dirs — ready when at least one arch is ready, preparing
	// when any dir is mid-flight, missing when none is.
	hp.DiscoveryOSByArch, hp.DiscoveryOS = h.discoveryByArch()
	hp.DefaultImageByArch, hp.DefaultImage = h.defaultImageByArch()

	hp.Counters = h.counters()
	hp.RecentErrors = h.recentErrors()

	// Head-Node Mode (docs/DHCP_GATEWAY.md): embed the built-in gateway
	// health under `dhcp` when a provider is configured; the omitempty tag
	// keeps the payload unchanged when FF_DHCP_ENABLED=false.
	if h.cfg.DHCP != nil {
		hp.DHCP = h.cfg.DHCP.Health()
	}
	return hp, nil
}

// tftpStatus maps the TFTP listener into core.ServiceStatus. A nil listener
// (server not constructed / failed early) reports stopped.
func (h *HealthProvider) tftpStatus() core.ServiceStatus {
	t := h.cfg.TFTP
	if t == nil {
		return core.ServiceStatus{State: core.StateStopped}
	}
	return core.ServiceStatus{State: t.State(), Addr: t.Addr(), Error: t.LastError()}
}

// httpStatus probes (or reads) the HTTP server status. A nil probe reports
// stopped with no address.
func (h *HealthProvider) httpStatus() core.ServiceStatus {
	if h.cfg.HTTP == nil {
		return core.ServiceStatus{State: core.StateStopped}
	}
	return h.cfg.HTTP()
}

// counters merges the caller-provided counters with TFTP's. TFTPRequests is
// the total RRQs handled (completed + failed) taken from the listener.
func (h *HealthProvider) counters() core.PXECounters {
	var c core.PXECounters
	if h.cfg.Counters != nil {
		c = h.cfg.Counters()
	}
	if t := h.cfg.TFTP; t != nil {
		c.TFTPRequests = t.RequestsServed() + t.RequestsErrored()
	}
	return c
}

// recentErrors merges the provider's own ring with the TFTP listener's,
// newest first, bounded to maxHealthErrors.
func (h *HealthProvider) recentErrors() []core.RecentError {
	h.mu.Lock()
	merged := make([]core.RecentError, 0, len(h.errs)+maxHealthErrors)
	merged = append(merged, h.errs...)
	h.mu.Unlock()

	if t := h.cfg.TFTP; t != nil {
		merged = append(merged, t.RecentErrors()...)
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].Time.After(merged[j].Time) })
	if len(merged) > maxHealthErrors {
		merged = merged[:maxHealthErrors]
	}
	return merged
}

// stagedStatus reports "ready" when the file exists in dir, else "missing"
// (the BootloadersBIOS/UEFI wire values).
func stagedStatus(dir, name string) string {
	if fileExists(filepath.Join(dir, name)) {
		return "ready"
	}
	return "missing"
}

// dirState classifies one asset directory for the mixed-arch readiness
// aggregation: missing (no directory, or none of the named files), partial
// (the directory exists but only some named files are — staging in
// flight), or ready (every named file present). The constant order is
// load-bearing: bestDirState picks the most advanced state.
type dirState int

const (
	dirMissing dirState = iota
	dirPartial
	dirReady
)

// dirStateOf classifies dir against the named artifact files: ready when
// all are present, partial when the directory exists but fewer are (an
// existing-but-empty directory counts as partial — prep is in flight),
// missing when the directory itself is absent.
func dirStateOf(dir string, names ...string) dirState {
	if !dirExists(dir) {
		return dirMissing
	}
	present := 0
	for _, n := range names {
		if fileExists(filepath.Join(dir, n)) {
			present++
		}
	}
	switch {
	case present == len(names):
		return dirReady
	default:
		return dirPartial
	}
}

// readinessFromDirState maps a dirState onto the wire AssetReadiness value.
func readinessFromDirState(s dirState) core.AssetReadiness {
	switch s {
	case dirReady:
		return core.AssetReady
	case dirPartial:
		return core.AssetPreparing
	default:
		return core.AssetMissing
	}
}

// bestDirState returns the most advanced state among its arguments
// (ready > partial > missing) — the mixed-arch aggregate rule: ready if at
// least one arch is ready, preparing if any dir is mid-flight, missing if
// none is (docs/PLANS/mixed-arch-pxe.md Track B).
func bestDirState(states ...dirState) dirState {
	best := dirMissing
	for _, s := range states {
		if s > best {
			best = s
		}
	}
	return best
}

// discoveryByArch reports the Discovery OS readiness per supported arch
// plus the aggregate. Per-arch assets live in <DiscoveryDir>/<arch>/
// (staged by packaging/entrypoint.sh); the host arch additionally falls
// back to the flat legacy alias <DiscoveryDir>/{vmlinuz,initrd.img} (the
// empty-?arch= boot path and pre-mixed-arch staging), so a ready host
// never reports missing. Non-host archs never inherit the flat alias — it
// may hold a wrong-arch kernel.
//
// Discovery OS staging is a synchronous startup step (never async-prepared
// in the background like the default image), so an empty or partial
// directory (including the empty /data/discovery created by ensureDirs)
// reports AssetMissing rather than AssetPreparing.
func (h *HealthProvider) discoveryByArch() (map[string]core.AssetReadiness, core.AssetReadiness) {
	byArch := make(map[string]core.AssetReadiness, len(core.SupportedArches))
	host := core.HostArch()
	states := make([]dirState, 0, len(core.SupportedArches))
	for _, arch := range core.SupportedArches {
		st := dirMissing
		if dirStateOf(filepath.Join(h.cfg.DiscoveryDir, arch), discoveryKernelName, discoveryInitrdName) == dirReady {
			st = dirReady
		} else if arch == host && dirStateOf(h.cfg.DiscoveryDir, discoveryKernelName, discoveryInitrdName) == dirReady {
			st = dirReady
		}
		byArch[arch] = readinessFromDirState(st)
		states = append(states, st)
	}
	return byArch, readinessFromDirState(bestDirState(states...))
}

// defaultImageByArch reports the default starter image readiness per
// supported arch plus the aggregate. Per-arch artifacts live in
// <ImageDir>/default-<arch>/ (the builder.DefaultImageIDForArch naming);
// the host arch additionally falls back to the legacy flat directory
// (cfg.DefaultImageDir, default /data/images/default), which stays on
// disk after the Track B migration for :previous rollback. Non-host
// archs never inherit the legacy directory.
func (h *HealthProvider) defaultImageByArch() (map[string]core.AssetReadiness, core.AssetReadiness) {
	byArch := make(map[string]core.AssetReadiness, len(core.SupportedArches))
	host := core.HostArch()
	artifacts := []string{discoveryKernelName, discoveryInitrdName, defaultImageRootfsName}
	states := make([]dirState, 0, len(core.SupportedArches))
	for _, arch := range core.SupportedArches {
		st := dirStateOf(filepath.Join(h.cfg.ImageDir, "default-"+arch), artifacts...)
		if st == dirMissing && arch == host {
			st = dirStateOf(h.cfg.DefaultImageDir, artifacts...)
		}
		byArch[arch] = readinessFromDirState(st)
		states = append(states, st)
	}
	return byArch, readinessFromDirState(bestDirState(states...))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
