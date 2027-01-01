package unlocker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// DefaultBinDir is where Dockerfile stages the compiled nvuu-assets binary,
// BOOTX64.EFI, and VERSION file.
const DefaultBinDir = "/opt/fastfarm/unlocker"

// ErrPrepareInProgress is returned when a second Prepare call overlaps an active one.
var ErrPrepareInProgress = errors.New("unlocker: asset preparation already in progress")

// ErrToolchainUnavailable is returned when nvuu-assets is not installed on disk.
var ErrToolchainUnavailable = errors.New("unlocker: nvuu-assets binary not installed")

// AssetsRunner runs the compiled nvuu-assets CLI. Injectable in unit tests.
type AssetsRunner interface {
	Run(ctx context.Context, bin string, args ...string) ([]byte, error)
}

type execAssetsRunner struct{}

func (execAssetsRunner) Run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	return cmd.CombinedOutput()
}

// Manager owns /data/unlocker/ (cache + staged assets) and coordinates
// on-demand SHA-256-verified asset staging and status reporting.
type Manager struct {
	dataDir    string
	binDir     string
	bus        core.EventBus
	httpClient *http.Client
	runner     AssetsRunner
	now        func() time.Time

	// Overridable sources for unit tests.
	kernelSource SourceInput
	utilsSources []SourceInput
	provenSource SourceInput
	skipPins     bool

	mu        sync.Mutex
	preparing bool
	lastErr   string
}

// Option configures a Manager.
type Option func(*Manager)

// WithBinDir overrides the bundled toolchain directory (default DefaultBinDir).
func WithBinDir(dir string) Option { return func(m *Manager) { m.binDir = dir } }

// WithEventBus wires lifecycle event publishing.
func WithEventBus(bus core.EventBus) Option { return func(m *Manager) { m.bus = bus } }

// WithHTTPClient overrides the HTTP client used for downloads.
func WithHTTPClient(c *http.Client) Option { return func(m *Manager) { m.httpClient = c } }

// WithAssetsRunner overrides the external nvuu-assets executor (tests).
func WithAssetsRunner(r AssetsRunner) Option { return func(m *Manager) { m.runner = r } }

