package builder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// default_image.go implements the auto-prepared built-in starter image
// (docs/DESIGN_SPEC.md §4 "Default Starter Image", docs/GETTING_STARTED.md):
// on first launch FastFarm prepares /data/images/default/ so nodes can boot
// immediately, before any operator-defined image exists.
//
// EnsureDefault owns only the artifacts on disk (never mutating the Store
// directly) and returns a *core.Image descriptor (with Source = SourceBuiltin)
// that cmd/fastfarm registers idempotently in SQLite so SelectImage, the Images
// page, and /api/v1/selection/preview see it cleanly.

const (
	// DefaultImageID is the well-known ID of the built-in starter image.
	// Its artifacts live at <dataDir>/default/, matching internal/pxe's
	// DefaultImageDir (/data/images/default with the default data dir).
	DefaultImageID = "default"

	// DefaultImageName is the display name of the built-in starter image.
	DefaultImageName = "default"

	// defaultSourceStampFile records a digest of the Containerfile content
	// (or OCI reference) that produced /data/images/default/. When a
	// FastFarm upgrade ships an updated default Containerfile, a mismatched
	// or missing stamp invalidates the cache and triggers a clean rebuild.
	defaultSourceStampFile = ".source-sha256"
)

// ErrNoDefaultSource is returned by EnsureDefault when the default image
// has not been prepared yet and no source was configured via
// WithDefaultSource. Wave 2C/3A wiring points the builder at the bundled
// Containerfile (or a prebuilt OCI reference) shipped with the runtime
// image.
var ErrNoDefaultSource = errors.New("builder: no default image source configured (use WithDefaultSource)")

// EnsureDefault implements core.ImageBuilder.EnsureDefault: it idempotently
// prepares the built-in `default` starter image into <dataDir>/default/ on
// first launch and returns its record.
//
// When all three artifacts (vmlinuz, initrd.img, rootfs.squashfs) already
// exist and are non-empty, the prepared record is returned without any
// external command running — repeat launches are free. Otherwise the image
// is (re)built through the same acquire → extract → pack → atomic-swap
// pipeline as Build: an existing file path in WithDefaultSource is treated
// as a Containerfile (built with buildah), anything else as an OCI
// reference (pulled with skopeo). Concurrent calls are serialized so the
// default image is built exactly once.
//
// The returned *core.Image is synthetic (not a store row; see the frozen
// ImageSource contract): ID/Name are "default", IsDefault and Enabled are
// true, BuildStatus is ready, and the artifact paths point at the files on
// disk.
func (b *Builder) EnsureDefault(ctx context.Context) (*core.Image, error) {
	b.defaultMu.Lock()
	defer b.defaultMu.Unlock()

	finalDir := filepath.Join(b.dataDir, DefaultImageID)
	wantStamp, err := b.defaultSourceStamp()
	if err != nil {
		return nil, err
	}
	// Fast path: already prepared on a previous launch (or an earlier
	// concurrent call) from the same default source — nothing to do.
	if err := validateArtifacts(finalDir); err == nil {
		if wantStamp == "" || defaultStampMatches(finalDir, wantStamp) {
			return b.defaultRecord(finalDir), nil
		}
		log.Printf("default-image: source changed (%s); rebuilding %s", b.defaultSource, finalDir)
	}
	if b.defaultSource == "" {
		return nil, ErrNoDefaultSource
	}

	// Tee every buildLog line to the server logger (docs/PLANS/logs-page.md
	// Track B): buildah/skopeo/mksquashfs command lines and their combined
	// output flow into docker logs and — via the stdlib-log ring tee'd in
	// cmd/fastfarm — onto the Logs page, so a failed default-image build
	// (e.g. buildah exit 125) shows the tool's actual output instead of
	// dying with the error.
	lg := newBuildLog(func(line string) { log.Printf("default-image: %s", line) })
	staging, err := newStagingDir(b.dataDir, DefaultImageID)
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staging)
		}
	}()

	rootfsDir := filepath.Join(staging, "rootfs")
	if err := b.acquireDefaultRootfs(ctx, staging, rootfsDir, lg); err != nil {
		return nil, err
	}
	if err := extractBootArtifacts(rootfsDir, staging, lg); err != nil {
		return nil, err
	}
	if err := b.packRootfs(ctx, rootfsDir, staging, lg); err != nil {
		return nil, err
	}
	// The packed squashfs supersedes the unpacked tree; discard it so the
	// published directory holds only the three netboot artifacts.
	discardRootfs(rootfsDir, lg)
	if err := validateArtifacts(staging); err != nil {
		return nil, err
	}
	if wantStamp != "" {
		if err := os.WriteFile(filepath.Join(staging, defaultSourceStampFile), []byte(wantStamp+"\n"), 0o644); err != nil {
			return nil, fmt.Errorf("builder: write default source stamp: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("builder: prepare default image cancelled: %w", err)
	}
	if err := swapIntoPlace(staging, finalDir); err != nil {
		return nil, err
	}
	published = true

	b.publish(core.Image{ID: DefaultImageID, Name: DefaultImageName},
		fmt.Sprintf("default image prepared: %s", finalDir))
	return b.defaultRecord(finalDir), nil
}

// acquireDefaultRootfs prepares the default image rootfs from the
// configured source: an existing file path is a Containerfile (buildah),
// anything else is an OCI reference (skopeo).
func (b *Builder) acquireDefaultRootfs(ctx context.Context, stagingDir, rootfsDir string, lg *buildLog) error {
	if _, err := os.Stat(b.defaultSource); err == nil {
		img := core.Image{
			ID:                DefaultImageID,
			Name:              DefaultImageName,
			ContainerfilePath: b.defaultSource,
		}
		return b.acquireContainerfile(ctx, img, stagingDir, rootfsDir, lg)
	}
	img := core.Image{
		ID:     DefaultImageID,
		Name:   DefaultImageName,
		OCIRef: b.defaultSource,
	}
	_, err := b.acquireOCI(ctx, img, stagingDir, rootfsDir, lg)
	return err
}

// defaultHostArch returns the normalized FastFarm node architecture string
// matching the running binary ("x86_64" on amd64, "arm64" on arm64).
func defaultHostArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "arm64"
	default:
		return runtime.GOARCH
	}
}

