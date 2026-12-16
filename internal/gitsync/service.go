package gitsync

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// DefaultWorkDir is where per-repo clones live when no WithWorkDir option is
// given: one subdirectory per repo id under the FastFarm data directory.
const DefaultWorkDir = "/data/gitsync"

const (
	// defaultReconcileInterval is how often the poll supervisor re-lists
	// repos so newly added/removed/edited repos get matching poll workers.
	defaultReconcileInterval = 30 * time.Second

	// minDefaultPollInterval floors the default per-repo interval so a
	// misconfigured PollIntervalSec can never hot-loop.
	minDefaultPollInterval = time.Second
)

// BuildTrigger runs the build for one synced image. It is the injection seam
// for the build stage: production wires it to core.ImageBuilder.Build (see
// WithBuilder), tests record calls, and a Wave 2C queue could substitute its
// own dispatcher. Implementations are called from a dedicated goroutine (one
// per sync batch, images in deterministic order) and must not block the Sync
// caller.
type BuildTrigger func(ctx context.Context, img core.Image) error

// Option configures a Service at construction time.
type Option func(*Service)

// WithWorkDir sets the base directory holding the per-repo clones (a
// subdirectory per repo id is created under it). Defaults to DefaultWorkDir.
func WithWorkDir(dir string) Option { return func(s *Service) { s.workDir = dir } }

// WithGitRunner replaces the git CLI runner (defaults to CLIRunner{}). Tests
// may inject a fake to exercise error paths deterministically.
func WithGitRunner(r GitRunner) Option { return func(s *Service) { s.git = &gitClient{runner: r} } }

// WithEventBus enables activity events (EventBuild when builds are queued,
// EventError when a sync fails).
func WithEventBus(b core.EventBus) Option { return func(s *Service) { s.bus = b } }

// WithBuilder wires builds to a core.ImageBuilder: each queued image is
// built via Build, streaming progress lines to the event bus (when set) as
// EventBuild entries. Ignored when WithBuildTrigger is also given.
func WithBuilder(b core.ImageBuilder) Option {
	return func(s *Service) { s.builder = b }
}

// WithBuildTrigger overrides the build dispatch entirely (takes precedence
// over WithBuilder). Without a trigger or builder, syncing still marks
// images pending and publishes EventBuild events, but nothing runs.
func WithBuildTrigger(fn BuildTrigger) Option { return func(s *Service) { s.trigger = fn } }

// WithPollInterval overrides the per-repo poll cadence (used by tests to
// avoid real-interval sleeps). The default derives the interval from
// GitRepo.PollIntervalSec seconds, floored at minDefaultPollInterval.
func WithPollInterval(fn func(core.GitRepo) time.Duration) Option {
	return func(s *Service) { s.pollInterval = fn }
}

// WithReconcileInterval overrides how often the poll supervisor re-lists
// repos to start/stop/restart per-repo workers (default 30s).
func WithReconcileInterval(d time.Duration) Option {
	return func(s *Service) { s.reconcileInterval = d }
}

// WithNow overrides the clock used for LastSyncedAt and event timestamps
// (default time.Now).
func WithNow(fn func() time.Time) Option { return func(s *Service) { s.now = fn } }

// WithHostArch configures the FastFarm host's normalized architecture
// ("x86_64" or "arm64"). When set, Sync still upserts every image.yaml in a
// mixed-arch Git repo (so operators see all recipes in the Images UI), but
// skips auto-building Containerfile recipes whose arch differs from the host
// (leaving them pending with a clear log/event note instead of failing them
// via cross-arch buildah). OCI-ref images of any arch are always built.
// Empty disables the guard (default, preserving test fixtures across hosts).
func WithHostArch(arch string) Option {
	return func(s *Service) {
		if norm, ok := core.NormalizeArch(arch); ok {
			s.hostArch = norm
		} else {
			s.hostArch = ""
		}
	}
}

