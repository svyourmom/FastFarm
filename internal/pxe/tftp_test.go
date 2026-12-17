package pxe

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// newTestServer starts a TFTP server on an ephemeral loopback port serving
// root, with short ACK timeouts so failure paths stay fast. The caller must
// Close it.
func newTestServer(t *testing.T, root string) *Server {
	t.Helper()
	srv := NewServer(Config{
		Addr:    "127.0.0.1:0",
		Root:    root,
		Timeout: 500 * time.Millisecond,
		Retries: 2,
	})
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func testServerAddr(t *testing.T, srv *Server) *net.UDPAddr {
	t.Helper()
	uaddr, err := net.ResolveUDPAddr("udp", srv.Addr())
	if err != nil {
		t.Fatalf("resolve server addr %q: %v", srv.Addr(), err)
	}
	return uaddr
}

// tftpClientResult is the outcome of one RRQ exchange.
type tftpClientResult struct {
	data     []byte // reassembled payload (successful transfers)
	op       uint16 // first response opcode (3 = DATA, 5 = ERROR)
	errCode  uint16
	errMsg   string
	complete bool
}

// tftpRRQ sends an RRQ for filename/mode to serverAddr from an ephemeral
// loopback socket, ACKing every DATA block, and reassembles the payload.
func tftpRRQ(t *testing.T, serverAddr *net.UDPAddr, filename, mode string, deadline time.Duration) tftpClientResult {
	t.Helper()
	laddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp", laddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(deadline)); err != nil {
		t.Fatal(err)
	}

	req := append([]byte{0, byte(opRRQ)}, filename...)
	req = append(req, 0)
	req = append(req, mode...)
	req = append(req, 0)
	if _, err := conn.WriteTo(req, serverAddr); err != nil {
		t.Fatalf("send RRQ: %v", err)
	}

	var res tftpClientResult
	var reassembled []byte
	for {
		buf := make([]byte, 4+tftpBlockSize)
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if n < 2 {
			continue
		}
		res.op = binary.BigEndian.Uint16(buf[:2])
		switch res.op {
		case opDATA:
			if n < 4 {
				t.Fatalf("short DATA packet: %d bytes", n)
			}
			payload := buf[4:n]
			reassembled = append(reassembled, payload...)
			// ACK the block back to the server's TID.
			ack := []byte{0, byte(opACK), buf[2], buf[3]}
			if _, err := conn.WriteTo(ack, from); err != nil {
				t.Fatalf("send ACK: %v", err)
			}
			if len(payload) < tftpBlockSize {
				res.data = reassembled
				res.complete = true
				return res
			}
		case opERROR:
			if n >= 4 {
				res.errCode = binary.BigEndian.Uint16(buf[2:4])
				res.errMsg = string(bytes.TrimRight(buf[4:n], "\x00"))
			}
			return res
		default:
			t.Fatalf("unexpected opcode %d", res.op)
		}
	}
}

// waitFor polls cond until true or timeout. Server-side counters advance
// asynchronously after the client observes the final DATA block.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

func TestTFTPRoundTripMultiBlock(t *testing.T) {
	root := t.TempDir()
	// 5000 bytes = 9 full blocks + 1 partial block.
	want := make([]byte, 5000)
	if _, err := rand.Read(want); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "undionly.kpxe"), want, 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newTestServer(t, root)
	if srv.State() != core.StateListening {
		t.Fatalf("state = %q, want listening", srv.State())
	}
	if srv.Addr() == "" {
		t.Fatal("Addr() empty after Listen")
	}

	res := tftpRRQ(t, testServerAddr(t, srv), "undionly.kpxe", "octet", 5*time.Second)
	if !res.complete {
		t.Fatalf("transfer incomplete (op=%d err=%d %q)", res.op, res.errCode, res.errMsg)
	}
	if !bytes.Equal(res.data, want) {
		t.Fatalf("reassembled %d bytes, want %d bytes (mismatch)", len(res.data), len(want))
	}
	if !waitFor(t, 2*time.Second, func() bool { return srv.RequestsServed() == 1 }) {
		t.Fatalf("RequestsServed = %d, want 1 (errored=%d)", srv.RequestsServed(), srv.RequestsErrored())
	}
	if got := srv.RequestsErrored(); got != 0 {
		t.Fatalf("RequestsErrored = %d, want 0", got)
	}
}

func TestTFTPRoundTripEmptyFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "empty.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	res := tftpRRQ(t, testServerAddr(t, srv), "empty.bin", "octet", 5*time.Second)
	if !res.complete || len(res.data) != 0 {
		t.Fatalf("empty file round-trip failed: complete=%v len=%d", res.complete, len(res.data))
	}
	if !waitFor(t, 2*time.Second, func() bool { return srv.RequestsServed() == 1 }) {
		t.Fatalf("RequestsServed = %d, want 1", srv.RequestsServed())
	}
}

