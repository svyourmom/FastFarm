package discovery_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// Default checkin reply: the server registers the node AND assigns an image
// (CheckinResponse.image is only omitted when nothing eligible was found).
const defaultCheckinBody = `{"node_id":"n1","mac":"m","status":"booting","tags":[],"image":{"id":"default-x86_64","name":"default-x86_64","kernel_url":"http://10.0.0.2:8080/assets/default-x86_64/vmlinuz","initrd_url":"http://10.0.0.2:8080/assets/default-x86_64/initrd.img","rootfs_url":"http://10.0.0.2:8080/assets/default-x86_64/rootfs.squashfs"}}`

// noImageCheckinBody mirrors a real server reply for a node that checked in
// successfully but has no eligible image yet (e.g. default image still
// building on first launch): status stays discovering and "image" is omitted.
const noImageCheckinBody = `{"node_id":"n1","mac":"m","status":"discovering","tags":[]}`

// recordedPost is one request the test servers captured.
type recordedPost struct {
	Path string
	Body []byte
}

// postServer captures POST bodies and replies with the scripted status codes
// and response bodies.
// GETs of /boot/ssh_pubkey (the Wave 3.5 key fetch) are recorded separately
// and answered from pubkey, so the scripted statuses keep indexing POSTs only.
type postServer struct {
	mu       sync.Mutex
	posts    []recordedPost
	gets     []recordedPost
	pubkey   string   // served at GET /boot/ssh_pubkey; empty → 404
	statuses []int    // per-POST response codes; last value repeats
	bodies   []string // per-POST response bodies; last value repeats; empty → defaultCheckinBody
	srv      *httptest.Server
}

func newPostServer(t *testing.T, statuses ...int) *postServer {
	t.Helper()
	ps := &postServer{statuses: statuses}
	ps.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ps.mu.Lock()
		if r.Method == http.MethodGet && r.URL.Path == "/boot/ssh_pubkey" {
			ps.gets = append(ps.gets, recordedPost{Path: r.URL.Path, Body: body})
			key := ps.pubkey
			ps.mu.Unlock()
			if key == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(key))
			return
		}
		ps.posts = append(ps.posts, recordedPost{Path: r.URL.Path, Body: body})
		code := ps.statuses[len(ps.statuses)-1]
		if len(ps.posts) <= len(ps.statuses) {
			code = ps.statuses[len(ps.posts)-1]
		}
		respBody := defaultCheckinBody
		if len(ps.bodies) > 0 {
			respBody = ps.bodies[len(ps.bodies)-1]
			if len(ps.posts) <= len(ps.bodies) {
				respBody = ps.bodies[len(ps.posts)-1]
			}
		}
		ps.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(ps.srv.Close)
	return ps
}

// setBodies scripts the response bodies returned for POSTs (the last value
// repeats once the slice is exhausted, mirroring the statuses behavior).
func (ps *postServer) setBodies(bodies ...string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.bodies = bodies
}

// setPubkey scripts the key served at GET /boot/ssh_pubkey ("" = 404).
func (ps *postServer) setPubkey(key string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pubkey = key
}

func (ps *postServer) count() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return len(ps.posts)
}

// pubkeyFetches returns the GET /boot/ssh_pubkey requests captured so far.
func (ps *postServer) pubkeyFetches() []recordedPost {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return append([]recordedPost(nil), ps.gets...)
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

func TestInitWaitsForImageAssignment(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root)
	// First checkin succeeds but assigns no image (default image still
	// building); the polling checkin assigns one. init must re-poll and exit
	// 0 (FF_NO_REBOOT=1) instead of rebooting into a bootloop.
	ps := newPostServer(t, http.StatusOK)
	ps.setBodies(noImageCheckinBody, defaultCheckinBody)

	runScript(t, "init",
		"FIXTURE_ROOT="+root,
		"FF_SERVER="+ps.srv.URL,
		"FF_SKIP_NET=1",
		"FF_NO_REBOOT=1",
		"FF_DELAY_BASE=0",
		"FF_NO_IMAGE_WAIT=10",
		"FF_NO_IMAGE_RETRY_DELAY=1",
	)

	if ps.count() != 2 {
		t.Fatalf("checkin requests = %d, want 2 (initial + 1 poll)", ps.count())
	}
}

func TestInitNoImageWaitGivesUp(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root)
	// The server keeps accepting checkins but never assigns an image: init
	// must stop polling once FF_NO_IMAGE_WAIT elapses (2 polls at 1s each)
	// and exit without rebooting into a bootloop (FF_NO_REBOOT=1).
	ps := newPostServer(t, http.StatusOK)
	ps.setBodies(noImageCheckinBody) // repeats: never assigned

	_, out := runScript(t, "init",
		"FIXTURE_ROOT="+root,
		"FF_SERVER="+ps.srv.URL,
		"FF_SKIP_NET=1",
		"FF_NO_REBOOT=1",
		"FF_DELAY_BASE=0",
		"FF_NO_IMAGE_WAIT=2",
		"FF_NO_IMAGE_RETRY_DELAY=1",
	)

	if ps.count() != 3 {
		t.Fatalf("checkin requests = %d, want 3 (initial + 2 polls)", ps.count())
	}
	if !strings.Contains(string(out), "still no image") {
		t.Errorf("output missing give-up message: %s", out)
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

func TestReadyShFetchesSSHPubkeyFromServer(t *testing.T) {
	ps := newPostServer(t, http.StatusOK)
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAAFETCH operator@fastfarm"
	ps.setPubkey(key)
	sshDir := filepath.Join(t.TempDir(), ".ssh")

	// No FF_SSH_PUBKEY and no initramfs key: the agent must pull the key
	// from the server's /boot/ssh_pubkey endpoint (Wave 3.5).
	runScript(t, "fastfarm-ready.sh",
		"FF_SERVER="+ps.srv.URL,
		"FF_IP=10.0.0.7",
		"FF_MAC=52:54:00:aa:bb:03",
		"FF_IMAGE=default",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_SSH_DIR="+sshDir,
	)

	data, err := os.ReadFile(filepath.Join(sshDir, "authorized_keys"))
	if err != nil {
		t.Fatalf("authorized_keys not written: %v", err)
	}
	if string(data) != key+"\n" {
		t.Errorf("authorized_keys = %q, want %q", data, key+"\n")
	}
	gets := ps.pubkeyFetches()
	if len(gets) != 1 {
		t.Fatalf("ssh_pubkey fetches = %d, want 1", len(gets))
	}
	if gets[0].Path != "/boot/ssh_pubkey" {
		t.Errorf("fetch path = %q, want /boot/ssh_pubkey", gets[0].Path)
	}
}
