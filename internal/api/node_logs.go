package api

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxNodeLogBodyBytes = 16 * 1024
	maxNodeLogLineBytes = 512
	maxNodeLogLines     = 200
	nodeLogBurst        = 20
)

var nodeLogSources = map[string]struct{}{
	"agent":      {},
	"k8s-agent":  {},
	"k3s-server": {},
	"k3s-agent":  {},
	"k8s-addon":  {},
	"ready":      {},
}

// nodeLogBucket is a per-MAC token bucket with a 20-request burst and a
// one-request-per-second refill rate.
type nodeLogBucket struct {
	tokens float64
	last   time.Time
}

// allowNodeLog reports whether one request may consume a token. The bucket is
// created only by handleNodeLogs after the node has been found in the store.
func (s *Server) allowNodeLog(mac string) bool {
	now := s.now()
	s.nodeLogMu.Lock()
	defer s.nodeLogMu.Unlock()
	if s.nodeLogBuckets == nil {
		s.nodeLogBuckets = make(map[string]*nodeLogBucket)
	}
	bucket, ok := s.nodeLogBuckets[mac]
	if !ok {
		bucket = &nodeLogBucket{tokens: nodeLogBurst, last: now}
		s.nodeLogBuckets[mac] = bucket
	}
	elapsed := now.Sub(bucket.last)
	if elapsed > 0 {
		bucket.tokens += elapsed.Seconds()
		if bucket.tokens > nodeLogBurst {
			bucket.tokens = nodeLogBurst
		}
		bucket.last = now
	}
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

func (s *Server) clearNodeLogRateState(mac string) {
	s.nodeLogMu.Lock()
	delete(s.nodeLogBuckets, mac)
	s.nodeLogMu.Unlock()
}

// handleNodeLogs answers POST /api/v1/nodes/{mac}/logs. Validation deliberately
// follows D6: MAC, source, registered-node lookup, rate limit, then body read.
func (s *Server) handleNodeLogs(w http.ResponseWriter, r *http.Request) {
	mac, ok := normalizeMAC(r.PathValue("mac"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid mac address %q", r.PathValue("mac"))
		return
	}
	source := r.URL.Query().Get("source")
	if source == "" {
		source = "agent"
	}
	if _, ok := nodeLogSources[source]; !ok {
		writeError(w, http.StatusBadRequest, "invalid log source %q", source)
		return
	}
	if _, err := s.st.GetNodeByMAC(r.Context(), mac); notFound(w, err) {
		return
	}
	if !s.allowNodeLog(mac) {
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxNodeLogBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, "could not read log body: %v", err)
		}
		return
	}

	lines := 0
	for _, raw := range strings.Split(string(body), "\n") {
		line := sanitizeNodeLogLine(raw)
		if line == "" {
			continue
		}
		logf("node[%s] %s: %s", mac, source, line)
		lines++
		if lines >= maxNodeLogLines {
			break
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// sanitizeNodeLogLine strips ASCII and Unicode line/control characters and
// caps the emitted line at 512 bytes. Newlines have already been split by the
// caller; stripping carriage returns also turns CRLF input into one clean line.
func sanitizeNodeLogLine(value string) string {
	line := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, value)
	if len(line) > maxNodeLogLineBytes {
		line = line[:maxNodeLogLineBytes]
	}
	return line
}
