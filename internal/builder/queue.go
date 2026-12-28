package builder

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

var (
	// ErrBuiltinImage reports an attempted manual build of the built-in image.
	ErrBuiltinImage = errors.New("builder: builtin images cannot be built through the image queue")
	// ErrAlreadyBuilding reports a duplicate manual build request for an image
	// that is either executing now or waiting in the FIFO queue.
	ErrAlreadyBuilding = errors.New("builder: image build is already active or queued")
	// ErrQueueClosed reports an enqueue attempt after queue shutdown.
	ErrQueueClosed = errors.New("builder: build queue is closed")
)

// QueueOption configures a Queue.
type QueueOption func(*Queue)

// WithQueueEventBus enables build queue and build-log activity events.
func WithQueueEventBus(bus core.EventBus) QueueOption {
	return func(q *Queue) { q.bus = bus }
}

// WithQueueHostArch sets the normalized host architecture used by the
// foreign-Containerfile guard. OCI references remain buildable for any arch.
func WithQueueHostArch(arch string) QueueOption {
	return func(q *Queue) {
		if normalized, ok := core.NormalizeArch(arch); ok {
			q.hostArch = normalized
		} else {
			q.hostArch = ""
		}
	}
}

// WithQueueNow overrides the clock used for queue event timestamps.
func WithQueueNow(now func() time.Time) QueueOption {
	return func(q *Queue) {
		if now != nil {
			q.now = now
		}
	}
}

// Queue serializes every manual and on-demand image build through one FIFO
// worker. Queue state is deliberately in memory: a restart drops waiting
// entries while persisted ready/failed/building rows retain their meaning.
type Queue struct {
	st       core.Store
	builder  core.ImageBuilder
	bus      core.EventBus
	hostArch string
	now      func() time.Time

	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	started  bool
	closed   bool
	done     chan struct{}
	wake     chan struct{}
	activeID string
	active   *core.Image
	pending  []string
	queued   map[string]bool
	foreign  map[string]bool
}

// NewQueue constructs a serialized build queue. Call Start before enqueueing;
// enqueue operations also start it lazily to preserve existing API test setup.
func NewQueue(st core.Store, b core.ImageBuilder, opts ...QueueOption) *Queue {
	q := &Queue{
		st:      st,
		builder: b,
		now:     time.Now,
		wake:    make(chan struct{}, 1),
		queued:  make(map[string]bool),
		foreign: make(map[string]bool),
	}
	for _, opt := range opts {
		opt(q)
	}
	return q
}

// Start launches the single worker. It is idempotent while running; a queue
// cannot be restarted after Close.
func (q *Queue) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrQueueClosed
	}
	if q.started {
		return nil
	}
	q.ctx, q.cancel = context.WithCancel(ctx)
	q.started = true
	q.done = make(chan struct{})
	go q.run(q.ctx, q.done)
	return nil
}

// Close cancels the active build, prevents queued builds from starting, and
// waits for the worker to exit. It is safe to call more than once.
func (q *Queue) Close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		if q.cancel != nil {
			q.cancel()
		}
		q.signalLocked()
	}
	started, done := q.started, q.done
	q.mu.Unlock()
	if started && done != nil {
		<-done
	}
}

