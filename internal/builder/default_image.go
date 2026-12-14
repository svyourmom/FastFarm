package builder

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"

	"github.com/svyourmom/fastfarm/internal/core"
)

// default_image.go implements the auto-prepared built-in starter image
// (docs/DESIGN_SPEC.md §4 "Default Starter Image", docs/GETTING_STARTED.md):
// on first launch FastFarm prepares /data/images/default/ so nodes can boot
// immediately, before any operator-defined image exists.
//
// Frozen-contract note: core.ImageSource documents that builtin images (the
// default starter image and the Discovery OS) are NOT rows in the images
// table and therefore have no source. EnsureDefault consequently never
// touches the Store — it prepares the artifacts on disk and returns a
// synthetic *core.Image record describing them.

const (
	// DefaultImageID is the well-known ID of the built-in starter image.
	// Its artifacts live at <dataDir>/default/, matching internal/pxe's
	// DefaultImageDir (/data/images/default with the default data dir).
	DefaultImageID = "default"

	// DefaultImageName is the display name of the built-in starter image.
	DefaultImageName = "default"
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
	// Fast path: already prepared on a previous launch (or an earlier
	// concurrent call) — nothing to do.
	if err := validateArtifacts(finalDir); err == nil {
		return b.defaultRecord(finalDir), nil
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

// defaultRecord builds the synthetic core.Image record for the prepared
// default image. Builtin images are not store rows (core.ImageSource), so
// Source is left empty and everything is derived from the artifacts on
// disk.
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
		UpdatedAt:   b.now(),
	}
}