// Service synchronizes declarative Git image repositories into core.Store
// and queues builds for changed definitions. It is the Track 2B engine:
//
//   - Sync(ctx, repoID) is the synchronous manual/webhook trigger (Wave 2C
//     calls it for POST /api/v1/git/sync and webhooks). It returns after the
//     store reflects the new commit; builds run in the background.
//   - Start(ctx) launches the per-repo poll loop (each repo at its
//     PollIntervalSec); Stop() shuts it down cleanly, waiting for in-flight
//     syncs and builds.
//
// A Service is safe for concurrent use: Sync calls for the same repo
// serialize on a per-repo mutex, and builds for one batch run in a single
// ordered goroutine tracked by the service so Stop never leaks them.
type Service struct {
	store core.Store
	git   *gitClient
	bus   core.EventBus

	builder core.ImageBuilder
	trigger BuildTrigger

	workDir           string
	hostArch          string
	pollInterval      func(core.GitRepo) time.Duration
	reconcileInterval time.Duration
	now               func() time.Time

	// repoMu serializes Sync per repo id so a webhook and the poll loop can
	// never interleave git operations in the same work dir.
	repoMu sync.Map // repoID → *sync.Mutex

	mu               sync.Mutex
	started          bool
	stopped          bool
	supervisorCancel context.CancelFunc

	// svcCtx bounds background work (build dispatch); svcCancel is invoked by
	// Stop so shutdown never leaves a build goroutine behind.
	svcCtx    context.Context
	svcCancel context.CancelFunc
	wg        sync.WaitGroup // supervisor + poll workers
	buildWG   sync.WaitGroup // build dispatch goroutines
}

