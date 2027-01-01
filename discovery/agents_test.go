package discovery_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
// GETs of /boot/ssh_pubkey (the Wave 3.5 key fetch) and */time-config (the
// §9.8 boot-time time config fetch) are recorded separately and answered from
// pubkey / timeResp, so the scripted statuses keep indexing POSTs only.
type postServer struct {
	mu       sync.Mutex
	posts    []recordedPost
	gets     []recordedPost
	timeGets []recordedPost
	pubkey   string   // served at GET /boot/ssh_pubkey; empty → 404
	timeResp string   // served at GET */time-config; empty → default empty config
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
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/time-config") {
			ps.timeGets = append(ps.timeGets, recordedPost{Path: r.URL.Path, Body: body})
			resp := ps.timeResp
			ps.mu.Unlock()
			if resp == "" {
				resp = `{"ntp_servers":[],"default_tz":"","rtc_sync":false}`
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(resp))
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

// setTimeConfig scripts the body served at GET */time-config ("" = the
// default empty config: no NTP sources, no timezone, RTC sync off).
func (ps *postServer) setTimeConfig(body string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.timeResp = body
}

// timeConfigFetches returns the GET */time-config requests captured so far.
func (ps *postServer) timeConfigFetches() []recordedPost {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return append([]recordedPost(nil), ps.timeGets...)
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

func isolateReadyPIDFile(t *testing.T, script string, env []string) []string {
	t.Helper()
	if filepath.Base(script) != "k8s-agent.sh" {
		return env
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "FF_READY_PID_FILE=") {
			return env
		}
	}
	return append(env, "FF_READY_PID_FILE="+filepath.Join(t.TempDir(), "ready.pid"))
}

func runScript(t *testing.T, script string, env ...string) (*exec.Cmd, []byte) {
	t.Helper()
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(), isolateReadyPIDFile(t, script, env)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\noutput: %s", script, err, out)
	}
	return cmd, out
}

type initNICFixture struct {
	name    string
	mac     string
	carrier string
}

func writeInitTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeInitTestExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// initDHCPOrder runs the real init script with a synthetic proc/sys tree and
// records the interfaces passed to udhcpc. All network commands are stubs so
// the test never touches the host's interfaces or DHCP configuration.
func initDHCPOrder(t *testing.T, cmdline, macEnv, mac string, nics []initNICFixture) []string {
	t.Helper()
	root := t.TempDir()
	writeFixture(t, root)
	writeInitTestFile(t, root, "proc/cmdline", cmdline)
	for _, nic := range nics {
		writeInitTestFile(t, root, "sys/class/net/"+nic.name+"/address", nic.mac+"\n")
		writeInitTestFile(t, root, "sys/class/net/"+nic.name+"/carrier", nic.carrier+"\n")
	}

	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ifconfig", "ip", "modprobe", "sleep", "hostname"} {
		writeInitTestExecutable(t, filepath.Join(bin, name), "#!/bin/sh\nexit 0\n")
	}
	writeInitTestExecutable(t, filepath.Join(bin, "mount"), "#!/bin/sh\nexit 1\n")
	dhcpLog := filepath.Join(root, "dhcp.log")
	writeInitTestExecutable(t, filepath.Join(bin, "udhcpc"), `#!/bin/sh
while [ "$#" -gt 0 ]; do
    if [ "$1" = "-i" ]; then
        shift
        printf "%s\n" "$1" >> "$FF_TEST_DHCP_LOG"
        break
    fi
    shift
done
exit 1
`)

	env := []string{
		"FIXTURE_ROOT=" + root,
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FF_TEST_DHCP_LOG=" + dhcpLog,
		"FF_SERVER=",
		"FF_SKIP_NET=0",
		"FF_NO_REBOOT=1",
		"FF_MAX_ATTEMPTS=1",
		"FF_DELAY_BASE=0",
		"FF_NO_IMAGE_WAIT=0",
		"FF_MAC=",
		"FF_BOOT_MAC=",
	}
	if macEnv != "" {
		env = append(env, macEnv+"="+mac)
	}
	runScript(t, "init", env...)

	data, err := os.ReadFile(dhcpLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

func TestInitDHCPPrioritizesBootMACAndCarrier(t *testing.T) {
	requireLinux(t)
	nics := []initNICFixture{
		{name: "eth0", mac: "52:54:00:aa:bb:01", carrier: "1"},
		{name: "eth1", mac: "52:54:00:aa:bb:02", carrier: "0"},
		{name: "eth2", mac: "52:54:00:aa:bb:03", carrier: "1"},
		{name: "eth3", mac: "52:54:00:aa:bb:04", carrier: "0"},
	}
	tests := []struct {
		name    string
		cmdline string
		macEnv  string
		mac     string
		want    string
	}{
		{
			name:    "BOOTIF match precedes carrier",
			cmdline: "BOOTIF=01-52-54-00-AA-BB-02 console=ttyS0\n",
			want:    "eth1 eth0 eth2 eth3",
		},
		{
			name:    "FF_MAC match is deduplicated",
			cmdline: "console=ttyS0\n",
			macEnv:  "FF_MAC",
			mac:     "52-54-00-AA-BB-03",
			want:    "eth2 eth0 eth1 eth3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := initDHCPOrder(t, tt.cmdline, tt.macEnv, tt.mac, nics)
			if strings.Join(got, " ") != tt.want {
				t.Fatalf("DHCP order = %q, want %q", strings.Join(got, " "), tt.want)
			}
		})
	}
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

func TestFastfarmReadyExecutesRebootOnFlag(t *testing.T) {
	tests := []struct {
		name        string
		response    string
		wantPosts   int
		wantReboots int
	}{
		{
			name:        "true triggers one reboot and stops the loop",
			response:    `{"status":"online", "reboot_requested" : true}`,
			wantPosts:   1,
			wantReboots: 1,
		},
		{
			name:        "omitted flag does not reboot",
			response:    `{"status":"online"}`,
			wantPosts:   2,
			wantReboots: 0,
		},
		{
			name:        "false flag does not reboot",
			response:    `{"status":"online","reboot_requested":false}`,
			wantPosts:   2,
			wantReboots: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newPostServer(t, http.StatusOK)
			ps.setBodies(tt.response)
			tmp := t.TempDir()
			bin := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			// Keep the test host safe even if reboot handling regresses. The
			// ready agent still uses the real wget from the original PATH.
			for _, name := range []string{"sync", "reboot", "systemctl"} {
				writeInitTestExecutable(t, filepath.Join(bin, name), "#!/bin/sh\nexit 0\n")
			}
			rebootLog := filepath.Join(tmp, "reboot.log")
			rebootStub := filepath.Join(tmp, "reboot-stub")
			writeInitTestExecutable(t, rebootStub, "#!/bin/sh\nprintf \"called\\n\" >> \"$FF_TEST_REBOOT_LOG\"\n")

			runScript(t, "fastfarm-ready.sh",
				"FF_SERVER="+ps.srv.URL,
				"FF_IP=10.0.0.5",
				"FF_MAC=52:54:00:aa:bb:01",
				"FF_IMAGE=default",
				"FF_HEARTBEAT_SEC=0",
				"FF_RUNS=2",
				"FF_SSH_PUBKEY=",
				"FF_SSH_DIR="+filepath.Join(tmp, "ssh"),
				"FF_REBOOT_CMD="+rebootStub,
				"FF_TEST_REBOOT_LOG="+rebootLog,
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			)

			if got := ps.count(); got != tt.wantPosts {
				t.Errorf("ready posts = %d, want %d", got, tt.wantPosts)
			}
			data, err := os.ReadFile(rebootLog)
			if tt.wantReboots == 0 {
				if err == nil && len(bytes.TrimSpace(data)) != 0 {
					t.Errorf("reboot stub ran unexpectedly: %q", data)
				} else if err != nil && !os.IsNotExist(err) {
					t.Fatalf("read reboot log: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("reboot stub did not run: %v", err)
			}
			if got := bytes.Count(data, []byte("called\n")); got != tt.wantReboots {
				t.Errorf("reboot stub calls = %d, want %d (log %q)", got, tt.wantReboots, data)
			}
		})
	}
}

func extractEmbeddedReadyScript(t *testing.T, containerfile []byte) string {
	t.Helper()
	const prefix = "RUN printf '%s\\n' "
	const target = "/usr/local/bin/fastfarm-ready"
	var out strings.Builder
	chunks := 0
	for lineNo, line := range strings.Split(string(containerfile), "\n") {
		if !strings.HasPrefix(line, "RUN printf") || !strings.HasSuffix(line, target) {
			continue
		}
		end := strings.LastIndex(line, target)
		if end < 0 {
			t.Fatalf("Containerfile line %d has no ready-script target", lineNo+1)
		}
		before := strings.TrimSpace(line[:end])
		redirect := ""
		switch {
		case strings.HasSuffix(before, ">>"):
			redirect = ">>"
			before = strings.TrimSpace(strings.TrimSuffix(before, ">>"))
		case strings.HasSuffix(before, ">"):
			redirect = ">"
			before = strings.TrimSpace(strings.TrimSuffix(before, ">"))
		default:
			t.Fatalf("Containerfile line %d has no output redirection", lineNo+1)
		}
		wantRedirect := ">>"
		if chunks == 0 {
			wantRedirect = ">"
		}
		if redirect != wantRedirect {
			t.Fatalf("Containerfile line %d has redirection %q, want %q", lineNo+1, redirect, wantRedirect)
		}
		if !strings.HasPrefix(before, prefix) {
			t.Fatalf("Containerfile line %d has unexpected printf prefix: %s", lineNo+1, before)
		}
		payload := strings.TrimSpace(strings.TrimPrefix(before, prefix))
		for payload != "" {
			if payload[0] != '\'' {
				t.Fatalf("Containerfile line %d has unquoted payload near %q", lineNo+1, payload)
			}
			endQuote := strings.IndexByte(payload[1:], '\'')
			if endQuote < 0 {
				t.Fatalf("Containerfile line %d has unterminated payload argument", lineNo+1)
			}
			out.WriteString(payload[1 : 1+endQuote])
			out.WriteByte('\n')
			payload = strings.TrimSpace(payload[endQuote+2:])
		}
		chunks++
	}
	if chunks == 0 {
		t.Fatal("no embedded fastfarm-ready printf chunks found")
	}
	return out.String()
}

func TestFastfarmReadyWritesConsoleBannerOnce(t *testing.T) {
	ps := newPostServer(t, http.StatusOK)
	tmp := t.TempDir()
	ttyFile := filepath.Join(tmp, "tty0")
	if err := os.WriteFile(ttyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	runScript(t, "fastfarm-ready.sh",
		"FF_SERVER="+ps.srv.URL,
		"FF_IP=192.168.1.67",
		"FF_MAC=52:54:00:aa:bb:09",
		"FF_IMAGE=default-x86_64",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=2",
		"FF_SSH_PUBKEY=",
		"FF_SSH_DIR="+filepath.Join(tmp, "ssh"),
		"FF_CONSOLE_TTY="+ttyFile,
	)

	gotBytes, err := os.ReadFile(ttyFile)
	if err != nil {
		t.Fatalf("read tty file: %v", err)
	}
	got := string(gotBytes)
	if count := strings.Count(got, "FastFarm Online"); count != 1 {
		t.Errorf("banner count = %d, want 1:\n%s", count, got)
	}
	for _, want := range []string{"Image: default-x86_64", "IP:    192.168.1.67", "SSH:   ssh root@192.168.1.67"} {
		if !strings.Contains(got, want) {
			t.Errorf("banner missing %q:\n%s", want, got)
		}
	}
}

func TestDefaultImageReadyScriptSync(t *testing.T) {
	discovery, err := os.ReadFile("fastfarm-ready.sh")
	if err != nil {
		t.Fatalf("read discovery ready script: %v", err)
	}
	if bytes.Contains(discovery, []byte("'")) {
		t.Error("discovery/fastfarm-ready.sh contains a single quote; Containerfile embedding requires zero")
	}
	packaged, err := os.ReadFile(filepath.Join("..", "packaging", "default-image", "fastfarm-ready.sh"))
	if err != nil {
		t.Fatalf("read packaged ready script: %v", err)
	}
	if bytes.Contains(packaged, []byte("'")) {
		t.Error("packaging/default-image/fastfarm-ready.sh contains a single quote")
	}
	if !bytes.Equal(discovery, packaged) {
		t.Error("discovery and default-image fastfarm-ready.sh files differ")
	}
	containerfile, err := os.ReadFile(filepath.Join("..", "packaging", "default-image", "Containerfile"))
	if err != nil {
		t.Fatalf("read default-image Containerfile: %v", err)
	}
	embedded := extractEmbeddedReadyScript(t, containerfile)
	if !bytes.Equal(discovery, []byte(embedded)) {
		t.Error("embedded /usr/local/bin/fastfarm-ready content differs from discovery/fastfarm-ready.sh")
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

// TestReadyShAppliesTimeConfig covers the §9.8 boot-time flow: the agent
// fetches the node-facing time config once, steps the clock from the
// configured NTP source, and — because the config opts in — writes the
// system time to the hardware RTC (with the documented warning). The fake
// ntpd/hwclock binaries record their invocations (FF_NTPD_BIN/FF_HWCLOCK_BIN
// test hooks, mirroring FF_K3S_BIN in the k8s-agent tests).
func TestReadyShAppliesTimeConfig(t *testing.T) {
	ps := newPostServer(t, http.StatusOK)
	ps.setTimeConfig(`{"ntp_servers":["10.0.0.9"],"default_tz":"Europe/Berlin","rtc_sync":true}`)

	tmp := t.TempDir()
	ntpdLog := filepath.Join(tmp, "ntpd-args.txt")
	hwclockLog := filepath.Join(tmp, "hwclock-args.txt")
	fakeNtpd := filepath.Join(tmp, "fake-ntpd")
	fakeHwclock := filepath.Join(tmp, "fake-hwclock")
	writeFake := func(path, log string) {
		t.Helper()
		script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + log + "\"\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", filepath.Base(path), err)
		}
	}
	writeFake(fakeNtpd, ntpdLog)
	writeFake(fakeHwclock, hwclockLog)

	_, out := runScript(t, "fastfarm-ready.sh",
		"FF_SERVER="+ps.srv.URL,
		"FF_IP=10.0.0.8",
		"FF_MAC=52:54:00:aa:bb:04",
		"FF_IMAGE=default",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_NTPD_BIN="+fakeNtpd,
		"FF_HWCLOCK_BIN="+fakeHwclock,
	)

	// The time config is fetched exactly once, before the ready loop.
	fetches := ps.timeConfigFetches()
	if len(fetches) != 1 {
		t.Fatalf("time-config fetches = %d, want 1", len(fetches))
	}
	if want := "/api/v1/nodes/52:54:00:aa:bb:04/time-config"; fetches[0].Path != want {
		t.Errorf("time-config path = %q, want %q", fetches[0].Path, want)
	}

	// The configured NTP source was stepped from (fake ntpd -n -q -p <server>).
	ntpdArgs, err := os.ReadFile(ntpdLog)
	if err != nil {
		t.Fatalf("fake ntpd was not invoked (time config not applied?): %v", err)
	}
	if !strings.Contains(string(ntpdArgs), "-n -q -p 10.0.0.9") {
		t.Errorf("ntpd args = %q, want them to contain %q", ntpdArgs, "-n -q -p 10.0.0.9")
	}

	// The opt-in RTC sync ran with the documented flags and a loud warning.
	hwclockArgs, err := os.ReadFile(hwclockLog)
	if err != nil {
		t.Fatalf("fake hwclock was not invoked (rtc_sync not applied?): %v", err)
	}
	if !strings.Contains(string(hwclockArgs), "--systohc --utc") {
		t.Errorf("hwclock args = %q, want them to contain %q", hwclockArgs, "--systohc --utc")
	}
	if !strings.Contains(string(out), "WARNING") {
		t.Errorf("output missing RTC-sync WARNING: %s", out)
	}

	// The heartbeat body carries the clock telemetry the server needs.
	if ps.count() != 1 {
		t.Fatalf("ready posts = %d, want 1", ps.count())
	}
	var rr core.ReadyRequest
	if err := json.Unmarshal(ps.posts[0].Body, &rr); err != nil {
		t.Fatalf("post body does not unmarshal into core.ReadyRequest: %v\n%s", err, ps.posts[0].Body)
	}
	if rr.NodeTimeMS <= 0 {
		t.Errorf("NodeTimeMS = %d, want > 0 (date is available on the test host)", rr.NodeTimeMS)
	}
}

// TestReadyShClockSyncFallback covers relay mode, NTP failure fallback, and
// the NTP success path. FF_DATE_BIN and FF_NTPD_BIN are recording fakes so the
// tests never step the host clock.
func TestReadyShClockSyncFallback(t *testing.T) {
	const relayConfig = `{"ntp_servers":[],"default_tz":"UTC","rtc_sync":false,"server_time_ms":1798212457600}`
	const ntpConfig = `{"ntp_servers":["10.0.0.9"],"default_tz":"UTC","rtc_sync":false,"server_time_ms":1798212457600}`
	tests := []struct {
		name       string
		config     string
		ntpExit    int
		wantNTP    bool
		wantDate   bool
		wantNTPArg string
	}{
		{name: "relay mode steps rounded server time", config: relayConfig, wantDate: true},
		{name: "NTP failure falls back to relay", config: ntpConfig, ntpExit: 1, wantNTP: true, wantDate: true, wantNTPArg: "-n -q -p 10.0.0.9"},
		{name: "NTP success skips relay step", config: ntpConfig, wantNTP: true, wantNTPArg: "-n -q -p 10.0.0.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newPostServer(t, http.StatusOK)
			ps.setTimeConfig(tt.config)
			tmp := t.TempDir()
			ntpdLog := filepath.Join(tmp, "ntpd-args.txt")
			dateLog := filepath.Join(tmp, "date-args.txt")
			fakeNtpd := filepath.Join(tmp, "fake-ntpd")
			fakeDate := filepath.Join(tmp, "fake-date")
			writeFake := func(path, log string, exit int) {
				t.Helper()
				exitCode := "0"
				if exit != 0 {
					exitCode = "1"
				}
				script := "#!/bin/sh\nprintf \"%s\\n\" \"$*\" >> \"" + log + "\"\nexit " + exitCode + "\n"
				if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
					t.Fatalf("write fake %s: %v", filepath.Base(path), err)
				}
			}
			writeFake(fakeNtpd, ntpdLog, tt.ntpExit)
			writeFake(fakeDate, dateLog, 0)

			runScript(t, "fastfarm-ready.sh",
				"FF_SERVER="+ps.srv.URL,
				"FF_IP=10.0.0.8",
				"FF_MAC=52:54:00:aa:bb:04",
				"FF_IMAGE=default",
				"FF_HEARTBEAT_SEC=0",
				"FF_RUNS=1",
				"FF_NTPD_BIN="+fakeNtpd,
				"FF_DATE_BIN="+fakeDate,
			)

			readLog := func(path string) string {
				t.Helper()
				data, err := os.ReadFile(path)
				if os.IsNotExist(err) {
					return ""
				}
				if err != nil {
					t.Fatalf("read fake log %s: %v", path, err)
				}
				return string(data)
			}
			ntpdArgs := readLog(ntpdLog)
			dateArgs := readLog(dateLog)
			if tt.wantNTP && !strings.Contains(ntpdArgs, tt.wantNTPArg) {
				t.Errorf("ntpd args = %q, want them to contain %q", ntpdArgs, tt.wantNTPArg)
			}
			if !tt.wantNTP && ntpdArgs != "" {
				t.Errorf("ntpd invoked in relay mode: %q", ntpdArgs)
			}
			if tt.wantDate && !strings.Contains(dateArgs, "-u -s @1798212458") {
				t.Errorf("date args = %q, want rounded relay step -u -s @1798212458", dateArgs)
			}
			if !tt.wantDate && dateArgs != "" {
				t.Errorf("date fallback invoked after successful NTP: %q", dateArgs)
			}
		})
	}
}

// ------------------------------------------------------------- k8s-agent

// k8sAgentTestEnv returns the standard environment for k8s-agent tests: a
// known server/MAC, dry-run (no k3s binary needed), and zero-delay knobs so
// the poll/backoff loops run instantly. Per-test knobs (e.g. poll caps) are
// appended by the caller — never repeat a key here.
func k8sAgentTestEnv(serverURL, mac string) []string {
	return []string{
		"FF_SERVER=" + serverURL,
		"FF_MAC=" + mac,
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.50",
		"FF_K8S_DRY_RUN=1",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_POLL_BASE_SEC=0",
	}
}

// clusterTestServer scripts the node-facing cluster-config endpoint (D2) for
// the k8s-agent tests. Only GETs of */cluster-config are scripted (statuses
// and bodies index per fetch, last value repeats); the heartbeat agent's
// /ready POSTs and kubeconfig uploads are answered with fixed codes and
// recorded separately, so they never pollute the scripted index.
type clusterTestServer struct {
	mu           sync.Mutex
	statuses     []int
	bodies       []string
	configGets   int
	readyPosts   int
	uploads      []recordedPost
	manifestGets int
	// manifest scripting (Slice B Track C): per-fetch statuses/bodies/ETags,
	// last value repeats; If-None-Match headers are recorded per fetch.
	manifestStatuses []int
	manifestBodies   []string
	manifestETags    []string
	inmSeen          []string
	statusPosts      []recordedPost
	logPosts         []recordedPost
	logStatus        int
	srv              *httptest.Server
}

func newClusterTestServer(t *testing.T, statuses []int, bodies ...string) *clusterTestServer {
	t.Helper()
	cs := &clusterTestServer{statuses: statuses, bodies: bodies}
	cs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/cluster-config"):
			cs.mu.Lock()
			n := cs.configGets
			cs.configGets++
			code := cs.statuses[len(cs.statuses)-1]
			if n < len(cs.statuses) {
				code = cs.statuses[n]
			}
			resp := ""
			if len(cs.bodies) > 0 {
				resp = cs.bodies[len(cs.bodies)-1]
				if n < len(cs.bodies) {
					resp = cs.bodies[n]
				}
			}
			cs.mu.Unlock()
			w.WriteHeader(code)
			_, _ = w.Write([]byte(resp))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ready"):
			cs.mu.Lock()
			cs.readyPosts++
			cs.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/addons/manifests"):
			cs.mu.Lock()
			n := cs.manifestGets
			cs.manifestGets++
			cs.inmSeen = append(cs.inmSeen, r.Header.Get("If-None-Match"))
			code := http.StatusNoContent // default: nothing enabled
			if n < len(cs.manifestStatuses) {
				code = cs.manifestStatuses[n]
			}
			resp := ""
			if n < len(cs.manifestBodies) {
				resp = cs.manifestBodies[n]
			}
			etag := ""
			if n < len(cs.manifestETags) {
				etag = cs.manifestETags[n]
			}
			cs.mu.Unlock()
			if etag != "" {
				w.Header().Set("ETag", etag)
			}
			w.WriteHeader(code)
			if resp != "" {
				_, _ = w.Write([]byte(resp))
			}
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/addons/status"):
			body, _ := io.ReadAll(r.Body)
			cs.mu.Lock()
			cs.statusPosts = append(cs.statusPosts, recordedPost{Path: r.URL.Path, Body: body})
			cs.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/kubeconfig"):
			body, _ := io.ReadAll(r.Body)
			cs.mu.Lock()
			cs.uploads = append(cs.uploads, recordedPost{Path: r.URL.Path, Body: body})
			cs.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/logs"):
			body, _ := io.ReadAll(r.Body)
			cs.mu.Lock()
			cs.logPosts = append(cs.logPosts, recordedPost{Path: r.URL.RequestURI(), Body: body})
			code := cs.logStatus
			cs.mu.Unlock()
			if code == 0 {
				code = http.StatusNotFound
			}
			w.WriteHeader(code)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cs.srv.Close)
	return cs
}

