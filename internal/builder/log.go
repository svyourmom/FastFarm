package builder

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// maxLogBytes caps the in-memory build log so a verbose tool (skopeo,
// buildah) cannot grow it without bound. The store additionally caps the
// persisted BuildLog column at a 64 KiB tail (internal/store/images.go).
const maxLogBytes = 512 * 1024

// sanitizeLogText removes control characters from values written directly to
// the server logger. In particular, embedded newlines cannot forge additional
// log-ring entries; ordinary build output and identifiers remain unchanged.
func sanitizeLogText(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, value)
}

// buildLog accumulates build log lines: every line is streamed to the
// caller's onLog callback (for the Web UI build monitor) and kept in a
// bounded in-memory copy that is persisted to the store at phase
// boundaries via Store.UpdateImageBuild.
//
// A buildLog belongs to a single Build/EnsureDefault call; the mutex only
// guards the accumulator so the type stays safe if a callback ever reads
// it from another goroutine.
type buildLog struct {
	onLog func(line string)

	// tee is the server-log sink (docs/PLANS/logs-page.md Track B): it
	// receives command lines always and full subprocess output only when
	// the command failed, so a successful multi-minute build does not flood
	// the server log while a failure stays diagnosable. Nil disables it
	// (EnsureDefault tees every line through its onLog callback instead).
	// Set once at construction; read-only afterwards like onLog.
	tee func(line string)

	// teeAlways streams subprocess output to tee as lines arrive. When false,
	// output is replayed only after a failed command.
	teeAlways bool

	// directTee receives phase messages emitted with line. Command transcripts
	// use commandLine instead so their output remains subject to teeAlways and
	// failure-only replay rather than being logged twice.
	directTee func(line string)

	mu    sync.Mutex
	lines []string
	size  int
}

// newBuildLog returns a buildLog that streams each line to onLog (which may
// be nil) and accumulates a bounded copy for persistence.
func newBuildLog(onLog func(line string)) *buildLog {
	return &buildLog{onLog: onLog}
}

// line appends one formatted phase line, streams it to onLog and directTee,
// and evicts the oldest lines when the accumulator exceeds maxLogBytes.
func (l *buildLog) line(format string, args ...any) {
	l.record(fmt.Sprintf(format, args...), true)
}

// commandLine records a command or subprocess output line without invoking
// directTee. runLogged handles those lines through tee explicitly.
func (l *buildLog) commandLine(format string, args ...any) {
	l.record(fmt.Sprintf(format, args...), false)
}

func (l *buildLog) record(s string, direct bool) {
	if l.onLog != nil {
		l.onLog(s)
	}
	if direct && l.directTee != nil {
		l.directTee(s)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
	l.size += len(s) + 1
	for l.size > maxLogBytes && len(l.lines) > 1 {
		l.size -= len(l.lines[0]) + 1
		l.lines = l.lines[1:]
	}
}

// text returns the accumulated log as a single newline-joined string.
func (l *buildLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// runLogged is the single place where external binaries are invoked with
// logging: it records the exact command line, runs name+args through the
// CommandRunner, and appends the combined output (which is still returned
// on failure so callers can log it before handling the error).
//
// Server-log tee policy (docs/PLANS/logs-page.md Track B): when lg.tee is
// set, the "$ cmd" line goes to it always and the full captured output is
// replayed to it only when the command failed — successful build progress
// stays out of the server log, failures remain diagnosable.
func runLogged(ctx context.Context, r CommandRunner, name string, args []string, lg *buildLog) ([]byte, error) {
	cmdLine := fmt.Sprintf("$ %s %s", name, strings.Join(args, " "))
	lg.commandLine("%s", cmdLine)
	if lg.tee != nil {
		lg.tee(cmdLine)
	}

	var out []byte
	var err error
	var outputLines []string
	if streaming, ok := r.(StreamingCommandRunner); ok {
		out, err = streaming.OutputStream(ctx, func(line string) {
			formatted := "  " + line
			lg.commandLine("%s", formatted)
			outputLines = append(outputLines, formatted)
			if lg.teeAlways && lg.tee != nil {
				lg.tee(formatted)
			}
		}, name, args...)
	} else {
		out, err = r.Output(ctx, name, args...)
		if len(out) > 0 {
			for _, line := range strings.Split(strings.TrimRight(string(out), "\r\n"), "\n") {
				formatted := "  " + line
				lg.commandLine("%s", formatted)
				outputLines = append(outputLines, formatted)
				if lg.teeAlways && lg.tee != nil {
					lg.tee(formatted)
				}
			}
		}
	}
	if err != nil && lg.tee != nil && !lg.teeAlways {
		for _, line := range outputLines {
			lg.tee(line)
		}
	}
	return out, err
}
