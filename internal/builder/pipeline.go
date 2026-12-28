package builder

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// DefaultDataDir is the artifact root used when no WithDataDir option is
// given; it matches the /data/images layout of docs/DESIGN_SPEC.md and the
// defaults of internal/pxe (DefaultImageDir = /data/images/default).
const DefaultDataDir = "/data/images"

// Netboot artifact file names under <dataDir>/<id>/. These are frozen:
// internal/pxe/health.go and the core.Image field comments reference them.
const (
	artifactKernel = "vmlinuz"
	artifactInitrd = "initrd.img"
	artifactRootfs = "rootfs.squashfs"
)

// Builder implements the core.ImageBuilder port: it turns an OCI reference
// or a Containerfile into the three netboot artifacts (vmlinuz,
// initrd.img, rootfs.squashfs) under the data directory, recording build
// state through the Store and announcing lifecycle transitions on the
// EventBus.
//
// A Builder is safe for concurrent use: each Build call works in its own
// staging directory and its own log, and the atomic swap publishes
// per-image directories independently.
type Builder struct {
	store   core.Store
	bus     core.EventBus
	runner  CommandRunner
	dataDir string

	// logOutputAlways controls whether successful subprocess output is teed
	// to the server log immediately. The default remains failure-only replay.
	logOutputAlways bool

	// defaultSource configures the built-in starter image acquisition for
	// EnsureDefault: a Containerfile path (built with buildah) or an OCI
	// reference (pulled with skopeo). Empty → EnsureDefault reports that no
	// source is configured.
	defaultSource string

	// bundlesDir points at the prebuilt dual-arch bundle tree shipped with
	// the runtime image (/opt/fastfarm/bundles): EnsureDefaults seeds
	// <dataDir>/default-<arch>/ from <bundlesDir>/default/<arch>/ when that
	// directory holds a complete artifact set, avoiding any buildah/skopeo
	// run. Empty (or missing bundle dirs) → the host-arch build fallback.
	bundlesDir string

	// defaultMu serializes EnsureDefault preparation so concurrent first
	// launches build the default image exactly once.
	defaultMu sync.Mutex

	now             func() time.Time
	onBuildComplete func(core.Image, core.BuildStatus)
}

// compile-time contract check: Builder implements the frozen port.
var _ core.ImageBuilder = (*Builder)(nil)

// Option configures optional Builder dependencies.
type Option func(*Builder)

// WithDataDir overrides the artifact root (default DefaultDataDir).
func WithDataDir(dir string) Option {
	return func(b *Builder) { b.dataDir = dir }
}

// WithCommandRunner overrides the external binary runner (default
// ExecRunner). Unit tests inject a fake here (docs/WORK_PLAN.md §4 Track
// 2A exit gate).
func WithCommandRunner(r CommandRunner) Option {
	return func(b *Builder) { b.runner = r }
}

// WithLogOutputAlways opts into live server-log output for successful builds.
// The default false value retains failure-only subprocess output replay.
func WithLogOutputAlways(always bool) Option {
	return func(b *Builder) { b.logOutputAlways = always }
}

// WithEventBus enables core.EventBuild publishing on bus (default: no
// events are published).
func WithEventBus(bus core.EventBus) Option {
	return func(b *Builder) { b.bus = bus }
}

// WithOnBuildComplete registers a callback for terminal build states. The
// callback runs after the ready/failed state and EventBuild publication; it is
// used to enqueue companion image hooks without coupling Builder to plugins.
func WithOnBuildComplete(fn func(core.Image, core.BuildStatus)) Option {
	return func(b *Builder) { b.onBuildComplete = fn }
}

// WithDefaultSource configures the built-in starter image source used by
// EnsureDefault: an existing file path is treated as a Containerfile
// (built with buildah), anything else as an OCI reference (pulled with
// skopeo).
func WithDefaultSource(source string) Option {
	return func(b *Builder) { b.defaultSource = source }
}