func (cs *clusterTestServer) configFetchCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.configGets
}

func (cs *clusterTestServer) readyPostCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.readyPosts
}

func (cs *clusterTestServer) kubeconfigUploads() []recordedPost {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return append([]recordedPost(nil), cs.uploads...)
}

// scriptManifests scripts the GET */addons/manifests replies (Slice B Track
// C): per-fetch statuses, bodies, and raw ETag header values. Unscripted
// fetches answer 204 (nothing enabled).
func (cs *clusterTestServer) scriptManifests(statuses []int, bodies, etags []string) {
	cs.mu.Lock()
	cs.manifestStatuses = statuses
	cs.manifestBodies = bodies
	cs.manifestETags = etags
	cs.mu.Unlock()
}

func (cs *clusterTestServer) manifestFetchCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.manifestGets
}

func (cs *clusterTestServer) inmHeaders() []string {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return append([]string(nil), cs.inmSeen...)
}

func (cs *clusterTestServer) addonStatusPosts() []recordedPost {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return append([]recordedPost(nil), cs.statusPosts...)
}

func (cs *clusterTestServer) setLogStatus(status int) {
	cs.mu.Lock()
	cs.logStatus = status
	cs.mu.Unlock()
}

func (cs *clusterTestServer) nodeLogPosts() []recordedPost {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return append([]recordedPost(nil), cs.logPosts...)
}

