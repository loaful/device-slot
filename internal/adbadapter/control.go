package adbadapter

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

const (
	controlRevokeTimeout = 6 * time.Second
	// controlReuseTimeout bounds the second revoke phase: the holder's
	// verified device cleanup after the access barrier.
	controlReuseTimeout = 20 * time.Second
	controlProbeTimeout = 250 * time.Millisecond
	maxControlLineBytes = 4096
)

// probeUnixSocketDead returns true ONLY when dialing sockPath fails with
// ECONNREFUSED or ENOENT (confirming no listener exists). Live sockets and
// transient errors (such as timeouts) return false so callers fail closed.
func probeUnixSocketDead(sockPath string) bool {
	c, err := net.DialTimeout("unix", sockPath, controlProbeTimeout)
	if err == nil {
		_ = c.Close()
		return false
	}
	return errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ENOENT)
}

func verifyUnixConnPeerUID(conn net.Conn) error {
	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		return envelope.New(envelope.CodeInvalidInput, "control connection is not AF_UNIX")
	}
	rc, err := uconn.SyscallConn()
	if err != nil {
		return envelope.New(envelope.CodeInternal, "inspect unix control peer: %v", err)
	}
	var peerErr error
	if cerr := rc.Control(func(fd uintptr) {
		peerErr = store.VerifyUnixPeerUID(int(fd))
	}); cerr != nil {
		return envelope.New(envelope.CodeInternal, "inspect unix control peer fd: %v", cerr)
	}
	return peerErr
}

func bindShortUnixControlSocket(tempPrefix, ownerTag string) (tmpDir, sockPath string, ln net.Listener, err error) {
	tmpDir, err = os.MkdirTemp("/tmp", tempPrefix+"*")
	if err != nil {
		return "", "", nil, envelope.New(envelope.CodeInternal, "create control socket temp dir: %v", err)
	}
	cleanup := func() {
		if ln != nil {
			_ = ln.Close()
		}
		store.CleanupControlTempDir(tmpDir, sockPath)
	}
	if err = os.Chmod(tmpDir, 0o700); err != nil {
		cleanup()
		return "", "", nil, envelope.New(envelope.CodeInternal, "chmod control socket temp dir %s: %v", tmpDir, err)
	}
	if err = store.WriteControlOwnerMarker(tmpDir, ownerTag); err != nil {
		cleanup()
		return "", "", nil, err
	}
	sockPath = filepath.Join(tmpDir, store.ControlSocketFilename)
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		cleanup()
		return "", "", nil, envelope.New(
			envelope.CodeInvalidInput,
			"control unix socket path %q is %d bytes (macOS limit %d)",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}
	ln, err = net.Listen("unix", sockPath)
	if err != nil {
		cleanup()
		return "", "", nil, envelope.New(envelope.CodeInternal, "listen control socket %s: %v", sockPath, err)
	}
	if err = os.Chmod(sockPath, 0o600); err != nil {
		cleanup()
		return "", "", nil, envelope.New(envelope.CodeInternal, "chmod control socket %s: %v", sockPath, err)
	}
	return tmpDir, sockPath, ln, nil
}

// ControlOptions configures a per-lease ControlServer.
type ControlOptions struct {
	OnRevoke func(reason envelope.Code) error
	// OnReopen optionally mints a fresh ephemeral lend-page launch URL (with a
	// single-use #boot= fragment) for the active generation. When nil, reopen
	// requests fail closed with capability_unsupported.
	OnReopen func() (string, error)
}