// WithBundlesDir configures the prebuilt dual-arch bundle root used by
// EnsureDefaults (docs/PLANS/mixed-arch-pxe.md Track B): when
// <bundlesDir>/default/<arch>/ holds a complete vmlinuz+initrd.img+
// rootfs.squashfs set, the built-in starter image for that arch is seeded
// by copying (no buildah/skopeo). Empty disables bundle seeding entirely.
func WithBundlesDir(dir string) Option {
	return func(b *Builder) { b.bundlesDir = dir }
}

// New returns a Builder recording build state in store. bus may be nil
// (event publishing is then skipped).
func New(store core.Store, opts ...Option) *Builder {
	b := &Builder{
		store:   store,
		runner:  ExecRunner{},
		dataDir: DefaultDataDir,
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Build implements core.ImageBuilder.Build.
//
// The pipeline (docs/DESIGN_SPEC.md §4 "OCI-to-SquashFS Build Pipeline")
// is: acquire rootfs (skopeo pull for OCIRef, buildah build for
// ContainerfilePath) → extract /boot/vmlinuz* + initrd* → pack
// rootfs.squashfs with mksquashfs (zstd) → validate → atomically swap the
// staging directory into <dataDir>/<id>/ → record the result through
// Store.UpdateImageBuild.
//
// The image row must already exist (the management API creates it); a
// missing row surfaces as the store's sql.ErrNoRows. On any failure the
// staging directory is removed, the store row is marked failed with the
// accumulated log, and a build-failed event is published. Progress lines
// are streamed via onLog (may be nil) and persisted at phase boundaries.
func (b *Builder) Build(ctx context.Context, img core.Image, onLog func(line string)) (retErr error) {
	if img.ID == "" {
		return errors.New("builder: image ID is required")
	}
	lg := newBuildLog(onLog)
	// Server-log tee (docs/PLANS/logs-page.md Track B): command lines
	// always, full subprocess output only on failure — a successful
	// multi-minute build must not flood the server log, but a failed one
	// has to be diagnosable from the Logs page / docker logs. The Web UI
	// build monitor keeps using onLog unchanged.
	lg.tee = func(line string) { log.Printf("build %s: %s", sanitizeLogText(img.ID), sanitizeLogText(line)) }
	lg.teeAlways = b.logOutputAlways
	// Every error return, including store failures before or after the normal
	// fail path, gets exactly one failed lifecycle log line.
	defer func() {
		if retErr != nil {
			log.Printf("build %s: failed (%s): %s", sanitizeLogText(img.ID), sanitizeLogText(describeSource(img)), sanitizeLogText(retErr.Error()))
		}
	}()

	// Mark the build as running before touching the filesystem so the UI
	// reflects the transition immediately.
	if _, err := b.store.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{
		Status: statusPtr(core.BuildBuilding),
	}); err != nil {
		return fmt.Errorf("builder: mark %s building: %w", img.ID, err)
	}
	b.publish(img, fmt.Sprintf("build started: %s", describeSource(img)))
	log.Printf("build %s: started (%s)", sanitizeLogText(img.ID), sanitizeLogText(describeSource(img)))

	staging, err := newStagingDir(b.dataDir, img.ID)
	if err != nil {
		return b.fail(ctx, img, lg, err)
	}
	// Unless the swap consumes the staging directory, every exit path must
	// remove it so no partial build is ever left behind.
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staging)
		}
	}()

	rootfsDir := filepath.Join(staging, "rootfs")
	var digest string
	switch {
	case img.OCIRef != "":
		digest, err = b.acquireOCI(ctx, img, staging, rootfsDir, lg)
	case img.ContainerfilePath != "":
		err = b.acquireContainerfile(ctx, img, staging, rootfsDir, lg)
	default:
		err = errors.New("image has neither oci_ref nor containerfile_path")
	}
	if err != nil {
		return b.fail(ctx, img, lg, err)
	}
	b.flushLog(ctx, img.ID, lg)

	if err := extractBootArtifacts(rootfsDir, staging, lg); err != nil {
		return b.fail(ctx, img, lg, err)
	}
	if err := b.packRootfs(ctx, rootfsDir, staging, lg); err != nil {
		return b.fail(ctx, img, lg, err)
	}
	// The packed squashfs supersedes the unpacked tree; discard it so the
	// published directory holds only the three netboot artifacts.
	discardRootfs(rootfsDir, lg)
	b.flushLog(ctx, img.ID, lg)

	if err := validateArtifacts(staging); err != nil {
		return b.fail(ctx, img, lg, err)
	}
	// Never publish after cancellation: the artifacts may be incomplete
	// and the store update that follows would fail anyway.
	if err := ctx.Err(); err != nil {
		return b.fail(ctx, img, lg, fmt.Errorf("build cancelled: %w", err))
	}

	finalDir := filepath.Join(b.dataDir, img.ID)
	if err := swapIntoPlace(staging, finalDir); err != nil {
		return b.fail(ctx, img, lg, err)
	}
	published = true

	paths := artifactPaths(finalDir)
	lg.line("build complete: artifacts published to %s", finalDir)
	patch := core.ImageBuildPatch{
		Status:     statusPtr(core.BuildReady),
		BuildLog:   strPtr(lg.text()),
		OCIDigest:  strPtr(digest),
		KernelPath: strPtr(paths.kernel),
		InitrdPath: strPtr(paths.initrd),
		RootfsPath: strPtr(paths.rootfs),
	}
	if img.GitCommit != "" {
		patch.BuiltCommit = strPtr(img.GitCommit)
	}
	if _, err := b.store.UpdateImageBuild(ctx, img.ID, patch); err != nil {
		return b.fail(ctx, img, lg, fmt.Errorf("builder: record ready for %s: %w", img.ID, err))
	}
	b.publish(img, fmt.Sprintf("build ready: %s", finalDir))
	log.Printf("build %s: ready (%s)", sanitizeLogText(img.ID), sanitizeLogText(finalDir))
	if b.onBuildComplete != nil {
		b.onBuildComplete(img, core.BuildReady)
	}
	return nil
}

