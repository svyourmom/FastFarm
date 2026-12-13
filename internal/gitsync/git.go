package gitsync

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// DefaultGitTimeout bounds every single git CLI invocation (clone, fetch,
// reset, rev-parse). Local and LAN clones finish in seconds; the generous cap
// only guards against a hung credential prompt or unreachable remote.
const DefaultGitTimeout = 2 * time.Minute

// GitRunner executes git CLI commands with dir as the process working
// directory and returns the command's standard output. It is the seam between
// the sync engine and the git binary: production uses CLIRunner, tests may
// substitute a fake to exercise error paths without a real repository.
//
// Implementations must be safe for concurrent use and must respect ctx
// cancellation.
type GitRunner interface {
	Run(ctx context.Context, dir string, args ...string) (string, error)
}

// Compile-time assertion.
var _ GitRunner = CLIRunner{}

// CLIRunner shells out to the git binary. A zero Bin means "git" (resolved
// via PATH) and a zero Timeout means DefaultGitTimeout. GIT_TERMINAL_PROMPT=0
// is set on every invocation so an unknown private repository fails fast
// instead of prompting interactively.
type CLIRunner struct {
	// Bin is the git executable (or absolute path). Defaults to "git".
	Bin string

	// Timeout bounds each command. Defaults to DefaultGitTimeout.
	Timeout time.Duration
}

// Run executes git with the given arguments in dir and returns stdout. On
// failure the returned error wraps the exit error and includes (a truncated
// copy of) stderr, which is where git reports what actually went wrong.
func (r CLIRunner) Run(ctx context.Context, dir string, args ...string) (string, error) {
	bin := r.Bin
	if bin == "" {
		bin = "git"
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultGitTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gitsync: git %s: %w: %s",
			strings.Join(args, " "), err, truncate(stderr.String(), 512))
	}
	return stdout.String(), nil
}

// gitClient layers the sync engine's high-level git operations on top of a
// GitRunner. All operations are shallow (depth 1) so a repo's full history is
// never downloaded.
type gitClient struct {
	runner GitRunner
}

// CloneShallow performs `git clone --depth 1 --single-branch --branch <branch>
// <url> <dir>`. The parent of dir is created if needed; dir itself must not
// exist or be empty (git enforces that).
func (c *gitClient) CloneShallow(ctx context.Context, url, branch, dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("gitsync: create work parent %s: %w", parent, err)
	}
	_, err := c.runner.Run(ctx, parent, "clone", "--depth", "1", "--single-branch",
		"--branch", branch, url, dir)
	return err
}

// FetchReset updates an existing shallow clone in place:
// `git fetch --depth 1 origin <branch>` followed by `git reset --hard
// FETCH_HEAD`, so the work tree always matches the remote branch tip and
// locally deleted tracked files come back.
func (c *gitClient) FetchReset(ctx context.Context, dir, branch string) error {
	if _, err := c.runner.Run(ctx, dir, "fetch", "--depth", "1", "origin", branch); err != nil {
		return err
	}
	_, err := c.runner.Run(ctx, dir, "reset", "--hard", "FETCH_HEAD")
	return err
}

// Head returns the full commit SHA currently checked out in dir
// (`git rev-parse HEAD`, whitespace-trimmed).
func (c *gitClient) Head(ctx context.Context, dir string) (string, error) {
	out, err := c.runner.Run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// IsGitClone reports whether dir looks like an existing git work tree (it
// contains a .git entry, directory or file).
func IsGitClone(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// truncate caps s at max bytes, suffixing a marker when it had to cut.
func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "... (truncated)"
}
