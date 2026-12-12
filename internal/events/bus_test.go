package events

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// makeEvent builds a deterministic event so tests can assert exact equality
// and ordering. IDs are zero-padded sequences ("evt-0000", "evt-0001", ...).
func makeEvent(i int) core.Event {
	return core.Event{
		ID:      fmt.Sprintf("evt-%04d", i),
		Type:    core.EventBoot,
		Time:    time.Unix(int64(1700000000+i), 0).UTC(),
		NodeID:  fmt.Sprintf("node-%d", i%7),
		MAC:     "02:00:00:00:00:01",
		Message: fmt.Sprintf("event %d", i),
	}
}

// readN reads exactly n events from sub, failing the test on channel close or
// timeout. It never blocks forever, so a broken bus fails instead of hanging.
func readN(t *testing.T, sub core.Subscriber, n int) []core.Event {
	t.Helper()
	out := make([]core.Event, 0, n)
	deadline := time.After(10 * time.Second)
	for len(out) < n {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatalf("Events channel closed after %d of %d events", len(out), n)
			}
			out = append(out, ev)
		case <-deadline:
			t.Fatalf("timed out after %d of %d events", len(out), n)
		}
	}
	return out
}

func assertSequence(t *testing.T, got []core.Event, first, last int) {
	t.Helper()
	if len(got) != last-first+1 {
		t.Fatalf("got %d events, want %d (evt-%04d..evt-%04d)",
			len(got), last-first+1, first, last)
	}
	for i := range got {
		if want := makeEvent(first + i); got[i] != want {
			t.Fatalf("event[%d] = %+v, want %+v", i, got[i], want)
		}
	}
}

func TestPublishDeliversToAllSubscribers(t *testing.T) {
	bus := New()
	s1 := bus.Subscribe()
	s2 := bus.Subscribe()
	defer s1.Close()
	defer s2.Close()

	ev := makeEvent(1)
	bus.Publish(ev)

	for i, s := range []core.Subscriber{s1, s2} {
		got := readN(t, s, 1)
		if got[0] != ev {
			t.Fatalf("subscriber %d got %+v, want %+v", i, got[0], ev)
		}
	}

	// A second publish reaches both subscribers too, in order.
	bus.Publish(makeEvent(2))
	for i, s := range []core.Subscriber{s1, s2} {
		got := readN(t, s, 1)
		if want := makeEvent(2); got[0] != want {
			t.Fatalf("subscriber %d got %+v, want %+v", i, got[0], want)
		}
	}
}

func TestPublishOrderSingleSubscriber(t *testing.T) {
	bus := New()
	sub := bus.Subscribe()
	defer sub.Close()

	// Publish and drain in chunks so the buffer never overflows (otherwise
	// drop-oldest would legitimately discard events, see
	// TestSlowConsumerDoesNotBlockPublish).
	const total, chunk = 1000, 100
	got := make([]core.Event, 0, total)
	for done := 0; done < total; done += chunk {
		for i := done; i < done+chunk; i++ {
			bus.Publish(makeEvent(i))
		}
		got = append(got, readN(t, sub, chunk)...)
	}
	assertSequence(t, got, 0, total-1)
}

// TestReplayOrdering subscribes after N published events and verifies the
// snapshot contains exactly the last min(N, 200) events oldest → newest,
// followed by live events with no gaps or duplicates at the boundary.
func TestReplayOrdering(t *testing.T) {
	cases := []struct {
		name        string
		published   int
		wantSnap    int
		snapshotBeg int
	}{
		{"empty bus", 0, 0, 0},
		{"partial ring", 37, 37, 0},
		{"full ring", 200, 200, 0},
		{"wrapped ring", 250, 200, 50},
		{"far beyond ring", 500, 200, 300},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := New()
			for i := 0; i < tc.published; i++ {
				bus.Publish(makeEvent(i))
			}

			sub := bus.Subscribe()
			defer sub.Close()

			// Snapshot: exactly the retained tail, oldest → newest.
			snap := readN(t, sub, tc.wantSnap)
			assertSequence(t, snap, tc.snapshotBeg, tc.published-1)
			if n := len(sub.Events()); n != 0 {
				t.Fatalf("subscriber buffered %d extra events after snapshot, want 0", n)
			}

			// Live events continue the sequence: boundary is gapless and
			// duplicate-free (last snapshot event is immediately followed by
			// the first event published after Subscribe).
			const live = 10
			for i := tc.published; i < tc.published+live; i++ {
				bus.Publish(makeEvent(i))
			}
			assertSequence(t, readN(t, sub, live), tc.published, tc.published+live-1)
		})
	}
}

// TestRingBufferBound publishes 500 events and verifies a fresh subscriber's
// snapshot holds exactly 200 events, oldest-first.
func TestRingBufferBound(t *testing.T) {
	bus := New()
	const total = 500
	for i := 0; i < total; i++ {
		bus.Publish(makeEvent(i))
	}

	sub := bus.Subscribe()
	defer sub.Close()

	snap := readN(t, sub, ringSize)
	if len(snap) != ringSize {
		t.Fatalf("snapshot has %d events, want exactly %d", len(snap), ringSize)
	}
	// Oldest retained event is evt-0300; newest is evt-0499.
	assertSequence(t, snap, total-ringSize, total-1)

	if n := len(sub.Events()); n != 0 {
		t.Fatalf("subscriber buffered %d events beyond the ring, want 0", n)
	}
}