// fail records a failed build: it appends the cause to the log, persists
// the failed status + log tail (best effort), publishes a build-failed
// event, and returns the cause unchanged (helpers already wrap it with
// builder context).
func (b *Builder) fail(ctx context.Context, img core.Image, lg *buildLog, cause error) error {
	lg.line("error: %v", cause)
	_, _ = b.store.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{
		Status:   statusPtr(core.BuildFailed),
		BuildLog: strPtr(lg.text()),
	})
	b.publish(img, fmt.Sprintf("build failed: %v", cause))
	if b.onBuildComplete != nil {
		b.onBuildComplete(img, core.BuildFailed)
	}
	return cause
}

// flushLog persists the accumulated log at a phase boundary (best effort:
// only the final ready/failed write is load-bearing).
func (b *Builder) flushLog(ctx context.Context, id string, lg *buildLog) {
	_, _ = b.store.UpdateImageBuild(ctx, id, core.ImageBuildPatch{
		BuildLog: strPtr(lg.text()),
	})
}

// publish announces msg on the EventBus as a core.EventBuild (no-op when
// no bus is configured).
func (b *Builder) publish(img core.Image, msg string) {
	if b.bus == nil {
		return
	}
	b.bus.Publish(core.Event{
		ID:      core.NewEventID(),
		Type:    core.EventBuild,
		Time:    b.now(),
		Image:   img.Name,
		Message: msg,
	})
}

// describeSource renders the acquisition source of img for log/event lines.
func describeSource(img core.Image) string {
	if img.OCIRef != "" {
		return "oci_ref " + img.OCIRef
	}
	if img.ContainerfilePath != "" {
		return "containerfile " + img.ContainerfilePath
	}
	return "no source"
}

// statusPtr / strPtr are pointer helpers for the frozen patch semantics
// (nil = leave unchanged, non-nil = write as given).
func statusPtr(s core.BuildStatus) *core.BuildStatus { return &s }
func strPtr(s string) *string                        { return &s }