// runScriptExpectStatus runs a script and asserts its exit code, returning
// the combined output. Unlike runScript it tolerates (and checks) failures —
// used for the k8s-agent error paths.
func runScriptExpectStatus(t *testing.T, script string, wantExit int, env ...string) []byte {
	t.Helper()
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(), isolateReadyPIDFile(t, script, env)...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		if wantExit == 0 {
			return out
		}
		t.Fatalf("%s exited 0, want %d\noutput: %s", script, wantExit, out)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("%s: %v\noutput: %s", script, err, out)
	}
	if got := exitErr.ExitCode(); got != wantExit {
		t.Fatalf("%s exit = %d, want %d\noutput: %s", script, got, wantExit, out)
	}
	return out
}

func runScriptExpectStatusTimeout(t *testing.T, timeout time.Duration, script string, wantExit int, env ...string) ([]byte, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", script)
	// Do not hang in CombinedOutput waiting on an orphaned background child
	// (such as fastfarm-ready.sh) if the parent script times out.
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), isolateReadyPIDFile(t, script, env)...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("%s exceeded %s\noutput: %s", script, timeout, out)
	}
	if err == nil {
		if wantExit == 0 {
			return out, elapsed
		}
		t.Fatalf("%s exited 0, want %d\noutput: %s", script, wantExit, out)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("%s: %v\noutput: %s", script, err, out)
	}
	if got := exitErr.ExitCode(); got != wantExit {
		t.Fatalf("%s exit = %d, want %d\noutput: %s", script, got, wantExit, out)
	}
	return out, elapsed
}

func TestK8sAgentPollsUntilAssignedThenCP(t *testing.T) {
	// Two 404s (node not assigned yet), then the control-plane assignment:
	// the agent must retry with backoff, then take the CP path (dry-run:
	// no k3s launch, no kubeconfig wait/upload).
	cs := newClusterTestServer(t,
		[]int{http.StatusNotFound, http.StatusNotFound, http.StatusOK},
		`{"id":"c1","name":"prod","role":"control-plane","token":"deadbeef"}`,
	)

	_, out := runScript(t, "k8s-agent.sh", append(k8sAgentTestEnv(cs.srv.URL, "52:54:00:aa:bb:10"), "FF_K8S_POLL_MAX_SEC=0")...)

	if n := cs.configFetchCount(); n != 3 {
		t.Errorf("cluster-config fetches = %d, want 3", n)
	}
	if n := cs.readyPostCount(); n != 1 {
		t.Errorf("heartbeat ready posts = %d, want 1 (fastfarm-ready underneath)", n)
	}
	if uploads := cs.kubeconfigUploads(); len(uploads) != 0 {
		t.Errorf("kubeconfig uploads = %d, want 0 in dry-run", len(uploads))
	}
	s := string(out)
	if !strings.Contains(s, "assigned to cluster c1 (prod) as control-plane") {
		t.Errorf("output missing assignment message: %s", s)
	}
	if !strings.Contains(s, "dry-run: would launch k3s server") {
		t.Errorf("output missing CP dry-run message: %s", s)
	}
	if n := strings.Count(s, "no cluster assignment yet"); n != 2 {
		t.Errorf("retry messages = %d, want 2", n)
	}
}

func TestK8sAgentWorkerWaitsForLateCPEndpoint(t *testing.T) {
	// The worker is assigned before the control-plane has heartbeated: the
	// first config reply carries no cp_endpoint, so the agent must re-poll
	// until the endpoint appears (the CP node may still be booting).
	cs := newClusterTestServer(t,
		[]int{http.StatusOK, http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"deadbeef"}`,
		`{"id":"c1","name":"prod","role":"worker","token":"deadbeef","cp_endpoint":"https://10.0.0.60:6443"}`,
	)

	_, out := runScript(t, "k8s-agent.sh", append(k8sAgentTestEnv(cs.srv.URL, "52:54:00:aa:bb:11"), "FF_K8S_POLL_MAX_SEC=0")...)

	if n := cs.configFetchCount(); n != 2 {
		t.Errorf("cluster-config fetches = %d, want 2 (initial + re-poll)", n)
	}
	s := string(out)
	if !strings.Contains(s, "waiting for the control-plane endpoint (cluster c1)") {
		t.Errorf("output missing CP wait message: %s", s)
	}
	if !strings.Contains(s, "dry-run: would launch k3s agent --server https://10.0.0.60:6443") {
		t.Errorf("output missing worker dry-run message: %s", s)
	}
}

func TestK8sAgentWorkerRetriesUnassignedThenJoins(t *testing.T) {
	// 404 while unassigned, then a worker assignment that already carries
	// cp_endpoint: no wait loop needed, the agent launches straight away.
	cs := newClusterTestServer(t,
		[]int{http.StatusNotFound, http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"deadbeef","cp_endpoint":"https://10.0.0.60:6443"}`,
	)

	_, out := runScript(t, "k8s-agent.sh", append(k8sAgentTestEnv(cs.srv.URL, "52:54:00:aa:bb:12"), "FF_K8S_POLL_MAX_SEC=0")...)

	if n := cs.configFetchCount(); n != 2 {
		t.Errorf("cluster-config fetches = %d, want 2", n)
	}
	s := string(out)
	if !strings.Contains(s, "assigned to cluster c1 (prod) as worker") {
		t.Errorf("output missing assignment message: %s", s)
	}
	if !strings.Contains(s, "dry-run: would launch k3s agent --server https://10.0.0.60:6443") {
		t.Errorf("output missing worker dry-run message: %s", s)
	}
}

func TestK8sAgentWorkerGivesUpWithoutCPEndpoint(t *testing.T) {
	// The CP never heartbeats: the worker must re-poll within the bounded
	// FF_K8S_CP_WAIT_SEC budget and then exit loudly (exit 1) — the
	// heartbeat agent underneath keeps the node Online meanwhile.
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"deadbeef"}`,
	)

	out := runScriptExpectStatus(t, "k8s-agent.sh", 1,
		append(k8sAgentTestEnv(cs.srv.URL, "52:54:00:aa:bb:13"),
			"FF_K8S_POLL_MAX_SEC=1", "FF_K8S_CP_WAIT_SEC=2")...)

	if n := cs.configFetchCount(); n != 3 {
		t.Errorf("cluster-config fetches = %d, want 3 (initial + 2 re-polls)", n)
	}
	if !strings.Contains(string(out), "control-plane endpoint never appeared after 2s") {
		t.Errorf("output missing give-up message: %s", out)
	}
}

func TestK8sAgentUnknownRoleExits(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"storage","token":"deadbeef"}`,
	)

	out := runScriptExpectStatus(t, "k8s-agent.sh", 1,
		append(k8sAgentTestEnv(cs.srv.URL, "52:54:00:aa:bb:14"), "FF_K8S_POLL_MAX_SEC=0")...)

	if !strings.Contains(string(out), "unknown cluster role storage") {
		t.Errorf("output missing unknown-role error: %s", out)
	}
}