// TestSlowConsumerDoesNotBlockPublish verifies that a subscriber that never
// reads cannot block Publish, and pins down the drop-oldest policy: after
// more events than the buffer holds, the buffer contains exactly the newest
// bufferSize events, in order.
func TestSlowConsumerDoesNotBlockPublish(t *testing.T) {
	bus := New()
	slow := bus.Subscribe() // never reads
	defer slow.Close()
	fast := bus.Subscribe() // read only after all publishes
	defer fast.Close()

	const total = 2000
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < total; i++ {
			bus.Publish(makeEvent(i))
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Publish blocked on a subscriber that never reads")
	}

	// Nobody read during the publishes, so both buffers hold exactly the
	// newest bufferSize events (drop-oldest): evt-1744..evt-1999 for total=2000.
	for name, s := range map[string]core.Subscriber{"slow": slow, "fast": fast} {
		got := readN(t, s, bufferSize)
		assertSequence(t, got, total-bufferSize, total-1)
		if n := len(s.Events()); n != 0 {
			t.Fatalf("%s subscriber buffered %d extra events, want 0", name, n)
		}
	}
}

func TestCloseSemantics(t *testing.T) {
	t.Run("idempotent, closes channel, publish-after-close safe", func(t *testing.T) {
		bus := New()
		sub := bus.Subscribe()
		bus.Publish(makeEvent(0))
		bus.Publish(makeEvent(1))

		if err := sub.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := sub.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if err := sub.Close(); err != nil {
			t.Fatalf("third Close: %v", err)
		}

		// The channel is closed: ranging drains the 2 buffered events and
		// then terminates (this is how SSE handlers exit cleanly).
		var drained []core.Event
		for ev := range sub.Events() {
			drained = append(drained, ev)
		}
		assertSequence(t, drained, 0, 1)

		// Publish after Close is safe and delivers nothing to this
		// subscriber (no send on a closed channel, no panic).
		bus.Publish(makeEvent(2))
		select {
		case ev, ok := <-sub.Events():
			if ok {
				t.Fatalf("received event after Close: %+v", ev)
			}
		default:
		}
	})

	t.Run("close on empty subscriber", func(t *testing.T) {
		bus := New()
		sub := bus.Subscribe()
		sub.Close()
		for ev := range sub.Events() {
			t.Fatalf("closed subscriber yielded event %+v", ev)
		}
	})

	t.Run("close removes subscriber from fan-out", func(t *testing.T) {
		bus := New()
		s1 := bus.Subscribe()
		s2 := bus.Subscribe()

		s1.Close()
		if n := len(bus.subs); n != 1 {
			t.Fatalf("bus has %d subscribers after one Close, want 1", n)
		}

		bus.Publish(makeEvent(0))
		s1.Close() // repeat close after publish is still safe

		// s2 still receives everything; s1's buffered pre-close event is
		// drained before its closed channel terminates.
		assertSequence(t, readN(t, s2, 1), 0, 0)
		var drained []core.Event
		for ev := range s1.Events() {
			drained = append(drained, ev)
		}
		if len(drained) != 0 {
			t.Fatalf("closed subscriber yielded %d events, want 0", len(drained))
		}
		s2.Close()
	})
}

// TestConcurrentPublishSubscribeStress hammers the bus with publishers
// running while churners subscribe, read a bounded number of events, and
// close (including double-close) concurrently. Any deadlock, panic, or
// send-on-closed-channel fails the test.
func TestConcurrentPublishSubscribeStress(t *testing.T) {
	bus := New()

	var wg sync.WaitGroup

	const publishers, perPublisher = 4, 500
	for p := 0; p < publishers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			base := p * perPublisher
			for i := 0; i < perPublisher; i++ {
				bus.Publish(makeEvent(base + i))
			}
		}(p)
	}

	const churners = 8
	for c := 0; c < churners; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < 20; round++ {
				sub := bus.Subscribe()
				deadline := time.After(10 * time.Second)
				timedOut := false
				for i := 0; i < 50 && !timedOut; i++ {
					select {
					case <-sub.Events():
					case <-deadline:
						timedOut = true
						t.Error("churner timed out waiting for an event")
					}
				}
				sub.Close()
				sub.Close() // double close under stress
			}
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("deadlock or hang under concurrent publish/subscribe/close stress")
	}

	// The bus must still be usable afterwards. Its ring is full from the
	// stress phase, so a fresh subscriber replays exactly ringSize stale
	// events before the new one arrives.
	sub := bus.Subscribe()
	defer sub.Close()
	bus.Publish(makeEvent(9999))
	got := readN(t, sub, ringSize+1)
	if last := got[len(got)-1]; last != makeEvent(9999) {
		t.Fatalf("last delivered event = %+v, want evt-9999", last)
	}
}

// TestGoroutineLeak verifies that creating and closing many subscribers does
// not leak goroutines (the implementation fans out synchronously and spawns
// none).
func TestGoroutineLeak(t *testing.T) {
	bus := New()
	baseline := runtime.NumGoroutine()

	for i := 0; i < 100; i++ {
		sub := bus.Subscribe()
		bus.Publish(makeEvent(i))
		if err := sub.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline+2 {
		t.Fatalf("goroutine leak: baseline %d, now %d", baseline, n)
	}
}
