package adbadapter

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

const (
	controlRevokeTimeout = 6 * time.Second
	maxControlLineBytes  = 4096
)

// ControlOptions configures a per-lease ControlServer.
type ControlOptions struct {
	OnRevoke func(reason envelope.Code) error
	// OnReopen optionally mints a fresh ephemeral lend-page launch URL (with a
	// single-use #boot= fragment) for the active generation. When nil, reopen
	// requests fail closed with capability_unsupported.
	OnReopen func() (string, error)
}

// ControlServer exposes an owner-private 0600 AF_UNIX control socket under
// <stateDir>/ctl/<leaseID>.sock so generation-named takeover, release,
// post-expiry slot reuse, and Finder reopen synchronously talk to the live
// holder for one exact (leaseID, fence) generation (spec §4.1, v0.3.0 §7).
type ControlServer struct {
	sockPath  string
	leaseID   string
	fence     uint64
	onRevoke  func(reason envelope.Code) error
	onReopen  func() (string, error)
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartControlServer binds <stateDir>/ctl/<leaseID>.sock (0600 inside 0700 ctl
// dir) and begins serving revocation requests for (leaseID, fence).
//
//go:noinline
func StartControlServer(stateDir, leaseID string, fence uint64, onRevoke func(reason envelope.Code) error) (*ControlServer, error) {
	return StartControlServerWithOptions(stateDir, leaseID, fence, ControlOptions{OnRevoke: onRevoke})
}

// StartControlServerWithOptions binds <stateDir>/ctl/<leaseID>.sock (0600
// inside 0700 ctl dir) and serves revocation and optional reopen requests for
// (leaseID, fence).
func StartControlServerWithOptions(stateDir, leaseID string, fence uint64, opts ControlOptions) (*ControlServer, error) {
	if stateDir == "" || leaseID == "" || fence == 0 || opts.OnRevoke == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "control server requires stateDir, leaseID, positive fence, and onRevoke callback")
	}
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid control socket lease id %q", leaseID)
	}
	ctlDir := store.ControlSocketDir(stateDir)
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create control socket dir %s: %v", ctlDir, err)
	}
	if err := os.Chmod(ctlDir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "chmod control socket dir %s: %v", ctlDir, err)
	}
	sockPath := store.LeaseControlSocket(stateDir, leaseID)
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		return nil, envelope.New(
			envelope.CodeInvalidInput,
			"control unix socket path %q is %d bytes (macOS limit %d); set a shorter DEVICE_SLOT_STATE_DIR",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "listen control socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, envelope.New(envelope.CodeInternal, "chmod control socket %s: %v", sockPath, err)
	}
	cs := &ControlServer{
		sockPath: sockPath,
		leaseID:  leaseID,
		fence:    fence,
		onRevoke: opts.OnRevoke,
		onReopen: opts.OnReopen,
		ln:       ln,
	}
	cs.wg.Add(1)
	go cs.acceptLoop()
	return cs, nil
}

// SocketPath returns the bound control AF_UNIX socket path.
func (c *ControlServer) SocketPath() string { return c.sockPath }

// Close stops accepting new control connections, unlinks the socket, and waits
// for in-flight handlers to finish.
func (c *ControlServer) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.ln.Close()
		_ = os.Remove(c.sockPath)
		c.wg.Wait()
	})
	return err
}

func (c *ControlServer) acceptLoop() {
	defer c.wg.Done()
	for {
		conn, err := c.ln.Accept()
		if err != nil {
			return
		}
		c.wg.Add(1)
		go func(nc net.Conn) {
			defer c.wg.Done()
			defer nc.Close()
			c.handleConn(nc)
		}(conn)
	}
}