func TestK8sAgentControlPlaneLaunchesK3sAndUploadsRewrittenKubeconfig(t *testing.T) {
	// Non-dry-run control-plane test using a fake k3s binary: verifies that
	// k3s server receives --token, --tls-san, --node-ip, the optional default
	// runtime, and a unique --node-name, and that upload_kubeconfig rewrites
	// 127.0.0.1:6443 to the node's LAN IP and uploads via curl/wget without
	// BusyBox --post-file.
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
	)
	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "k3s-args.txt")
	kcFile := filepath.Join(tmp, "k3s.yaml")
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	fakeScript := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" > \"" + argsFile + "\"\n" +
		"printf 'apiVersion: v1\\nclusters:\\n- cluster:\\n    server: https://127.0.0.1:6443\\n' > \"" + kcFile + "\"\n"
	if err := os.WriteFile(fakeK3s, []byte(fakeScript), 0o755); err != nil {
		t.Fatalf("write fake k3s: %v", err)
	}

	runScript(t, "k8s-agent.sh",
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:15",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.55",
		"FF_K8S_DRY_RUN=0",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K3S_BIN="+fakeK3s,
		// Keep the heartbeat's live probe from invoking the fake binary and
		// overwriting the server-launch argument log under test.
		"FF_K8S_READY_CMD=exit 0",
		"FF_K3S_DEFAULT_RUNTIME=nvidia",
		"FF_K3S_LOG_DIR="+tmp,
		"FF_KUBECONFIG_FILE="+kcFile,
		"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
		// One reconciler tick (unscripted manifests answer 204) so the CP
		// path exits instead of looping forever.
		"FF_K3S_MANIFEST_DIR="+filepath.Join(tmp, "manifests"),
		"FF_K8S_ADDON_SYNC_SEC=0",
		"FF_K8S_ADDON_RUNS=1",
	)

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("fake k3s did not run: %v", err)
	}
	gotArgs := string(argsBytes)
	for _, want := range []string{
		"server",
		"--token secret-token-123",
		"--node-name ff-aabb15",
		"--tls-san 10.0.0.55",
		"--node-ip 10.0.0.55",
		"--default-runtime nvidia",
		"--write-kubeconfig-mode 644",
	} {
		if !strings.Contains(gotArgs, want) {
			t.Errorf("k3s args %q missing %q", gotArgs, want)
		}
	}

	// The test server deliberately answers node log POSTs with 404. Shipping
	// must remain best effort and must not prevent a successful CP join.
	if len(cs.nodeLogPosts()) == 0 {
		t.Error("expected best-effort log posts against the old-server 404 endpoint")
	}
	uploads := cs.kubeconfigUploads()
	if len(uploads) != 1 {
		t.Fatalf("kubeconfig uploads = %d, want 1", len(uploads))
	}
	if !strings.Contains(string(uploads[0].Body), "server: https://10.0.0.55:6443") {
		t.Errorf("uploaded kubeconfig did not rewrite 127.0.0.1 -> 10.0.0.55:\n%s", uploads[0].Body)
	}
}

func TestK8sAgentAddonReconcile(t *testing.T) {
	// Slice B Track C: the CP reconciler applies the 200 bundle atomically,
	// keeps it across a 304, removes it on a 204, and reports the observed
	// HelmChart states + allocatable GPU counts on every tick that has a
	// cluster view (200 and 304; the 204 tick skips the probe).
	etagVal := strings.Repeat("a", 64)
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
	)
	cs.setLogStatus(http.StatusNoContent)
	cs.scriptManifests(
		[]int{http.StatusOK, http.StatusNotModified, http.StatusNoContent},
		[]string{"manifest-v1\n", "", ""},
		[]string{`"` + etagVal + `"`, "", ""},
	)

	tmp := t.TempDir()
	manifestDir := filepath.Join(tmp, "manifests")
	addonFile := filepath.Join(manifestDir, "fastfarm-addons.yaml")
	kcFile := filepath.Join(tmp, "k3s.yaml")
	snapshots := filepath.Join(tmp, "snapshots.txt")
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	// The fake k3s answers the probe calls: the nvidia release is ready, the
	// amd release is degraded, and the node list mixes Ready nodes (4 nvidia,
	// 2 amd GPUs) with a NotReady one (8 nvidia GPUs that must not count).
	// Every "get nodes" probe snapshots the manifest file so the test can
	// prove the 200 wrote it and the 304 kept it.
	fakeScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"server\" ]; then\n" +
		"    printf 'apiVersion: v1\\n' > \"" + kcFile + "\"\n" +
		"    exit 0\n" +
		"fi\n" +
		"args=\"$*\"\n" +
		"case \"$args\" in\n" +
		"    *\"logs job/\"*)\n" +
		"        printf '%020000d\\n' 0\n" +
		"        printf 'amd installer crash log\\n'\n" +
		"        ;;\n" +
		"    *\"get nodes\"*)\n" +
		"        if [ -f \"" + addonFile + "\" ]; then\n" +
		"            cat \"" + addonFile + "\" >> \"" + snapshots + "\"\n" +
		"        fi\n" +
		"        printf '4||True\\n|2|True\\n||False\\n'\n" +
		"        ;;\n" +
		"    *\"get helmchart fastfarm-nvidia-gpu-operator\"*)\n" +
		"        case \"$args\" in\n" +
		"            *jobName*) printf 'helm-install-fastfarm-nvidia-gpu-operator' ;;\n" +
		"        esac\n" +
		"        ;;\n" +
		"    *\"get job helm-install-fastfarm-nvidia-gpu-operator\"*)\n" +
		"        case \"$args\" in\n" +
		"            *succeeded*) printf '1' ;;\n" +
		"        esac\n" +
		"        ;;\n" +
		"    *\"get helmchart fastfarm-amd-gpu-operator\"*)\n" +
		"        case \"$args\" in\n" +
		"            *jobName*) printf 'helm-install-fastfarm-amd-gpu-operator' ;;\n" +
		"        esac\n" +
		"        ;;\n" +
		"    *\"get job helm-install-fastfarm-amd-gpu-operator\"*)\n" +
		"        case \"$args\" in\n" +
		"            *message*) printf 'install job failed: CrashLoopBackOff' ;;\n" +
		"            *Failed*) printf 'True' ;;\n" +
		"            *failed*) printf '1' ;;\n" +
		"        esac\n" +
		"        ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeK3s, []byte(fakeScript), 0o755); err != nil {
		t.Fatalf("write fake k3s: %v", err)
	}

	_, out := runScript(t, "k8s-agent.sh",
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:20",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.60",
		"FF_K8S_DRY_RUN=0",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K3S_BIN="+fakeK3s,
		"FF_K3S_LOG_DIR="+tmp,
		"FF_KUBECONFIG_FILE="+kcFile,
		"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
		"FF_K3S_MANIFEST_DIR="+manifestDir,
		"FF_K8S_ADDON_SYNC_SEC=0",
		"FF_K8S_ADDON_RUNS=3",
	)

	// Three manifest fetches; If-None-Match only from the second on, carrying
	// the ETag the server sent verbatim.
	if n := cs.manifestFetchCount(); n != 3 {
		t.Errorf("manifest fetches = %d, want 3", n)
	}
	wantINM := []string{"", `"` + etagVal + `"`, `"` + etagVal + `"`}
	gotINM := cs.inmHeaders()
	if len(gotINM) != len(wantINM) {
		t.Fatalf("If-None-Match headers = %q, want %q", gotINM, wantINM)
	}
	for i := range wantINM {
		if gotINM[i] != wantINM[i] {
			t.Errorf("If-None-Match[%d] = %q, want %q", i, gotINM[i], wantINM[i])
		}
	}

	// The 200 wrote the bundle (probe snapshots prove the content on both
	// probe ticks) and the 204 removed it.
	snapBytes, err := os.ReadFile(snapshots)
	if err != nil {
		t.Fatalf("no probe snapshots — the reconciler never probed: %v\noutput: %s", err, out)
	}
	if string(snapBytes) != "manifest-v1\nmanifest-v1\n" {
		t.Errorf("probe snapshots = %q, want the v1 manifest seen on both probe ticks", snapBytes)
	}
	if _, err := os.Stat(addonFile); !os.IsNotExist(err) {
		t.Errorf("addon file still present after the 204 tick (stat err = %v)", err)
	}

	// Two status reports (the 200 and 304 ticks), with the probed states and
	// the Ready-node GPU sums.
	posts := cs.addonStatusPosts()
	if len(posts) != 2 {
		t.Fatalf("status posts = %d, want 2\noutput: %s", len(posts), out)
	}
	for i, p := range posts {
		var req core.AddonStatusUpdateRequest
		if err := json.Unmarshal(p.Body, &req); err != nil {
			t.Fatalf("status post %d does not unmarshal: %v\n%s", i, err, p.Body)
		}
		if len(req.Addons) != 2 {
			t.Fatalf("post %d carries %d addons, want 2: %s", i, len(req.Addons), p.Body)
		}
		nv, amd := req.Addons[0], req.Addons[1]
		if nv.AddonID != core.AddonNvidiaGPU || nv.Status != core.AddonReady || nv.GPUCapacity != 4 || nv.StatusMessage != "helm job helm-install-fastfarm-nvidia-gpu-operator succeeded" {
			t.Errorf("post %d nvidia report = %+v", i, nv)
		}
		if amd.AddonID != core.AddonAMDGPU || amd.Status != core.AddonDegraded || amd.GPUCapacity != 2 || amd.StatusMessage != "install job failed: CrashLoopBackOff" {
			t.Errorf("post %d amd report = %+v", i, amd)
		}
	}

	addonLogCount := 0
	for _, post := range cs.nodeLogPosts() {
		if strings.Contains(post.Path, "source=k8s-addon") {
			addonLogCount++
			if len(post.Body) > 12*1024 {
				t.Errorf("add-on log body = %d bytes, want at most 12 KiB", len(post.Body))
			}
			if !strings.Contains(string(post.Body), "amd installer crash log") {
				t.Errorf("add-on log body = %q", post.Body)
			}
		}
	}
	if addonLogCount != 1 {
		t.Errorf("degraded add-on log posts = %d, want 1 (deduped across ticks)", addonLogCount)
	}
	addonTempFiles, err := filepath.Glob(filepath.Join(tmp, "fastfarm-addon-log.*"))
	if err != nil {
		t.Fatalf("glob add-on temporary files: %v", err)
	}
	if len(addonTempFiles) != 0 {
		t.Errorf("add-on log temporary files were not cleaned up: %v", addonTempFiles)
	}

	s := string(out)
	for _, want := range []string{"add-on reconciler running", "add-on manifests applied", "removed " + addonFile} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
}

