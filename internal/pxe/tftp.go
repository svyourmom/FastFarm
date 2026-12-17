package pxe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// tftp.go implements an embedded read-only TFTP server (RFC 1350 + RFC 2347/
// 2348/2349 option negotiation for blksize, tsize, and timeout) serving the
// iPXE bootloaders (undionly.kpxe, ipxe.efi, autoexec.ipxe) over UDP/69
// (docs/DESIGN_SPEC.md §2). Scope: RRQ in octet mode only, OACK negotiation
// for UEFI/iPXE clients, per-transfer ACK/retry handling, ERROR packets for
// not-found/access/illegal-operation cases, atomic request counters, bounded
// recent-error ring, port-conflict diagnostics, stdlib log output, optional
// EventBus publishing, and graceful Close.

const (
	// DefaultTFTPAddr is the default listen address. Binding UDP/69 needs
	// privileges at runtime (NET_BIND_SERVICE in docker-compose); tests use
	// port 0 and read the actual port via Addr().
	DefaultTFTPAddr = ":69"

	tftpBlockSize    = 512
	minTFTPBlockSize = 8
	maxTFTPBlockSize = 65464

	// TFTP opcodes (RFC 1350 + RFC 2347 OACK).
	opRRQ       = 1
	opWRQ       = 2
	opDATA      = 3
	opACK       = 4
	opERROR     = 5
	opOACK      = 6
	errNotFound = 1
	errAccess   = 2
	errIllegal  = 4

	// maxRecentErrors bounds the server's recent-error ring.
	maxRecentErrors = 20
)

// ErrServerClosed is returned by Serve when the server was closed gracefully.
var ErrServerClosed = errors.New("pxe: tftp server closed")

// Config configures a TFTP Server. Zero values fall back to defaults.
type Config struct {
	// Addr is the listen address (e.g. "0.0.0.0:69", ":69", "127.0.0.1:0").
	// Empty means DefaultTFTPAddr.
	Addr string
	// Root is the filesystem root served read-only. Requests are resolved
	// relative to it; traversal ("..", absolute escapes) is rejected.
	Root string
	// Timeout is the per-ACK wait before a DATA block is retransmitted.
	// Default 3s.
	Timeout time.Duration
	// Retries is the number of DATA retransmissions before a transfer is
	// abandoned. Default 4.
	Retries int
	// EventBus optionally receives core.EventTFTP / core.EventError entries
	// for the Live PXE Activity Feed (SSE). Nil disables event publishing.
	EventBus core.EventBus
}

// Server is an embedded read-only TFTP server. It is safe for concurrent
// use; each RRQ spawns a transfer goroutine on its own ephemeral TID socket
// (classic TFTP behavior).
type Server struct {
	addr    string
	root    string
	timeout time.Duration
	retries int
	bus     core.EventBus

	conn net.PacketConn

	mu        sync.Mutex
	state     core.ServiceState
	boundAddr string
	lastErr   string
	errs      []core.RecentError // bounded ring, oldest first
	closed    bool
	cancel    context.CancelFunc
	sessions  map[*net.UDPConn]struct{}
	wg        sync.WaitGroup

	served  atomic.Int64
	errored atomic.Int64
	evtSeq  atomic.Uint64
}

// NewServer returns a configured (not yet listening) TFTP server.
func NewServer(cfg Config) *Server {
	addr := cfg.Addr
	if addr == "" {
		addr = DefaultTFTPAddr
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	retries := cfg.Retries
	if retries <= 0 {
		retries = 4
	}
	return &Server{
		addr:     addr,
		root:     cfg.Root,
		timeout:  timeout,
		retries:  retries,
		bus:      cfg.EventBus,
		sessions: make(map[*net.UDPConn]struct{}),
	}
}

// Listen binds the UDP socket and moves the server into listening state (or
// records a conflict/stopped state on failure). It does not serve; call
// Serve (usually in a goroutine) to process requests. On bind failure the
// returned error explains the conflict and State()/LastError() expose it for
// the health payload (core.ServiceStatus conflict case).
func (s *Server) Listen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return errors.New("pxe: tftp already listening")
	}
	if s.closed {
		return errors.New("pxe: tftp server closed")
	}
	uaddr, err := net.ResolveUDPAddr("udp", s.addr)
	if err != nil {
		s.setBindFailureLocked(err)
		return fmt.Errorf("pxe: tftp: resolve %s: %w", s.addr, err)
	}
	conn, err := net.ListenUDP("udp", uaddr)
	if err != nil {
		s.setBindFailureLocked(err)
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("pxe: tftp: cannot bind %s: address already in use (port conflict — another service holds UDP %s)", s.addr, portOf(uaddr))
		}
		return fmt.Errorf("pxe: tftp: bind %s: %w", s.addr, err)
	}
	s.conn = conn
	s.boundAddr = conn.LocalAddr().String()
	s.state = core.StateListening
	s.lastErr = ""
	return nil
}

