package logring

import (
	"fmt"
	"sync"
	"testing"
)

// writeLines appends n complete lines ("line 1".."line n") to the ring.
func writeLines(t *testing.T, r *Ring, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if _, err := fmt.Fprintf(r, "line %d\n", i); err != nil {
			t.Fatalf("write line %d: %v", i, err)
		}
	}
}

func TestWriteSplitsLines(t *testing.T) {
	r := New()
	if _, err := r.Write([]byte("hello\nworld\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	lines, nextSeq, evicted := r.After(0, 10)
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	if lines[0].Seq != 1 || lines[0].Text != "hello" {
		t.Errorf("line[0] = %+v, want {Seq:1 Text:hello}", lines[0])
	}
	if lines[1].Seq != 2 || lines[1].Text != "world" {
		t.Errorf("line[1] = %+v, want {Seq:2 Text:world}", lines[1])
	}
	if lines[0].Time.IsZero() || lines[1].Time.IsZero() {
		t.Error("line time not stamped")
	}
	if nextSeq != 2 || evicted != 0 {
		t.Errorf("nextSeq = %d, evicted = %d, want 2, 0", nextSeq, evicted)
	}
}

func TestWriteBuffersPartialLines(t *testing.T) {
	r := New()
	if _, err := r.Write([]byte("hel")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The incomplete line must not be visible yet.
	if lines, _, _ := r.After(0, 10); len(lines) != 0 {
		t.Fatalf("partial line visible: %+v", lines)
	}
	_, _ = r.Write([]byte("lo\nwor"))
	if lines, _, _ := r.After(0, 10); len(lines) != 1 || lines[0].Text != "hello" {
		t.Fatalf("after second write = %+v, want only \"hello\"", lines)
	}
	// A trailing \r is trimmed (CRLF tolerance).
	_, _ = r.Write([]byte("ld\r\n"))
	lines, nextSeq, _ := r.After(0, 10)
	if len(lines) != 2 || lines[0].Text != "hello" || lines[1].Text != "world" {
		t.Fatalf("lines = %+v, want [hello world]", lines)
	}
	if nextSeq != 2 {
		t.Errorf("nextSeq = %d, want 2", nextSeq)
	}
}

func TestWriteEmptyAndBlank(t *testing.T) {
	r := New()
	if _, err := r.Write(nil); err != nil {
		t.Fatalf("write nil: %v", err)
	}
	if _, err := r.Write([]byte("\n")); err != nil {
		t.Fatalf("write blank: %v", err)
	}
	// One empty line is recorded honestly (log output never produces it,
	// but the writer must not invent or drop content).
	lines, _, _ := r.After(0, 10)
	if len(lines) != 1 || lines[0].Text != "" {
		t.Errorf("lines = %+v, want one empty line", lines)
	}
}

func TestEviction(t *testing.T) {
	r := New()
	writeLines(t, r, Capacity+5)
	lines, nextSeq, evicted := r.After(0, Capacity)
	if evicted != 5 {
		t.Errorf("evicted = %d, want 5", evicted)
	}
	if len(lines) != Capacity {
		t.Fatalf("lines = %d, want %d", len(lines), Capacity)
	}
	// The 5 oldest lines are gone; seqs 6..Capacity+5 survive, newest last.
	if lines[0].Seq != 6 {
		t.Errorf("oldest retained seq = %d, want 6", lines[0].Seq)
	}
	if lines[Capacity-1].Seq != uint64(Capacity+5) {
		t.Errorf("newest retained seq = %d, want %d", lines[Capacity-1].Seq, Capacity+5)
	}
	if nextSeq != uint64(Capacity+5) {
		t.Errorf("nextSeq = %d, want %d", nextSeq, Capacity+5)
	}
}

func TestCapacityConfiguration(t *testing.T) {
	r := NewWithCapacity(3)
	writeLines(t, r, 4)
	lines, _, evicted := r.After(0, 10)
	if len(lines) != 3 || lines[0].Seq != 2 || evicted != 1 {
		t.Fatalf("NewWithCapacity(3): lines=%+v evicted=%d, want seqs 2..4 and one eviction", lines, evicted)
	}

	r.SetCapacity(2)
	lines, _, evicted = r.After(0, 10)
	if len(lines) != 2 || lines[0].Seq != 3 || lines[1].Seq != 4 || evicted != 2 {
		t.Fatalf("SetCapacity(2): lines=%+v evicted=%d, want seqs 3..4 and two evictions", lines, evicted)
	}

	r.SetCapacity(0)
	writeLines(t, r, Capacity-1)
	lines, _, evicted = r.After(0, Capacity+1)
	if len(lines) != Capacity || evicted != 3 {
		t.Fatalf("SetCapacity(0): retained=%d evicted=%d, want default capacity and three total evictions", len(lines), evicted)
	}
}

func TestNewWithCapacityDefaults(t *testing.T) {
	for _, n := range []int{0, -1} {
		r := NewWithCapacity(n)
		writeLines(t, r, Capacity+1)
		lines, _, evicted := r.After(0, Capacity+1)
		if len(lines) != Capacity || evicted != 1 {
			t.Errorf("NewWithCapacity(%d): retained=%d evicted=%d, want default capacity", n, len(lines), evicted)
		}
	}
}

func TestAfterNoCursorReturnsNewestWindow(t *testing.T) {
	r := New()
	writeLines(t, r, 10)
	lines, nextSeq, _ := r.After(0, 3)
	if len(lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(lines))
	}
	// Newest window: seqs 8..10, oldest first.
	if lines[0].Seq != 8 || lines[2].Seq != 10 {
		t.Errorf("window seqs = %d..%d, want 8..10", lines[0].Seq, lines[2].Seq)
	}
	if nextSeq != 10 {
		t.Errorf("nextSeq = %d, want 10", nextSeq)
	}
}

func TestAfterCursor(t *testing.T) {
	r := New()
	writeLines(t, r, 5)

	// after=3 → seqs 4,5; cursor advances to 5.
	lines, nextSeq, _ := r.After(3, 10)
	if len(lines) != 2 || lines[0].Seq != 4 || lines[1].Seq != 5 {
		t.Fatalf("lines = %+v, want seqs 4,5", lines)
	}
	if nextSeq != 5 {
		t.Errorf("nextSeq = %d, want 5", nextSeq)
	}

	// Cursor at the newest line → empty window, cursor unchanged.
	lines, nextSeq, _ = r.After(5, 10)
	if len(lines) != 0 {
		t.Fatalf("lines = %+v, want empty", lines)
	}
	if nextSeq != 5 {
		t.Errorf("nextSeq = %d, want 5 (unchanged)", nextSeq)
	}

	// limit <= 0 → empty window, cursor unchanged.
	lines, nextSeq, _ = r.After(2, 0)
	if len(lines) != 0 || nextSeq != 2 {
		t.Errorf("After(2,0) = %+v, %d, want empty, 2", lines, nextSeq)
	}
	lines, nextSeq, _ = r.After(2, -1)
	if len(lines) != 0 || nextSeq != 2 {
		t.Errorf("After(2,-1) = %+v, %d, want empty, 2", lines, nextSeq)
	}
}

func TestAfterCursorBurstKeepsOldest(t *testing.T) {
	r := New()
	writeLines(t, r, 10)
	// 7 lines match after=3 but limit is 3: the OLDEST matching lines are
	// kept so the next poll continues the stream without gaps.
	lines, nextSeq, _ := r.After(3, 3)
	if len(lines) != 3 || lines[0].Seq != 4 || lines[2].Seq != 6 {
		t.Fatalf("lines = %+v, want seqs 4..6", lines)
	}
	if nextSeq != 6 {
		t.Errorf("nextSeq = %d, want 6", nextSeq)
	}
	// The follow-up poll picks up exactly where the burst left off.
	lines, nextSeq, _ = r.After(nextSeq, 10)
	if len(lines) != 4 || lines[0].Seq != 7 || lines[3].Seq != 10 {
		t.Fatalf("follow-up lines = %+v, want seqs 7..10", lines)
	}
}

func TestAfterEmptyRing(t *testing.T) {
	r := New()
	lines, nextSeq, evicted := r.After(0, 100)
	if len(lines) != 0 || nextSeq != 0 || evicted != 0 {
		t.Errorf("After on empty ring = %+v, %d, %d", lines, nextSeq, evicted)
	}
	// The result must serialize as [] not null.
	if lines == nil {
		t.Error("lines is nil, want empty non-nil slice")
	}
}

func TestConcurrentWriteAfter(t *testing.T) {
	r := New()
	const writers, perWriter, polls = 4, 500, 200

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				fmt.Fprintf(r, "writer %d line %d\n", w, i)
			}
		}(w)
	}
	for rd := 0; rd < 2; rd++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			after := uint64(0)
			for i := 0; i < polls; i++ {
				lines, next, _ := r.After(after, 50)
				for _, ln := range lines {
					if ln.Seq <= after {
						t.Errorf("reader got seq %d ≤ cursor %d (duplicate/gap)", ln.Seq, after)
						return
					}
					if ln.Text == "" {
						t.Error("reader got empty text")
						return
					}
				}
				after = next
			}
		}()
	}
	wg.Wait()

	// Every line written is either retained or counted as evicted.
	total := writers * perWriter
	lines, _, evicted := r.After(0, Capacity)
	if retained := len(lines) + int(evicted); retained != total {
		t.Errorf("retained + evicted = %d, want %d", retained, total)
	}
}
