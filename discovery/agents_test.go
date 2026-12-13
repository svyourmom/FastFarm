package discovery_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// recordedPost is one request the test servers captured.
type recordedPost struct {
	Path string
	Body []byte
}

// postServer captures POST bodies and replies with the scripted status codes.
type postServer struct {
	mu       sync.Mutex
	posts    []recordedPost
	statuses []int // per-request response codes; last value repeats
	srv      *httptest.Server
}

func newPostServer(t *testing.T, statuses ...int) *postServer {
	t.Helper()
	ps := &postServer{statuses: statuses}
	ps.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ps.mu.Lock()
		ps.posts = append(ps.posts, recordedPost{Path: r.URL.Path, Body: body})
		code := ps.statuses[len(ps.statuses)-1]
		if len(ps.posts) <= len(ps.statuses) {
			code = ps.statuses[len(ps.posts)-1]
		}
		ps.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"node_id":"n1","mac":"m","status":"booting","tags":[]}`))
	}))
	t.Cleanup(ps.srv.Close)
	return ps
}

func (ps *postServer) count() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return len(ps.posts)
}

func runScript(t *testing.T, script string, env ...string) (*exec.Cmd, []byte) {
	t.Helper()
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\noutput: %s", script, err, out)
	}
	return cmd, out
}

func TestInitPostsCheckin(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root)
	ps := newPostServer(t, http.StatusOK)

	runScript(t, "init",
		"FIXTURE_ROOT="+root,
		"FF_SERVER="+ps.srv.URL,
		"FF_SKIP_NET=1",
		"FF_NO_REBOOT=1",
		"FF_DELAY_BASE=0",
	)

	if ps.count() != 1 {
		t.Fatalf("checkin requests = %d, want 1", ps.count())
	}
	want := "/api/v1/checkin"
	if ps.posts[0].Path != want {
		t.Errorf("path = %q, want %q", ps.posts[0].Path, want)
	}
	var req core.CheckinRequest
	if err := json.Unmarshal(ps.posts[0].Body, &req); err != nil {
		t.Fatalf("checkin body does not unmarshal into core.CheckinRequest: %v\n%s", err, ps.posts[0].Body)
	}
	if req.MAC != "52:54:00:aa:bb:01" || req.Hostname != "node-42" {
		t.Errorf("checkin body = %+v", req)
	}
}

func TestInitRetriesWithBackoff(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root)
	// Two 500s, then success: init must retry with (near-zero) backoff.
	ps := newPostServer(t,
		http.StatusInternalServerError,
		http.StatusInternalServerError,
		http.StatusOK,
	)

	runScript(t, "init",
		"FIXTURE_ROOT="+root,
		"FF_SERVER="+ps.srv.URL,
		"FF_SKIP_NET=1",
		"FF_NO_REBOOT=1",
		"FF_DELAY_BASE=0",
		"FF_MAX_ATTEMPTS=5",
	)

	if ps.count() != 3 {
		t.Fatalf("checkin attempts = %d, want 3", ps.count())
	}
}

func TestInitGivesUpAfterMaxAttempts(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root)
	ps := newPostServer(t, http.StatusServiceUnavailable)

	// FF_NO_REBOOT=1 keeps the script exiting 0 even when checkin fails.
	runScript(t, "init",
		"FIXTURE_ROOT="+root,
		"FF_SERVER="+ps.srv.URL,
		"FF_SKIP_NET=1",
		"FF_NO_REBOOT=1",
		"FF_DELAY_BASE=0",
		"FF_MAX_ATTEMPTS=3",
	)

	if ps.count() != 3 {
		t.Fatalf("checkin attempts = %d, want 3", ps.count())
	}
}

func TestReadyShHeartbeats(t *testing.T) {
	ps := newPostServer(t, http.StatusOK)

	runScript(t, "fastfarm-ready.sh",
		"FF_SERVER="+ps.srv.URL,
		"FF_IP=10.0.0.5",
		"FF_MAC=52:54:00:aa:bb:01",
		"FF_IMAGE=ubuntu-gpu",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=2",
	)

	if ps.count() != 2 {
		t.Fatalf("ready posts = %d, want 2 (ready + 1 heartbeat)", ps.count())
	}
	for i, p := range ps.posts {
		want := "/api/v1/nodes/52:54:00:aa:bb:01/ready"
		if p.Path != want {
			t.Errorf("post %d path = %q, want %q", i, p.Path, want)
		}
		var rr core.ReadyRequest
		if err := json.Unmarshal(p.Body, &rr); err != nil {
			t.Fatalf("post %d body does not unmarshal into core.ReadyRequest: %v\n%s", i, err, p.Body)
		}
		if rr.IP != "10.0.0.5" || rr.Image != "ubuntu-gpu" {
			t.Errorf("post %d = %+v", i, rr)
		}
	}
}

func TestReadyShInjectsSSHKey(t *testing.T) {
	ps := newPostServer(t, http.StatusOK)
	sshDir := filepath.Join(t.TempDir(), ".ssh")
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAATEST operator@fastfarm"

	runScript(t, "fastfarm-ready.sh",
		"FF_SERVER="+ps.srv.URL,
		"FF_IP=10.0.0.6",
		"FF_MAC=52:54:00:aa:bb:02",
		"FF_IMAGE=default",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_SSH_DIR="+sshDir,
		"FF_SSH_PUBKEY="+key,
	)

	data, err := os.ReadFile(filepath.Join(sshDir, "authorized_keys"))
	if err != nil {
		t.Fatalf("authorized_keys not written: %v", err)
	}
	if string(data) != key+"\n" {
		t.Errorf("authorized_keys = %q, want %q", data, key+"\n")
	}
	info, err := os.Stat(filepath.Join(sshDir, "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("authorized_keys perm = %o, want 600", perm)
	}
}