// setBindFailureLocked records a bind failure for diagnostics.
func (s *Server) setBindFailureLocked(err error) {
	if errors.Is(err, syscall.EADDRINUSE) {
		s.state = core.StateConflict
	} else {
		s.state = core.StateStopped
	}
	s.lastErr = err.Error()
	s.appendErrorLocked(time.Now(), "tftp bind failed: "+err.Error())
}

// Serve runs the receive loop until the server is closed or the socket fails.
// It returns ErrServerClosed on graceful Close. Listen must be called first.
func (s *Server) Serve() error {
	s.mu.Lock()
	conn := s.conn
	if conn == nil {
		s.mu.Unlock()
		return errors.New("pxe: tftp: not listening (call Listen first)")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.mu.Unlock()
	defer cancel()

	buf := make([]byte, 1500)
	for {
		n, raddr, err := conn.ReadFrom(buf)
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || ctx.Err() != nil {
				return ErrServerClosed
			}
			return fmt.Errorf("pxe: tftp: read: %w", err)
		}
		packet := make([]byte, n)
		copy(packet, buf[:n])
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handlePacket(ctx, packet, raddr.(*net.UDPAddr))
		}()
	}
}

// Start is a convenience for callers that do not need the Serve error:
// Listen + Serve in a goroutine.
func (s *Server) Start() error {
	if err := s.Listen(); err != nil {
		return err
	}
	go func() { _ = s.Serve() }()
	return nil
}

// Addr returns the actual bound address ("" when not listening). With port 0
// in Addr this reports the ephemeral port actually chosen.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// State reports the listener state for the health payload: listening,
// conflict (port held by another service), or stopped.
func (s *Server) State() core.ServiceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// LastError returns the most recent bind/listen error detail ("" when clean).
func (s *Server) LastError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// RequestsServed returns the number of RRQ transfers completed successfully.
func (s *Server) RequestsServed() int64 { return s.served.Load() }

// RequestsErrored returns the number of failed requests (file not found,
// access violation, illegal operation, abandoned transfers).
func (s *Server) RequestsErrored() int64 { return s.errored.Load() }

// RecentErrors returns a snapshot of recent errors, newest first (bounded).
func (s *Server) RecentErrors() []core.RecentError {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.RecentError, 0, len(s.errs))
	for i := len(s.errs) - 1; i >= 0; i-- {
		out = append(out, s.errs[i])
	}
	return out
}

// Close gracefully shuts the server down: stops accepting, aborts in-flight
// transfers, waits for handlers, and is idempotent.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conn := s.conn
	cancel := s.cancel
	sessions := make([]*net.UDPConn, 0, len(s.sessions))
	for c := range s.sessions {
		sessions = append(sessions, c)
	}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, c := range sessions {
		_ = c.Close() // unblocks transfers waiting for ACKs
	}
	var err error
	if conn != nil {
		err = conn.Close()
	}
	s.wg.Wait()

	s.mu.Lock()
	s.state = core.StateStopped
	s.conn = nil
	s.boundAddr = ""
	s.cancel = nil
	s.sessions = make(map[*net.UDPConn]struct{})
	s.mu.Unlock()
	return err
}

