// Package internal/logring implements the bounded in-memory log ring that
// backs GET /api/v1/logs (docs/PLANS/logs-page.md Track A).
//
// cmd/fastfarm tees the stdlib logger into a Ring via
// log.SetOutput(io.MultiWriter(os.Stderr, ring)), so every line FastFarm
// logs — startup warnings, default-image build output, request errors —
// lands in the ring with zero per-call-site changes, while stderr output
// (docker logs) is unchanged. The ring is deliberately volatile: it keeps
// the newest Capacity lines and drops older ones — counting them, so the
// Logs page can report evictions. A restart clears it (docs/PLANS/logs-page.md
// §3: no on-disk persistence in v1).
//
// Ring also implements io.Writer: writes are split on newlines and partial
// lines are buffered across Write calls, so fragmented log writes never
// produce torn lines.
package logring

import (
	"bytes"
	"strings"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// Capacity is the number of lines the ring retains; once full, the oldest
// lines are evicted (counted in Ring.After's evicted result). Per
// docs/PLANS/logs-page.md §6 this is a constant — not environment-
// configurable in v1.
const Capacity = 2000

// Ring is a bounded, concurrency-safe log ring implementing core.LogRing
// and io.Writer. All methods are safe for concurrent use.
type Ring struct {
	mu      sync.Mutex
	lines   []core.LogLine
	seq     uint64 // Seq assigned to the most recent line
	evicted uint64 // total lines dropped since process start
	partial []byte // trailing bytes of an incomplete line (no newline yet)
}

// Ring satisfies the frozen LogRing port.
var _ core.LogRing = (*Ring)(nil)

// New returns an empty ring; line timestamps come from time.Now.
func New() *Ring {
	return &Ring{}
}

// Write implements io.Writer (the io.MultiWriter sink). It never returns an
// error and never blocks: complete lines (split on "\n", trailing "\r"
// trimmed) are appended with a fresh Seq and timestamp; a trailing partial
// line is buffered until the rest arrives. Log writes are line-oriented, so
// the partial buffer stays bounded in practice.
func (r *Ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.partial = append(r.partial, p...)
	for {
		i := bytes.IndexByte(r.partial, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSuffix(string(r.partial[:i]), "\r")
		r.partial = append([]byte(nil), r.partial[i+1:]...)
		r.appendLocked(line)
	}
	return len(p), nil
}

// appendLocked records one complete line. The caller holds r.mu.
func (r *Ring) appendLocked(line string) {
	r.seq++
	r.lines = append(r.lines, core.LogLine{Seq: r.seq, Time: time.Now(), Text: line})
	if excess := len(r.lines) - Capacity; excess > 0 {
		// Reslice instead of copy-shift: appends stay amortized O(1) and the
		// backing array is reclaimed whenever append reallocates (bounded at
		// roughly 2x Capacity lines).
		r.lines = r.lines[excess:]
		r.evicted += uint64(excess)
	}
}

// After implements core.LogRing.After — the poll-tail window query:
//
//   - after == 0 (no cursor yet): the newest limit lines.
//   - after > 0: lines with Seq > after, oldest first; when more than limit
//     match, the oldest limit are kept so successive polls continue the
//     stream without gaps.
//
// The second result is the Seq of the last returned line — the cursor to
// pass as after on the next poll (unchanged when the window is empty) —
// and the third is the total number of lines evicted from the ring since
// process start. limit <= 0 yields an empty window.
func (r *Ring) After(after uint64, limit int) ([]core.LogLine, uint64, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 {
		return []core.LogLine{}, after, r.evicted
	}

	out := make([]core.LogLine, 0, min(limit, len(r.lines)))
	if after == 0 {
		// No cursor yet: newest window (the Logs page first load).
		out = append(out, r.lines[max(0, len(r.lines)-limit):]...)
	} else {
		for _, ln := range r.lines {
			if ln.Seq > after {
				out = append(out, ln)
			}
		}
		if len(out) > limit {
			out = out[:limit]
		}
	}

	nextSeq := after
	if n := len(out); n > 0 {
		nextSeq = out[n-1].Seq
	}
	return out, nextSeq, r.evicted
}
