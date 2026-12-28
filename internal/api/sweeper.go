package api

import (
	"context"
	"fmt"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// Offline sweeper (docs/DESIGN_SPEC.md §3): nodes whose last heartbeat is
// older than the threshold are flipped online/booting → offline, and one
// offline event is published per affected node.
const (
	// DefaultSweepInterval is how often the sweeper runs.
	DefaultSweepInterval = 30 * time.Second
	// DefaultOfflineThreshold matches discovery/fastfarm-ready.sh: a node
	// that has not heartbeated for 90s is considered gone.
	DefaultOfflineThreshold = 90 * time.Second
)

// OfflineSweeper flips stale online/booting nodes to offline. The interval
// and threshold are injectable so tests can drive a full lifecycle without
// waiting a minute and a half.
type OfflineSweeper struct {
	st            core.Store
	bus           core.EventBus
	now           func() time.Time
	interval      time.Duration
	threshold     time.Duration
	onNodeOffline func(core.Node)
}

// NewOfflineSweeper builds a sweeper with the production defaults (30s
// interval, 90s threshold).
func NewOfflineSweeper(st core.Store, bus core.EventBus) *OfflineSweeper {
	return &OfflineSweeper{
		st:        st,
		bus:       bus,
		now:       time.Now,
		interval:  DefaultSweepInterval,
		threshold: DefaultOfflineThreshold,
	}
}

// WithInterval overrides the sweep interval (tests).
func (sw *OfflineSweeper) WithInterval(d time.Duration) *OfflineSweeper {
	if d > 0 {
		sw.interval = d
	}
	return sw
}

// WithThreshold overrides the offline threshold (tests).
func (sw *OfflineSweeper) WithThreshold(d time.Duration) *OfflineSweeper {
	if d > 0 {
		sw.threshold = d
	}
	return sw
}

// WithSweeperNow overrides the clock (tests).
func (sw *OfflineSweeper) WithSweeperNow(fn func() time.Time) *OfflineSweeper {
	sw.now = fn
	return sw
}

// WithOnNodeOffline sets an optional callback invoked for each node transitioned
// to offline. It is used to enqueue the companion plugin lifecycle hook.
func (sw *OfflineSweeper) WithOnNodeOffline(fn func(core.Node)) *OfflineSweeper {
	sw.onNodeOffline = fn
	return sw
}

// Run sweeps every interval until ctx is cancelled.
func (sw *OfflineSweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(sw.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := sw.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				logf("api: offline sweep: %v", err)
			}
		}
	}
}

// SweepOnce performs one sweep pass and returns the number of nodes flipped.
//
// The affected set is captured before the store update (list → MarkOffline-
// Before → publish) so each transition gets its own offline event; a node
// that heartbeats back in between the list and the update is a benign race
// (its next heartbeat re-arms last_seen and the UI refreshes from the API).
func (sw *OfflineSweeper) SweepOnce(ctx context.Context) (int, error) {
	nodes, err := sw.st.ListNodes(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := sw.now().Add(-sw.threshold)

	var stale []core.Node
	for _, n := range nodes {
		if n.LastSeenAt == nil {
			continue // never seen: the sweeper must not touch it
		}
		if (n.Status == core.StatusOnline || n.Status == core.StatusBooting) && n.LastSeenAt.Before(cutoff) {
			stale = append(stale, n)
		}
	}

	flipped, err := sw.st.MarkOfflineBefore(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	for _, n := range stale {
		n.Status = core.StatusOffline
		logf("boot: node %s marked offline (no heartbeat for %s)", sanitizeLogText(n.MAC), sanitizeLogText(sw.threshold.String()))
		if sw.onNodeOffline != nil {
			sw.onNodeOffline(n)
		}
		if sw.bus == nil {
			continue
		}
		sw.bus.Publish(core.Event{
			ID:      core.NewEventID(),
			Type:    core.EventOffline,
			Time:    sw.now(),
			NodeID:  n.ID,
			MAC:     n.MAC,
			Message: fmt.Sprintf("node %s marked offline (no heartbeat for %s)", n.MAC, sw.threshold),
		})
	}
	return flipped, nil
}