// handlePacket parses one datagram from the well-known port and dispatches.
func (s *Server) handlePacket(ctx context.Context, data []byte, raddr *net.UDPAddr) {
	if len(data) < 2 {
		return
	}
	switch binary.BigEndian.Uint16(data[:2]) {
	case opRRQ:
		filename, mode, opts, ok := parseRequest(data[2:])
		if !ok {
			s.errored.Add(1)
			s.recordError("malformed read request from " + raddr.String())
			s.sendError(raddr, errIllegal, "illegal TFTP operation")
			return
		}
		if !strings.EqualFold(mode, "octet") {
			s.errored.Add(1)
			s.recordError("unsupported mode " + mode + " from " + raddr.String())
			s.sendError(raddr, errIllegal, "illegal TFTP operation: only octet mode supported")
			return
		}
		s.handleRRQ(ctx, raddr, filename, opts)
	case opWRQ:
		s.errored.Add(1)
		s.recordError("write request rejected (read-only server) from " + raddr.String())
		s.sendError(raddr, errIllegal, "illegal TFTP operation: server is read-only")
	default:
		// Stray DATA/ACK/ERROR on the well-known port: ignore.
	}
}

// parseRequest splits a null-terminated "filename\0mode\0[opt\0val\0...]" RRQ
// payload (RFC 1350 + RFC 2347 option extensions). Option keys are normalized
// to lowercase.
func parseRequest(payload []byte) (filename, mode string, opts map[string]string, ok bool) {
	parts := strings.Split(string(payload), "\x00")
	if len(parts) < 3 {
		return "", "", nil, false
	}
	filename, mode = parts[0], parts[1]
	if filename == "" {
		return "", "", nil, false
	}
	// Trailing empty element after the final NUL terminator is normal.
	rest := parts[2:]
	if len(rest) > 0 && rest[len(rest)-1] == "" {
		rest = rest[:len(rest)-1]
	}
	for i := 0; i+1 < len(rest); i += 2 {
		k := strings.ToLower(strings.TrimSpace(rest[i]))
		v := strings.TrimSpace(rest[i+1])
		if k == "" {
			continue
		}
		if opts == nil {
			opts = make(map[string]string)
		}
		opts[k] = v
	}
	return filename, mode, opts, true
}

// handleRRQ validates the request and, on success, starts a transfer on a
// fresh ephemeral TID socket.
func (s *Server) handleRRQ(ctx context.Context, raddr *net.UDPAddr, filename string, opts map[string]string) {
	p, err := s.resolve(filename)
	if err != nil {
		s.errored.Add(1)
		s.recordError("access violation for " + filename + " from " + raddr.String())
		s.sendError(raddr, errAccess, "access violation")
		return
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.errored.Add(1)
			s.recordError("file not found: " + filename + " (from " + raddr.String() + ")")
			s.sendError(raddr, errNotFound, "file not found")
		} else {
			s.errored.Add(1)
			s.recordError("open failed for " + filename + ": " + err.Error())
			s.sendError(raddr, errNotFound, "file not found")
		}
		return
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		s.errored.Add(1)
		s.recordError("stat failed for " + filename + ": " + err.Error())
		s.sendError(raddr, errNotFound, "file not found")
		return
	}

	tid, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		f.Close()
		s.errored.Add(1)
		s.recordError("tid allocate failed: " + err.Error())
		s.sendError(raddr, errNotFound, "file not found")
		return
	}
	s.mu.Lock()
	s.sessions[tid] = struct{}{}
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer f.Close()
		s.transfer(ctx, tid, raddr, f, info.Size(), filename, opts)
	}()
}

// resolve maps a TFTP filename to a path under the server root, rejecting
// traversal and absolute-path escapes.
func (s *Server) resolve(name string) (string, error) {
	name = strings.TrimPrefix(name, "/")
	if name == "" || name == "." {
		return "", errors.New("empty filename")
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", errors.New("path traversal")
		}
	}
	root := filepath.Clean(s.root)
	p := filepath.Join(root, filepath.FromSlash(path.Clean("/"+name)))
	if p != root && !strings.HasPrefix(p, root+string(os.PathSeparator)) {
		return "", errors.New("path escapes root")
	}
	return p, nil
}

