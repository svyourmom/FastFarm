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
	DefaultBootloaderDir   = "/data/bootloaders"
	DefaultDiscoveryDir    = "/data/discovery"
	DefaultImageDir        = "/data/images/default"
	BootloaderBIOSName     = "undionly.kpxe"
	BootloaderUEFIName     = "ipxe.efi"
	discoveryKernelName    = "vmlinuz"
	discoveryInitrdName    = "initrd.img"
	defaultImageRootfsName = "rootfs.squashfs"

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

	// Counters provides the non-TFTP counters (iPXE scripts served,
	// checkins, ready callbacks) from the API track. TFTPRequests is
	// overwritten from the TFTP listener when one is configured.
	// Nil → zeros.
	Counters func() core.PXECounters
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
		Interface:       h.cfg.Interface,
		IPAddress:       h.cfg.IPAddress,
		TFTP:            h.tftpStatus(),
		HTTP:            h.httpStatus(),
		BootloadersBIOS: stagedStatus(h.cfg.BootloaderDir, BootloaderBIOSName),
		BootloadersUEFI: stagedStatus(h.cfg.BootloaderDir, BootloaderUEFIName),
		DiscoveryOS:     dirReadiness(h.cfg.DiscoveryDir, discoveryKernelName, discoveryInitrdName),
		DefaultImage:    imageReadiness(h.cfg.DefaultImageDir),
		Option66:        h.cfg.IPAddress,
		Option67UEFI:    BootloaderUEFIName,
		Option67BIOS:    BootloaderBIOSName,
		RecentErrors:    []core.RecentError{},
	}

	hp.Counters = h.counters()
	hp.RecentErrors = h.recentErrors()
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

// dirReadiness reports AssetReady when every named file exists under dir.
// A missing directory is AssetMissing; a partially staged directory is also
// reported as AssetMissing (Discovery OS staging is a one-shot startup step;
// the "preparing" state is reserved for the default image below).
func dirReadiness(dir string, names ...string) core.AssetReadiness {
	if !dirExists(dir) {
		return core.AssetMissing
	}
	for _, n := range names {
		if !fileExists(filepath.Join(dir, n)) {
			return core.AssetMissing
		}
	}
	return core.AssetReady
}

// imageReadiness reports the default starter image state: ready when all
// artifacts (vmlinuz, initrd.img, rootfs.squashfs) are present, preparing
// while the first-launch prep is mid-flight (directory exists, artifacts
// incomplete), missing when the directory does not exist at all.
func imageReadiness(dir string) core.AssetReadiness {
	if !dirExists(dir) {
		return core.AssetMissing
	}
	all := []string{discoveryKernelName, discoveryInitrdName, defaultImageRootfsName}
	complete := true
	for _, n := range all {
		if !fileExists(filepath.Join(dir, n)) {
			complete = false
			break
		}
	}
	if complete {
		return core.AssetReady
	}
	return core.AssetPreparing
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