func (c *ControlServer) handleConn(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(conn, maxControlLineBytes)).ReadString('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 3 {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed control request\n")
		return
	}
	op := fields[0]
	if op != "revoke" && op != "reopen" {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed control request\n")
		return
	}
	reqLease := fields[1]
	reqFence, ferr := strconv.ParseUint(fields[2], 10, 64)
	if ferr != nil || reqLease != c.leaseID || reqFence != c.fence {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR fence_mismatch expected (%s,%d) got (%s,%s)\n", c.leaseID, c.fence, reqLease, fields[2])
		return
	}
	if op == "reopen" {
		if len(fields) != 3 {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed reopen request\n")
			return
		}
		if c.onReopen == nil {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = fmt.Fprintf(conn, "ERR capability_unsupported no lend page is attached to this lease\n")
			return
		}
		launchURL, rerr := c.onReopen()
		if rerr != nil {
			ae := envelope.As(rerr)
			msg := strings.ReplaceAll(strings.ReplaceAll(ae.Message, "\n", " "), "\r", " ")
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = fmt.Fprintf(conn, "ERR %s %s\n", ae.Code, msg)
			return
		}
		if launchURL == "" || strings.ContainsAny(launchURL, " \t\r\n") {
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = fmt.Fprintf(conn, "ERR internal invalid reopen URL\n")
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "OK %s\n", launchURL)
		return
	}
	reason := envelope.CodePreempted
	if len(fields) >= 4 && fields[3] != "" {
		reason = envelope.Code(fields[3])
	}
	if rerr := c.onRevoke(reason); rerr != nil {
		ae := envelope.As(rerr)
		msg := strings.ReplaceAll(strings.ReplaceAll(ae.Message, "\n", " "), "\r", " ")
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR %s %s\n", ae.Code, msg)
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = fmt.Fprintf(conn, "OK\n")
}

// RequestControlRevoke synchronously invokes a live scoped holder's revocation
// barrier and device reverse cleanup via its AF_UNIX control socket.
func RequestControlRevoke(ctx context.Context, stateDir, leaseID string, fence uint64, reason envelope.Code) error {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return envelope.New(envelope.CodeInvalidInput, "invalid lease id %q", leaseID)
	}
	if reason == "" {
		reason = envelope.CodePreempted
	}
	sockPath := store.LeaseControlSocket(stateDir, leaseID)
	callCtx, cancel := context.WithTimeout(ctx, controlRevokeTimeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(callCtx, "unix", sockPath)
	if err != nil {
		return envelope.New(
			envelope.CodeResourceLocked,
			"live scoped lease %s (fence %d) revocation barrier unreachable: %v",
			leaseID, fence, err,
		).WithDetails(map[string]any{"lease_id": leaseID, "fence": fence})
	}
	defer conn.Close()
	if dl, ok := callCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(conn, "revoke %s %d %s\n", leaseID, fence, reason); err != nil {
		return envelope.New(
			envelope.CodeResourceLocked,
			"write revocation request to live scoped lease %s: %v",
			leaseID, err,
		)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return envelope.New(
			envelope.CodeResourceLocked,
			"wait for live scoped lease %s barrier acknowledgement: %v",
			leaseID, err,
		)
	}
	reply = strings.TrimSpace(reply)
	if reply == "OK" {
		return nil
	}
	if rest, ok := strings.CutPrefix(reply, "ERR "); ok {
		codeStr, detail, _ := strings.Cut(rest, " ")
		code := envelope.Code(codeStr)
		if code == "" {
			code = envelope.CodeInternal
		}
		return envelope.New(code, "%s", strings.TrimSpace(detail))
	}
	return envelope.New(envelope.CodeResourceLocked, "unexpected control reply from lease %s: %q", leaseID, reply)
}