// EnqueueManual claims an idle image synchronously, returning a building image
// immediately. While another build is active it appends the image to the FIFO
// without changing its persisted status. Rebuilding ready or failed images is
// allowed; builtin and duplicate active/queued requests are rejected.
func (q *Queue) EnqueueManual(ctx context.Context, imageID string) (*core.Image, bool, error) {
	if err := q.ensureStarted(); err != nil {
		return nil, false, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.enqueueErrLocked(); err != nil {
		return nil, false, err
	}
	img, err := q.st.GetImageByID(ctx, imageID)
	if err != nil {
		return nil, false, err
	}
	if img.Source == core.SourceBuiltin {
		return nil, false, ErrBuiltinImage
	}
	if q.queued[imageID] || img.BuildStatus == core.BuildBuilding {
		return nil, false, ErrAlreadyBuilding
	}
	var retired *core.Image
	if q.activeID == imageID {
		if img.BuildStatus != core.BuildReady && img.BuildStatus != core.BuildFailed {
			return nil, false, ErrAlreadyBuilding
		}
		// The real builder persists its terminal status just before Build
		// returns. Treat that as completion even if the worker has not cleaned
		// up its active entry yet, so an immediate rebuild is not a spurious
		// duplicate. The worker uses pointer ownership to avoid finishing or
		// clearing a newer build generation.
		retired = q.active
		q.activeID, q.active = "", nil
	}
	if q.activeID != "" || len(q.pending) > 0 {
		q.pending = append(q.pending, imageID)
		q.queued[imageID] = true
		log.Printf("builder: queued %s (manual)", sanitizeLogText(img.Name))
		q.publish(core.Event{
			ID:      core.NewEventID(),
			Type:    core.EventBuild,
			Time:    q.now(),
			Image:   img.Name,
			Message: fmt.Sprintf("build queued for %s", img.Name),
		})
		return img, true, nil
	}

	claimed, ok, err := q.st.ClaimImageBuild(ctx, imageID)
	if err != nil {
		if retired != nil {
			q.activeID, q.active = imageID, retired
		}
		return nil, false, err
	}
	if !ok {
		if retired != nil {
			q.activeID, q.active = imageID, retired
		}
		return nil, false, ErrAlreadyBuilding
	}
	q.activeID, q.active = claimed.ID, claimed
	q.signalLocked()
	return claimed, false, nil
}

// EnsurePending enqueues a never-built, non-builtin image when demand is
// observed. Ready, failed, active, queued, and foreign-Containerfile images are
// not rebuilt or queued. Foreign OCI references are intentionally allowed.
func (q *Queue) EnsurePending(ctx context.Context, imageID, reason string) (bool, bool, error) {
	if err := q.ensureStarted(); err != nil {
		return false, false, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.enqueueErrLocked(); err != nil {
		return false, false, err
	}
	img, err := q.st.GetImageByID(ctx, imageID)
	if err != nil {
		return false, false, err
	}
	if img.BuildStatus == core.BuildReady || img.BuildStatus == core.BuildBuilding {
		return false, false, nil
	}
	if img.BuildStatus == core.BuildFailed || img.Source == core.SourceBuiltin {
		return false, true, nil
	}
	if img.BuildStatus != core.BuildPending {
		return false, false, nil
	}
	if q.activeID == imageID || q.queued[imageID] {
		return false, false, nil
	}
	if q.isForeignContainerfile(*img) {
		if !q.foreign[imageID] {
			q.foreign[imageID] = true
			log.Printf("builder: skipping on-demand build of %s (arch=%s Containerfile on %s host)", sanitizeLogText(img.Name), sanitizeLogText(img.Arch), sanitizeLogText(q.hostArch))
			q.publish(core.Event{
				ID:      core.NewEventID(),
				Type:    core.EventBuild,
				Time:    q.now(),
				Image:   img.Name,
				Message: fmt.Sprintf("skipped on-demand build for %s (%s Containerfile on %s host)", img.Name, img.Arch, q.hostArch),
			})
		}
		return false, true, nil
	}

	if q.activeID != "" || len(q.pending) > 0 {
		q.pending = append(q.pending, imageID)
		q.queued[imageID] = true
	} else {
		claimed, ok, err := q.st.ClaimImageBuild(ctx, imageID)
		if err != nil {
			return false, false, err
		}
		if !ok {
			// Another claim won between the read and this conditional update.
			// Treat demand as already satisfied rather than surfacing a spurious
			// internal error to node-facing API callers.
			return false, false, nil
		}
		q.activeID, q.active = claimed.ID, claimed
		q.signalLocked()
	}
	log.Printf("builder: queued %s (%s)", sanitizeLogText(img.Name), sanitizeLogText(reason))
	q.publish(core.Event{
		ID:      core.NewEventID(),
		Type:    core.EventBuild,
		Time:    q.now(),
		Image:   img.Name,
		Message: fmt.Sprintf("on-demand build queued for %s (%s)", img.Name, reason),
	})
	return true, false, nil
}

// IsQueued reports whether imageID is waiting behind the active build.
func (q *Queue) IsQueued(imageID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.queued[imageID]
}

// QueuedIDs returns a snapshot of waiting image IDs, excluding the active build.
func (q *Queue) QueuedIDs() map[string]bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make(map[string]bool, len(q.queued))
	for id := range q.queued {
		out[id] = true
	}
	return out
}

func (q *Queue) ensureStarted() error {
	q.mu.Lock()
	started, closed := q.started, q.closed
	var ctxErr error
	if started {
		ctxErr = q.ctx.Err()
	}
	q.mu.Unlock()
	if closed {
		return ErrQueueClosed
	}
	if started {
		return ctxErr
	}
	return q.Start(context.Background())
}

func (q *Queue) enqueueErrLocked() error {
	if q.closed {
		return ErrQueueClosed
	}
	if q.started && q.ctx.Err() != nil {
		return q.ctx.Err()
	}
	return nil
}

func (q *Queue) signalLocked() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return
		}
		if q.active == nil {
			if ctx.Err() != nil {
				q.mu.Unlock()
				return
			}
			if len(q.pending) == 0 {
				q.mu.Unlock()
				select {
				case <-q.wake:
					continue
				case <-ctx.Done():
					return
				}
			}

			// Claim the next FIFO entry while holding mu so no other caller can
			// slip into the idle gap and overtake it.
			id := q.pending[0]
			q.pending = q.pending[1:]
			delete(q.queued, id)
			img, ok, err := q.st.ClaimImageBuild(ctx, id)
			if err != nil {
				log.Printf("builder: claim %s failed: %s", sanitizeLogText(id), sanitizeLogText(err.Error()))
				q.mu.Unlock()
				q.publish(core.Event{
					ID:      core.NewEventID(),
					Type:    core.EventError,
					Time:    q.now(),
					Message: fmt.Sprintf("could not claim queued image %s: %v", id, err),
				})
				continue
			}
			if !ok {
				q.mu.Unlock()
				q.publish(core.Event{
					ID:      core.NewEventID(),
					Type:    core.EventBuild,
					Time:    q.now(),
					Message: fmt.Sprintf("skipped queued image %s because it is already building", id),
				})
				continue
			}
			q.activeID, q.active = img.ID, img
		}
		active := q.active
		img := *active
		q.mu.Unlock()

		err := q.builder.Build(ctx, img, q.buildLog(img.Name))

		q.mu.Lock()
		// A manual rebuild may have observed a terminal status persisted by
		// the builder and retired this generation before Build returned. Only
		// the worker owning the current pointer may publish final status or
		// clear active state; otherwise it could clobber the newer generation.
		if q.active == active {
			q.finishBuildLocked(img, err)
			q.activeID, q.active = "", nil
		}
		closed := q.closed
		q.mu.Unlock()
		if err != nil && !errors.Is(err, context.Canceled) {
			q.publish(core.Event{
				ID:      core.NewEventID(),
				Type:    core.EventError,
				Time:    q.now(),
				Image:   img.Name,
				Message: fmt.Sprintf("build of %s failed: %v", img.Name, err),
			})
		}
		if closed {
			return
		}
	}
}