// New returns a Service backed by st. All dependencies are optional; see the
// With* options. New does no I/O: call Start to begin polling or Sync to
// pull a specific repo.
func New(st core.Store, opts ...Option) *Service {
	s := &Service{
		store:             st,
		git:               &gitClient{runner: CLIRunner{}},
		workDir:           DefaultWorkDir,
		reconcileInterval: defaultReconcileInterval,
		pollInterval:      defaultPollInterval,
		now:               time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.trigger == nil && s.builder != nil {
		s.trigger = builderTrigger(s.builder, s.bus, s.now)
	}
	s.svcCtx, s.svcCancel = context.WithCancel(context.Background())
	return s
}

// Sync synchronizes one repo: it shallow-clones or fetches+resets the repo's
// work dir, parses every image.yaml, and — when the remote commit differs
// from the stored LastCommit — upserts the images (source=git), marks them
// build-pending, publishes EventBuild activity, and queues builds in the
// background. LastCommit/LastSyncedAt are recorded on success (LastError
// cleared); any failure records LastError and returns the cause.
//
// The ctx bounds the git and store operations; queued builds run under the
// service's own lifetime so they survive the calling request ending. Sync is
// safe to call concurrently for the same repo (serialized) and for different
// repos (parallel).
func (s *Service) Sync(ctx context.Context, repoID string) error {
	mu, _ := s.repoMu.LoadOrStore(repoID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()

	stored, err := s.store.GetGitRepoByID(ctx, repoID)
	if err != nil {
		return fmt.Errorf("gitsync: load repo %s: %w", repoID, err)
	}
	repo := *stored
	workDir, err := s.workDirFor(repo)
	if err != nil {
		s.recordFailure(ctx, repo, err)
		return err
	}

	sha, err := s.fetch(ctx, repo, workDir)
	if err != nil {
		s.recordFailure(ctx, repo, err)
		return err
	}
	defs, err := DiscoverImages(workDir)
	if err != nil {
		s.recordFailure(ctx, repo, err)
		return err
	}

	if sha != repo.LastCommit {
		synced, err := s.upsertImages(ctx, repo, sha, defs)
		if err != nil {
			s.recordFailure(ctx, repo, err)
			return err
		}
		if err := s.markPending(ctx, synced); err != nil {
			s.recordFailure(ctx, repo, err)
			return err
		}
		buildable, skipped := s.partitionBuildable(synced)
		s.publishSkippedForeign(skipped)
		s.publishQueued(repo, sha, buildable)
		s.dispatchBuilds(buildable)
	}

	now := s.now()
	lastErr := ""
	if _, err := s.store.UpdateGitRepo(ctx, repo.ID, core.GitRepoPatch{
		LastCommit: &sha, LastSyncedAt: &now, LastError: &lastErr,
	}); err != nil {
		return fmt.Errorf("gitsync: record sync of repo %s: %w", repoID, err)
	}
	return nil
}

// Start launches the poll supervisor: it immediately lists configured repos
// and runs one goroutine per repo, syncing it now and then every
// PollIntervalSec (see WithPollInterval). The supervisor re-lists repos every
// WithReconcileInterval so repos added, removed or edited while running are
// picked up. Start returns an error if the service was already started or
// stopped; Stop must eventually be called to release resources.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.stopped:
		return errors.New("gitsync: service was stopped and cannot be restarted")
	case s.started:
		return errors.New("gitsync: service already started")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.started = true
	supCtx, cancel := context.WithCancel(ctx)
	s.supervisorCancel = cancel
	s.wg.Add(1)
	go s.supervise(supCtx)
	return nil
}

// Stop shuts the service down cleanly and is idempotent: it stops the poll
// supervisor and every per-repo worker, cancels in-flight builds, and waits
// for all of them to exit so no goroutine is leaked. After Stop the service
// is terminal (Start returns an error); construct a new Service to resume.
func (s *Service) Stop() {
	s.mu.Lock()
	cancel := s.supervisorCancel
	s.supervisorCancel = nil
	s.stopped = true
	s.started = false
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	s.svcCancel()
	s.buildWG.Wait()
}

// supervise is the poll supervisor loop: reconcile workers against the
// current repo list now and on every reconcile tick, until ctx is done.
func (s *Service) supervise(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.reconcileInterval)
	defer ticker.Stop()

	workers := make(map[string]*pollWorker)
	reconcile := func() {
		if ctx.Err() != nil {
			return
		}
		repos, err := s.store.ListGitRepos(ctx)
		if err != nil {
			return // transient store error: retry on the next tick
		}
		seen := make(map[string]struct{}, len(repos))
		for _, repo := range repos {
			seen[repo.ID] = struct{}{}
			if w, ok := workers[repo.ID]; ok {
				if w.fingerprint == workerFingerprintOf(repo) {
					continue
				}
				w.cancel() // config changed: restart with the new settings
				delete(workers, repo.ID)
			}
			workers[repo.ID] = s.newWorker(ctx, repo)
		}
		for id, w := range workers {
			if _, ok := seen[id]; !ok {
				w.cancel() // repo removed: stop polling it
				delete(workers, id)
			}
		}
	}

	reconcile()
	for {
		select {
		case <-ctx.Done():
			for _, w := range workers {
				w.cancel()
			}
			return
		case <-ticker.C:
			reconcile()
		}
	}
}

// pollWorker is one running per-repo poll goroutine.
type pollWorker struct {
	cancel      context.CancelFunc
	fingerprint workerFingerprint
}

// workerFingerprint captures the repo settings a poll worker was started
// with; a change restarts the worker.
type workerFingerprint struct {
	url, branch string
	intervalSec int
}

func workerFingerprintOf(repo core.GitRepo) workerFingerprint {
	return workerFingerprint{url: repo.URL, branch: repo.Branch, intervalSec: repo.PollIntervalSec}
}

