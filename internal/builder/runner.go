package builder

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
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

// StreamingCommandRunner is an optional extension for runners that can emit
// subprocess output as it arrives. CommandRunner remains unchanged so existing
// fakes and adapters continue to work without implementing this interface.
type StreamingCommandRunner interface {
	OutputStream(ctx context.Context, onLine func(string), name string, args ...string) ([]byte, error)
}

// Compile-time assertions: the real runner satisfies both ports.
var _ CommandRunner = ExecRunner{}
var _ StreamingCommandRunner = ExecRunner{}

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

// OutputStream implements StreamingCommandRunner. Stdout and stderr share a
// single pipe so their lines retain the combined-output ordering expected by
// build logs. The reader drains until EOF even after an overlong line; the
// decoder caps emitted lines without using bufio.Scanner's token limit.
func (ExecRunner) OutputStream(ctx context.Context, onLine func(string), name string, args ...string) ([]byte, error) {
	pr, pw := io.Pipe()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = pw
	cmd.Stderr = pw
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return nil, commandError(name, args, err)
	}

	var raw bytes.Buffer
	done := make(chan struct{})
	var readErr error
	go func() {
		defer close(done)
		defer func() { _ = pr.Close() }()
		reader := bufio.NewReaderSize(pr, streamLineCap)
		decoder := streamLineDecoder{onLine: onLine}
		buffer := make([]byte, streamLineCap)
		for {
			// Read available chunks rather than waiting for LF: the decoder
			// handles CR progress updates as soon as they arrive. Every chunk
			// is drained into raw output and the decoder, even after a line
			// exceeds the emitted-line cap.
			n, err := reader.Read(buffer)
			if n > 0 {
				_, _ = raw.Write(buffer[:n])
				decoder.write(buffer[:n])
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readErr = err
				}
				decoder.finish()
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	_ = pw.Close()
	<-done
	if waitErr != nil {
		return raw.Bytes(), commandError(name, args, waitErr)
	}
	if readErr != nil {
		return raw.Bytes(), commandError(name, args, readErr)
	}
	return raw.Bytes(), nil
}

const streamLineCap = 4096

// streamLineDecoder splits on both LF and CR, treating CRLF as one delimiter.
// It retains at most streamLineCap bytes for each emitted logical line while
// continuing to consume and discard the remainder of an overlong line.
type streamLineDecoder struct {
	onLine func(string)
	line   []byte
	open   bool
	skipLF bool
}

func (d *streamLineDecoder) write(p []byte) {
	for _, b := range p {
		if d.skipLF {
			d.skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\r':
			d.emit()
			d.skipLF = true
		case '\n':
			d.emit()
		default:
			d.open = true
			if len(d.line) < streamLineCap {
				d.line = append(d.line, b)
			}
		}
	}
}

func (d *streamLineDecoder) finish() {
	if d.open {
		d.emit()
	}
}

func (d *streamLineDecoder) emit() {
	if d.onLine != nil {
		d.onLine(string(d.line))
	}
	d.line = d.line[:0]
	d.open = false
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
