package store

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

func makeLongStateDir(t *testing.T, targetLen int) string {
	t.Helper()
	base := t.TempDir()
	// Ensure base itself isn't already longer than targetLen; build a ~targetLen
	// nested path resembling macOS $TMPDIR/device-slot-preview.XXXXXXXX.
	dir := base
	for len(dir) < targetLen {
		rem := targetLen - len(dir) - 1
		if rem <= 0 {
			break
		}
		seg := "device-slot-preview-long-segment"
		if rem < len(seg) {
			seg = strings.Repeat("x", rem)
		}
		dir = filepath.Join(dir, seg)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func bindTempControlUnixSocket(t *testing.T, prefix string) (tmpDir, sockPath string, ln net.Listener) {
	t.Helper()
	var err error
	tmpDir, err = os.MkdirTemp("/tmp", prefix+"*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		t.Fatal(err)
	}
	sockPath = filepath.Join(tmpDir, ControlSocketFilename)
	ln, err = net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		t.Fatal(err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(tmpDir)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(tmpDir)
	})
	return tmpDir, sockPath, ln
}

func TestControlPointerSecurityValidation(t *testing.T) {
	stateDir := makeLongStateDir(t, 95)
	leaseID := "sl-0123456789abcdef"
	rid := "0123456789abcdef0123456789abcdef"

	// Prove a raw <stateDir>/bctl/<leaseID>.sock would exceed macOS 103-byte sun_path.
	if raw := filepath.Join(BorrowControlDir(stateDir), leaseID+".sock"); len(raw) <= 103 {
		t.Fatalf("test setup error: raw bctl path len=%d, want >103 (%s)", len(raw), raw)
	}

	bctlDir := BorrowControlDir(stateDir)
	if err := os.MkdirAll(bctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ptrPath := BorrowControlPointerFile(stateDir, leaseID)

	_, validSock, _ := bindTempControlUnixSocket(t, BorrowControlTempPrefix)

	// 1. Valid pointer resolves cleanly on a ~95-byte stateDir.
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  validSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatalf("WriteControlPointerAtomic: %v", err)
	}
	got, err := ResolveBorrowControlSocket(stateDir, leaseID)
	if err != nil || got != validSock {
		t.Fatalf("ResolveBorrowControlSocket = (%q, %v), want (%q, nil)", got, err, validSock)
	}

	// 2. Spoofed pointer pointing outside /tmp/ds-bctl-* (e.g. /tmp/evil.sock).
	evilSock := filepath.Join("/tmp", "ds-evil-test-"+leaseID+".sock")
	evilLn, err := net.Listen("unix", evilSock)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(evilSock, 0o600)
	t.Cleanup(func() {
		_ = evilLn.Close()
		_ = os.Remove(evilSock)
	})
	for _, badTarget := range []string{
		evilSock,
		"/var/tmp/ds-bctl-abc/c.sock",
		"/tmp/ds-bctl-abc/other.sock",
		"/tmp/ds-bctl-abc/../ds-bctl-def/c.sock",
		"/tmp/ds-ctl-abc/c.sock", // wrong prefix for bctl
	} {
		if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
			Socket:  badTarget,
			LeaseID: leaseID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("spoofed target %q resolved with err=%v, want invalid_input", badTarget, err)
		}
	}

	// 3. Mismatched lease_id fails closed.
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  validSock,
		LeaseID: "sl-ffffffffffffffff",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("mismatched lease_id err=%v, want invalid_input", err)
	}

	// 4. Unknown fields / trailing garbage / mixed rid+lease_id fail closed.
	for _, rawJSON := range []string{
		`{"socket":"` + validSock + `","lease_id":"` + leaseID + `","extra":1}`,
		`{"socket":"` + validSock + `","lease_id":"` + leaseID + `"}{"trailing":true}`,
		`{"socket":"` + validSock + `","lease_id":"` + leaseID + `","rid":"` + rid + `"}`,
	} {
		if err := os.WriteFile(ptrPath, []byte(rawJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(ptrPath, 0o600)
		if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("malformed JSON %q err=%v, want invalid_input", rawJSON, err)
		}
	}

	// 5. Wrong permissions (0644) on pointer file fail closed.
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  validSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ptrPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("0644 pointer err=%v, want invalid_input", err)
	}
	_ = os.Chmod(ptrPath, 0o600)

	// 6. Wrong permissions (0755) on pointer dir fail closed.
	if err := os.Chmod(bctlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("0755 bctl dir err=%v, want invalid_input", err)
	}
	_ = os.Chmod(bctlDir, 0o700)

	// 7. Symlink pointer file fails closed on BOTH Resolve and PrepareControlPointerBind.
	realTarget := filepath.Join(t.TempDir(), "real-ptr.json")
	if err := os.WriteFile(realTarget, []byte(`{"socket":"`+validSock+`","lease_id":"`+leaseID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(ptrPath)
	if err := os.Symlink(realTarget, ptrPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("symlink pointer resolve err=%v, want invalid_input", err)
	}
	if err := PrepareControlPointerBind(bctlDir, ptrPath, leaseID, "", BorrowControlTempPrefix, nil); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("symlink pointer bind err=%v, want invalid_input", err)
	}
	// Symlink target must remain untouched.
	if _, err := os.Stat(realTarget); err != nil {
		t.Fatalf("symlink target was touched: %v", err)
	}
	_ = os.Remove(ptrPath)

	// 8. Wrong permissions on target temp dir / socket fail closed.
	tmpDir := filepath.Dir(validSock)
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  validSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(validSock, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("0644 socket err=%v, want invalid_input", err)
	}
	_ = os.Chmod(validSock, 0o600)
	if err := os.Chmod(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBorrowControlSocket(stateDir, leaseID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("0755 tmpDir err=%v, want invalid_input", err)
	}
	_ = os.Chmod(tmpDir, 0o700)
}

func TestControlPointerStaleCleanupAndArbitraryTargetProtection(t *testing.T) {
	stateDir := makeLongStateDir(t, 95)
	leaseID := "sl-stale01234567890"
	bctlDir := BorrowControlDir(stateDir)
	ptrPath := BorrowControlPointerFile(stateDir, leaseID)

	// Case A: Stale valid pointer to a dead /tmp/ds-bctl-* socket is cleaned up cleanly.
	staleTmpDir, staleSock, staleLn := bindTempControlUnixSocket(t, BorrowControlTempPrefix)
	_ = staleLn.Close() // close listener; socket file remains on disk as stale
	if err := os.MkdirAll(bctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  staleSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := PrepareControlPointerBind(bctlDir, ptrPath, leaseID, "", BorrowControlTempPrefix, func(string) bool { return false }); err != nil {
		t.Fatalf("PrepareControlPointerBind on stale valid pointer failed: %v", err)
	}
	if _, err := os.Lstat(ptrPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale pointer file not removed: %v", err)
	}
	if _, err := os.Lstat(staleTmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale /tmp/ds-bctl-* dir not removed: %v", err)
	}

	// Case B: Spoofed stale pointer pointing to an arbitrary file NEVER deletes that file,
	// and does not block a fresh bind.
	sentinel := filepath.Join(t.TempDir(), "do-not-delete.sock")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  sentinel,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	probed := false
	if err := PrepareControlPointerBind(bctlDir, ptrPath, leaseID, "", BorrowControlTempPrefix, func(string) bool {
		probed = true
		return true
	}); err != nil {
		t.Fatalf("PrepareControlPointerBind on spoofed regular pointer failed: %v", err)
	}
	if probed {
		t.Fatalf("PrepareControlPointerBind dialed spoofed target!")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("spoofed target sentinel was deleted or modified: %v", err)
	}

	// Case C: RemoveControlPointerIfMatches preserves a newer pointer.
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  "/tmp/ds-bctl-newer/c.sock",
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	RemoveControlPointerIfMatches(bctlDir, ptrPath, "/tmp/ds-bctl-older/c.sock")
	if _, err := os.Stat(ptrPath); err != nil {
		t.Fatalf("RemoveControlPointerIfMatches deleted newer pointer: %v", err)
	}
	RemoveControlPointerIfMatches(bctlDir, ptrPath, "/tmp/ds-bctl-newer/c.sock")
	if _, err := os.Stat(bctlDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty bctl dir not removed after matching cleanup: %v", err)
	}

	// Case D: ReadAndReapLeases reaps orphan ctl/*.json pointers + validated /tmp/ds-ctl-* dirs
	// without deleting arbitrary targets referenced by spoofed pointers.
	ctlDir := ControlSocketDir(stateDir)
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(LeasesDir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	orphanTmp, orphanSock, orphanLn := bindTempControlUnixSocket(t, ControlTempPrefix)
	_ = orphanLn.Close()
	if err := WriteControlPointerAtomic(ctlDir, "sl-orphan1111111111.json", ControlPointer{
		Socket:  orphanSock,
		LeaseID: "sl-orphan1111111111",
	}); err != nil {
		t.Fatal(err)
	}
	if err := WriteControlPointerAtomic(ctlDir, "sl-spoof2222222222.json", ControlPointer{
		Socket:  sentinel,
		LeaseID: "sl-spoof2222222222",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAndReapLeases(stateDir, time.Now(), func(int) bool { return false }, true); err != nil {
		t.Fatalf("ReadAndReapLeases: %v", err)
	}
	if _, err := os.Lstat(orphanTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan /tmp/ds-ctl-* dir not reaped: %v", err)
	}
	if _, err := os.Lstat(ctlDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty ctl dir not removed after reap: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("reaper deleted arbitrary sentinel target: %v", err)
	}
}