// RequestControlReopen asks a live lend worker over its 0600 AF_UNIX control
// socket to mint a fresh single-use #boot= lend-page URL for the exact
// (leaseID, fence) generation (v0.3.0 spec §7).
func RequestControlReopen(ctx context.Context, stateDir, leaseID string, fence uint64) (string, error) {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid lease id %q", leaseID)
	}
	if fence == 0 {
		return "", envelope.New(envelope.CodeInvalidInput, "reopen requires positive fence")
	}
	sockPath := store.LeaseControlSocket(stateDir, leaseID)
	callCtx, cancel := context.WithTimeout(ctx, controlRevokeTimeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(callCtx, "unix", sockPath)
	if err != nil {
		return "", envelope.New(
			envelope.CodeResourceLocked,
			"live lease %s (fence %d) control socket unreachable: %v",
			leaseID, fence, err,
		).WithDetails(map[string]any{"lease_id": leaseID, "fence": fence})
	}
	defer conn.Close()
	if dl, ok := callCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(conn, "reopen %s %d\n", leaseID, fence); err != nil {
		return "", envelope.New(
			envelope.CodeResourceLocked,
			"write reopen request to live lease %s: %v",
			leaseID, err,
		)
	}
	reply, err := bufio.NewReader(io.LimitReader(conn, maxControlLineBytes)).ReadString('\n')
	if err != nil {
		return "", envelope.New(
			envelope.CodeResourceLocked,
			"wait for live lease %s reopen reply: %v",
			leaseID, err,
		)
	}
	reply = strings.TrimSpace(reply)
	if rest, ok := strings.CutPrefix(reply, "OK "); ok {
		launchURL := strings.TrimSpace(rest)
		if launchURL == "" || strings.ContainsAny(launchURL, " \t\r\n") {
			return "", envelope.New(envelope.CodeInternal, "live lease %s returned malformed reopen URL", leaseID)
		}
		return launchURL, nil
	}
	if rest, ok := strings.CutPrefix(reply, "ERR "); ok {
		codeStr, detail, _ := strings.Cut(rest, " ")
		code := envelope.Code(codeStr)
		if code == "" {
			code = envelope.CodeInternal
		}
		return "", envelope.New(code, "%s", strings.TrimSpace(detail))
	}
	return "", envelope.New(envelope.CodeResourceLocked, "unexpected control reopen reply from lease %s: %q", leaseID, reply)
}

func isValidRIDHex(rid string) bool {
	if len(rid) != 32 {
		return false
	}
	for i := 0; i < len(rid); i++ {
		c := rid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isValidLoopbackLaunchURL(u string) bool {
	rest, ok := strings.CutPrefix(u, "http://127.0.0.1:")
	if !ok {
		return false
	}
	portStr, tok, ok := strings.Cut(rest, "/#boot=")
	if !ok || portStr == "" || len(tok) < 32 || len(tok) > 128 {
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 || strconv.Itoa(port) != portStr {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// RIDReopenServer exposes an owner-private 0600 AF_UNIX socket at
// store.RIDReopenSocket(stateDir, rid) (<stateDir>/ctl/r-<22-char-base64url>)
// so a duplicate click on an already-open click-to-lend invitation reopens the
// existing worker's single loopback page across connecting, pending, granting,
// and active phases without popping a duplicate-worker error dialog.
type RIDReopenServer struct {
	sockPath  string
	rid       string
	onReopen  func() (string, error)
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartRIDReopenServer binds store.RIDReopenSocket(stateDir, rid) (0600 inside
// 0700 ctl dir) and serves single-use #boot= reopen requests verified against
// the full 32-hex rid on the wire.
func StartRIDReopenServer(stateDir, rid string, onReopen func() (string, error)) (*RIDReopenServer, error) {
	if stateDir == "" || onReopen == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "rid reopen server requires stateDir and onReopen callback")
	}
	if !isValidRIDHex(rid) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid rid %q for reopen socket", rid)
	}
	ctlDir := store.ControlSocketDir(stateDir)
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create control socket dir %s: %v", ctlDir, err)
	}
	if err := os.Chmod(ctlDir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "chmod control socket dir %s: %v", ctlDir, err)
	}
	sockPath := store.RIDReopenSocket(stateDir, rid)
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		return nil, envelope.New(
			envelope.CodeInvalidInput,
			"rid reopen unix socket path %q is %d bytes (macOS limit %d); set a shorter DEVICE_SLOT_STATE_DIR",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "listen rid reopen socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, envelope.New(envelope.CodeInternal, "chmod rid reopen socket %s: %v", sockPath, err)
	}
	srv := &RIDReopenServer{
		sockPath: sockPath,
		rid:      rid,
		onReopen: onReopen,
		ln:       ln,
	}
	srv.wg.Add(1)
	go srv.acceptLoop()
	return srv, nil
}

// SocketPath returns the bound AF_UNIX socket path.
func (s *RIDReopenServer) SocketPath() string { return s.sockPath }

// Close stops accepting reopen requests, unlinks the socket, and waits for
// in-flight handlers to finish.
func (s *RIDReopenServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.ln.Close()
		_ = os.Remove(s.sockPath)
		s.wg.Wait()
	})
	return err
}