func symlinkHostTool(t *testing.T, binDir, name string) {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("%s not found on host PATH: %v", name, err)
	}
	if err := os.Symlink(path, filepath.Join(binDir, name)); err != nil {
		t.Fatalf("symlink %s: %v", name, err)
	}
}

func TestK8sAgentResolvesUsrLocalBinAndFailsFast(t *testing.T) {
	t.Run("missing binary fails before kubeconfig wait", func(t *testing.T) {
		cs := newClusterTestServer(t,
			[]int{http.StatusOK},
			`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
		)
		tmp := t.TempDir()
		bin := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		// Keep wget reachable when PATH is narrowed to /usr/bin:/bin (e.g.
		// Homebrew on macOS installs wget under /opt/homebrew/bin) without
		// exposing any host-installed k3s binary from that directory.
		symlinkHostTool(t, bin, "wget")
		oldK3SBin, hadK3SBin := os.LookupEnv("FF_K3S_BIN")
		if err := os.Unsetenv("FF_K3S_BIN"); err != nil {
			t.Fatalf("unset FF_K3S_BIN: %v", err)
		}
		t.Cleanup(func() {
			if hadK3SBin {
				_ = os.Setenv("FF_K3S_BIN", oldK3SBin)
			} else {
				_ = os.Unsetenv("FF_K3S_BIN")
			}
		})
		pathValue := bin + ":/usr/bin:/bin"
		pathCmd := exec.Command("sh", "-c", "command -v k3s")
		pathCmd.Env = []string{"PATH=" + pathValue}
		if output, err := pathCmd.CombinedOutput(); err == nil {
			t.Skipf("test requires k3s to be absent from PATH, found: %s", output)
		}
		for _, localBin := range []string{"/usr/local/bin/k3s", "/usr/local/sbin/k3s"} {
			if _, err := os.Stat(localBin); err == nil {
				t.Skipf("test requires %s to be absent because the script appends local binary directories", localBin)
			}
		}
		out, elapsed := runScriptExpectStatusTimeout(t, 5*time.Second, "k8s-agent.sh", 1,
			"FF_SERVER="+cs.srv.URL,
			"FF_MAC=52:54:00:aa:bb:30",
			"FF_IMAGE=k8s",
			"FF_IP=10.0.0.70",
			"FF_K8S_DRY_RUN=0",
			"FF_HEARTBEAT_SEC=0",
			"FF_RUNS=1",
			"FF_K8S_POLL_BASE_SEC=0",
			"FF_K8S_POLL_MAX_SEC=0",
			"FF_K3S_LOG_DIR="+tmp,
			"FF_KUBECONFIG_FILE="+filepath.Join(tmp, "k3s.yaml"),
			"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
			"PATH="+pathValue,
		)
		if elapsed >= 5*time.Second {
			t.Fatalf("missing k3s took %s, want fail-fast", elapsed)
		}
		if !strings.Contains(string(out), "k3s binary") || !strings.Contains(string(out), "not on PATH or executable") {
			t.Errorf("missing-binary error is not loud enough: %s", out)
		}
		logData, err := os.ReadFile(filepath.Join(tmp, "k3s-control-plane.log"))
		if err != nil {
			t.Fatalf("missing k3s was not written to role log: %v", err)
		}
		if !strings.Contains(string(logData), "not on PATH or executable") {
			t.Errorf("role log = %q, want missing-binary error", logData)
		}
	})

	t.Run("early control plane exit skips kubeconfig wait", func(t *testing.T) {
		cs := newClusterTestServer(t,
			[]int{http.StatusOK},
			`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
		)
		cs.setLogStatus(http.StatusNoContent)
		tmp := t.TempDir()
		fakeK3s := filepath.Join(tmp, "fake-k3s")
		writeInitTestExecutable(t, fakeK3s, "#!/bin/sh\necho cp-server-boom >&2\nexit 1\n")
		out, elapsed := runScriptExpectStatusTimeout(t, 5*time.Second, "k8s-agent.sh", 1,
			"FF_SERVER="+cs.srv.URL,
			"FF_MAC=52:54:00:aa:bb:31",
			"FF_IMAGE=k8s",
			"FF_IP=10.0.0.71",
			"FF_K8S_DRY_RUN=0",
			"FF_HEARTBEAT_SEC=0",
			"FF_RUNS=1",
			"FF_K8S_POLL_BASE_SEC=0",
			"FF_K8S_POLL_MAX_SEC=0",
			"FF_K3S_BIN="+fakeK3s,
			"FF_K3S_LOG_DIR="+tmp,
			"FF_KUBECONFIG_FILE="+filepath.Join(tmp, "k3s.yaml"),
			"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
		)
		if elapsed >= 5*time.Second {
			t.Fatalf("early k3s exit took %s, want immediate failure", elapsed)
		}
		if !strings.Contains(string(out), "k3s server exited before creating") {
			t.Errorf("output missing early-exit error: %s", out)
		}
		var serverTail *recordedPost
		for i := range cs.nodeLogPosts() {
			post := cs.nodeLogPosts()[i]
			if strings.Contains(post.Path, "source=k3s-server") {
				serverTail = &post
			}
		}
		if serverTail == nil || !strings.Contains(string(serverTail.Body), "cp-server-boom") {
			t.Errorf("missing shipped k3s-server tail: %+v", cs.nodeLogPosts())
		}
	})

	t.Run("PATH appends local directories without shadowing caller binaries", func(t *testing.T) {
		cs := newClusterTestServer(t,
			[]int{http.StatusOK},
			`{"id":"c1","name":"prod","role":"worker","token":"secret-token-123","cp_endpoint":"https://10.0.0.60:6443"}`,
		)
		tmp := t.TempDir()
		bin := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		symlinkHostTool(t, bin, "wget")
		pathLog := filepath.Join(tmp, "path.txt")
		fakeK3s := filepath.Join(bin, "k3s")
		writeInitTestExecutable(t, fakeK3s, "#!/bin/sh\nprintf \"%s\\n\" \"$PATH\" > \""+pathLog+"\"\n")
		runScript(t, "k8s-agent.sh",
			"FF_SERVER="+cs.srv.URL,
			"FF_MAC=52:54:00:aa:bb:32",
			"FF_IMAGE=k8s",
			"FF_IP=10.0.0.72",
			"FF_K8S_DRY_RUN=0",
			"FF_HEARTBEAT_SEC=0",
			"FF_RUNS=1",
			"FF_K8S_POLL_BASE_SEC=0",
			"FF_K8S_POLL_MAX_SEC=0",
			"FF_K3S_BIN=",
			"FF_K8S_JOIN_WAIT_SEC=0",
			"FF_K3S_LOG_DIR="+tmp,
			"FF_KUBECONFIG_FILE="+filepath.Join(tmp, "k3s.yaml"),
			"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
			"PATH="+bin+":/usr/bin:/bin",
		)
		stateData, err := os.ReadFile(filepath.Join(tmp, "k8s-state"))
		if err != nil {
			t.Fatalf("read automatically resolved k8s state: %v", err)
		}
		if !strings.Contains(string(stateData), "K8S_BIN="+fakeK3s+"\n") {
			t.Errorf("k3s was not resolved from caller PATH: %s", stateData)
		}
		var pathValue string
		deadline := time.Now().Add(2 * time.Second)
		for {
			data, err := os.ReadFile(pathLog)
			if err == nil && len(data) > 0 {
				pathValue = strings.TrimSpace(string(data))
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("fake k3s did not record PATH: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !strings.HasPrefix(pathValue, bin+":") {
			t.Errorf("caller PATH was shadowed: %q", pathValue)
		}
		if !strings.HasSuffix(pathValue, ":/usr/local/sbin:/usr/local/bin") {
			t.Errorf("local directories were not appended: %q", pathValue)
		}
	})
}

func TestK8sAgentStateAndReadyReportsK8sFields(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
	)
	tmp := t.TempDir()
	stateFile := filepath.Join(tmp, "k8s-state")
	kubeconfigFile := filepath.Join(tmp, "k3s.yaml")
	runScript(t, "k8s-agent.sh", append(k8sAgentTestEnv(cs.srv.URL, "52:54:00:aa:bb:33"),
		"FF_K8S_STATE_FILE="+stateFile,
		"FF_NODE_NAME=cp-test-node",
		"FF_K3S_BIN=/fake/k3s",
		"FF_KUBECONFIG_FILE="+kubeconfigFile,
	)...)
	stateData, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read k8s state handoff: %v", err)
	}
	wantState := "K8S_NODE=cp-test-node\n" +
		"K8S_ROLE=control-plane\n" +
		"K8S_BIN=/fake/k3s\n" +
		"K8S_KUBECONFIG=" + kubeconfigFile + "\n"
	if string(stateData) != wantState {
		t.Errorf("state handoff = %q, want %q", stateData, wantState)
	}

	tests := []struct {
		name       string
		stateFile  string
		readyCmd   string
		wantFields bool
		wantReady  bool
	}{
		{name: "ready true", stateFile: stateFile, readyCmd: "exit 0", wantFields: true, wantReady: true},
		{name: "ready false", stateFile: stateFile, readyCmd: "exit 1", wantFields: true, wantReady: false},
		{name: "state absent", stateFile: filepath.Join(tmp, "absent-state"), readyCmd: "exit 0", wantFields: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newPostServer(t, http.StatusOK)
			runScript(t, "fastfarm-ready.sh",
				"FF_SERVER="+ps.srv.URL,
				"FF_IP=10.0.0.73",
				"FF_MAC=52:54:00:aa:bb:34",
				"FF_IMAGE=k8s",
				"FF_HEARTBEAT_SEC=0",
				"FF_RUNS=1",
				"FF_SSH_PUBKEY=",
				"FF_SSH_DIR="+filepath.Join(tmp, "ssh"),
				"FF_CONSOLE_TTY=",
				"FF_K8S_STATE_FILE="+tt.stateFile,
				"FF_K8S_READY_CMD="+tt.readyCmd,
			)
			if ps.count() != 1 {
				t.Fatalf("ready posts = %d, want 1", ps.count())
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(ps.posts[0].Body, &payload); err != nil {
				t.Fatalf("ready body is not JSON: %v\n%s", err, ps.posts[0].Body)
			}
			nodeJSON, hasNode := payload["k8s_node"]
			readyJSON, hasReady := payload["k8s_ready"]
			if !tt.wantFields {
				if hasNode || hasReady {
					t.Errorf("k8s fields must be omitted without state: %s", ps.posts[0].Body)
				}
				return
			}
			if !hasNode || !hasReady {
				t.Fatalf("k8s fields missing from ready body: %s", ps.posts[0].Body)
			}
			var node string
			if err := json.Unmarshal(nodeJSON, &node); err != nil || node != "cp-test-node" {
				t.Errorf("k8s_node = %q, err = %v", node, err)
			}
			var ready bool
			if err := json.Unmarshal(readyJSON, &ready); err != nil || ready != tt.wantReady {
				t.Errorf("k8s_ready = %v, err = %v, want %v", ready, err, tt.wantReady)
			}
		})
	}
}