// newWorker starts the poll goroutine for one repo: it syncs immediately,
// then on every tick of the repo's interval, until the worker context is
// cancelled.
func (s *Service) newWorker(parent context.Context, repo core.GitRepo) *pollWorker {
	wCtx, cancel := context.WithCancel(parent)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		interval := s.pollInterval(repo)
		if interval <= 0 {
			interval = time.Millisecond
		}
		// Sync right away so a newly configured repo is picked up without
		// waiting a full interval; errors are recorded as repo LastError.
		_ = s.Sync(wCtx, repo.ID)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-wCtx.Done():
				return
			case <-ticker.C:
				_ = s.Sync(wCtx, repo.ID)
			}
		}
	}()
	return &pollWorker{cancel: cancel, fingerprint: workerFingerprintOf(repo)}
}

// defaultPollInterval derives the poll cadence from GitRepo.PollIntervalSec,
// floored at minDefaultPollInterval.
func defaultPollInterval(repo core.GitRepo) time.Duration {
	d := time.Duration(repo.PollIntervalSec) * time.Second
	if d < minDefaultPollInterval {
		return minDefaultPollInterval
	}
	return d
}

// workDirFor returns the absolute per-repo clone directory, rejecting ids
// that would escape the base directory.
func (s *Service) workDirFor(repo core.GitRepo) (string, error) {
	base, err := filepath.Abs(s.workDir)
	if err != nil {
		return "", fmt.Errorf("gitsync: resolve work dir %q: %w", s.workDir, err)
	}
	dir := filepath.Join(base, repo.ID)
	if dir == base || !hasPathPrefix(dir, base) {
		return "", fmt.Errorf("gitsync: repo id %q cannot be used as a work directory name", repo.ID)
	}
	return dir, nil
}

// fetch ensures the repo's work dir exists and matches the remote branch
// tip (shallow clone on first run, fetch+reset afterwards), then returns the
// checked-out commit SHA.
func (s *Service) fetch(ctx context.Context, repo core.GitRepo, workDir string) (string, error) {
	branch := repo.Branch
	if branch == "" {
		branch = "main"
	}
	if IsGitClone(workDir) {
		if err := s.git.FetchReset(ctx, workDir, branch); err != nil {
			return "", fmt.Errorf("gitsync: update clone of %s: %w", repo.URL, err)
		}
	} else {
		if _, err := os.Stat(workDir); err == nil {
			return "", fmt.Errorf("gitsync: work dir %s exists but is not a git clone", workDir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("gitsync: stat work dir %s: %w", workDir, err)
		}
		if err := s.git.CloneShallow(ctx, repo.URL, branch, workDir); err != nil {
			return "", fmt.Errorf("gitsync: clone %s: %w", repo.URL, err)
		}
	}
	sha, err := s.git.Head(ctx, workDir)
	if err != nil {
		return "", fmt.Errorf("gitsync: read HEAD of %s: %w", repo.URL, err)
	}
	return sha, nil
}

// upsertImages applies every discovered definition: images are created with
// source=git or updated in place when the name already exists.
func (s *Service) upsertImages(ctx context.Context, repo core.GitRepo, sha string, defs []imageDef) ([]core.Image, error) {
	out := make([]core.Image, 0, len(defs))
	for _, def := range defs {
		img, err := s.upsertImage(ctx, repo, sha, def)
		if err != nil {
			return nil, err
		}
		out = append(out, *img)
	}
	return out, nil
}

// upsertImage creates or updates the images row for one definition. Names
// are globally unique in the frozen schema, so a name already taken by a
// non-git (UI) image is a hard error rather than a silent takeover. The
// update path refreshes git_path/git_commit alongside the definition fields
// so the row always reflects the commit the image was last synced from.
func (s *Service) upsertImage(ctx context.Context, repo core.GitRepo, sha string, def imageDef) (*core.Image, error) {
	m := def.Manifest
	tags := m.ImageTags("")

	existing, err := s.store.GetImageByName(ctx, m.Name)
	if err == nil {
		if existing.Source != core.SourceGit {
			return nil, fmt.Errorf("gitsync: image name %q already exists with source %q (names are globally unique)",
				m.Name, existing.Source)
		}
		patch := core.ImagePatch{
			Arch:       &m.Arch,
			KernelArgs: &m.KernelArgs,
			Priority:   &m.Priority,
			// Track the synced commit and the definition's directory so the
			// row never lags behind the repo (the create path below sets the
			// same two fields).
			GitCommit: &sha,
			GitPath:   &def.RelDir,
			Tags:      tags,
		}
		// Always write both source fields so switching a definition between
		// Containerfile and OCIRef clears the stale one ("" maps to NULL).
		empty := ""
		if m.OCIRef != "" {
			ref := m.OCIRef
			patch.OCIRef = &ref
			patch.ContainerfilePath = &empty
		} else {
			cf, err := ResolveSourcePath(def.Root, def.Dir, m.Containerfile)
			if err != nil {
				return nil, err
			}
			patch.ContainerfilePath = &cf
			patch.OCIRef = &empty
		}
		img, err := s.store.UpdateImage(ctx, existing.ID, patch)
		if err != nil {
			return nil, fmt.Errorf("gitsync: update image %q: %w", m.Name, err)
		}
		return img, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("gitsync: look up image %q: %w", m.Name, err)
	}

	img := core.Image{
		Name:        m.Name,
		Arch:        m.Arch,
		KernelArgs:  m.KernelArgs,
		Priority:    m.Priority,
		Tags:        tags,
		BuildStatus: core.BuildPending,
		Enabled:     true,
		Source:      core.SourceGit,
		GitRepoURL:  repo.URL,
		GitPath:     def.RelDir,
		GitCommit:   sha,
	}
	if m.OCIRef != "" {
		img.OCIRef = m.OCIRef
	} else {
		cf, err := ResolveSourcePath(def.Root, def.Dir, m.Containerfile)
		if err != nil {
			return nil, err
		}
		img.ContainerfilePath = cf
	}
	created, err := s.store.CreateImage(ctx, img)
	if err != nil {
		return nil, fmt.Errorf("gitsync: create image %q: %w", m.Name, err)
	}
	return created, nil
}

// markPending resets every synced image's build status to pending so the UI
// reflects that a new commit needs a build.
func (s *Service) markPending(ctx context.Context, imgs []core.Image) error {
	pending := core.BuildPending
	for _, img := range imgs {
		if _, err := s.store.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &pending}); err != nil {
			return fmt.Errorf("gitsync: mark image %q pending: %w", img.Name, err)
		}
	}
	return nil
}