// ControlServer exposes an owner-private 0600 AF_UNIX control socket under
// `/tmp/ds-ctl-<rand>/c.sock`, indexed by an atomic 0600 pointer file at
// `<stateDir>/ctl/<leaseID>.json`, so generation-named takeover, release,
// post-expiry slot reuse, and Finder reopen synchronously talk to the live
// holder for one exact (leaseID, fence) generation regardless of stateDir
// path length (spec §4.1, v0.3.0 §7).
type ControlServer struct {
	sockPath  string
	tmpDir    string
	ptrDir    string
	ptrPath   string
	leaseID   string
	fence     uint64
	onRevoke  func(reason envelope.Code) error
	onReopen  func() (string, error)
	reusable  atomic.Pointer[func(context.Context) error]
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartControlServer binds an owner-private 0600 control socket indexed by
// <stateDir>/ctl/<leaseID>.json and begins serving revocation requests for
// (leaseID, fence).
//
//go:noinline
func StartControlServer(stateDir, leaseID string, fence uint64, onRevoke func(reason envelope.Code) error) (*ControlServer, error) {
	return StartControlServerWithOptions(stateDir, leaseID, fence, ControlOptions{OnRevoke: onRevoke})
}

// StartControlServerWithOptions binds an owner-private 0600 control socket
// under /tmp/ds-ctl-<rand>/c.sock indexed by <stateDir>/ctl/<leaseID>.json
// and serves revocation and optional reopen requests for (leaseID, fence).
func StartControlServerWithOptions(stateDir, leaseID string, fence uint64, opts ControlOptions) (*ControlServer, error) {
	if stateDir == "" || leaseID == "" || fence == 0 || opts.OnRevoke == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "control server requires stateDir, leaseID, positive fence, and onRevoke callback")
	}
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid control socket lease id %q", leaseID)
	}
	ctlDir := store.ControlSocketDir(stateDir)
	ptrPath := store.LeaseControlPointerFile(stateDir, leaseID)
	if err := store.PrepareControlPointerBind(ctlDir, ptrPath, leaseID, "", store.ControlTempPrefix, probeUnixSocketDead); err != nil {
		return nil, err
	}
	tmpDir, sockPath, ln, err := bindShortUnixControlSocket(store.ControlTempPrefix, store.ControlOwnerTagLease(leaseID))
	if err != nil {
		return nil, err
	}
	if err := store.WriteControlPointerAtomic(ctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  sockPath,
		LeaseID: leaseID,
	}); err != nil {
		_ = ln.Close()
		store.CleanupControlTempDir(tmpDir, sockPath)
		return nil, err
	}
	cs := &ControlServer{
		sockPath: sockPath,
		tmpDir:   tmpDir,
		ptrDir:   ctlDir,
		ptrPath:  ptrPath,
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

// SetAwaitReusable installs the second revoke phase: after the access
// barrier (reply "ACCESS"), the revoke reply waits for fn, which returns
// once the holder's device cleanup is verified (nil: the slot may be
// reused) or failed (the slot stays parked), and before the holder takes
// pool.lock. Call it before the lease record that names this socket is
// published.
func (c *ControlServer) SetAwaitReusable(fn func(context.Context) error) {
	c.reusable.Store(&fn)
}

// SocketPath returns the bound control AF_UNIX socket path.
func (c *ControlServer) SocketPath() string { return c.sockPath }

// Close stops accepting new control connections, unlinks the socket and temp
// dir, removes the pointer file, removes empty ctl dir, and waits for in-flight
// handlers to finish.
func (c *ControlServer) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.ln.Close()
		store.CleanupControlTempDir(c.tmpDir, c.sockPath)
		c.wg.Wait()
		store.RemoveControlPointerIfMatches(c.ptrDir, c.ptrPath, c.sockPath)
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
	writeErr := func(err error) {
		ae := envelope.As(err)
		msg := strings.ReplaceAll(strings.ReplaceAll(ae.Message, "\n", " "), "\r", " ")
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR %s %s\n", ae.Code, msg)
	}
	if rerr := c.onRevoke(reason); rerr != nil {
		writeErr(rerr)
		return
	}
	// Phase 1: the access barrier completed. Phase 2: the slot is reusable
	// (verified cleanup), which every releasing consumer waits for.
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = fmt.Fprintf(conn, "ACCESS\n")
	if fn := c.reusable.Load(); fn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), controlReuseTimeout)
		err := (*fn)(ctx)
		cancel()
		if err != nil {
			writeErr(err)
			return
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = fmt.Fprintf(conn, "OK\n")
}

// RequestControlRevoke synchronously invokes a live scoped holder's revocation
// barrier and device reverse cleanup via its AF_UNIX control socket. It
// returns nil only once the holder reports the slot reusable (verified
// cleanup), so a caller may release or reuse the slot afterwards.
func RequestControlRevoke(ctx context.Context, stateDir, leaseID string, fence uint64, reason envelope.Code) error {
	return RequestControlRevokeAccess(ctx, stateDir, leaseID, fence, reason, nil)
}

