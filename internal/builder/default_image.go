package builder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

	// legacyDefaultKernelArgs are the console args of the pre-mixed-arch
	// single-arch built-in default image (EnsureDefault). Kept verbatim so
	// the legacy record does not change on any host architecture.
	legacyDefaultKernelArgs = "console=tty0 console=ttyS0,115200"
)

// ErrNoDefaultSource is returned by EnsureDefault when the default image
// has not been prepared yet and no source was configured via
// WithDefaultSource. Wave 2C/3A wiring points the builder at the bundled
// Containerfile (or a prebuilt OCI reference) shipped with the runtime
// image.
var ErrNoDefaultSource = errors.New("builder: no default image source configured (use WithDefaultSource)")

// DefaultImageIDForArch returns the well-known ID (and display name) of the
// built-in starter image for arch: "default-x86_64", "default-arm64"
// (docs/PLANS/mixed-arch-pxe.md Track B). Their artifacts live at
// <dataDir>/default-<arch>/ alongside the legacy <dataDir>/default/.
func DefaultImageIDForArch(arch string) string {
	return "default-" + arch
}

// defaultKernelArgsForArch returns the console kernel arguments recorded on
// a built-in default image of arch: arm64 boards expose their serial console
// on ttyAMA0, x86_64 on ttyS0 (both keep the primary VGA/tty0 console).
func defaultKernelArgsForArch(arch string) string {
	if arch == core.ArchARM64 {
		return "console=tty0 console=ttyAMA0,115200"
	}
	return legacyDefaultKernelArgs
}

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

	return b.ensureDefaultBuilt(ctx, DefaultImageID, defaultHostArch(), legacyDefaultKernelArgs)
}

// EnsureDefaults prepares the built-in starter image for the mixed-arch boot
// chain (docs/PLANS/mixed-arch-pxe.md Track B): one record per architecture,
// ID/Name "default-<arch>", artifacts at <dataDir>/default-<arch>/.
//
// Complete prebuilt bundles under <bundlesDir>/default/<arch>/ are seeded by
// copying — no buildah/skopeo/mksquashfs runs. When no complete bundle
// exists for any supported arch, the host-arch build fallback runs instead
// (ErrNoDefaultSource when no source is configured), so bare checkouts and
// dev runs behave exactly as before Track B.
//
// The legacy <dataDir>/default/ row and directory are left untouched;
// migrating an existing legacy row is cmd/fastfarm's job.
func (b *Builder) EnsureDefaults(ctx context.Context) ([]*core.Image, error) {
	b.defaultMu.Lock()
	defer b.defaultMu.Unlock()

	if arches := b.bundledDefaultArches(); len(arches) > 0 {
		imgs := make([]*core.Image, 0, len(arches))
		var lastErr error
		for _, arch := range arches {
			img, err := b.ensureBundledDefault(ctx, arch)
			if err != nil {
				log.Printf("default-image: seeding %s from bundle failed: %v", arch, err)
				lastErr = err
				continue
			}
			imgs = append(imgs, img)
		}
		if len(imgs) == 0 {
			return nil, lastErr
		}
		return imgs, nil
	}
	// No usable bundle: fall back to building the host-arch default.
	arch := defaultHostArch()
	img, err := b.ensureDefaultBuilt(ctx, DefaultImageIDForArch(arch), arch, defaultKernelArgsForArch(arch))
	if err != nil {
		return nil, err
	}
	return []*core.Image{img}, nil
}

