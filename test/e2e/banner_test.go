package e2e

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/pxe"
)

// TestStartupBannerSubprocess builds cmd/fastfarm, runs it as a real
// subprocess against a temp data dir, and asserts the printed startup banner
// matches the fenced block documented in docs/GETTING_STARTED.md verbatim
// (with the doc's <host-ip>/<detected-iface> placeholders substituted for
// this machine's detected values and the doc's :8080 replaced by the chosen
// test port). It then sends SIGTERM and asserts the graceful-shutdown exit
// code is 0.
//
// Deliberately NOT asserted from the subprocess (per the Wave 3B brief):
// asset readiness and TFTP state in the health payload. The Go binary never
// stages bootloader/Discovery assets (the container Dockerfile does), and it
// binds TFTP on :69 with bind-failure treated as a non-fatal warning — both
// are production-container concerns, not host-run-binary contracts. The
// banner's "Default OS:  ready" line is a static string in renderBanner and
// is asserted as documented, not as an asset check.
func TestStartupBannerSubprocess(t *testing.T) {
	if testing.Short() {
		t.Skip("banner subprocess test builds a binary; skipped in -short mode")
	}

	// Detect the interface exactly like the binary does (same pxe.Detect
	// code path), then re-detect with the override so the expected values
	// match what the subprocess will compute for FF_BIND_INTERFACE=<iface>.
	det, err := pxe.Detect("")
	if err != nil {
		t.Skipf("no auto-detected interface for banner test on this host (%v); "+
			"the banner contract is covered by cmd/fastfarm unit tests", err)
	}
	det, err = pxe.Detect(det.Interface)
	if err != nil {
		t.Skipf("interface %s unusable for banner test (%v)", det.Interface, err)
	}

	port := freePort(t)
	dataDir := t.TempDir()

	bin := filepath.Join(t.TempDir(), "fastfarm")
	buildCmd := exec.Command(goTool(), "build", "-o", bin, "./cmd/fastfarm")
	buildCmd.Dir = repoRoot(t)
	buildCmd.Stdout = os.Stdout
	buildCmd.Stderr = os.Stderr
	if err := buildCmd.Run(); err != nil {
		t.Fatalf("go build ./cmd/fastfarm: %v", err)
	}

	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"FF_DATA_DIR="+dataDir,
		fmt.Sprintf("FF_HTTP_PORT=%d", port),
		"FF_BIND_INTERFACE="+det.Interface,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderr safeBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fastfarm: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	// Read stdout until the banner's last line arrives (the banner is printed
	// only after the HTTP port is live, so reaching it proves the server is
	// up; warnings go to stderr and never mix into stdout).
	const marker = "Default OS:  ready"
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()

	var banner []string
	bannerDone := false
	deadline := time.After(20 * time.Second)
	for !bannerDone {
		select {
		case ln, ok := <-lines:
			if !ok {
				t.Fatalf("fastfarm exited before printing the banner;\nstderr:\n%s", stderr.String())
			}
			banner = append(banner, ln)
			if ln == marker {
				bannerDone = true
			}
		case <-deadline:
			_ = cmd.Process.Kill()
			t.Fatalf("timed out waiting for banner;\ncollected: %q\nstderr:\n%s", banner, stderr.String())
		}
	}

	// Compare against the documented block with placeholder substitution.
	want := bannerFromDoc(t, det.Interface, det.IP, port)
	got := strings.Join(banner, "\n") + "\n"
	if got != want {
		t.Errorf("startup banner drifted from docs/GETTING_STARTED.md:\ngot:\n%q\nwant:\n%q", got, want)
	}
	if strings.Contains(stderr.String(), "panic") {
		t.Errorf("stderr contains a panic:\n%s", stderr.String())
	}

	// The server must actually be live on the advertised port (status only —
	// payload contents depend on staged assets the host binary does not have).
	resp, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("HTTP port %d not reachable after banner: %v", port, err)
	}
	_ = resp.Close()

	// SIGTERM → graceful shutdown → exit 0.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("fastfarm did not exit cleanly on SIGTERM: %v\nstderr:\n%s", err, stderr.String())
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("fastfarm did not exit within 15s of SIGTERM")
	}
}

// bannerFromDoc extracts the first fenced "FastFarm ready" block from
// docs/GETTING_STARTED.md and substitutes the placeholders the same way the
// startup banner does on a real host.
func bannerFromDoc(t *testing.T, iface, ip string, port int) string {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "GETTING_STARTED.md"))
	if err != nil {
		t.Fatalf("read docs/GETTING_STARTED.md: %v", err)
	}
	var block []string
	inBlock := false
	for _, ln := range strings.Split(string(doc), "\n") {
		trimmed := strings.TrimSpace(ln)
		if !inBlock {
			if trimmed == "```text" {
				inBlock = true
			}
			continue
		}
		if trimmed == "```" {
			break
		}
		block = append(block, trimmed)
	}
	if len(block) == 0 || block[0] != "FastFarm ready" {
		t.Fatal("docs/GETTING_STARTED.md: no fenced 'FastFarm ready' banner block found")
	}
	joined := strings.Join(block, "\n")
	joined = strings.ReplaceAll(joined, "<host-ip>", ip)
	joined = strings.ReplaceAll(joined, "<detected-iface>", iface)
	joined = strings.ReplaceAll(joined, ":8080", fmt.Sprintf(":%d", port))
	return joined + "\n"
}

// freePort binds :0, reports the chosen port, and releases it (tiny race
// window accepted; a collision would fail the binary's own listen loudly).
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// repoRoot returns the repository root (test/e2e → ../..).
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	return root
}

// goTool locates the go toolchain (PATH first, then the sandbox location).
func goTool() string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	return "/usr/local/go/bin/go"
}

// safeBuffer is a concurrency-safe strings.Builder: the subprocess's stderr
// is copied by an exec-internal goroutine while the test reads diagnostics,
// so both sides must be synchronized for the race detector.
type safeBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
