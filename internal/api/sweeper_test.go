package api

import (
	"context"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// TestOfflineSweeperFlipsStaleNodes drives one full sweep pass with an
// injected future clock: stale online/booting nodes flip to offline with one
// EventOffline each, while discovering/offline nodes and fresh heartbeats
// are untouched.
func TestOfflineSweeperFlipsStaleNodes(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	ctx := context.Background()

	// Subscribe before sweeping so every published event is captured.
	sub := bus.Subscribe()
	defer func() { _ = sub.Close() }()

	// Node A: booting with a fresh heartbeat → stale under the future clock.
	a, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:00:11", "uuid-a", "x86_64")
	if err != nil {
		t.Fatalf("upsert a: %v", err)
	}
	if _, err := st.MarkHeartbeat(ctx, a.MAC, "10.0.0.11"); err != nil {
		t.Fatalf("heartbeat a: %v", err)
	}
	booting := core.StatusBooting
	if _, err := st.UpdateNode(ctx, a.ID, core.NodePatch{Status: &booting}); err != nil {
		t.Fatalf("a -> booting: %v", err)
	}

	// Node B: online with a fresh heartbeat → stale under the future clock.
	b, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:00:12", "uuid-b", "x86_64")
	if err != nil {
		t.Fatalf("upsert b: %v", err)
	}
	if _, err := st.MarkHeartbeat(ctx, b.MAC, "10.0.0.12"); err != nil {
		t.Fatalf("heartbeat b: %v", err)
	}

	// Node C: discovering (never heartbeated past discovery) → untouched.
	c, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:00:13", "uuid-c", "x86_64")
	if err != nil {
		t.Fatalf("upsert c: %v", err)
	}

	// Node D: already offline → untouched.
	d, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:00:14", "uuid-d", "x86_64")
	if err != nil {
		t.Fatalf("upsert d: %v", err)
	}
	if _, err := st.MarkHeartbeat(ctx, d.MAC, "10.0.0.14"); err != nil {
		t.Fatalf("heartbeat d: %v", err)
	}
	offline := core.StatusOffline
	if _, err := st.UpdateNode(ctx, d.ID, core.NodePatch{Status: &offline}); err != nil {
		t.Fatalf("d -> offline: %v", err)
	}

	// The sweeper's clock sits an hour ahead, so every last_seen_at recorded
	// above is older than the 1-minute threshold.
	future := time.Now().Add(time.Hour)
	sw := NewOfflineSweeper(st, bus).
		WithThreshold(time.Minute).
		WithSweeperNow(func() time.Time { return future })

	flipped, err := sw.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if flipped != 2 {
		t.Errorf("flipped = %d, want 2", flipped)
	}

	for _, tc := range []struct {
		node *core.Node
		want core.NodeStatus
	}{
		{a, core.StatusOffline},
		{b, core.StatusOffline},
		{c, core.StatusDiscovering}, // discovering is never swept
		{d, core.StatusOffline},     // already offline: untouched
	} {
		got, err := st.GetNodeByID(ctx, tc.node.ID)
		if err != nil {
			t.Fatalf("get %s: %v", tc.node.MAC, err)
		}
		if got.Status != tc.want {
			t.Errorf("node %s status = %q, want %q", tc.node.MAC, got.Status, tc.want)
		}
	}

	// Exactly one offline event per flipped node, nothing else. Close first:
	// ranging over Events() drains buffered events and terminates on close.
	_ = sub.Close()
	seen := map[string]core.Event{}
	for ev := range sub.Events() {
		seen[ev.NodeID] = ev
	}
	if len(seen) != 2 {
		t.Fatalf("events = %d, want 2 (one per flipped node): %+v", len(seen), seen)
	}
	for _, n := range []*core.Node{a, b} {
		ev, ok := seen[n.ID]
		if !ok {
			t.Errorf("no offline event for node %s", n.MAC)
			continue
		}
		if ev.Type != core.EventOffline || ev.MAC != n.MAC {
			t.Errorf("event for %s = %+v", n.MAC, ev)
		}
	}

	// A second pass finds nothing left to sweep.
	flipped, err = sw.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("second SweepOnce: %v", err)
	}
	if flipped != 0 {
		t.Errorf("second sweep flipped = %d, want 0", flipped)
	}
}

// TestOfflineSweeperFreshNodeUntouched verifies the threshold actually gates
// the flip: a node that heartbeated recently stays online.
func TestOfflineSweeperFreshNodeUntouched(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	ctx := context.Background()

	n, err := st.UpsertDiscoveredNode(ctx, "aa:bb:cc:00:00:15", "uuid-e", "x86_64")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := st.MarkHeartbeat(ctx, n.MAC, "10.0.0.15"); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	// Clock is exactly "now": the heartbeat is fresh, nothing is stale.
	sw := NewOfflineSweeper(st, bus).WithThreshold(DefaultOfflineThreshold)
	flipped, err := sw.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if flipped != 0 {
		t.Errorf("flipped = %d, want 0", flipped)
	}
	got, err := st.GetNodeByID(ctx, n.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != core.StatusOnline {
		t.Errorf("status = %q, want online", got.Status)
	}
}