// negotiateOptions parses RFC 2348/2349 RRQ options (blksize, tsize, timeout)
// and returns the effective transfer parameters plus an ordered OACK packet
// (nil when no supported options were requested).
func (s *Server) negotiateOptions(opts map[string]string, fileSize int64) (blksize int, timeout time.Duration, oack []byte) {
	blksize = tftpBlockSize
	timeout = s.timeout
	if len(opts) == 0 {
		return blksize, timeout, nil
	}

	var pairs []string
	if v, ok := opts["blksize"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= minTFTPBlockSize && n <= maxTFTPBlockSize {
			blksize = n
			pairs = append(pairs, "blksize", strconv.Itoa(blksize))
		}
	}
	if _, ok := opts["tsize"]; ok {
		pairs = append(pairs, "tsize", strconv.FormatInt(fileSize, 10))
	}
	if v, ok := opts["timeout"]; ok {
		if sec, err := strconv.Atoi(v); err == nil && sec >= 1 && sec <= 255 {
			timeout = time.Duration(sec) * time.Second
			pairs = append(pairs, "timeout", strconv.Itoa(sec))
		}
	}
	if len(pairs) == 0 {
		return blksize, timeout, nil
	}

	pkt := make([]byte, 0, 64)
	pkt = append(pkt, 0, byte(opOACK))
	for _, item := range pairs {
		pkt = append(pkt, item...)
		pkt = append(pkt, 0)
	}
	return blksize, timeout, pkt
}

// transfer optionally negotiates RFC 2347 OACK options, then sends the file
// as DATA blocks of size blksize, waiting for each ACK (retransmitting up to
// Retries times per block on timeouts and unexpected ACKs). An empty file is
// a single zero-length DATA block.
func (s *Server) transfer(ctx context.Context, tid *net.UDPConn, client *net.UDPAddr, f *os.File, fileSize int64, filename string, opts map[string]string) {
	defer func() {
		_ = tid.Close()
		s.mu.Lock()
		delete(s.sessions, tid)
		s.mu.Unlock()
	}()

	blksize, timeout, oack := s.negotiateOptions(opts, fileSize)
	log.Printf("tftp: RRQ %q from %s (size=%d blksize=%d oack=%v)", filename, client, fileSize, blksize, len(oack) > 0)
	s.publish(core.EventTFTP, fmt.Sprintf("TFTP RRQ %s from %s (%d bytes)", filename, client.IP, fileSize))

	// RFC 2347 option negotiation: send OACK and await ACK(0) before DATA(1).
	// UEFI PXE ROMs commonly send a tsize=0 probe RRQ and immediately answer
	// OACK with ERROR(0) to close the probe before starting the real download;
	// treat that as a normal probe completion rather than a transfer error.
	if len(oack) > 0 {
		for attempt := 0; ; attempt++ {
			if _, werr := tid.WriteToUDP(oack, client); werr != nil {
				return
			}
			ackBlock, ok, clientErr := s.waitACK(ctx, tid, client, timeout)
			if clientErr {
				log.Printf("tftp: client %s closed after OACK for %q (size=%d)", client, filename, fileSize)
				return
			}
			if ok && ackBlock == 0 {
				break
			}
			if ctx.Err() != nil {
				return
			}
			if attempt >= s.retries {
				s.errored.Add(1)
				s.recordError("OACK abandoned (no ACK 0) for " + filename + " from " + client.String())
				return
			}
		}
	}

	block := uint16(1)
	buf := make([]byte, blksize)
	var totalBytes int64
	for {
		n, rerr := io.ReadFull(f, buf)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			s.errored.Add(1)
			s.recordError("read failed for " + filename + ": " + rerr.Error())
			return
		}
		data := buf[:n]
		pkt := make([]byte, 0, 4+len(data))
		pkt = append(pkt, 0, byte(opDATA), byte(block>>8), byte(block))
		pkt = append(pkt, data...)

		for attempt := 0; ; attempt++ {
			if _, werr := tid.WriteToUDP(pkt, client); werr != nil {
				return // client gone
			}
			ackBlock, ok, clientErr := s.waitACK(ctx, tid, client, timeout)
			if clientErr {
				log.Printf("tftp: transfer aborted by client %s for %q at block %d", client, filename, block)
				return
			}
			if ok {
				if ackBlock == block {
					break
				}
				// Unexpected block number: retransmit and keep waiting —
				// but within the same retry budget as timeouts, so a client
				// stuck ACKing the wrong block (or spoofing ACKs) cannot
				// hold the transfer, its session, and its goroutine open
				// forever.
				if attempt >= s.retries {
					s.errored.Add(1)
					s.recordError("transfer abandoned (unexpected ACK " + strconv.Itoa(int(ackBlock)) +
						", want " + strconv.Itoa(int(block)) + ") for " + filename + " from " + client.String())
					return
				}
				continue
			}
			if ctx.Err() != nil {
				return // server closed mid-transfer
			}
			if attempt >= s.retries {
				s.errored.Add(1)
				s.recordError("transfer abandoned (no ACK) for " + filename + " from " + client.String())
				return
			}
			// timeout: loop retransmits the same block
		}
		totalBytes += int64(n)
		if n < blksize {
			s.served.Add(1) // final ACK received; transfer complete
			log.Printf("tftp: sent %q (%d bytes) to %s", filename, totalBytes, client)
			return
		}
		block++
	}
}

