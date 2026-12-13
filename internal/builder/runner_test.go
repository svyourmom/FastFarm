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