// dialTFTPClient opens an ephemeral loopback UDP socket for raw TFTP client
// exchanges (the ACK helpers cannot express wrong-ACK scenarios).
func dialTFTPClient(t *testing.T) *net.UDPConn {
	t.Helper()
	laddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp", laddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// sendRRQ writes an octet-mode RRQ for filename.
func sendRRQ(t *testing.T, conn *net.UDPConn, addr *net.UDPAddr, filename string) {
	t.Helper()
	req := append([]byte{0, byte(opRRQ)}, filename...)
	req = append(req, 0)
	req = append(req, "octet"...)
	req = append(req, 0)
	if _, err := conn.WriteTo(req, addr); err != nil {
		t.Fatalf("send RRQ: %v", err)
	}
}

// A client that keeps ACKing the wrong block must not be able to hold the
// transfer open forever: the server retransmits within the configured retry
// budget (newTestServer uses Retries: 2), then abandons the transfer and
// records the error.
func TestTFTPUnexpectedACKCapped(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	addr := testServerAddr(t, srv)
	conn := dialTFTPClient(t)
	sendRRQ(t, conn, addr, "blob.bin")

	// ACK the wrong block (always 0) every time: the server must give up
	// after the initial send plus Retries retransmissions.
	const wantData = 3 // initial DATA + 2 retries
	for i := 0; i < wantData; i++ {
		buf := make([]byte, 4+tftpBlockSize)
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("read DATA %d: %v", i, err)
		}
		if n < 4 || binary.BigEndian.Uint16(buf[:2]) != opDATA {
			t.Fatalf("packet %d: n=%d, want DATA", i, n)
		}
		ack := []byte{0, byte(opACK), 0, 0} // wrong block: always 0
		if _, err := conn.WriteTo(ack, from); err != nil {
			t.Fatalf("send ACK: %v", err)
		}
	}

	// Budget exhausted: the server must go silent (no further retransmits).
	// The 900ms window comfortably exceeds the server's 500ms ACK timeout,
	// so a buggy uncapped loop would still be caught.
	buf := make([]byte, 4+tftpBlockSize)
	if err := conn.SetReadDeadline(time.Now().Add(900 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, _, err := conn.ReadFrom(buf); err == nil {
		t.Fatalf("server sent %d more bytes after abandoning; want silence", n)
	}
	if !waitFor(t, 2*time.Second, func() bool { return srv.RequestsErrored() == 1 }) {
		t.Fatalf("RequestsErrored = %d, want 1", srv.RequestsErrored())
	}
	found := false
	for _, e := range srv.RecentErrors() {
		if strings.Contains(e.Message, "unexpected ACK") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no 'unexpected ACK' entry in recent errors: %+v", srv.RecentErrors())
	}
}

// A sporadic wrong ACK (a duplicate or stale packet) must not kill the
// transfer: the retry budget is per block, and a correct ACK resumes it.
func TestTFTPRecoversFromSporadicWrongACK(t *testing.T) {
	root := t.TempDir()
	want := make([]byte, 600) // 2 blocks: 512 + 88
	if _, err := rand.Read(want); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "two.bin"), want, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	addr := testServerAddr(t, srv)
	conn := dialTFTPClient(t)
	sendRRQ(t, conn, addr, "two.bin")

	// First DATA: answer with a wrong ACK once; every later block gets the
	// block number the server actually sent. Retransmitted blocks are
	// deduped by block number, as a real client would.
	var got []byte
	nextBlock := uint16(1)
	wrongOnce := false
	for {
		buf := make([]byte, 4+tftpBlockSize)
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if n < 4 || binary.BigEndian.Uint16(buf[:2]) != opDATA {
			t.Fatalf("short/non-DATA packet: n=%d", n)
		}
		block := binary.BigEndian.Uint16(buf[2:4])
		if block == nextBlock {
			got = append(got, buf[4:n]...)
			nextBlock++
		}
		ackBlock := block
		if !wrongOnce {
			ackBlock = 0 // wrong on purpose, once
			wrongOnce = true
		}
		ack := []byte{0, byte(opACK), byte(ackBlock >> 8), byte(ackBlock)}
		if _, err := conn.WriteTo(ack, from); err != nil {
			t.Fatalf("send ACK: %v", err)
		}
		if len(buf[4:n]) < tftpBlockSize {
			break // final (partial) block ACKed
		}
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("reassembled %d bytes, want %d (mismatch)", len(got), len(want))
	}
	if !waitFor(t, 2*time.Second, func() bool { return srv.RequestsServed() == 1 }) {
		t.Fatalf("RequestsServed = %d, want 1 (errored=%d)", srv.RequestsServed(), srv.RequestsErrored())
	}
	if errs := srv.RequestsErrored(); errs != 0 {
		t.Fatalf("RequestsErrored = %d, want 0", errs)
	}
}

func TestTFTPFileNotFound(t *testing.T) {
	srv := newTestServer(t, t.TempDir())
	res := tftpRRQ(t, testServerAddr(t, srv), "nope.bin", "octet", 5*time.Second)
	if res.op != opERROR {
		t.Fatalf("expected ERROR packet, got op=%d", res.op)
	}
	if res.errCode != errNotFound {
		t.Fatalf("error code = %d, want %d (file not found)", res.errCode, errNotFound)
	}
	if srv.RequestsErrored() != 1 {
		t.Fatalf("RequestsErrored = %d, want 1", srv.RequestsErrored())
	}
	// The server records the error before emitting the ERROR packet, so
	// this already holds by the time the client observes the failure;
	// waitFor keeps the assert robust regardless (same convention as the
	// RequestsServed checks above).
	if !waitFor(t, 2*time.Second, func() bool { return len(srv.RecentErrors()) > 0 }) {
		t.Fatal("recent errors empty after file-not-found")
	}
}

func TestTFTPWriteRejected(t *testing.T) {
	srv := newTestServer(t, t.TempDir())
	laddr, _ := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	conn, err := net.ListenUDP("udp", laddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := append([]byte{0, byte(opWRQ)}, "whatever.bin"...)
	req = append(req, 0, 'n', 'e', 't', 'a', 's', 'c', 'i', 'i', 0)
	if _, err := conn.WriteTo(req, testServerAddr(t, srv)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := conn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read ERROR response: %v", err)
	}
	if n < 4 || binary.BigEndian.Uint16(buf[:2]) != opERROR {
		t.Fatalf("expected ERROR packet, got %v", buf[:n])
	}
	if code := binary.BigEndian.Uint16(buf[2:4]); code != errIllegal {
		t.Fatalf("error code = %d, want %d (illegal operation)", code, errIllegal)
	}
}

func TestTFTPTraversalRejected(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(filepath.Dir(root), "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)

	for _, name := range []string{"../secret.txt", "sub/../../secret.txt", "/etc/passwd"} {
		res := tftpRRQ(t, testServerAddr(t, srv), name, "octet", 5*time.Second)
		if res.op != opERROR {
			t.Fatalf("%q: expected ERROR packet, got op=%d", name, res.op)
		}
		if name == "/etc/passwd" {
			// Absolute paths are re-rooted under the server root; /etc/passwd
			// does not exist there → not found (and never escapes the root).
			if res.errCode != errNotFound {
				t.Fatalf("%q: error code = %d, want %d", name, res.errCode, errNotFound)
			}
			continue
		}
		if res.errCode != errAccess {
			t.Fatalf("%q: error code = %d, want %d (access violation)", name, res.errCode, errAccess)
		}
	}
	if data, _ := os.ReadFile(secret); string(data) != "secret" {
		t.Fatal("sanity: secret file mutated")
	}
}

func TestTFTPUnsupportedMode(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	res := tftpRRQ(t, testServerAddr(t, srv), "f.bin", "netascii", 5*time.Second)
	if res.op != opERROR || res.errCode != errIllegal {
		t.Fatalf("expected ERROR/%d for netascii mode, got op=%d code=%d", errIllegal, res.op, res.errCode)
	}
}

func TestTFTPResolve(t *testing.T) {
	srv := NewServer(Config{Root: "/data/tftp"})
	tests := []struct {
		name    string
		want    string
		wantErr bool
	}{
		{name: "undionly.kpxe", want: filepath.Join("/data/tftp", "undionly.kpxe")},
		{name: "/ipxe.efi", want: filepath.Join("/data/tftp", "ipxe.efi")},
		{name: "sub/file.bin", want: filepath.Join("/data/tftp", "sub", "file.bin")},
		{name: "../escape", wantErr: true},
		{name: "", wantErr: true},
		{name: ".", wantErr: true},
	}
	for _, tc := range tests {
		got, err := srv.resolve(tc.name)
		if tc.wantErr {
			if err == nil {
				t.Errorf("resolve(%q) = %q, want error", tc.name, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("resolve(%q) = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestTFTPBindConflict(t *testing.T) {
	// Occupy an ephemeral UDP port with another socket, then try to bind it.
	occupier, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer occupier.Close()
	addr := occupier.LocalAddr().(*net.UDPAddr)

	srv := NewServer(Config{Addr: addr.String(), Root: t.TempDir()})
	err = srv.Listen()
	if err == nil {
		t.Fatal("expected bind failure on occupied port")
	}
	if srv.State() != core.StateConflict {
		t.Fatalf("state = %q, want conflict", srv.State())
	}
	if srv.LastError() == "" {
		t.Fatal("LastError empty after conflict")
	}
	// The error message must name the conflict clearly for the health payload.
	if !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("conflict error not diagnostic: %v", err)
	}
}

func TestTFTPCloseGraceful(t *testing.T) {
	srv := NewServer(Config{Addr: "127.0.0.1:0", Root: t.TempDir(), Timeout: 200 * time.Millisecond, Retries: 1})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()

	// Give the serve loop a moment to be blocked in ReadFrom.
	time.Sleep(50 * time.Millisecond)
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-serveErr; err != ErrServerClosed {
		t.Fatalf("Serve returned %v, want ErrServerClosed", err)
	}
	if srv.State() != core.StateStopped {
		t.Fatalf("state = %q after Close, want stopped", srv.State())
	}
	if srv.Addr() != "" {
		t.Fatalf("Addr = %q after Close, want empty", srv.Addr())
	}
	// Close is idempotent.
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Listen after Close must fail cleanly.
	if err := srv.Listen(); err == nil {
		t.Fatal("Listen after Close should fail")
	}
}

func TestTFTPCountersConcurrent(t *testing.T) {
	root := t.TempDir()
	payload := bytes.Repeat([]byte("A"), 1500) // 3 blocks
	if err := os.WriteFile(filepath.Join(root, "f.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	saddr := testServerAddr(t, srv)

	const workers = 8
	done := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			res := tftpRRQTolerant(saddr, "f.bin", "octet", 5*time.Second)
			if res == nil || !res.complete {
				t.Errorf("concurrent transfer failed")
			}
		}()
	}
	for i := 0; i < workers; i++ {
		<-done
	}
	if !waitFor(t, 2*time.Second, func() bool { return srv.RequestsServed() == workers }) {
		t.Fatalf("RequestsServed = %d, want %d (errored=%d, recent=%+v)",
			srv.RequestsServed(), workers, srv.RequestsErrored(), srv.RecentErrors())
	}
}

// tftpRRQTolerant is tftpRRQ without *testing.T usage (for goroutines that
// must not call t.Fatalf); returns nil on any failure.
func tftpRRQTolerant(serverAddr *net.UDPAddr, filename, mode string, deadline time.Duration) *tftpClientResult {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(deadline))

	req := append([]byte{0, byte(opRRQ)}, filename...)
	req = append(req, 0)
	req = append(req, mode...)
	req = append(req, 0)
	if _, err := conn.WriteTo(req, serverAddr); err != nil {
		return nil
	}

	var res tftpClientResult
	var reassembled []byte
	for {
		buf := make([]byte, 4+tftpBlockSize)
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return nil
		}
		if n < 4 {
			continue
		}
		switch binary.BigEndian.Uint16(buf[:2]) {
		case opDATA:
			payload := buf[4:n]
			reassembled = append(reassembled, payload...)
			ack := []byte{0, byte(opACK), buf[2], buf[3]}
			if _, err := conn.WriteTo(ack, from); err != nil {
				return nil
			}
			if len(payload) < tftpBlockSize {
				res.data = reassembled
				res.complete = true
				return &res
			}
		case opERROR:
			return &res
		}
	}
}

func buildRRQWithOptions(filename, mode string, kv ...string) []byte {
	pkt := append([]byte{0, byte(opRRQ)}, filename...)
	pkt = append(pkt, 0)
	pkt = append(pkt, mode...)
	pkt = append(pkt, 0)
	for _, s := range kv {
		pkt = append(pkt, s...)
		pkt = append(pkt, 0)
	}
	return pkt
}

func parseOACK(payload []byte) map[string]string {
	parts := strings.Split(string(payload), "\x00")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	out := make(map[string]string)
	for i := 0; i+1 < len(parts); i += 2 {
		out[strings.ToLower(parts[i])] = parts[i+1]
	}
	return out
}

func TestTFTPOACKBlksizeAndTsize(t *testing.T) {
	root := t.TempDir()
	// 3000 bytes: 3 blocks at blksize=1468 (1468 + 1468 + 64).
	want := bytes.Repeat([]byte("UEFI-PXE-TEST!"), 215)[:3000]
	if err := os.WriteFile(filepath.Join(root, "ipxe.efi"), want, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	saddr := testServerAddr(t, srv)

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := buildRRQWithOptions("ipxe.efi", "octet", "blksize", "1468", "tsize", "0")
	if _, err := conn.WriteTo(req, saddr); err != nil {
		t.Fatalf("send RRQ: %v", err)
	}

	buf := make([]byte, 4+1468)
	n, from, err := conn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read OACK: %v", err)
	}
	if op := binary.BigEndian.Uint16(buf[:2]); op != opOACK {
		t.Fatalf("first response opcode = %d, want OACK (%d)", op, opOACK)
	}
	oackOpts := parseOACK(buf[2:n])
	if oackOpts["blksize"] != "1468" || oackOpts["tsize"] != "3000" {
		t.Fatalf("OACK options = %v, want blksize=1468 tsize=3000", oackOpts)
	}

	// Acknowledge OACK with ACK(0).
	if _, err := conn.WriteTo([]byte{0, byte(opACK), 0, 0}, from); err != nil {
		t.Fatalf("send ACK(0): %v", err)
	}

	var got []byte
	blocks := 0
	for {
		n, tid, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("read DATA: %v", err)
		}
		if op := binary.BigEndian.Uint16(buf[:2]); op != opDATA {
			t.Fatalf("opcode = %d, want DATA (%d)", op, opDATA)
		}
		blocks++
		chunk := buf[4:n]
		got = append(got, chunk...)
		if _, err := conn.WriteTo([]byte{0, byte(opACK), buf[2], buf[3]}, tid); err != nil {
			t.Fatalf("send ACK: %v", err)
		}
		if len(chunk) < 1468 {
			break
		}
	}
	if blocks != 3 {
		t.Errorf("received %d blocks, want 3 at blksize=1468", blocks)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("reassembled payload mismatch (got %d bytes, want %d)", len(got), len(want))
	}
	if !waitFor(t, 2*time.Second, func() bool { return srv.RequestsServed() == 1 }) {
		t.Fatalf("RequestsServed = %d, want 1", srv.RequestsServed())
	}
}

func TestTFTPOACKUEFIProbeAbort(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ipxe.efi"), []byte("efi-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, root)
	saddr := testServerAddr(t, srv)

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := buildRRQWithOptions("ipxe.efi", "octet", "tsize", "0")
	if _, err := conn.WriteTo(req, saddr); err != nil {
		t.Fatalf("send RRQ: %v", err)
	}
	buf := make([]byte, 512)
	n, from, err := conn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read OACK: %v", err)
	}
	if op := binary.BigEndian.Uint16(buf[:2]); op != opOACK {
		t.Fatalf("opcode = %d, want OACK (%d)", op, opOACK)
	}
	if oack := parseOACK(buf[2:n]); oack["tsize"] != "9" {
		t.Fatalf("OACK tsize = %q, want 9", oack["tsize"])
	}

	// Classic UEFI PXE probe termination: reply ERROR(0) right after OACK.
	errPkt := append([]byte{0, byte(opERROR), 0, 0}, "TFTP Aborted\x00"...)
	if _, err := conn.WriteTo(errPkt, from); err != nil {
		t.Fatalf("send ERROR: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if srv.RequestsErrored() != 0 {
		t.Errorf("RequestsErrored = %d, want 0 for clean UEFI tsize probe abort", srv.RequestsErrored())
	}
}

type recordingBus struct {
	mu     sync.Mutex
	events []core.Event
}

func (b *recordingBus) Publish(ev core.Event) {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
}

func (b *recordingBus) Subscribe() core.Subscriber { return nil }

func (b *recordingBus) count(t core.EventType) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, ev := range b.events {
		if ev.Type == t {
			n++
		}
	}
	return n
}

func TestTFTPPublishesEvents(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.bin"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	bus := &recordingBus{}
	srv := NewServer(Config{
		Addr:     "127.0.0.1:0",
		Root:     root,
		Timeout:  200 * time.Millisecond,
		Retries:  2,
		EventBus: bus,
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })

	saddr := testServerAddr(t, srv)
	if res := tftpRRQ(t, saddr, "ok.bin", "octet", 2*time.Second); !res.complete {
		t.Fatal("expected ok.bin transfer to complete")
	}
	_ = tftpRRQ(t, saddr, "missing.bin", "octet", 2*time.Second)

	if !waitFor(t, 2*time.Second, func() bool {
		return bus.count(core.EventTFTP) >= 1 && bus.count(core.EventError) >= 1
	}) {
		t.Fatalf("events = tftp:%d error:%d, want >=1 each", bus.count(core.EventTFTP), bus.count(core.EventError))
	}
}
