package builder

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBuildLogStreamsAndAccumulates(t *testing.T) {
	var streamed []string
	lg := newBuildLog(func(line string) { streamed = append(streamed, line) })

	lg.line("hello %s", "world")
	lg.line("second")

	if len(streamed) != 2 || streamed[0] != "hello world" || streamed[1] != "second" {
		t.Errorf("streamed = %v", streamed)
	}
	if got := lg.text(); got != "hello world\nsecond" {
		t.Errorf("text = %q", got)
	}
}

func TestBuildLogNilCallback(t *testing.T) {
	lg := newBuildLog(nil)
	lg.line("no panic")
	if got := lg.text(); got != "no panic" {
		t.Errorf("text = %q", got)
	}
}

func TestBuildLogBoundedAccumulator(t *testing.T) {
	lg := newBuildLog(nil)
	// 10 KiB of 100-byte lines: far past the 512 KiB cap.
	line := strings.Repeat("x", 99)
	for i := 0; i < 10_000; i++ {
		lg.line("%s", line)
	}
	got := lg.text()
	if len(got) > maxLogBytes {
		t.Errorf("log size = %d, want ≤ %d", len(got), maxLogBytes)
	}
	// The newest line must survive eviction.
	if !strings.HasSuffix(got, line) {
		t.Error("eviction dropped the newest line")
	}
}

func TestRunLogged(t *testing.T) {
	cause := errors.New("exit status 2")
	out := []byte("line one\nline two\n")
	r := &stubRunner{out: out, err: cause}
	lg := newBuildLog(nil)

	got, err := runLogged(context.Background(), r, "skopeo", []string{"copy", "a", "b"}, lg)
	if !errors.Is(err, cause) {
		t.Errorf("err = %v, want wrapped cause", err)
	}
	if string(got) != string(out) {
		t.Errorf("output = %q, want partial output retained", got)
	}
	text := lg.text()
	for _, want := range []string{"$ skopeo copy a b", "  line one", "  line two"} {
		if !strings.Contains(text, want) {
			t.Errorf("log missing %q:\n%s", want, text)
		}
	}
}

func TestRunLoggedSuccess(t *testing.T) {
	r := &stubRunner{out: []byte("ok\n")}
	lg := newBuildLog(nil)
	got, err := runLogged(context.Background(), r, "mksquashfs", []string{"a", "b"}, lg)
	if err != nil {
		t.Fatalf("runLogged: %v", err)
	}
	if string(got) != "ok\n" {
		t.Errorf("output = %q", got)
	}
	if !strings.Contains(lg.text(), "  ok") {
		t.Errorf("log = %q", lg.text())
	}
}

// stubRunner returns canned output/error regardless of the invocation.
type stubRunner struct {
	out []byte
	err error
}

func (s *stubRunner) Run(context.Context, string, ...string) error { return s.err }

func (s *stubRunner) Output(context.Context, string, ...string) ([]byte, error) {
	return s.out, s.err
}

type streamingStubRunner struct {
	stubRunner
	lines []string
}

func (s *streamingStubRunner) OutputStream(_ context.Context, onLine func(string), _ string, _ ...string) ([]byte, error) {
	for _, line := range s.lines {
		onLine(line)
	}
	return s.out, s.err
}

func TestRunLoggedStreamingTeeModes(t *testing.T) {
	cause := errors.New("exit status 1")
	for _, tc := range []struct {
		name   string
		always bool
		fail   bool
	}{
		{name: "failure mode success"},
		{name: "always mode success", always: true},
		{name: "failure mode failure", fail: true},
		{name: "always mode failure", always: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &streamingStubRunner{
				stubRunner: stubRunner{out: []byte("one\ntwo\n")},
				lines:      []string{"one", "two"},
			}
			if tc.fail {
				r.err = cause
			}
			lg := newBuildLog(nil)
			lg.teeAlways = tc.always
			var teed []string
			lg.tee = func(line string) { teed = append(teed, line) }
			_, err := runLogged(context.Background(), r, "buildah", []string{"bud"}, lg)
			if tc.fail && !errors.Is(err, cause) {
				t.Fatalf("err = %v, want cause", err)
			}
			if !tc.fail && err != nil {
				t.Fatalf("runLogged: %v", err)
			}
			wantTee := []string{"$ buildah bud"}
			if tc.always || tc.fail {
				wantTee = append(wantTee, "  one", "  two")
			}
			if len(teed) != len(wantTee) {
				t.Fatalf("tee = %v, want %v", teed, wantTee)
			}
			for i := range wantTee {
				if teed[i] != wantTee[i] {
					t.Errorf("tee[%d] = %q, want %q", i, teed[i], wantTee[i])
				}
			}
			if got := strings.Count(lg.text(), "  one"); got != 1 {
				t.Errorf("build log contains one %d times, want once: %q", got, lg.text())
			}
		})
	}
}

// --- Server-log tee policy (docs/PLANS/logs-page.md Track B) ------------------------

func TestRunLoggedServerTeeSuccess(t *testing.T) {
	// Success: the tee gets only the command line — successful multi-minute
	// build progress must not flood the server log.
	r := &stubRunner{out: []byte("progress line\n")}
	lg := newBuildLog(nil)
	var teed []string
	lg.tee = func(line string) { teed = append(teed, line) }

	if _, err := runLogged(context.Background(), r, "mksquashfs", []string{"a", "b"}, lg); err != nil {
		t.Fatalf("runLogged: %v", err)
	}
	if len(teed) != 1 || teed[0] != "$ mksquashfs a b" {
		t.Errorf("tee = %v, want only the cmd line", teed)
	}
	// The build monitor / accumulator still sees everything.
	if !strings.Contains(lg.text(), "  progress line") {
		t.Errorf("log = %q", lg.text())
	}
}

func TestRunLoggedServerTeeFailureReplaysOutput(t *testing.T) {
	// Failure: the tee gets the cmd line followed by the full captured
	// output (the tool's actual stderr) — the exit-125 diagnosability fix.
	cause := errors.New("exit status 125")
	r := &stubRunner{out: []byte("STEP 1/1: COMMIT\nerror: exit status 125\n"), err: cause}
	lg := newBuildLog(nil)
	var teed []string
	lg.tee = func(line string) { teed = append(teed, line) }

	if _, err := runLogged(context.Background(), r, "buildah", []string{"bud", "-t", "x"}, lg); !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the cause", err)
	}
	want := []string{"$ buildah bud -t x", "  STEP 1/1: COMMIT", "  error: exit status 125"}
	if len(teed) != len(want) {
		t.Fatalf("tee = %v, want %v", teed, want)
	}
	for i := range want {
		if teed[i] != want[i] {
			t.Errorf("tee[%d] = %q, want %q", i, teed[i], want[i])
		}
	}
}

func TestRunLoggedServerTeeFailureNoOutput(t *testing.T) {
	// Failure without output: the tee gets only the cmd line.
	r := &stubRunner{err: errors.New("exit status 125")}
	lg := newBuildLog(nil)
	var teed []string
	lg.tee = func(line string) { teed = append(teed, line) }

	if _, err := runLogged(context.Background(), r, "buildah", []string{"from", "tag"}, lg); err == nil {
		t.Fatal("runLogged: want error")
	}
	if len(teed) != 1 || teed[0] != "$ buildah from tag" {
		t.Errorf("tee = %v, want only the cmd line", teed)
	}
}