func (s *RIDReopenServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(nc net.Conn) {
			defer s.wg.Done()
			defer nc.Close()
			s.handleConn(nc)
		}(conn)
	}
}

func (s *RIDReopenServer) handleConn(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(conn, maxControlLineBytes)).ReadString('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) != 2 || fields[0] != "reopen" {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed rid reopen request\n")
		return
	}
	if fields[1] != s.rid {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR fence_mismatch rid mismatch\n")
		return
	}
	launchURL, rerr := s.onReopen()
	if rerr != nil {
		ae := envelope.As(rerr)
		msg := strings.ReplaceAll(strings.ReplaceAll(ae.Message, "\n", " "), "\r", " ")
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR %s %s\n", ae.Code, msg)
		return
	}
	if !isValidLoopbackLaunchURL(launchURL) {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR internal invalid reopen URL\n")
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = fmt.Fprintf(conn, "OK %s\n", launchURL)
}

// RequestRIDReopen asks an existing live click-to-lend worker over its 0600
// AF_UNIX per-rid reopen socket to mint a fresh single-use #boot= launch URL.
func RequestRIDReopen(ctx context.Context, stateDir, rid string) (string, error) {
	if stateDir == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "rid reopen requires stateDir")
	}
	if !isValidRIDHex(rid) {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid rid %q", rid)
	}
	sockPath := store.RIDReopenSocket(stateDir, rid)
	callCtx, cancel := context.WithTimeout(ctx, controlRevokeTimeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(callCtx, "unix", sockPath)
	if err != nil {
		return "", envelope.New(
			envelope.CodeResourceLocked,
			"live lend rid %s reopen socket unreachable: %v",
			rid, err,
		).WithDetails(map[string]any{"rid": rid})
	}
	defer conn.Close()
	if dl, ok := callCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(conn, "reopen %s\n", rid); err != nil {
		return "", envelope.New(
			envelope.CodeResourceLocked,
			"write rid reopen request for %s: %v",
			rid, err,
		)
	}
	reply, err := bufio.NewReader(io.LimitReader(conn, maxControlLineBytes)).ReadString('\n')
	if err != nil {
		return "", envelope.New(
			envelope.CodeResourceLocked,
			"wait for rid %s reopen reply: %v",
			rid, err,
		)
	}
	reply = strings.TrimSpace(reply)
	if rest, ok := strings.CutPrefix(reply, "OK "); ok {
		launchURL := strings.TrimSpace(rest)
		if !isValidLoopbackLaunchURL(launchURL) {
			return "", envelope.New(envelope.CodeInternal, "live lend rid %s returned invalid reopen URL", rid)
		}
		return launchURL, nil
	}
	if rest, ok := strings.CutPrefix(reply, "ERR "); ok {
		codeStr, detail, _ := strings.Cut(rest, " ")
		code := envelope.Code(codeStr)
		if code == "" {
			code = envelope.CodeInternal
		}
		return "", envelope.New(code, "%s", strings.TrimSpace(detail))
	}
	return "", envelope.New(envelope.CodeResourceLocked, "unexpected rid reopen reply for %s: %q", rid, reply)
}
