package builder

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// CommandRunner is the injectable surface through which the builder invokes
// every external binary (skopeo, buildah, mksquashfs). The production
// implementation is ExecRunner, which shells out with context-aware
// cancellation; unit tests substitute a fake that scripts success or
// failure per command (docs/WORK_PLAN.md §4 Track 2A exit gate).
//
// Implementations must be safe for concurrent use and must abort the
// command when ctx is cancelled.
type CommandRunner interface {
	// Run executes name with args under ctx, discarding its output. It
	// returns a wrapped error when the command exits non-zero or cannot be
	// started (for example a missing binary).
	Run(ctx context.Context, name string, args ...string) error

	// Output executes name with args under ctx and returns the command's
	// combined stdout+stderr output. Partial output is still returned when
	// the command fails, so callers can log it before handling the error.
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Compile-time assertion: the real runner satisfies the port.
var _ CommandRunner = ExecRunner{}

// ExecRunner is the production CommandRunner: it shells out to the real
// binaries via os/exec, killing the process when the context is cancelled.
// It holds no state and is safe for concurrent use.
type ExecRunner struct{}

// Run implements CommandRunner.Run.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if err := cmd.Run(); err != nil {
		return commandError(name, args, err)
	}
	return nil
}

// Output implements CommandRunner.Output. CombinedOutput captures stdout
// and stderr together, which is what the build log wants for tools that
// report progress on stderr (skopeo, buildah, mksquashfs).
func (ExecRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, commandError(name, args, err)
	}
	return out, nil
}

// commandError renders a uniform, wrapped error for a failed command so
// build logs and API responses name the exact invocation that failed. A
// missing binary is reported explicitly instead of surfacing the raw
// exec.ErrNotFound text.
func commandError(name string, args []string, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("builder: required binary %q not found in PATH: %w", name, err)
	}
	return fmt.Errorf("builder: %s %s: %w", name, strings.Join(args, " "), err)
}
