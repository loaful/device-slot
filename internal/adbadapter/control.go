package adbadapter

import (
	"bufio"
	"context"
	"fmt"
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

const controlRevokeTimeout = 6 * time.Second

// ControlServer exposes an owner-private 0600 AF_UNIX control socket under
// <stateDir>/ctl/<leaseID>.sock so generation-named takeover, release, and
// post-expiry slot reuse synchronously complete the live scoped holder's
// access barrier and reverse cleanup before publishing a new generation
// (spec §4.1, S1, S2).
type ControlServer struct {
	sockPath  string
	leaseID   string
	fence     uint64
	onRevoke  func(reason envelope.Code) error
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartControlServer binds <stateDir>/ctl/<leaseID>.sock (0600 inside 0700 ctl
// dir) and begins serving revocation requests for (leaseID, fence).
func StartControlServer(stateDir, leaseID string, fence uint64, onRevoke func(reason envelope.Code) error) (*ControlServer, error) {
	if stateDir == "" || leaseID == "" || fence == 0 || onRevoke == nil {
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
		onRevoke: onRevoke,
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
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 3 || fields[0] != "revoke" {
		_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed control request\n")
		return
	}
	reqLease := fields[1]
	reqFence, ferr := strconv.ParseUint(fields[2], 10, 64)
	if ferr != nil || reqLease != c.leaseID || reqFence != c.fence {
		_, _ = fmt.Fprintf(conn, "ERR fence_mismatch expected (%s,%d) got (%s,%s)\n", c.leaseID, c.fence, reqLease, fields[2])
		return
	}
	reason := envelope.CodePreempted
	if len(fields) >= 4 && fields[3] != "" {
		reason = envelope.Code(fields[3])
	}
	if rerr := c.onRevoke(reason); rerr != nil {
		ae := envelope.As(rerr)
		msg := strings.ReplaceAll(strings.ReplaceAll(ae.Message, "\n", " "), "\r", " ")
		_, _ = fmt.Fprintf(conn, "ERR %s %s\n", ae.Code, msg)
		return
	}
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