// defaultSourceStamp computes a stable digest identifying b.defaultSource:
//   - "" when no defaultSource is configured (fast path accepts any valid dir)
//   - "file:<sha256>" when defaultSource is a readable file (Containerfile)
//   - "oci:<sha256>" when defaultSource is an OCI image reference string
func (b *Builder) defaultSourceStamp() (string, error) {
	if b.defaultSource == "" {
		return "", nil
	}
	fi, err := os.Stat(b.defaultSource)
	if err == nil && !fi.IsDir() {
		data, err := os.ReadFile(b.defaultSource)
		if err != nil {
			return "", fmt.Errorf("builder: read default source %s: %w", b.defaultSource, err)
		}
		sum := sha256.Sum256(data)
		return "file:" + hex.EncodeToString(sum[:]), nil
	}
	sum := sha256.Sum256([]byte(b.defaultSource))
	return "oci:" + hex.EncodeToString(sum[:]), nil
}

// defaultStampMatches reports whether dir contains a .source-sha256 file equal
// to want.
func defaultStampMatches(dir, want string) bool {
	got, err := os.ReadFile(filepath.Join(dir, defaultSourceStampFile))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(got)) == want
}

// defaultRecord builds the core.Image descriptor for the prepared built-in
// default starter image.
func (b *Builder) defaultRecord(finalDir string) *core.Image {
	paths := artifactPaths(finalDir)
	return &core.Image{
		ID:          DefaultImageID,
		Name:        DefaultImageName,
		Arch:        defaultHostArch(),
		BuildStatus: core.BuildReady,
		KernelPath:  paths.kernel,
		InitrdPath:  paths.initrd,
		RootfsPath:  paths.rootfs,
		KernelArgs:  "console=tty0 console=ttyS0,115200",
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
		UpdatedAt:   b.now(),
	}
}
