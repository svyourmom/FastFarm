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