// isForeignContainerfile reports whether img is a Containerfile-based recipe
// targeting an architecture other than s.hostArch. OCI-ref images pull and
// pack cross-arch natively via skopeo, so they always return false.
func (s *Service) isForeignContainerfile(img core.Image) bool {
	if s.hostArch == "" || img.ContainerfilePath == "" || img.OCIRef != "" {
		return false
	}
	arch, ok := core.NormalizeArch(img.Arch)
	return ok && arch != s.hostArch
}

// partitionBuildable splits synced images into those eligible for automatic
// building on this host and foreign-arch Containerfile recipes to skip.
func (s *Service) partitionBuildable(imgs []core.Image) (buildable, skipped []core.Image) {
	for _, img := range imgs {
		if s.isForeignContainerfile(img) {
			skipped = append(skipped, img)
		} else {
			buildable = append(buildable, img)
		}
	}
	return buildable, skipped
}

// publishSkippedForeign logs and emits an informational EventBuild for each
// foreign-arch Containerfile skipped by the host-arch guard.
func (s *Service) publishSkippedForeign(imgs []core.Image) {
	for _, img := range imgs {
		log.Printf("gitsync: skipping auto-build of %s (arch=%s Containerfile on %s host; use oci_ref for cross-arch or build on a matching host)",
			img.Name, img.Arch, s.hostArch)
		s.publish(core.Event{
			ID:      newEventID(),
			Type:    core.EventBuild,
			Time:    s.now(),
			Image:   img.Name,
			Message: fmt.Sprintf("skipped auto-build for %s (%s Containerfile on %s host)", img.Name, img.Arch, s.hostArch),
		})
	}
}

