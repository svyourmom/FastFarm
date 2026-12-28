package builder

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestCommandError(t *testing.T) {
	t.Run("missing binary", func(t *testing.T) {
		err := commandError("skopeo", []string{"copy", "x"}, exec.ErrNotFound)
		if !strings.Contains(err.Error(), `required binary "skopeo" not found in PATH`) {
			t.Errorf("err = %v, want explicit missing-binary message", err)
		}
		if !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("err = %v, want it to wrap exec.ErrNotFound", err)
		}
	})

	t.Run("failed command", func(t *testing.T) {
		cause := errors.New("exit status 1")
		err := commandError("mksquashfs", []string{"-comp", "zstd", "src", "dst"}, cause)
		if !errors.Is(err, cause) {
			t.Errorf("err = %v, want wrapped cause", err)
		}
		if !strings.Contains(err.Error(), "mksquashfs -comp zstd src dst") {
			t.Errorf("err = %v, want exact invocation in message", err)
		}
	})
}

func TestExecRunnerOutputStream(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available on this platform")
	}
	r := ExecRunner{}

	t.Run("splits newline and carriage return progress", func(t *testing.T) {
		var lines []string
		out, err := r.OutputStream(context.Background(), func(line string) {
			lines = append(lines, line)
		}, "sh", "-c", "printf 'one\\ntwo\\rthree\\r\\nfour'")
		if err != nil {
			t.Fatalf("OutputStream: %v", err)
		}
		want := []string{"one", "two", "three", "four"}
		if len(lines) != len(want) {
			t.Fatalf("lines = %q, want %q", lines, want)
		}
		for i := range want {
			if lines[i] != want[i] {
				t.Errorf("lines[%d] = %q, want %q", i, lines[i], want[i])
			}
		}
		if !strings.Contains(string(out), "two\rthree") {
			t.Errorf("raw output = %q, want original progress bytes", out)
		}
	})

	t.Run("streams carriage return before command exits", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		lines := make(chan string, 4)
		done := make(chan error, 1)
		go func() {
			_, err := r.OutputStream(ctx, func(line string) { lines <- line }, "sh", "-c", "printf '50%%\\r'; exec sleep 30")
			done <- err
		}()
		select {
		case line := <-lines:
			if line != "50%" {
				t.Fatalf("streamed line = %q, want 50%%", line)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CR progress was not streamed before command exit")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Fatal("OutputStream did not stop after cancellation")
		}
	})

	t.Run("caps long lines and drains all output", func(t *testing.T) {
		var lines []string
		out, err := r.OutputStream(context.Background(), func(line string) {
			lines = append(lines, line)
		}, "sh", "-c", "printf '%070000d' 0")
		if err != nil {
			t.Fatalf("OutputStream: %v", err)
		}
		if len(out) != 70000 {
			t.Errorf("raw output length = %d, want 70000", len(out))
		}
		if len(lines) != 1 || len(lines[0]) != streamLineCap {
			t.Errorf("emitted lines = %d with lengths %v, want one %d-byte line", len(lines), lineLengths(lines), streamLineCap)
		}
	})

	t.Run("cancellation returns with lingering child", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := r.OutputStream(ctx, nil, "sh", "-c", "(sleep 30) & wait")
		if err == nil {
			t.Fatal("OutputStream with expired ctx = nil, want error")
		}
		if elapsed := time.Since(start); elapsed > 8*time.Second {
			t.Errorf("OutputStream took %v; cancellation did not bound WaitDelay", elapsed)
		}
	})
}

func lineLengths(lines []string) []int {
	out := make([]int, len(lines))
	for i, line := range lines {
		out[i] = len(line)
	}
	return out
}

func TestExecRunner(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available on this platform")
	}
	r := ExecRunner{}
	ctx := context.Background()

	t.Run("run success", func(t *testing.T) {
		if err := r.Run(ctx, "sh", "-c", "exit 0"); err != nil {
			t.Errorf("Run(exit 0) = %v, want nil", err)
		}
	})

	t.Run("run failure", func(t *testing.T) {
		err := r.Run(ctx, "sh", "-c", "exit 3")
		if err == nil {
			t.Fatal("Run(exit 3) = nil, want error")
		}
		if !strings.Contains(err.Error(), "sh -c exit 3") {
			t.Errorf("err = %v, want invocation in message", err)
		}
	})

	t.Run("output combines stdout and stderr", func(t *testing.T) {
		out, err := r.Output(ctx, "sh", "-c", "echo to-stdout; echo to-stderr >&2")
		if err != nil {
			t.Fatalf("Output: %v", err)
		}
		s := string(out)
		if !strings.Contains(s, "to-stdout") || !strings.Contains(s, "to-stderr") {
			t.Errorf("output = %q, want both streams", s)
		}
	})

	t.Run("output returns partial output on failure", func(t *testing.T) {
		out, err := r.Output(ctx, "sh", "-c", "echo partial; exit 7")
		if err == nil {
			t.Fatal("Output(exit 7) = nil, want error")
		}
		if !strings.Contains(string(out), "partial") {
			t.Errorf("output = %q, want partial output retained", out)
		}
	})

	t.Run("missing binary", func(t *testing.T) {
		err := r.Run(ctx, "fastfarm-definitely-missing-binary")
		if err == nil || !strings.Contains(err.Error(), "not found in PATH") {
			t.Errorf("err = %v, want missing-binary error", err)
		}
	})

	t.Run("context cancellation kills the command", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := r.Run(cctx, "sh", "-c", "sleep 30")
		if err == nil {
			t.Fatal("Run with expired ctx = nil, want error")
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Errorf("Run took %v; cancellation did not abort the command", elapsed)
		}
	})
}