func TestK8sAgentDryRunWithoutStateOverrideIsStateless(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"deadbeef","cp_endpoint":"https://10.0.0.60:6443"}`,
	)
	tmp := t.TempDir()
	agentData, err := os.ReadFile("k8s-agent.sh")
	if err != nil {
		t.Fatalf("read k8s-agent.sh: %v", err)
	}
	writeInitTestFile(t, tmp, "k8s-agent.sh", string(agentData))
	readyStatePath := filepath.Join(tmp, "ready-state-path")
	writeInitTestExecutable(t, filepath.Join(tmp, "fastfarm-ready"),
		"#!/bin/sh\nprintf \"%s\\n\" \"$FF_K8S_STATE_FILE\" > \""+readyStatePath+"\"\n")

	// An empty environment value is treated as unset. The fake heartbeat records
	// the path it inherits without reading or writing the host's default file.
	t.Setenv("FF_K8S_STATE_FILE", "")
	runScript(t, filepath.Join(tmp, "k8s-agent.sh"),
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:35",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.74",
		"FF_K8S_DRY_RUN=1",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K8S_STATE_FILE=",
	)
	pathData, err := os.ReadFile(readyStatePath)
	if err != nil {
		t.Fatalf("read heartbeat state path: %v", err)
	}
	gotPath := strings.TrimSpace(string(pathData))
	if gotPath == "" || gotPath == "/run/fastfarm/k8s-state" {
		t.Fatalf("dry-run heartbeat inherited shared state path %q", gotPath)
	}
	if _, err := os.Stat(gotPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote a state file despite no explicit override: %s (stat err = %v)", gotPath, err)
	}
}

func TestK8sAgentCreatesMissingTmpDirForKubeconfigAndAddons(t *testing.T) {
	// Regression test: if a rootfs image lacks /tmp (e.g. mksquashfs -e tmp
	// without a mountpoint), k8s-agent must still create a writable scratch
	// dir instead of letting curl --data-binary @<missing> send a 0-byte POST.
	etagVal := strings.Repeat("b", 64)
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
	)
	cs.scriptManifests(
		[]int{http.StatusOK},
		[]string{"manifest-from-missing-tmp\n"},
		[]string{`"` + etagVal + `"`},
	)
	tmp := t.TempDir()
	missingTmp := filepath.Join(tmp, "missing-tmp")
	manifestDir := filepath.Join(tmp, "manifests")
	kcFile := filepath.Join(tmp, "k3s.yaml")
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	fakeScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"server\" ]; then\n" +
		"    printf 'apiVersion: v1\\nclusters:\\n- cluster:\\n    server: https://127.0.0.1:6443\\n' > \"" + kcFile + "\"\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeK3s, []byte(fakeScript), 0o755); err != nil {
		t.Fatalf("write fake k3s: %v", err)
	}

	runScript(t, "k8s-agent.sh",
		"TMPDIR="+missingTmp,
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:36",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.75",
		"FF_K8S_DRY_RUN=0",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K3S_BIN="+fakeK3s,
		"FF_K8S_READY_CMD=exit 0",
		"FF_K3S_LOG_DIR="+tmp,
		"FF_KUBECONFIG_FILE="+kcFile,
		"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
		"FF_K3S_MANIFEST_DIR="+manifestDir,
		"FF_K8S_ADDON_SYNC_SEC=0",
		"FF_K8S_ADDON_RUNS=1",
	)

	uploads := cs.kubeconfigUploads()
	if len(uploads) != 1 {
		t.Fatalf("kubeconfig uploads = %d, want 1", len(uploads))
	}
	if !strings.Contains(string(uploads[0].Body), "server: https://10.0.0.75:6443") {
		t.Errorf("uploaded kubeconfig = %q, want rewritten non-empty YAML", uploads[0].Body)
	}
	manifestData, err := os.ReadFile(filepath.Join(manifestDir, "fastfarm-addons.yaml"))
	if err != nil {
		t.Fatalf("add-on manifest not applied with missing TMPDIR: %v", err)
	}
	if string(manifestData) != "manifest-from-missing-tmp\n" {
		t.Errorf("manifest = %q, want %q", manifestData, "manifest-from-missing-tmp\n")
	}
}

func TestK8sAgentWorkerEarlyExitShipsAgentTail(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"secret-token-123","cp_endpoint":"https://10.0.0.60:6443"}`,
	)
	cs.setLogStatus(http.StatusNoContent)
	tmp := t.TempDir()
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	writeInitTestExecutable(t, fakeK3s, "#!/bin/sh\necho worker-agent-boom >&2\nexit 1\n")

	runScriptExpectStatus(t, "k8s-agent.sh", 1,
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:90",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.90",
		"FF_K8S_DRY_RUN=0",
		"FF_K8S_JOIN_WAIT_SEC=5",
		"FF_K8S_HEALTH_URL=http://127.0.0.1:1/healthz",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_READY_CMD=exit 0",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K3S_BIN="+fakeK3s,
		"FF_K3S_LOG_DIR="+tmp,
		"FF_KUBECONFIG_FILE="+filepath.Join(tmp, "k3s.yaml"),
		"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
	)

	for _, post := range cs.nodeLogPosts() {
		if strings.Contains(post.Path, "source=k3s-agent") && strings.Contains(string(post.Body), "worker-agent-boom") {
			return
		}
	}
	t.Errorf("missing shipped k3s-agent tail: %+v", cs.nodeLogPosts())
}