// publishQueued emits one EventBuild per image announcing the queued build.
func (s *Service) publishQueued(repo core.GitRepo, sha string, imgs []core.Image) {
	for _, img := range imgs {
		s.publish(core.Event{
			ID:      newEventID(),
			Type:    core.EventBuild,
			Time:    s.now(),
			Image:   img.Name,
			Message: fmt.Sprintf("build queued for %s at commit %s (repo %s)", img.Name, shortSHA(sha), repo.URL),
		})
	}
}

// dispatchBuilds runs the trigger for each synced image in one background
// goroutine, in deterministic order, so Sync returns without waiting for
// builds and Stop can wait for them.
func (s *Service) dispatchBuilds(imgs []core.Image) {
	if len(imgs) == 0 || s.trigger == nil {
		return
	}
	s.buildWG.Add(1)
	go func() {
		defer s.buildWG.Done()
		for _, img := range imgs {
			if s.svcCtx.Err() != nil {
				return // service shutting down: drop the remaining builds
			}
			if err := s.trigger(s.svcCtx, img); err != nil {
				s.buildFailed(img, err)
			}
		}
	}()
}

// buildFailed records a failed build (unless the service is shutting down,
// which cancels builds without a verdict) and publishes an EventError.
func (s *Service) buildFailed(img core.Image, cause error) {
	if errors.Is(cause, context.Canceled) {
		return
	}
	ctx := context.WithoutCancel(s.svcCtx)
	failed := core.BuildFailed
	if _, err := s.store.UpdateImageBuild(ctx, img.ID, core.ImageBuildPatch{Status: &failed}); err != nil {
		return
	}
	s.publish(core.Event{
		ID:      newEventID(),
		Type:    core.EventError,
		Time:    s.now(),
		Image:   img.Name,
		Message: fmt.Sprintf("build of %s failed: %s", img.Name, truncate(cause.Error(), 512)),
	})
}

// recordFailure stores cause as the repo's LastError (detached from ctx so a
// cancelled caller still records it) and publishes an EventError. When the
// caller's context is already cancelled the sync is shutting down rather
// than failing, so nothing is recorded (avoids "context canceled" noise in
// LastError during Stop).
func (s *Service) recordFailure(ctx context.Context, repo core.GitRepo, cause error) {
	if ctx.Err() != nil {
		return
	}
	detached := context.WithoutCancel(ctx)
	msg := truncate(cause.Error(), 4096)
	patch := core.GitRepoPatch{LastError: &msg}
	if _, err := s.store.UpdateGitRepo(detached, repo.ID, patch); err != nil {
		return // the caller already gets the original error
	}
	s.publish(core.Event{
		ID:      newEventID(),
		Type:    core.EventError,
		Time:    s.now(),
		Message: fmt.Sprintf("git sync failed for repo %s: %s", repo.URL, msg),
	})
}

// publish delivers ev to the event bus, if one is configured.
func (s *Service) publish(ev core.Event) {
	if s.bus != nil {
		s.bus.Publish(ev)
	}
}

// builderTrigger adapts a core.ImageBuilder to a BuildTrigger, streaming
// build log lines to the event bus as EventBuild entries when one is set.
func builderTrigger(b core.ImageBuilder, bus core.EventBus, now func() time.Time) BuildTrigger {
	return func(ctx context.Context, img core.Image) error {
		onLog := func(line string) {
			line = strings.TrimSpace(line)
			if bus == nil || line == "" {
				return
			}
			bus.Publish(core.Event{
				ID:      newEventID(),
				Type:    core.EventBuild,
				Time:    now(),
				Image:   img.Name,
				Message: line,
			})
		}
		return b.Build(ctx, img, onLog)
	}
}

// shortSHA abbreviates a commit SHA for log/event messages.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// newEventID returns a random hex event id (crypto/rand; falls back to a
// nanosecond timestamp only if the RNG is unavailable).
func newEventID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("evt-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
