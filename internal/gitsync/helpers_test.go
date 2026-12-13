package gitsync

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/store"
)

// openTestStore opens a real migrated SQLite store in a temp directory and
// registers cleanup. Integration tests run against the real store on purpose
// (it is a merged, frozen dependency) so sync behavior is verified end to end.
func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// testRepo is a local bare remote plus a working clone used to create
// commits without touching the network.
type testRepo struct {
	t    *testing.T
	bare string // bare remote path (the URL the Service syncs)
	work string // working clone used to author commits
}

// newTestRepo creates a bare repo and a working clone on branch "main" with
// per-repo git identity (no dependence on machine-global config).
func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "remote.git")
	gitCmd(t, tmp, "init", "--bare", "-b", "main", bare)
	work := filepath.Join(tmp, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	gitCmd(t, work, "init", "-b", "main")
	gitCmd(t, work, "config", "user.email", "gitsync@example.com")
	gitCmd(t, work, "config", "user.name", "GitSync Test")
	gitCmd(t, work, "config", "commit.gpgsign", "false")
	gitCmd(t, work, "remote", "add", "origin", bare)
	return &testRepo{t: t, bare: bare, work: work}
}

// write places content at rel (creating parent directories) in the working
// clone.
func (r *testRepo) write(rel, content string) {
	r.t.Helper()
	path := filepath.Join(r.work, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatalf("mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatalf("write %s: %v", rel, err)
	}
}

// commitAll stages everything, commits, pushes to the bare remote and
// returns the new commit SHA.
func (r *testRepo) commitAll(msg string) string {
	r.t.Helper()
	gitCmd(r.t, r.work, "add", "-A")
	gitCmd(r.t, r.work, "commit", "-m", msg)
	gitCmd(r.t, r.work, "push", "origin", "main")
	return strings.TrimSpace(r.gitOut("rev-parse", "HEAD"))
}

// head returns the current commit SHA of the working clone.
func (r *testRepo) head() string {
	r.t.Helper()
	return strings.TrimSpace(r.gitOut("rev-parse", "HEAD"))
}

func (r *testRepo) gitOut(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.work
	cmd.Env = isolatedGitEnv()
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

// gitCmd runs a git command in dir, failing the test on error.
func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// isolatedGitEnv hides machine-global/system git config so tests are
// deterministic (no signing, no credential helpers, no autocrlf surprises).
func isolatedGitEnv() []string {
	env := os.Environ()
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
	return env
}

// fakeRunner is a GitRunner substitute: it records every call and delegates
// to runFn (which may inject errors). A nil runFn succeeds with empty output.
type fakeRunner struct {
	mu    sync.Mutex
	calls []fakeGitCall
	runFn func(ctx context.Context, dir string, args []string) (string, error)
}

type fakeGitCall struct {
	dir  string
	args []string
}

func (f *fakeRunner) Run(ctx context.Context, dir string, args ...string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeGitCall{dir: dir, args: append([]string(nil), args...)})
	runFn := f.runFn
	f.mu.Unlock()
	if runFn == nil {
		return "", nil
	}
	return runFn(ctx, dir, args)
}

// count returns the number of recorded calls.
func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// countingRunner delegates to inner and counts invocations (used to observe
// poll-loop activity without waiting on real intervals).
type countingRunner struct {
	inner GitRunner

	mu    sync.Mutex
	count int
}

func (c *countingRunner) Run(ctx context.Context, dir string, args ...string) (string, error) {
	c.mu.Lock()
	c.count++
	c.mu.Unlock()
	return c.inner.Run(ctx, dir, args...)
}

func (c *countingRunner) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

// recordingTrigger is a BuildTrigger that records every image it is asked to
// build and signals via a channel so tests can wait deterministically.
type recordingTrigger struct {
	mu    sync.Mutex
	built []string
	ch    chan core.Image
	err   error
}

func newRecordingTrigger(buf int) *recordingTrigger {
	return &recordingTrigger{ch: make(chan core.Image, buf)}
}

func (r *recordingTrigger) Run(ctx context.Context, img core.Image) error {
	r.mu.Lock()
	r.built = append(r.built, img.Name)
	r.mu.Unlock()
	select {
	case r.ch <- img:
	default: // never block the dispatch goroutine in tests
	}
	return r.err
}

// names returns the recorded image names in call order.
func (r *recordingTrigger) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.built...)
}

// recv waits up to timeout for the next built image, failing the test on
// timeout.
func (r *recordingTrigger) recv(t *testing.T, timeout time.Duration) core.Image {
	t.Helper()
	select {
	case img := <-r.ch:
		return img
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for a build trigger (got %v)", timeout, r.names())
		return core.Image{}
	}
}

// drainEmpty reports whether the trigger channel holds no pending images
// (without consuming anything).
func (r *recordingTrigger) drainEmpty() bool {
	return len(r.ch) == 0
}

// fakeBuilder is a core.ImageBuilder that records builds and optionally
// streams a log line through onLog.
type fakeBuilder struct {
	mu    sync.Mutex
	built []string
	ch    chan core.Image
	err   error
	log   string
}

func newFakeBuilder(buf int) *fakeBuilder {
	return &fakeBuilder{ch: make(chan core.Image, buf)}
}

// Build implements core.ImageBuilder.
func (b *fakeBuilder) Build(ctx context.Context, img core.Image, onLog func(line string)) error {
	b.mu.Lock()
	b.built = append(b.built, img.Name)
	logLine := b.log
	b.mu.Unlock()
	select {
	case b.ch <- img:
	default:
	}
	if onLog != nil && logLine != "" {
		onLog(logLine)
	}
	return b.err
}

// recvImage waits up to waitTimeout for the next built image, failing the
// test on timeout.
func (b *fakeBuilder) recvImage(t *testing.T) core.Image {
	t.Helper()
	select {
	case img := <-b.ch:
		return img
	case <-time.After(waitTimeout):
		t.Fatalf("timed out after %s waiting for a build (built so far: %v)", waitTimeout, b.names())
		return core.Image{}
	}
}

// names returns the recorded image names in call order.
func (b *fakeBuilder) names() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.built...)
}

// EnsureDefault implements core.ImageBuilder.
func (b *fakeBuilder) EnsureDefault(ctx context.Context) (*core.Image, error) {
	return nil, nil
}

// validImageYAML is a minimal valid containerfile-based definition used
// across tests.
func validImageYAML(name, arch string, priority int, tagsYAML string) string {
	return "name: " + name + "\n" +
		"arch: " + arch + "\n" +
		"priority: " + strconv.Itoa(priority) + "\n" +
		"source:\n" +
		"  containerfile: ./Containerfile\n" +
		tagsYAML +
		"kernel_args: \"console=ttyS0 quiet\"\n"
}