// NewManager constructs a Manager rooted at dataDir (e.g. /data/unlocker).
func NewManager(dataDir string, opts ...Option) *Manager {
	m := &Manager{
		dataDir: dataDir,
		binDir:  DefaultBinDir,
		httpClient: &http.Client{
			Timeout: 30 * time.Minute,
		},
		runner:       execAssetsRunner{},
		now:          time.Now,
		kernelSource: PinnedKernelSource,
		utilsSources: PinnedUtilsSources,
		provenSource: PinnedProvenBlob,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// AssetsDir returns the directory holding staged netboot unlocker assets.
func (m *Manager) AssetsDir() string { return filepath.Join(m.dataDir, "assets") }

// CacheDir returns the directory caching verified upstream downloads.
func (m *Manager) CacheDir() string { return filepath.Join(m.dataDir, "cache") }

// AssetsBinPath returns the compiled nvuu-assets executable path.
func (m *Manager) AssetsBinPath() string {
	if m.binDir == "" {
		return ""
	}
	return filepath.Join(m.binDir, "nvuu-assets")
}

// BundledBootEFIPath returns the bundled BOOTX64.EFI path in binDir.
func (m *Manager) BundledBootEFIPath() string {
	if m.binDir == "" {
		return ""
	}
	return filepath.Join(m.binDir, BootEFIName)
}

// Version returns the pinned upstream version string from binDir/VERSION or
// DefaultUpstreamVersion.
func (m *Manager) Version() string {
	if m.binDir != "" {
		if raw, err := os.ReadFile(filepath.Join(m.binDir, "VERSION")); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	return DefaultUpstreamVersion
}

// EnsureBaseAssets idempotently ensures the assets directory, the 1-byte
// tx-no-early-reconnect.txt sentinel, and (when bundled in binDir) BOOTX64.EFI
// are staged under AssetsDir().
func (m *Manager) EnsureBaseAssets() error {
	if err := os.MkdirAll(m.AssetsDir(), 0o755); err != nil {
		return err
	}
	sentinel := filepath.Join(m.AssetsDir(), NoEarlyReconnectFile)
	if st, err := os.Stat(sentinel); err != nil || st.Size() == 0 {
		if err := os.WriteFile(sentinel, []byte("\n"), 0o644); err != nil {
			return err
		}
	}
	if src := m.BundledBootEFIPath(); src != "" {
		if _, err := os.Stat(src); err == nil {
			dst := filepath.Join(m.AssetsDir(), BootEFIName)
			if err := copyFileAtomic(src, dst); err != nil {
				return err
			}
		}
	}
	return nil
}

// AssetPath resolves a whitelisted asset filename under AssetsDir(). Returns
// ("", false) for any non-whitelisted or escaping path.
func (m *Manager) AssetPath(file string) (string, bool) {
	if !AllowedAssetFiles()[file] {
		return "", false
	}
	root := filepath.Clean(m.AssetsDir())
	p := filepath.Clean(filepath.Join(root, file))
	if !strings.HasPrefix(p, root+string(os.PathSeparator)) {
		return "", false
	}
	return p, true
}

// FamiliesReady reports whether BOOTX64.EFI, tx-no-early-reconnect.txt, and
// every required asset for the requested families exist and are non-empty.
func (m *Manager) FamiliesReady(families []string) bool {
	if len(families) == 0 {
		return false
	}
	if !nonEmptyFile(filepath.Join(m.AssetsDir(), BootEFIName)) {
		return false
	}
	if !nonEmptyFile(filepath.Join(m.AssetsDir(), NoEarlyReconnectFile)) {
		return false
	}
	for _, fam := range families {
		files := FilesForFamily(fam)
		if len(files) == 0 {
			return false
		}
		for _, f := range files {
			if !nonEmptyFile(filepath.Join(m.AssetsDir(), f)) {
				return false
			}
		}
	}
	return true
}

// Status returns a live snapshot of toolchain availability, per-family staged
// asset readiness, active preparation state, and the provided config.
func (m *Manager) Status(cfg core.UnlockerConfigDTO, eligibleNodes int) core.UnlockerStatusDTO {
	m.mu.Lock()
	preparing := m.preparing
	lastErr := m.lastErr
	m.mu.Unlock()

	bootReady := nonEmptyFile(filepath.Join(m.AssetsDir(), BootEFIName))
	binReady := isExecutable(m.AssetsBinPath())

	fams := make([]core.UnlockerFamilyStatusDTO, 0, len(AllFamilies))
	for _, fam := range AllFamilies {
		files := FilesForFamily(fam)
		var missing []string
		var total int64
		for _, f := range files {
			st, err := os.Stat(filepath.Join(m.AssetsDir(), f))
			if err != nil || st.IsDir() || st.Size() == 0 {
				missing = append(missing, f)
			} else {
				total += st.Size()
			}
		}
		fams = append(fams, core.UnlockerFamilyStatusDTO{
			Family:       fam,
			Ready:        len(missing) == 0,
			MissingFiles: missing,
			TotalBytes:   total,
		})
	}

	return core.UnlockerStatusDTO{
		Available:     binReady && (bootReady || nonEmptyFile(m.BundledBootEFIPath())),
		Version:       m.Version(),
		Preparing:     preparing,
		LastError:     lastErr,
		BootEFIReady:  bootReady,
		Families:      fams,
		Config:        cfg,
		EligibleNodes: eligibleNodes,
	}
}

// StartPrepare validates req and starts background asset preparation. Returns
// ErrPrepareInProgress if another preparation is already running, or
// ErrToolchainUnavailable if nvuu-assets is absent.
func (m *Manager) StartPrepare(req core.UnlockerPrepareRequest, tu10xPayload string) ([]string, error) {
	families, err := NormalizeFamilies(req.Families)
	if err != nil {
		return nil, err
	}
	utilsSource := strings.ToLower(strings.TrimSpace(req.UtilsSource))
	if utilsSource == "" {
		utilsSource = "auto"
	}
	switch utilsSource {
	case "auto", "arch", "run":
	default:
		return nil, fmt.Errorf("unlocker: invalid utils_source %q (want auto, arch, or run)", req.UtilsSource)
	}
	if !isExecutable(m.AssetsBinPath()) {
		return nil, ErrToolchainUnavailable
	}
	if tu10xPayload == "" {
		tu10xPayload = Tu10xPayloadAllGates
	}

	m.mu.Lock()
	if m.preparing {
		m.mu.Unlock()
		return nil, ErrPrepareInProgress
	}
	m.preparing = true
	m.lastErr = ""
	m.mu.Unlock()

	go func() {
		err := m.runPrepare(context.Background(), families, utilsSource, tu10xPayload)
		m.mu.Lock()
		m.preparing = false
		if err != nil {
			m.lastErr = err.Error()
		}
		m.mu.Unlock()
		if err != nil {
			log.Printf("unlocker: prepare failed: %v", err)
			m.publish(core.EventError, fmt.Sprintf("nv-uefi-unlocker prepare failed: %v", err))
		} else {
			log.Printf("unlocker: prepare ready for families [%s]", strings.Join(families, ", "))
			m.publish(core.EventBuild, fmt.Sprintf("nv-uefi-unlocker assets ready (%s)", strings.Join(families, ", ")))
		}
	}()
	return families, nil
}

// Prepare runs asset preparation synchronously (used by tests and CLI helpers).
func (m *Manager) Prepare(ctx context.Context, req core.UnlockerPrepareRequest, tu10xPayload string) error {
	families, err := NormalizeFamilies(req.Families)
	if err != nil {
		return err
	}
	utilsSource := strings.ToLower(strings.TrimSpace(req.UtilsSource))
	if utilsSource == "" {
		utilsSource = "auto"
	}
	if !isExecutable(m.AssetsBinPath()) {
		return ErrToolchainUnavailable
	}
	if tu10xPayload == "" {
		tu10xPayload = Tu10xPayloadAllGates
	}
	m.mu.Lock()
	if m.preparing {
		m.mu.Unlock()
		return ErrPrepareInProgress
	}
	m.preparing = true
	m.lastErr = ""
	m.mu.Unlock()

	err = m.runPrepare(ctx, families, utilsSource, tu10xPayload)
	m.mu.Lock()
	m.preparing = false
	if err != nil {
		m.lastErr = err.Error()
	}
	m.mu.Unlock()
	return err
}

func (m *Manager) runPrepare(ctx context.Context, families []string, utilsSource, tu10xPayload string) error {
	if err := m.EnsureBaseAssets(); err != nil {
		return err
	}
	if err := os.MkdirAll(m.CacheDir(), 0o755); err != nil {
		return err
	}
	log.Printf("unlocker: preparing families [%s] (tu10x_payload=%s utils_source=%s)",
		strings.Join(families, ","), tu10xPayload, utilsSource)
	m.publish(core.EventBuild, fmt.Sprintf("nv-uefi-unlocker staging started (%s)", strings.Join(families, ", ")))

	srcTar, err := m.fetchVerify(ctx, m.kernelSource)
	if err != nil {
		return fmt.Errorf("fetch kernel module source: %w", err)
	}

	utilsPath, utilsKind, err := m.resolveUtils(ctx, utilsSource)
	if err != nil {
		return err
	}

	needsTuring := hasAny(families, FamilyTU10X, FamilyTU11X)
	needsScrub := hasAny(families, FamilyGA102, FamilyAD102)
	var provenPath string
	if needsTuring {
		provenPath, err = m.fetchVerify(ctx, m.provenSource)
		if err != nil {
			return fmt.Errorf("fetch proven Turing GspRmBoot blob: %w", err)
		}
	}

	staging, err := os.MkdirTemp(m.dataDir, "staging-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	bin := m.AssetsBinPath()
	// 1. Extract shared GSP ELFs (gsp_ga10x.bin + gsp_tu10x.bin).
	fwCmd := "fw"
	if utilsKind == "run" {
		fwCmd = "fw-run"
	}
	if err := m.execAssets(ctx, bin, fwCmd, utilsPath, staging); err != nil {
		return err
	}

	// 2. Shared SEC2 scrubber for Ampere/Ada.
	if needsScrub {
		if err := m.execAssets(ctx, bin, "extract-scrub", srcTar, staging); err != nil {
			return err
		}
	}

	// 3. Per-family extraction and V67 payload generation.
	var gaSigFams, tuSigFams []string
	for _, fam := range families {
		switch fam {
		case FamilyGA102:
			gaSigFams = append(gaSigFams, "ga10x")
		case FamilyAD102:
			gaSigFams = append(gaSigFams, "ad10x")
		case FamilyTU10X:
			tuSigFams = append(tuSigFams, "tu10x")
		case FamilyTU11X:
			tuSigFams = append(tuSigFams, "tu11x")
		}
	}
	if len(gaSigFams) > 0 {
		args := append([]string{"gsp-sections", filepath.Join(staging, "gsp_ga10x.bin"), staging}, gaSigFams...)
		if err := m.execAssets(ctx, bin, args...); err != nil {
			return err
		}
	}
	if len(tuSigFams) > 0 {
		args := append([]string{"gsp-sections", filepath.Join(staging, "gsp_tu10x.bin"), staging}, tuSigFams...)
		if err := m.execAssets(ctx, bin, args...); err != nil {
			return err
		}
	}

	var publishFiles []string
	seenPublish := make(map[string]bool)
	addPublish := func(names ...string) {
		for _, n := range names {
			if !seenPublish[n] {
				seenPublish[n] = true
				publishFiles = append(publishFiles, n)
			}
		}
	}

	for _, fam := range families {
		switch fam {
		case FamilyAD102:
			if err := m.execAssets(ctx, bin, "extract-ad102", srcTar, staging); err != nil {
				return err
			}
			v67 := filepath.Join(staging, "v67-ad102-four-plm.bin")
			if err := m.execAssets(ctx, bin, "generate-ad102", v67); err != nil {
				return err
			}
			if err := m.verifyReadbackSHA(v67, V67PinAD102); err != nil {
				return err
			}
			if err := copyFileAtomic(filepath.Join(staging, "fwimage_ad10x.bin"), filepath.Join(staging, "fwimage_ad102.bin")); err != nil {
				return err
			}
			if err := copyFileAtomic(filepath.Join(staging, "fwsignature_ad10x.bin"), filepath.Join(staging, "fwsignature_ad102.bin")); err != nil {
				return err
			}
		case FamilyGA102:
			if err := m.execAssets(ctx, bin, "extract", srcTar, staging); err != nil {
				return err
			}
			v67 := filepath.Join(staging, "v67-ga102-four-plm.bin")
			if err := m.execAssets(ctx, bin, "generate", v67); err != nil {
				return err
			}
			if err := m.verifyReadbackSHA(v67, V67PinGA102); err != nil {
				return err
			}
			if err := copyFileAtomic(filepath.Join(staging, "fwimage_ga10x.bin"), filepath.Join(staging, "fwimage_ga102.bin")); err != nil {
				return err
			}
			if err := copyFileAtomic(filepath.Join(staging, "fwsignature_ga10x.bin"), filepath.Join(staging, "fwsignature_ga102.bin")); err != nil {
				return err
			}
		case FamilyTU10X:
			if err := m.execAssets(ctx, bin, "extract-tu10x", srcTar, staging); err != nil {
				return err
			}
			v67 := filepath.Join(staging, "v67-tu10x-four-plm.bin")
			if err := m.execAssets(ctx, bin, "generate-tu10x", "--golden", tu10xPayload, v67); err != nil {
				return err
			}
			wantPin := V67PinTU10XAllGates
			if tu10xPayload == Tu10xPayloadSS {
				wantPin = V67PinTU10XSS
			}
			if err := m.verifyReadbackSHA(v67, wantPin); err != nil {
				return err
			}
			cmp := filepath.Join(staging, CMP40HXGen3Payload)
			if err := m.execAssets(ctx, bin, "generate-cmp-gen3", cmp); err != nil {
				return err
			}
			if err := m.verifyReadbackSHA(cmp, V67PinTU10XCMP40Gen3); err != nil {
				return err
			}
			if err := m.sliceProven(ctx, bin, provenPath, staging, FamilyTU10X); err != nil {
				return err
			}
		case FamilyTU11X:
			if err := m.execAssets(ctx, bin, "extract-tu11x", srcTar, staging); err != nil {
				return err
			}
			v67 := filepath.Join(staging, "v67-tu11x-four-plm.bin")
			if err := m.execAssets(ctx, bin, "generate-tu11x", v67); err != nil {
				return err
			}
			if err := m.verifyReadbackSHA(v67, V67PinTU11X); err != nil {
				return err
			}
			if err := m.sliceProven(ctx, bin, provenPath, staging, FamilyTU11X); err != nil {
				return err
			}
		}
		addPublish(FilesForFamily(fam)...)
	}

	// Verify every expected output is present and non-empty before publishing.
	for _, f := range publishFiles {
		if !nonEmptyFile(filepath.Join(staging, f)) {
			return fmt.Errorf("unlocker: staged asset %s missing or empty", f)
		}
	}
	for _, f := range publishFiles {
		src := filepath.Join(staging, f)
		dst := filepath.Join(m.AssetsDir(), f)
		if err := copyFileAtomic(src, dst); err != nil {
			return fmt.Errorf("unlocker: publish %s: %w", f, err)
		}
	}
	return nil
}

func (m *Manager) sliceProven(ctx context.Context, bin, provenPath, staging, fam string) error {
	if err := m.execAssets(ctx, bin, "slice-proven-rm-boot", provenPath, staging, fam); err != nil {
		return err
	}
	out := filepath.Join(staging, "gsp_boot_"+fam+".bin")
	if !m.skipPins {
		st, err := os.Stat(out)
		if err != nil {
			return err
		}
		if st.Size() != ProvenSliceLen {
			return fmt.Errorf("unlocker: gsp_boot_%s.bin is %d bytes, want %d", fam, st.Size(), ProvenSliceLen)
		}
		if err := m.verifyReadbackSHA(out, ProvenSliceSHA); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) execAssets(ctx context.Context, bin string, args ...string) error {
	log.Printf("unlocker: [assets] %s", strings.Join(args, " "))
	out, err := m.runner.Run(ctx, bin, args...)
	if err != nil {
		tail := strings.TrimSpace(string(out))
		if len(tail) > 512 {
			tail = tail[len(tail)-512:]
		}
		return fmt.Errorf("nvuu-assets %s failed: %w (%s)", args[0], err, tail)
	}
	return nil
}

func (m *Manager) resolveUtils(ctx context.Context, utilsSource string) (string, string, error) {
	var errs []string
	for _, src := range m.utilsSources {
		if utilsSource != "auto" && src.ID != utilsSource {
			continue
		}
		p, err := m.fetchVerify(ctx, src)
		if err == nil {
			log.Printf("unlocker: resolved nvidia-utils via %s (%s)", src.ID, src.Name)
			return p, src.Kind, nil
		}
		log.Printf("unlocker: nvidia-utils source %s failed: %v", src.ID, err)
		errs = append(errs, fmt.Sprintf("%s: %v", src.ID, err))
	}
	return "", "", fmt.Errorf("all pinned nvidia-utils sources failed (%s)", strings.Join(errs, "; "))
}

func (m *Manager) fetchVerify(ctx context.Context, src SourceInput) (string, error) {
	dest := filepath.Join(m.CacheDir(), src.Name)
	if sha, err := sha256File(dest); err == nil && sha == src.SHA {
		log.Printf("unlocker: cached %s SHA-256 verified", src.Name)
		return dest, nil
	}
	_ = os.Remove(dest)
	part := dest + ".part"

	var lastErr error
	for _, u := range src.URLs {
		log.Printf("unlocker: downloading %s from %s", src.Name, u)
		if err := m.downloadResumable(ctx, u, part); err != nil {
			lastErr = err
			log.Printf("unlocker: download failed (%s): %v", u, err)
			continue
		}
		got, err := sha256File(part)
		if err != nil {
			lastErr = err
			continue
		}
		if got != src.SHA {
			_ = os.Remove(part)
			lastErr = fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", src.Name, got, src.SHA)
			log.Printf("unlocker: %v", lastErr)
			continue
		}
		if err := os.Rename(part, dest); err != nil {
			return "", err
		}
		log.Printf("unlocker: verified %s (sha256=%s)", src.Name, got[:12])
		return dest, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no download URLs configured for %s", src.Name)
	}
	return "", lastErr
}

func (m *Manager) downloadResumable(ctx context.Context, url, partPath string) error {
	var existing int64
	if st, err := os.Stat(partPath); err == nil {
		existing = st.Size()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if existing > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existing))
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	flags := os.O_CREATE | os.O_WRONLY
	switch resp.StatusCode {
	case http.StatusPartialContent:
		flags |= os.O_APPEND
	case http.StatusOK:
		flags |= os.O_TRUNC
	case http.StatusRequestedRangeNotSatisfiable:
		// Stale .part larger than remote — discard and retry clean once.
		_ = os.Remove(partPath)
		req2, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp2, err := m.httpClient.Do(req2)
		if err != nil {
			return err
		}
		defer resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK {
			return fmt.Errorf("HTTP %d", resp2.StatusCode)
		}
		f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(f, resp2.Body)
		return err
	default:
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

func (m *Manager) verifyReadbackSHA(path, want string) error {
	if m.skipPins {
		return nil
	}
	got, err := sha256File(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("unlocker: readback SHA-256 mismatch for %s: got %s, want %s", filepath.Base(path), got, want)
	}
	return nil
}

func (m *Manager) publish(typ core.EventType, msg string) {
	if m.bus == nil {
		return
	}
	m.bus.Publish(core.Event{
		ID:      core.NewEventID(),
		Type:    typ,
		Time:    m.now(),
		Message: msg,
	})
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func nonEmptyFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}

func isExecutable(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && (st.Mode()&0o111 != 0)
}

func hasAny(list []string, targets ...string) bool {
	for _, x := range list {
		for _, t := range targets {
			if x == t {
				return true
			}
		}
	}
	return false
}
