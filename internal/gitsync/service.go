package gitsync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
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

// BuildTrigger is retained for source compatibility with older integrations.
// Git sync no longer dispatches builds; on-demand builds use builder.Queue.
type BuildTrigger func(ctx context.Context, img core.Image) error

// Option configures a Service at construction time.
type Option func(*Service)

// WithWorkDir sets the base directory holding the per-repo clones (a
// subdirectory per repo id is created under it). Defaults to DefaultWorkDir.
func WithWorkDir(dir string) Option { return func(s *Service) { s.workDir = dir } }

// WithGitRunner replaces the git CLI runner (defaults to CLIRunner{}). Tests
// may inject a fake to exercise error paths deterministically.
func WithGitRunner(r GitRunner) Option { return func(s *Service) { s.git = &gitClient{runner: r} } }

// WithEventBus enables activity events (EventBuild after a successful sync,
// EventError when a sync fails).
func WithEventBus(b core.EventBus) Option { return func(s *Service) { s.bus = b } }

// WithBuilder is deprecated. Git repositories register recipes lazily and do
// not invoke an ImageBuilder during Sync; use builder.Queue for on-demand builds.
func WithBuilder(core.ImageBuilder) Option { return func(*Service) {} }

// WithBuildTrigger is deprecated. Git sync never invokes build triggers.
func WithBuildTrigger(BuildTrigger) Option { return func(*Service) {} }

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

// WithHostArch is deprecated. Architecture guards now run when the build
// queue receives on-demand work, not while registering Git metadata.
func WithHostArch(string) Option { return func(*Service) {} }

// WithOnSyncComplete registers a callback invoked after a changed commit's
// image definitions have been upserted successfully. The callback can reconcile
// existing node demand without making Git sync wait for image builds.
func WithOnSyncComplete(fn func(ctx context.Context, synced []core.Image)) Option {
	return func(s *Service) { s.onSyncComplete = fn }
}

// Service synchronizes declarative Git image repositories into core.Store as
// a lazy catalog. Sync never builds images or resets their build status.
//
//   - Sync(ctx, repoID) returns after the store reflects the new commit and
//     invokes the optional post-sync reconciliation callback.
//   - Start(ctx) launches the per-repo poll loop; Stop shuts it down cleanly.
//
// A Service is safe for concurrent use: Sync calls for the same repo serialize
// on a per-repo mutex.
type Service struct {
	store core.Store
	git   *gitClient
	bus   core.EventBus

	onSyncComplete    func(context.Context, []core.Image)
	workDir           string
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

	wg sync.WaitGroup // supervisor + poll workers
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
	return s
}

// Sync synchronizes one repo: it shallow-clones or fetches+resets the repo's
// work dir, parses every image.yaml, and — when the remote commit differs from
// the stored LastCommit — upserts image metadata without changing build status.
// New rows are pending; existing ready/failed rows keep their artifacts and
// verdicts. LastCommit/LastSyncedAt are recorded on success (LastError cleared);
// any failure records LastError and returns the cause.
//
// The ctx bounds git, store, and post-sync reconciliation work. Sync is safe to
// call concurrently for the same repo (serialized) and for different repos.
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

	changed := sha != repo.LastCommit
	var synced []core.Image
	if changed {
		synced, err = s.upsertImages(ctx, repo, sha, defs)
		if err != nil {
			s.recordFailure(ctx, repo, err)
			return err
		}
	}

	now := s.now()
	lastErr := ""
	if _, err := s.store.UpdateGitRepo(ctx, repo.ID, core.GitRepoPatch{
		LastCommit: &sha, LastSyncedAt: &now, LastError: &lastErr,
	}); err != nil {
		syncErr := fmt.Errorf("gitsync: record sync of repo %s: %w", repoID, err)
		s.recordFailure(ctx, repo, syncErr)
		return syncErr
	}

	// Success side effects belong after the final bookkeeping update. If that
	// update fails, callers must not see a success event, callback, or log line.
	if changed {
		s.publish(core.Event{
			ID:      core.NewEventID(),
			Type:    core.EventBuild,
			Time:    s.now(),
			Message: fmt.Sprintf("synced %d image definitions from %s at %s (on-demand builds)", len(synced), sanitizeLogText(redactGitURL(repo.URL)), sanitizeLogText(shortSHA(sha))),
		})
		log.Printf("gitsync: synced %d images from %s at %s", len(synced), sanitizeLogText(redactGitURL(repo.URL)), sanitizeLogText(shortSHA(sha)))
		if s.onSyncComplete != nil {
			s.onSyncComplete(ctx, synced)
		}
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
// supervisor and every per-repo worker and waits for them to exit. After Stop
// the service is terminal (Start returns an error); construct a new Service to
// resume.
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
	msg := redactGitMessage(repo.URL, truncate(cause.Error(), 4096))
	log.Printf("gitsync: sync failed for %s: %s", sanitizeLogText(redactGitURL(repo.URL)), sanitizeLogText(msg))
	patch := core.GitRepoPatch{LastError: &msg}
	if _, err := s.store.UpdateGitRepo(detached, repo.ID, patch); err != nil {
		return // the caller already gets the original error
	}
	s.publish(core.Event{
		ID:      core.NewEventID(),
		Type:    core.EventError,
		Time:    s.now(),
		Message: fmt.Sprintf("git sync failed for repo %s: %s", sanitizeLogText(redactGitURL(repo.URL)), sanitizeLogText(msg)),
	})
}

// publish delivers ev to the event bus, if one is configured.
func (s *Service) publish(ev core.Event) {
	if s.bus != nil {
		s.bus.Publish(ev)
	}
}

var gitURLUserinfoPattern = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/@]+@`)
var gitSCPURLUserinfoPattern = regexp.MustCompile(`(?i)(^|[\s("'])([^/@]+@)([a-z0-9.-]+):`)

// redactGitURL removes URL userinfo, which can contain a Git credential. The
// SCP-like form without a scheme is handled as well. The expressions deliberately
// allow control characters in userinfo: stripping those characters afterwards
// must not turn an unredacted URL into a credential-bearing one.
func redactGitURL(raw string) string {
	redacted := gitURLUserinfoPattern.ReplaceAllString(raw, "${1}redacted@")
	redacted = gitSCPURLUserinfoPattern.ReplaceAllString(redacted, "${1}redacted@${3}:")
	if redacted != raw {
		return redacted
	}
	if at := strings.LastIndex(raw, "@"); at > 0 && !strings.Contains(raw[:at], "/") {
		return "redacted@" + raw[at+1:]
	}
	return raw
}

// redactGitMessage removes credentials from both the known repository URL and
// scheme-qualified or SCP-style URLs embedded in an error returned by git.
func redactGitMessage(repoURL, message string) string {
	if repoURL != "" {
		message = strings.ReplaceAll(message, repoURL, redactGitURL(repoURL))
	}
	message = gitURLUserinfoPattern.ReplaceAllString(message, "${1}redacted@")
	return gitSCPURLUserinfoPattern.ReplaceAllString(message, "${1}redacted@${3}:")
}

// sanitizeLogText prevents repository metadata and errors from injecting
// additional server-log lines while leaving normal Git URLs readable.
func sanitizeLogText(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, value)
}

// shortSHA abbreviates a commit SHA for log/event messages.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
