package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// TestConcurrentMixedOperations hammers a single store from multiple
// goroutines with the node-facing flows (discovery upsert, heartbeat, list)
// under the race detector: no panics, no deadlocks, no data races, and the
// final state is consistent.
func TestConcurrentMixedOperations(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const (
		workers = 8
		iters   = 30
	)

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			mac := fmt.Sprintf("aa:bb:cc:dd:ee:%02x", w)
			for i := 0; i < iters; i++ {
				switch i % 3 {
				case 0:
					if _, err := s.UpsertDiscoveredNode(ctx, mac, fmt.Sprintf("uuid-%d", w), "x86_64"); err != nil {
						errCh <- err
					}
				case 1:
					if _, err := s.MarkHeartbeat(ctx, mac, fmt.Sprintf("10.0.0.%d", w)); err != nil &&
						!errors.Is(err, sql.ErrNoRows) {
						errCh <- err
					}
				case 2:
					if _, err := s.ListNodes(ctx); err != nil {
						errCh <- err
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent store operation failed: %v", err)
	}

	// Final state: every worker registered exactly one node, all online.
	nodes, err := s.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != workers {
		t.Fatalf("nodes = %d, want %d", len(nodes), workers)
	}
	for _, n := range nodes {
		if n.Status != core.StatusOnline {
			t.Errorf("node %s status = %q, want online", n.MAC, n.Status)
		}
		if n.LastSeenAt == nil {
			t.Errorf("node %s has no last_seen_at", n.MAC)
		}
	}
}