// finishBuildLocked preserves the Builder port's historical status contract
// for simple ImageBuilder implementations as well as the real pipeline. The
// real builder has usually already persisted the terminal status, making these
// updates no-ops. A detached context ensures a cancelled build request or
// server shutdown cannot leave the row stuck in building. The caller holds q.mu
// and has verified that img still owns the active build generation.
func (q *Queue) finishBuildLocked(img core.Image, buildErr error) {
	ctx := context.WithoutCancel(q.ctx)
	status := core.BuildReady
	if buildErr != nil {
		status = core.BuildFailed
	}
	patch := core.ImageBuildPatch{Status: &status}
	if buildErr == nil {
		if img.GitCommit != "" {
			commit := img.GitCommit
			patch.BuiltCommit = &commit
		}
		current, err := q.st.GetImageByID(ctx, img.ID)
		if err != nil {
			return
		}
		// A real builder may already have persisted ready and its commit. Do
		// not overwrite an existing commit, but fill an empty one even when the
		// status write itself would be a no-op.
		if current.BuildStatus == core.BuildReady && (patch.BuiltCommit == nil || current.BuiltCommit != "") {
			return
		}
	}
	_, _ = q.st.UpdateImageBuild(ctx, img.ID, patch)
}

func (q *Queue) buildLog(imageName string) func(string) {
	return func(line string) {
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		q.publish(core.Event{
			ID:      core.NewEventID(),
			Type:    core.EventBuild,
			Time:    q.now(),
			Image:   imageName,
			Message: line,
		})
	}
}

func (q *Queue) isForeignContainerfile(img core.Image) bool {
	if q.hostArch == "" || img.ContainerfilePath == "" || img.OCIRef != "" {
		return false
	}
	arch, ok := core.NormalizeArch(img.Arch)
	return ok && arch != q.hostArch
}

func (q *Queue) publish(ev core.Event) {
	if q.bus != nil {
		q.bus.Publish(ev)
	}
}