// waitACK waits for an ACK from client until timeout expires. It reports
// (blockNumber, true, false) on a valid ACK, (0, false, true) on a client
// ERROR packet, and (0, false, false) on timeout or context cancellation.
func (s *Server) waitACK(ctx context.Context, tid *net.UDPConn, client *net.UDPAddr, timeout time.Duration) (uint16, bool, bool) {
	buf := make([]byte, 512)
	for {
		_ = tid.SetReadDeadline(time.Now().Add(timeout))
		n, from, err := tid.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return 0, false, false
			}
			// Deadline exceeded (or socket closed): retry the packet.
			return 0, false, false
		}
		if n < 4 {
			continue
		}
		if !from.(*net.UDPAddr).IP.Equal(client.IP) {
			continue // ignore spoofed/other sources
		}
		switch binary.BigEndian.Uint16(buf[:2]) {
		case opACK:
			return binary.BigEndian.Uint16(buf[2:4]), true, false
		case opERROR:
			return 0, false, true // client aborted
		}
	}
}

// publish emits an event to the optional EventBus.
func (s *Server) publish(evType core.EventType, msg string) {
	if s.bus == nil {
		return
	}
	seq := s.evtSeq.Add(1)
	s.bus.Publish(core.Event{
		ID:      fmt.Sprintf("tftp-%d-%d", time.Now().UnixNano(), seq),
		Type:    evType,
		Time:    time.Now(),
		Message: msg,
	})
}

// sendError emits an RFC 1350 ERROR packet from the well-known port.
func (s *Server) sendError(raddr *net.UDPAddr, code uint16, msg string) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return
	}
	payload := make([]byte, 0, 8+len(msg))
	payload = append(payload, 0, byte(opERROR), byte(code>>8), byte(code))
	payload = append(payload, msg...)
	payload = append(payload, 0)
	_, _ = conn.WriteTo(payload, raddr)
}

// recordError appends to the bounded recent-error ring (newest last), logs
// to stdlib log (captured by /logs), and emits an EventError when EventBus
// is wired.
//
// Ordering invariant: callers that also emit an ERROR packet to the client
// MUST call recordError BEFORE sendError, so a client (or health poller)
// that observes the ERROR packet always observes the recorded error too.
func (s *Server) recordError(msg string) {
	s.recordErrorAt(time.Now(), msg)
	log.Printf("tftp: %s", msg)
	s.publish(core.EventError, "TFTP: "+msg)
}

func (s *Server) recordErrorAt(t time.Time, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendErrorLocked(t, msg)
}

func (s *Server) appendErrorLocked(t time.Time, msg string) {
	s.errs = append(s.errs, core.RecentError{Time: t, Message: msg})
	if len(s.errs) > maxRecentErrors {
		s.errs = s.errs[len(s.errs)-maxRecentErrors:]
	}
}

// portOf extracts the port number from a resolved address for messages.
func portOf(uaddr *net.UDPAddr) string {
	if uaddr == nil {
		return "?"
	}
	return fmt.Sprintf("%d", uaddr.Port)
}
