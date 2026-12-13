package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/logring"
)

// logs_test.go covers GET /api/v1/logs (docs/PLANS/logs-page.md Track C):
// the poll-tail cursor, default/capped limit, the evicted counter, and the
// unwired 501 — driven through a real logring.Ring so the ring and the
// handler are tested together.

// newLogsTestServer spins up a test API server with a real ring wired in and
// pre-populated with n lines ("line 1".."line n").
func newLogsTestServer(t *testing.T, n int) (*httptest.Server, *logring.Ring) {
	t.Helper()
	ring := logring.New()
	for i := 1; i <= n; i++ {
		if _, err := fmt.Fprintf(ring, "line %d\n", i); err != nil {
			t.Fatalf("seed line %d: %v", i, err)
		}
	}
	srv := newTestServer(t, openTestStore(t), newTestBus(t), WithLogRing(ring))
	return newTestAPIServer(t, srv), ring
}

func TestLogsNotWired(t *testing.T) {
	srv := newTestServer(t, openTestStore(t), newTestBus(t))
	ts := newTestAPIServer(t, srv)
	w := request(t, ts, "GET", "/api/v1/logs", nil)
	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want 501 (body %s)", w.Code, w.Body.String())
	}
}

func TestLogsDefaultWindow(t *testing.T) {
	ts, _ := newLogsTestServer(t, 3)
	w := request(t, ts, "GET", "/api/v1/logs", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	got := decode[core.LogsResponse](t, w)
	if len(got.Lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(got.Lines))
	}
	// Oldest first, seqs 1..3, text and timestamp carried through.
	if got.Lines[0].Seq != 1 || got.Lines[0].Text != "line 1" || got.Lines[0].Time.IsZero() {
		t.Errorf("lines[0] = %+v", got.Lines[0])
	}
	if got.Lines[2].Seq != 3 || got.Lines[2].Text != "line 3" {
		t.Errorf("lines[2] = %+v", got.Lines[2])
	}
	if got.NextSeq != 3 {
		t.Errorf("next_seq = %d, want 3", got.NextSeq)
	}
	if got.Evicted != 0 {
		t.Errorf("evicted = %d, want 0", got.Evicted)
	}
}

func TestLogsAfterCursor(t *testing.T) {
	ts, _ := newLogsTestServer(t, 5)

	// after=3 → seqs 4,5; next_seq 5.
	w := request(t, ts, "GET", "/api/v1/logs?after=3", nil)
	got := decode[core.LogsResponse](t, w)
	if len(got.Lines) != 2 || got.Lines[0].Seq != 4 || got.Lines[1].Seq != 5 {
		t.Fatalf("lines = %+v, want seqs 4,5", got.Lines)
	}
	if got.NextSeq != 5 {
		t.Errorf("next_seq = %d, want 5", got.NextSeq)
	}

	// Polling with the returned cursor once nothing new arrived → empty.
	w = request(t, ts, "GET", fmt.Sprintf("/api/v1/logs?after=%d", got.NextSeq), nil)
	got = decode[core.LogsResponse](t, w)
	if len(got.Lines) != 0 || got.NextSeq != 5 {
		t.Errorf("empty poll = %+v, want no lines, next_seq 5", got)
	}
}

func TestLogsPollTailWithNewLines(t *testing.T) {
	ts, ring := newLogsTestServer(t, 2)
	w := request(t, ts, "GET", "/api/v1/logs", nil)
	first := decode[core.LogsResponse](t, w)

	if _, err := fmt.Fprint(ring, "line 3\nline 4\n"); err != nil {
		t.Fatalf("ring write: %v", err)
	}
	w = request(t, ts, "GET", fmt.Sprintf("/api/v1/logs?after=%d", first.NextSeq), nil)
	got := decode[core.LogsResponse](t, w)
	if len(got.Lines) != 2 || got.Lines[0].Text != "line 3" || got.Lines[1].Text != "line 4" {
		t.Fatalf("lines = %+v, want the two new lines", got.Lines)
	}
	if got.NextSeq != 4 {
		t.Errorf("next_seq = %d, want 4", got.NextSeq)
	}
}

func TestLogsLimitDefaultAndExplicit(t *testing.T) {
	ts, _ := newLogsTestServer(t, 600)

	// Omitted limit → newest logsDefaultLimit (500) lines: seqs 101..600.
	w := request(t, ts, "GET", "/api/v1/logs", nil)
	got := decode[core.LogsResponse](t, w)
	if len(got.Lines) != logsDefaultLimit {
		t.Fatalf("lines = %d, want %d", len(got.Lines), logsDefaultLimit)
	}
	if got.Lines[0].Seq != 101 || got.Lines[logsDefaultLimit-1].Seq != 600 {
		t.Errorf("window = %d..%d, want 101..600", got.Lines[0].Seq, got.Lines[logsDefaultLimit-1].Seq)
	}
	if got.NextSeq != 600 {
		t.Errorf("next_seq = %d, want 600", got.NextSeq)
	}

	// Explicit smaller limit → newest N.
	w = request(t, ts, "GET", "/api/v1/logs?limit=2", nil)
	got = decode[core.LogsResponse](t, w)
	if len(got.Lines) != 2 || got.Lines[0].Seq != 599 || got.Lines[1].Seq != 600 {
		t.Errorf("lines = %+v, want seqs 599,600", got.Lines)
	}
}

func TestLogsLimitCapped(t *testing.T) {
	// The handler clamps limit to logsMaxLimit; the ring (logring.Capacity
	// lines) is the effective ceiling today, so an oversized limit returns
	// the whole ring, newest last.
	ts, _ := newLogsTestServer(t, logring.Capacity+100)
	w := request(t, ts, "GET", "/api/v1/logs?limit=99999", nil)
	got := decode[core.LogsResponse](t, w)
	if len(got.Lines) != logring.Capacity {
		t.Fatalf("lines = %d, want %d", len(got.Lines), logring.Capacity)
	}
	// Newest Capacity of Capacity+100 lines start at seq 101.
	if got.Lines[0].Seq != 101 {
		t.Errorf("first seq = %d, want 101", got.Lines[0].Seq)
	}
	if got.NextSeq != uint64(logring.Capacity+100) {
		t.Errorf("next_seq = %d, want %d", got.NextSeq, logring.Capacity+100)
	}
}

func TestLogsEvictedCount(t *testing.T) {
	// Capacity+10 lines written → the 10 oldest are evicted; the response
	// reports them so the UI can say "M older lines evicted".
	ts, _ := newLogsTestServer(t, logring.Capacity+10)
	w := request(t, ts, "GET", "/api/v1/logs?limit=5", nil)
	got := decode[core.LogsResponse](t, w)
	if got.Evicted != 10 {
		t.Errorf("evicted = %d, want 10", got.Evicted)
	}
	if len(got.Lines) != 5 {
		t.Fatalf("lines = %d, want 5", len(got.Lines))
	}
	if got.Lines[0].Seq != uint64(logring.Capacity+6) {
		t.Errorf("first seq = %d, want %d", got.Lines[0].Seq, logring.Capacity+6)
	}
}

func TestLogsInvalidParams(t *testing.T) {
	ts, _ := newLogsTestServer(t, 1)
	for _, query := range []string{"?after=abc", "?after=-1", "?limit=xyz", "?limit=0", "?limit=-5"} {
		w := request(t, ts, "GET", "/api/v1/logs"+query, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET /api/v1/logs%s → %d, want 400 (body %s)", query, w.Code, w.Body.String())
		}
	}
}