// RequestControlRevokeAccess is RequestControlRevoke that also calls
// onAccess as soon as the holder reports its access barrier complete
// (before verified cleanup).
func RequestControlRevokeAccess(ctx context.Context, stateDir, leaseID string, fence uint64, reason envelope.Code, onAccess func()) error {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return envelope.New(envelope.CodeInvalidInput, "invalid lease id %q", leaseID)
	}
	if reason == "" {
		reason = envelope.CodePreempted
	}
	sockPath, err := store.ResolveLeaseControlSocket(stateDir, leaseID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, store.ErrControlSocketMissing) {
			return envelope.New(
				envelope.CodeResourceLocked,
				"live scoped lease %s (fence %d) revocation barrier unreachable: %v",
				leaseID, fence, err,
			).WithDetails(map[string]any{"lease_id": leaseID, "fence": fence})
		}
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, controlRevokeTimeout+controlReuseTimeout)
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
	if err := verifyUnixConnPeerUID(conn); err != nil {
		return err
	}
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
	br := bufio.NewReader(io.LimitReader(conn, 2*maxControlLineBytes))
	reply, err := br.ReadString('\n')
	if err != nil {
		return envelope.New(
			envelope.CodeResourceLocked,
			"wait for live scoped lease %s barrier acknowledgement: %v",
			leaseID, err,
		)
	}
	reply = strings.TrimSpace(reply)
	accessed := false
	if reply == "ACCESS" {
		accessed = true
		if onAccess != nil {
			onAccess()
		}
		if reply, err = br.ReadString('\n'); err != nil {
			return envelope.New(
				envelope.CodeResourceLocked,
				"live scoped lease %s revoked access but did not confirm verified cleanup: %v",
				leaseID, err,
			).WithDetails(map[string]any{"lease_id": leaseID, "fence": fence, "access_revoked": true})
		}
		reply = strings.TrimSpace(reply)
	}
	if reply == "OK" {
		return nil
	}
	if rest, ok := strings.CutPrefix(reply, "ERR "); ok && accessed {
		codeStr, detail, _ := strings.Cut(rest, " ")
		code := envelope.Code(codeStr)
		if code == "" {
			code = envelope.CodeInternal
		}
		return envelope.New(code, "access revoked; %s", strings.TrimSpace(detail)).
			WithDetails(map[string]any{"lease_id": leaseID, "fence": fence, "access_revoked": true})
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
	sockPath, err := store.ResolveLeaseControlSocket(stateDir, leaseID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, store.ErrControlSocketMissing) {
			return "", envelope.New(
				envelope.CodeResourceLocked,
				"live lease %s (fence %d) control socket unreachable: %v",
				leaseID, fence, err,
			).WithDetails(map[string]any{"lease_id": leaseID, "fence": fence})
		}
		return "", err
	}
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
	if err := verifyUnixConnPeerUID(conn); err != nil {
		return "", err
	}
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

// RIDReopenServer exposes an owner-private 0600 AF_UNIX socket under
// `/tmp/ds-ctl-<rand>/c.sock`, indexed by an atomic 0600 pointer file at
// `<stateDir>/ctl/r-<rid>.json`, so a duplicate click on an already-open
// click-to-lend invitation reopens the existing worker's single loopback page
// across connecting, pending, granting, and active phases regardless of
// stateDir path length.
type RIDReopenServer struct {
	sockPath  string
	tmpDir    string
	ptrDir    string
	ptrPath   string
	rid       string
	onReopen  func() (string, error)
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartRIDReopenServer binds an owner-private 0600 socket under
// `/tmp/ds-ctl-<rand>/c.sock` indexed by `<stateDir>/ctl/r-<rid>.json` and
// serves single-use #boot= reopen requests verified against the full 32-hex rid
// on the wire.
func StartRIDReopenServer(stateDir, rid string, onReopen func() (string, error)) (*RIDReopenServer, error) {
	if stateDir == "" || onReopen == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "rid reopen server requires stateDir and onReopen callback")
	}
	if !isValidRIDHex(rid) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid rid %q for reopen socket", rid)
	}
	ctlDir := store.ControlSocketDir(stateDir)
	ptrPath := store.RIDReopenPointerFile(stateDir, rid)
	if err := store.PrepareControlPointerBind(ctlDir, ptrPath, "", rid, store.ControlTempPrefix, probeUnixSocketDead); err != nil {
		return nil, err
	}
	tmpDir, sockPath, ln, err := bindShortUnixControlSocket(store.ControlTempPrefix, store.ControlOwnerTagRID(rid))
	if err != nil {
		return nil, err
	}
	if err := store.WriteControlPointerAtomic(ctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket: sockPath,
		RID:    rid,
	}); err != nil {
		_ = ln.Close()
		store.CleanupControlTempDir(tmpDir, sockPath)
		return nil, err
	}
	store.SweepStaleControlPointers(ctlDir, filepath.Base(ptrPath), "r-", store.ControlTempPrefix, true, probeUnixSocketDead)
	srv := &RIDReopenServer{
		sockPath: sockPath,
		tmpDir:   tmpDir,
		ptrDir:   ctlDir,
		ptrPath:  ptrPath,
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

// Close stops accepting reopen requests, unlinks the socket and temp dir,
// removes the pointer file, removes empty ctl dir, and waits for in-flight
// handlers to finish.
func (s *RIDReopenServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.ln.Close()
		store.CleanupControlTempDir(s.tmpDir, s.sockPath)
		s.wg.Wait()
		store.RemoveControlPointerIfMatches(s.ptrDir, s.ptrPath, s.sockPath)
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
	sockPath, err := store.ResolveRIDReopenSocket(stateDir, rid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, store.ErrControlSocketMissing) {
			return "", envelope.New(
				envelope.CodeResourceLocked,
				"live lend rid %s reopen socket unreachable: %v",
				rid, err,
			).WithDetails(map[string]any{"rid": rid})
		}
		return "", err
	}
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
	if err := verifyUnixConnPeerUID(conn); err != nil {
		return "", err
	}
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