// ensureDefaultBuilt is the shared acquisition engine behind EnsureDefault
// and the bundle-less EnsureDefaults fallback: it idempotently prepares
// <dataDir>/<id>/ from b.defaultSource (existing file path → Containerfile
// via buildah, anything else → OCI reference via skopeo) and returns a
// synthetic record stamped with the given arch/kernelArgs. Callers serialize
// via b.defaultMu.
func (b *Builder) ensureDefaultBuilt(ctx context.Context, id, arch, kernelArgs string) (*core.Image, error) {
	finalDir := filepath.Join(b.dataDir, id)
	wantStamp, err := b.defaultSourceStamp()
	if err != nil {
		return nil, err
	}
	// Fast path: already prepared on a previous launch (or an earlier
	// concurrent call) from the same default source — nothing to do.
	if err := validateArtifacts(finalDir); err == nil {
		if wantStamp == "" || defaultStampMatches(finalDir, wantStamp) {
			return b.defaultRecordFor(id, arch, kernelArgs, finalDir), nil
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
	staging, err := newStagingDir(b.dataDir, id)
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
	if err := b.acquireDefaultRootfs(ctx, staging, rootfsDir, id, lg); err != nil {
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

	b.publish(core.Image{ID: id, Name: id},
		fmt.Sprintf("default image prepared: %s", finalDir))
	return b.defaultRecordFor(id, arch, kernelArgs, finalDir), nil
}

// acquireDefaultRootfs prepares the default image rootfs from the
// configured source: an existing file path is a Containerfile (buildah),
// anything else is an OCI reference (skopeo). id is the image ID (used for
// the buildah tag); the display name matches the ID.
func (b *Builder) acquireDefaultRootfs(ctx context.Context, stagingDir, rootfsDir, id string, lg *buildLog) error {
	if _, err := os.Stat(b.defaultSource); err == nil {
		img := core.Image{
			ID:                id,
			Name:              id,
			ContainerfilePath: b.defaultSource,
		}
		return b.acquireContainerfile(ctx, img, stagingDir, rootfsDir, lg)
	}
	img := core.Image{
		ID:     id,
		Name:   id,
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

// defaultRecordFor builds the core.Image descriptor for a prepared built-in
// default starter image: synthetic (not a store row; see the frozen
// ImageSource contract), with ID == Name, artifacts pointing at finalDir.
func (b *Builder) defaultRecordFor(id, arch, kernelArgs, finalDir string) *core.Image {
	paths := artifactPaths(finalDir)
	return &core.Image{
		ID:          id,
		Name:        id,
		Arch:        arch,
		BuildStatus: core.BuildReady,
		KernelPath:  paths.kernel,
		InitrdPath:  paths.initrd,
		RootfsPath:  paths.rootfs,
		KernelArgs:  kernelArgs,
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
		UpdatedAt:   b.now(),
	}
}

// bundledDefaultArches returns the supported architectures (in
// core.SupportedArches order) that have a complete prebuilt default bundle
// under <bundlesDir>/default/<arch>/: all three artifacts present and
// non-empty. Empty when no bundles dir is configured or no bundle is
// complete.
func (b *Builder) bundledDefaultArches() []string {
	if b.bundlesDir == "" {
		return nil
	}
	var out []string
	for _, arch := range core.SupportedArches {
		if validateArtifacts(filepath.Join(b.bundlesDir, "default", arch)) == nil {
			out = append(out, arch)
		}
	}
	return out
}

// ensureBundledDefault seeds <dataDir>/default-<arch>/ from the prebuilt
// bundle at <bundlesDir>/default/<arch>/ — a pure copy, running no
// buildah/skopeo/mksquashfs. The bundle's own .source-sha256 (when shipped)
// or a digest over the three artifacts acts as the cache stamp: a matching
// stamp plus valid artifacts short-circuits with zero copying.
func (b *Builder) ensureBundledDefault(ctx context.Context, arch string) (*core.Image, error) {
	id := DefaultImageIDForArch(arch)
	bundleDir := filepath.Join(b.bundlesDir, "default", arch)
	finalDir := filepath.Join(b.dataDir, id)

	stamp, err := bundleStamp(bundleDir)
	if err != nil {
		return nil, err
	}
	// Fast path: already seeded from this exact bundle on a previous launch.
	if err := validateArtifacts(finalDir); err == nil && defaultStampMatches(finalDir, stamp) {
		return b.defaultRecordFor(id, arch, defaultKernelArgsForArch(arch), finalDir), nil
	}

	staging, err := newStagingDir(b.dataDir, id)
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staging)
		}
	}()
	for _, name := range []string{artifactKernel, artifactInitrd, artifactRootfs} {
		if err := copyFile(filepath.Join(bundleDir, name), filepath.Join(staging, name)); err != nil {
			return nil, fmt.Errorf("builder: seed %s from bundle: %w", id, err)
		}
	}
	if err := os.WriteFile(filepath.Join(staging, defaultSourceStampFile), []byte(stamp+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("builder: write bundle stamp: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("builder: seed default image cancelled: %w", err)
	}
	if err := swapIntoPlace(staging, finalDir); err != nil {
		return nil, err
	}
	published = true

	b.publish(core.Image{ID: id, Name: id},
		fmt.Sprintf("default image seeded from bundle: %s", finalDir))
	return b.defaultRecordFor(id, arch, defaultKernelArgsForArch(arch), finalDir), nil
}

// bundleStamp computes the cache stamp of a prebuilt bundle: the bundle's
// own .source-sha256 content when shipped (CI stamps the recipe input
// digest there), otherwise "bundle:<sha256>" over the three artifact files
// in fixed order.
func bundleStamp(bundleDir string) (string, error) {
	if data, err := os.ReadFile(filepath.Join(bundleDir, defaultSourceStampFile)); err == nil {
		if s := strings.TrimSpace(string(data)); s != "" {
			return s, nil
		}
	}
	h := sha256.New()
	for _, name := range []string{artifactKernel, artifactInitrd, artifactRootfs} {
		f, err := os.Open(filepath.Join(bundleDir, name))
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(h, f); err != nil {
			_ = f.Close()
			return "", err
		}
		_ = f.Close()
	}
	return "bundle:" + hex.EncodeToString(h.Sum(nil)), nil
}
