// Package events implements core.EventBus (internal/core/ports.go): a
// thread-safe, non-blocking in-process pub/sub bus that feeds the Live PXE
// Activity Feed (SSE, GET /api/v1/events).
//
// Design:
//
//   - Every Bus owns a bounded ring buffer of the last ringSize (200) events,
//     shared by all of its subscribers so new subscribers get a short replay
//     snapshot (the frozen contract in core.EventBus).
//   - Publish appends the event to the ring and fans it out to every current
//     subscriber. It never blocks: each subscriber has its own buffered
//     channel (bufferSize >= ringSize), and when a subscriber's buffer is
//     full the OLDEST queued event for that subscriber is dropped ("drop
//     oldest") to make room for the newer one — a live activity feed should
//     prefer recency. Slow or absent subscribers therefore lose their oldest
//     events instead of stalling the publisher or faster subscribers.
//   - Subscribe registers the subscriber with the bus and then loads the
//     ring-buffer snapshot (oldest → newest) into its channel, both under the
//     same mutex hold. Because registration happens before the snapshot is
//     sent and all fan-out is serialized by the mutex, a new subscriber sees
//     the snapshot strictly before any live event: no live event published
//     during registration is lost, and there are no gaps or duplicates at the
//     snapshot/live boundary.
//   - Subscriber.Close is idempotent: it removes the subscriber from the
//     fan-out set and closes its Events channel exactly once (so SSE handlers
//     ranging over Events() drain any buffered events and exit cleanly). All
//     state transitions happen under the bus mutex, so Close is safe to call
//     concurrently with Publish, and Publish after Close is a no-op for that
//     subscriber (never a send on a closed channel).
//   - The implementation spawns no goroutines; fan-out is synchronous under
//     the bus mutex, so there are no goroutine leaks to clean up.
package events

import (
	"sync"

	"github.com/svyourmom/fastfarm/internal/core"
)

const (
	// ringSize is the number of events retained for replay snapshots. Frozen
	// by the core.EventBus contract (internal/core/ports.go): "a bounded ring
	// buffer of the last 200 events".
	ringSize = 200

	// bufferSize is the per-subscriber channel capacity. It must be at least
	// ringSize so a full replay snapshot always fits without dropping any
	// snapshot event.
	bufferSize = ringSize + 56
)

// Compile-time interface assertions.
var (
	_ core.EventBus   = (*Bus)(nil)
	_ core.Subscriber = (*subscriber)(nil)
)

// Bus is an in-process pub/sub event bus implementing core.EventBus. It is
// safe for concurrent use by multiple publishers and subscribers.
type Bus struct {
	mu   sync.Mutex
	ring ringBuffer
	subs map[*subscriber]struct{}
}

// New returns a ready-to-use event bus with an empty replay ring.
func New() *Bus {
	return &Bus{subs: make(map[*subscriber]struct{})}
}

// Publish appends ev to the replay ring and delivers it to all current
// subscribers without ever blocking. Slow subscribers whose buffer is full
// drop their oldest queued event (see subscriber.deliver); subscribers that
// are not reading are simply skipped once their buffer fills.
func (b *Bus) Publish(ev core.Event) {
	b.mu.Lock()
	b.ring.push(ev)
	for s := range b.subs {
		s.deliver(ev)
	}
	b.mu.Unlock()
}

// Subscribe returns a subscriber that first receives the ring-buffer snapshot
// (oldest → newest) and then live events, in order. The subscriber is
// registered with the bus before the snapshot is sent, so no live event
// published between registration and snapshot delivery can be lost or
// reordered. Callers must Close the subscriber when done.
func (b *Bus) Subscribe() core.Subscriber {
	s := &subscriber{bus: b, events: make(chan core.Event, bufferSize)}

	b.mu.Lock()
	b.subs[s] = struct{}{}
	for _, ev := range b.ring.snapshot() {
		// The channel is brand new and bufferSize >= ringSize, so the whole
		// snapshot always fits and nothing is dropped here.
		s.deliver(ev)
	}
	b.mu.Unlock()

	return s
}

// subscriber is one core.Subscriber consumer (typically one SSE connection).
type subscriber struct {
	bus    *Bus
	events chan core.Event
	closed bool // guarded by bus.mu
}

// Events yields events until the subscriber is closed. The channel is closed
// by Close; ranging over it drains any buffered events first and then
// terminates.
func (s *subscriber) Events() <-chan core.Event {
	return s.events
}

// Close removes the subscriber from the bus and closes its Events channel
// exactly once, so publishers stop fanning out to it and SSE handlers exit
// cleanly. Close is idempotent (repeat calls are no-ops returning nil) and
// safe to call concurrently with Publish.
func (s *subscriber) Close() error {
	s.bus.mu.Lock()
	if !s.closed {
		s.closed = true
		delete(s.bus.subs, s)
		close(s.events)
	}
	s.bus.mu.Unlock()
	return nil
}

// deliver queues ev for the subscriber without ever blocking. It must be
// called with bus.mu held, which makes it the only send path: Close (which
// closes the channel) cannot race with it.
//
// Drop policy ("drop oldest"): when the buffer is full, the oldest queued
// event is discarded to make room for the newer one, so subscribers that fall
// behind keep the most recent events. The fallback branches keep delivery
// non-blocking even if the buffer concurrently drains toward empty.
func (s *subscriber) deliver(ev core.Event) {
	select {
	case s.events <- ev:
		return
	default:
	}
	select {
	case <-s.events: // buffer full: drop the oldest queued event
	default:
	}
	select {
	case s.events <- ev:
	default:
		// Defensive only: unreachable while the caller holds bus.mu, since
		// after dropping one queued event there is always room.
	}
}

// ringBuffer is a fixed-capacity FIFO of the most recent ringSize events.
// It is only accessed while the owning Bus.mu is held, so it needs no lock
// of its own.
type ringBuffer struct {
	events [ringSize]core.Event
	count  int // number of valid events (<= ringSize)
	next   int // write position for the next push
}

// push appends ev, evicting the oldest event once the buffer is full.
func (r *ringBuffer) push(ev core.Event) {
	r.events[r.next] = ev
	r.next = (r.next + 1) % ringSize
	if r.count < ringSize {
		r.count++
	}
}

// snapshot returns a copy of the buffered events, oldest → newest.
func (r *ringBuffer) snapshot() []core.Event {
	out := make([]core.Event, 0, r.count)
	oldest := (r.next - r.count + ringSize) % ringSize
	for i := 0; i < r.count; i++ {
		out = append(out, r.events[(oldest+i)%ringSize])
	}
	return out
}