func TestK8sAgentWorkerTimeoutShipsTailAndExitsZero(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"secret-token-123","cp_endpoint":"https://10.0.0.60:6443"}`,
	)
	cs.setLogStatus(http.StatusNoContent)
	slowHealth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(slowHealth.Close)
	tmp := t.TempDir()
	stopFile := filepath.Join(tmp, "stop-k3s")
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	writeInitTestExecutable(t, fakeK3s, "#!/bin/sh\necho worker-timeout-log >&2\nwhile [ ! -f \"$FF_TEST_STOP_FILE\" ]; do sleep 1; done\n")

	out, elapsed := runScriptExpectStatusTimeout(t, 8*time.Second, "k8s-agent.sh", 0,
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:91",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.91",
		"FF_K8S_DRY_RUN=0",
		"FF_K8S_JOIN_WAIT_SEC=1",
		"FF_K8S_HEALTH_URL="+slowHealth.URL,
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_READY_CMD=exit 0",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K3S_BIN="+fakeK3s,
		"FF_K3S_LOG_DIR="+tmp,
		"FF_KUBECONFIG_FILE="+filepath.Join(tmp, "k3s.yaml"),
		"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
		"FF_TEST_STOP_FILE="+stopFile,
	)
	if elapsed > 5*time.Second {
		t.Fatalf("worker join timeout took %s for a 1s limit (output: %s)", elapsed, out)
	}
	if err := os.WriteFile(stopFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, post := range cs.nodeLogPosts() {
		if strings.Contains(post.Path, "source=k3s-agent") && strings.Contains(string(post.Body), "worker-timeout-log") {
			return
		}
	}
	t.Errorf("missing timeout k3s-agent tail: %+v", cs.nodeLogPosts())
}

func TestK8sAgentWorkerJoinShipsMilestone(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"worker","token":"secret-token-123","cp_endpoint":"https://10.0.0.60:6443"}`,
	)
	cs.setLogStatus(http.StatusNoContent)
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(health.Close)
	tmp := t.TempDir()
	stopFile := filepath.Join(tmp, "stop-k3s")
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	writeInitTestExecutable(t, fakeK3s, "#!/bin/sh\necho worker-join-log >&2\nwhile [ ! -f \"$FF_TEST_STOP_FILE\" ]; do sleep 1; done\n")

	runScriptExpectStatus(t, "k8s-agent.sh", 0,
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:92",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.92",
		"FF_K8S_DRY_RUN=0",
		"FF_K8S_JOIN_WAIT_SEC=3",
		"FF_K8S_HEALTH_URL="+health.URL,
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_READY_CMD=exit 0",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_K3S_BIN="+fakeK3s,
		"FF_K3S_LOG_DIR="+tmp,
		"FF_KUBECONFIG_FILE="+filepath.Join(tmp, "k3s.yaml"),
		"FF_K8S_STATE_FILE="+filepath.Join(tmp, "k8s-state"),
		"FF_TEST_STOP_FILE="+stopFile,
	)
	if err := os.WriteFile(stopFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, post := range cs.nodeLogPosts() {
		if strings.Contains(post.Path, "source=k8s-agent") && strings.Contains(string(post.Body), "k3s agent joined") {
			return
		}
	}
	t.Errorf("missing joined milestone: %+v", cs.nodeLogPosts())
}

func TestK8sAgentReadyPIDGuardSkipsDuplicate(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"prod","role":"control-plane","token":"secret-token-123"}`,
	)
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "ready.pid")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out := runScript(t, "k8s-agent.sh",
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:93",
		"FF_IMAGE=k8s",
		"FF_IP=10.0.0.93",
		"FF_K8S_DRY_RUN=1",
		"FF_READY_PID_FILE="+pidFile,
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
	)
	if !strings.Contains(string(out), "heartbeat agent already running") {
		t.Fatalf("expected PID guard skip message, got:\n%s", out)
	}
	if got := cs.readyPostCount(); got != 0 {
		t.Fatalf("ready posts = %d, want 0 when heartbeat PID is already alive", got)
	}
}

func TestK8sAgentNoSingleQuotes(t *testing.T) {
	data, err := os.ReadFile("k8s-agent.sh")
	if err != nil {
		t.Fatalf("read k8s-agent.sh: %v", err)
	}
	if bytes.Contains(data, []byte("'")) {
		t.Error("discovery/k8s-agent.sh contains a single quote; Containerfile embedding requires zero")
	}
}

func TestReadyShReportsNvUnlockState(t *testing.T) {
	ps := newPostServer(t, http.StatusOK)
	tmp := t.TempDir()
	stateFile := filepath.Join(tmp, "nv-unlock-state")
	if err := os.WriteFile(stateFile, []byte("NV_UNLOCK_STATUS=unlocked\nNV_UNLOCK_DETAIL=1/1 GPUs unlocked (10de:2206)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runScript(t, "fastfarm-ready.sh",
		"FF_SERVER="+ps.srv.URL,
		"FF_IP=10.0.0.88",
		"FF_MAC=52:54:00:aa:bb:88",
		"FF_IMAGE=k8s-nvdriver-x86_64",
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_SSH_DIR="+filepath.Join(tmp, ".ssh"),
		"FF_NV_UNLOCK_STATE_FILE="+stateFile,
		"FF_CONSOLE_TTY=",
	)
	ps.mu.Lock()
	posts := append([]recordedPost(nil), ps.posts...)
	ps.mu.Unlock()
	if len(posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(posts))
	}
	var req core.ReadyRequest
	if err := json.Unmarshal(posts[0].Body, &req); err != nil {
		t.Fatalf("unmarshal ReadyRequest: %v (body=%s)", err, posts[0].Body)
	}
	if req.NvUnlockStatus != "unlocked" || req.NvUnlockDetail != "1/1 GPUs unlocked (10de:2206)" {
		t.Fatalf("got nv_unlock=(%q, %q), want unlocked + detail", req.NvUnlockStatus, req.NvUnlockDetail)
	}
}

func TestK8sAgentForwardsNodeLabelsFile(t *testing.T) {
	cs := newClusterTestServer(t,
		[]int{http.StatusOK},
		`{"id":"c1","name":"gpu","role":"worker","token":"tok-123","cp_endpoint":"https://10.0.0.1:6443"}`,
	)
	tmp := t.TempDir()
	argsOut := filepath.Join(tmp, "k3s-args.txt")
	fakeK3s := filepath.Join(tmp, "fake-k3s")
	if err := os.WriteFile(fakeK3s, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+argsOut+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	labelsFile := filepath.Join(tmp, "k3s-node-labels")
	if err := os.WriteFile(labelsFile, []byte("# comment\nfastfarm.dev/nv-unlocked=true\ninvalid label=bad!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runScript(t, "k8s-agent.sh",
		"FF_SERVER="+cs.srv.URL,
		"FF_MAC=52:54:00:aa:bb:89",
		"FF_IMAGE=k8s-nvdriver-x86_64",
		"FF_IP=10.0.0.89",
		"FF_K3S_BIN="+fakeK3s,
		"FF_K3S_LOG_DIR="+tmp,
		"FF_K3S_NODE_LABELS_FILE="+labelsFile,
		"FF_K8S_JOIN_WAIT_SEC=0",
		"FF_READY_PID_FILE="+filepath.Join(tmp, "ready.pid"),
		"FF_HEARTBEAT_SEC=0",
		"FF_RUNS=1",
		"FF_K8S_POLL_BASE_SEC=0",
		"FF_K8S_POLL_MAX_SEC=0",
		"FF_CONSOLE_TTY=",
	)
	// Give the backgrounded fake-k3s a brief beat to flush argsOut.
	var got string
	for i := 0; i < 40; i++ {
		if raw, err := os.ReadFile(argsOut); err == nil && len(raw) > 0 {
			got = string(raw)
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(got, "--node-label\nfastfarm.dev/nv-unlocked=true\n") {
		t.Fatalf("expected --node-label fastfarm.dev/nv-unlocked=true in k3s args, got:\n%s", got)
	}
	if strings.Contains(got, "invalid") {
		t.Fatalf("malformed label should have been ignored, got:\n%s", got)
	}
}
