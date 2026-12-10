package adbadapter_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

func shortControlDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-ctl-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestControlServerReopenGenerationBoundAndHeadlessRefusal(t *testing.T) {
	stateDir := shortControlDir(t)

	var mintCount atomic.Int32
	var revoked atomic.Bool
	srv, err := adbadapter.StartControlServerWithOptions(stateDir, "sl-reopen-1", 7, adbadapter.ControlOptions{
		OnRevoke: func(envelope.Code) error {
			revoked.Store(true)
			return nil
		},
		OnReopen: func() (string, error) {
			n := mintCount.Add(1)
			return fmt.Sprintf("http://127.0.0.1:43210/#boot=token_%d_0123456789abcdef0123456789abcdef", n), nil
		},
	})
	if err != nil {
		t.Fatalf("StartControlServerWithOptions: %v", err)
	}
	defer srv.Close()

	// Each reopen call mints a fresh URL.
	u1, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 7)
	if err != nil {
		t.Fatalf("first RequestControlReopen: %v", err)
	}
	u2, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 7)
	if err != nil {
		t.Fatalf("second RequestControlReopen: %v", err)
	}
	if u1 == u2 || u1 == "" || u2 == "" {
		t.Fatalf("reopen must mint distinct URLs: u1=%q u2=%q", u1, u2)
	}

	// Wrong fence fails closed with fence_mismatch without minting.
	before := mintCount.Load()
	if _, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 6); err == nil || envelope.As(err).Code != envelope.CodeFenceMismatch {
		t.Fatalf("stale fence reopen = %v, want fence_mismatch", err)
	}
	if mintCount.Load() != before {
		t.Fatalf("stale fence invoked OnReopen")
	}

	// Revoke still works on the same socket.
	if err := adbadapter.RequestControlRevoke(context.Background(), stateDir, "sl-reopen-1", 7, envelope.CodePreempted); err != nil {
		t.Fatalf("RequestControlRevoke: %v", err)
	}
	if !revoked.Load() {
		t.Fatalf("OnRevoke not called")
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen fails once closed.
	if _, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 7); err == nil || envelope.As(err).Code != envelope.CodeResourceLocked {
		t.Fatalf("post-close reopen = %v, want resource_locked", err)
	}

	// Headless ControlServer (OnReopen == nil) refuses reopen with capability_unsupported.
	headless, err := adbadapter.StartControlServer(stateDir, "sl-headless-1", 2, func(envelope.Code) error { return nil })
	if err != nil {
		t.Fatalf("StartControlServer headless: %v", err)
	}
	defer headless.Close()
	if _, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-headless-1", 2); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("headless reopen = %v, want capability_unsupported", err)
	}
}

func TestRIDReopenServerPermissionsValidationAndCleanup(t *testing.T) {
	stateDir := shortControlDir(t)
	rid := "0123456789abcdef0123456789abcdef"

	// Invalid rid fails closed on both server and client.
	if _, err := adbadapter.StartRIDReopenServer(stateDir, "../bad", func() (string, error) { return "", nil }); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("invalid rid StartRIDReopenServer = %v, want invalid_input", err)
	}
	if _, err := adbadapter.RequestRIDReopen(context.Background(), stateDir, "NOTHEX"); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("invalid rid RequestRIDReopen = %v, want invalid_input", err)
	}

	var count atomic.Int32
	srv, err := adbadapter.StartRIDReopenServer(stateDir, rid, func() (string, error) {
		n := count.Add(1)
		return fmt.Sprintf("http://127.0.0.1:45678/#boot=token_%d_0123456789abcdef0123456789abcdef", n), nil
	})
	if err != nil {
		t.Fatalf("StartRIDReopenServer: %v", err)
	}
	defer srv.Close()

	// Socket must be owner-private 0600.
	fi, err := os.Stat(srv.SocketPath())
	if err != nil {
		t.Fatalf("stat rid reopen socket: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("rid reopen socket mode = %04o, want 0600", fi.Mode().Perm())
	}

	u1, err := adbadapter.RequestRIDReopen(context.Background(), stateDir, rid)
	if err != nil {
		t.Fatalf("first RequestRIDReopen: %v", err)
	}
	u2, err := adbadapter.RequestRIDReopen(context.Background(), stateDir, rid)
	if err != nil {
		t.Fatalf("second RequestRIDReopen: %v", err)
	}
	if u1 == u2 || u1 == "" || u2 == "" {
		t.Fatalf("expected distinct single-use launch URLs: u1=%q u2=%q", u1, u2)
	}

	// Non-loopback URL from callback is rejected fail-closed.
	badRID := "fedcba9876543210fedcba9876543210"
	badSrv, err := adbadapter.StartRIDReopenServer(stateDir, badRID, func() (string, error) {
		return "https://evil.example/#boot=0123456789abcdef0123456789abcdef0123", nil
	})
	if err != nil {
		t.Fatalf("StartRIDReopenServer bad: %v", err)
	}
	defer badSrv.Close()
	if _, err := adbadapter.RequestRIDReopen(context.Background(), stateDir, badRID); err == nil || envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("non-loopback URL reopen = %v, want internal error", err)
	}

	// Close unlinks the socket cleanly.
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(srv.SocketPath()); !os.IsNotExist(err) {
		t.Fatalf("socket still exists after Close: %v", err)
	}
	if _, err := adbadapter.RequestRIDReopen(context.Background(), stateDir, rid); err == nil || envelope.As(err).Code != envelope.CodeResourceLocked {
		t.Fatalf("post-close RequestRIDReopen = %v, want resource_locked", err)
	}

	// S4 regression: a 68-byte stateDir that fits LeaseControlSocket MUST also fit RIDReopenSocket,
	// and full 32-hex rid mismatch on the wire MUST fail closed with fence_mismatch.
	base := shortControlDir(t)
	padLen := 68 - len(base) - 1
	if padLen < 1 {
		padLen = 1
	}
	longState := filepath.Join(base, strings.Repeat("a", padLen))
	if err := os.MkdirAll(longState, 0o700); err != nil {
		t.Fatal(err)
	}
	leaseID, err := store.NewLeaseID()
	if err != nil {
		t.Fatal(err)
	}
	if len(store.RIDReopenSocket(longState, rid)) > len(store.LeaseControlSocket(longState, leaseID)) {
		t.Fatalf("RIDReopenSocket (%d bytes) exceeds LeaseControlSocket (%d bytes)", len(store.RIDReopenSocket(longState, rid)), len(store.LeaseControlSocket(longState, leaseID)))
	}
	longSrv, err := adbadapter.StartRIDReopenServer(longState, rid, func() (string, error) {
		return "http://127.0.0.1:45679/#boot=token_long_0123456789abcdef0123456789abcdef", nil
	})
	if err != nil {
		t.Fatalf("StartRIDReopenServer on %d-byte stateDir failed: %v", len(longState), err)
	}
	defer longSrv.Close()
	if got, err := adbadapter.RequestRIDReopen(context.Background(), longState, rid); err != nil || !strings.HasPrefix(got, "http://127.0.0.1:45679/#boot=") {
		t.Fatalf("RequestRIDReopen on %d-byte stateDir = (%q, %v)", len(longState), got, err)
	}
	// Wire protocol still enforces full 32-hex rid equality.
	rawConn, err := net.Dial("unix", longSrv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	_, _ = fmt.Fprintf(rawConn, "reopen %s\n", "ffffffffffffffffffffffffffffffff")
	line, err := bufio.NewReader(rawConn).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "ERR fence_mismatch ") {
		t.Fatalf("wire rid mismatch reply = (%q, %v), want ERR fence_mismatch", line, err)
	}
}

func TestControlAndRIDReopenServersLongStateDirAndSecurity(t *testing.T) {
	// Build a ~95-byte stateDir reproducing macOS $TMPDIR/device-slot-preview.XXXXXXXX
	// where <stateDir>/ctl/<leaseID>.sock would exceed macOS's 103-byte sun_path limit.
	base := t.TempDir()
	longState := base
	for len(longState) < 95 {
		rem := 95 - len(longState) - 1
		if rem <= 0 {
			break
		}
		seg := "device-slot-preview-long"
		if rem < len(seg) {
			seg = strings.Repeat("p", rem)
		}
		longState = filepath.Join(longState, seg)
	}
	if err := os.MkdirAll(longState, 0o700); err != nil {
		t.Fatal(err)
	}
	leaseID := "sl-0123456789abcdef"
	rid := "0123456789abcdef0123456789abcdef"
	if len(store.LeaseControlSocket(longState, leaseID)) <= 103 {
		t.Fatalf("test setup: legacy ctl path len=%d, want >103", len(store.LeaseControlSocket(longState, leaseID)))
	}

	// 1. ControlServer binds short /tmp/ds-ctl-*/c.sock, serves Reopen & Revoke, and cleans up 100%.
	var revoked atomic.Bool
	srv, err := adbadapter.StartControlServerWithOptions(longState, leaseID, 9, adbadapter.ControlOptions{
		OnRevoke: func(envelope.Code) error {
			revoked.Store(true)
			return nil
		},
		OnReopen: func() (string, error) {
			return "http://127.0.0.1:45680/#boot=longstate_0123456789abcdef0123456789abcdef", nil
		},
	})
	if err != nil {
		t.Fatalf("StartControlServerWithOptions on %d-byte stateDir failed: %v", len(longState), err)
	}
	sockPath := srv.SocketPath()
	tmpDir := filepath.Dir(sockPath)
	if !strings.HasPrefix(sockPath, "/tmp/ds-ctl-") || !strings.HasSuffix(sockPath, "/c.sock") || len(sockPath) > 103 {
		t.Fatalf("unexpected bound socket path: %q", sockPath)
	}
	if u, err := adbadapter.RequestControlReopen(context.Background(), longState, leaseID, 9); err != nil || !strings.HasPrefix(u, "http://127.0.0.1:45680/#boot=") {
		t.Fatalf("RequestControlReopen = (%q, %v)", u, err)
	}
	if err := adbadapter.RequestControlRevoke(context.Background(), longState, leaseID, 9, envelope.CodePreempted); err != nil || !revoked.Load() {
		t.Fatalf("RequestControlRevoke = %v (revoked=%v)", err, revoked.Load())
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("ControlServer.Close: %v", err)
	}
	if _, err := os.Lstat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("leftover /tmp/ds-ctl-* dir after Close: %s (err=%v)", tmpDir, err)
	}
	if _, err := os.Lstat(store.ControlSocketDir(longState)); !os.IsNotExist(err) {
		t.Fatalf("leftover ctl dir after Close: %v", err)
	}

	// 2. RIDReopenServer binds short /tmp/ds-ctl-*/c.sock on the same ~95-byte stateDir and cleans up 100%.
	ridSrv, err := adbadapter.StartRIDReopenServer(longState, rid, func() (string, error) {
		return "http://127.0.0.1:45681/#boot=ridlong_0123456789abcdef0123456789abcdef", nil
	})
	if err != nil {
		t.Fatalf("StartRIDReopenServer on %d-byte stateDir failed: %v", len(longState), err)
	}
	ridTmpDir := filepath.Dir(ridSrv.SocketPath())
	if got, err := adbadapter.RequestRIDReopen(context.Background(), longState, rid); err != nil || !strings.HasPrefix(got, "http://127.0.0.1:45681/#boot=") {
		t.Fatalf("RequestRIDReopen = (%q, %v)", got, err)
	}
	if err := ridSrv.Close(); err != nil {
		t.Fatalf("RIDReopenServer.Close: %v", err)
	}
	if _, err := os.Lstat(ridTmpDir); !os.IsNotExist(err) {
		t.Fatalf("leftover /tmp/ds-ctl-* dir after RID Close: %s (err=%v)", ridTmpDir, err)
	}
	if _, err := os.Lstat(store.ControlSocketDir(longState)); !os.IsNotExist(err) {
		t.Fatalf("leftover ctl dir after RID Close: %v", err)
	}

	// 3. Spoofed pointer never gets dialed and does not block a fresh StartControlServer bind.
	evilSock := filepath.Join("/tmp", "ds-evil-ctl-"+leaseID+".sock")
	evilLn, err := net.Listen("unix", evilSock)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(evilSock, 0o600)
	var evilDialed atomic.Bool
	go func() {
		if c, aerr := evilLn.Accept(); aerr == nil {
			evilDialed.Store(true)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = evilLn.Close()
		_ = os.Remove(evilSock)
	})
	ctlDir := store.ControlSocketDir(longState)
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ptrPath := store.LeaseControlPointerFile(longState, leaseID)
	if err := store.WriteControlPointerAtomic(ctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  evilSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := adbadapter.RequestControlRevoke(context.Background(), longState, leaseID, 9, envelope.CodePreempted); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("spoofed RequestControlRevoke = %v, want invalid_input", err)
	}
	if evilDialed.Load() {
		t.Fatalf("RequestControlRevoke dialed spoofed socket %s!", evilSock)
	}
	fresh, err := adbadapter.StartControlServer(longState, leaseID, 10, func(envelope.Code) error { return nil })
	if err != nil {
		t.Fatalf("StartControlServer blocked by stale/spoofed pointer: %v", err)
	}
	_ = fresh.Close()
	if evilDialed.Load() {
		t.Fatalf("StartControlServer dialed spoofed socket %s!", evilSock)
	}
	if _, err := os.Stat(evilSock); err != nil {
		t.Fatalf("StartControlServer deleted spoofed socket %s: %v", evilSock, err)
	}
}
