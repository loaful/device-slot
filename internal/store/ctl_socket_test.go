package store

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

func makeLongStateDir(t *testing.T, targetLen int) string {
	t.Helper()
	base := t.TempDir()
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

func bindTempControlUnixSocket(t *testing.T, prefix, ownerTag string) (tmpDir, sockPath string, ln *net.UnixListener) {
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
	if ownerTag != "" {
		if err := WriteControlOwnerMarker(tmpDir, ownerTag); err != nil {
			_ = os.RemoveAll(tmpDir)
			t.Fatal(err)
		}
	}
	sockPath = filepath.Join(tmpDir, ControlSocketFilename)
	rawLn, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		t.Fatal(err)
	}
	ln = rawLn.(*net.UnixListener)
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(tmpDir)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		CleanupControlTempDir(tmpDir, sockPath)
	})
	return tmpDir, sockPath, ln
}

func testProbeDead(sockPath string) bool {
	c, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if err == nil {
		_ = c.Close()
		return false
	}
	return errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ENOENT)
}

func TestControlPointerSecurityValidation(t *testing.T) {
	stateDir := makeLongStateDir(t, 95)
	leaseID := "sl-0123456789abcdef"
	rid := "0123456789abcdef0123456789abcdef"

	if raw := filepath.Join(BorrowControlDir(stateDir), leaseID+".sock"); len(raw) <= 103 {
		t.Fatalf("test setup error: raw bctl path len=%d, want >103 (%s)", len(raw), raw)
	}

	bctlDir := BorrowControlDir(stateDir)
	if err := os.MkdirAll(bctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ptrPath := BorrowControlPointerFile(stateDir, leaseID)

	_, validSock, _ := bindTempControlUnixSocket(t, BorrowControlTempPrefix, ControlOwnerTagBorrow(leaseID))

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
		"/tmp/ds-ctl-abc/c.sock",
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
	if err := PrepareControlPointerBind(bctlDir, ptrPath, leaseID, "", BorrowControlTempPrefix, testProbeDead); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("symlink pointer bind err=%v, want invalid_input", err)
	}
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

func TestControlPointerStaleCleanupSymlinkDirAndCrossLeaseProtection(t *testing.T) {
	stateDir := makeLongStateDir(t, 95)
	leaseID := "sl-stale01234567890"
	bctlDir := BorrowControlDir(stateDir)
	ptrPath := BorrowControlPointerFile(stateDir, leaseID)

	// Case A: Real stale socket inode remaining on disk (ECONNREFUSED) is detected
	// by real probeDead and cleaned up cleanly.
	staleTmpDir, staleSock, staleLn := bindTempControlUnixSocket(t, BorrowControlTempPrefix, ControlOwnerTagBorrow(leaseID))
	staleLn.SetUnlinkOnClose(false)
	_ = staleLn.Close()
	if _, err := os.Lstat(staleSock); err != nil {
		t.Fatalf("expected stale socket inode to remain on disk: %v", err)
	}
	if err := os.MkdirAll(bctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), ControlPointer{
		Socket:  staleSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := PrepareControlPointerBind(bctlDir, ptrPath, leaseID, "", BorrowControlTempPrefix, testProbeDead); err != nil {
		t.Fatalf("PrepareControlPointerBind on ECONNREFUSED stale socket failed: %v", err)
	}
	if _, err := os.Lstat(ptrPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale pointer file not removed: %v", err)
	}
	if _, err := os.Lstat(staleTmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale /tmp/ds-bctl-* dir not removed: %v", err)
	}

	// Case B: Spoofed pointer pointing to an arbitrary file NEVER deletes or dials it,
	// and does not block a fresh bind.
	sentinel := filepath.Join(t.TempDir(), "do-not-delete.sock")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o600); err != nil {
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

	// Case C: Cross-lease spoofing inside /tmp/ds-ctl-* (pointer for sl-attacker
	// pointing at live sl-victim's valid /tmp/ds-ctl-*/c.sock): MUST fail resolve
	// AND MUST NEVER delete sl-victim's socket or temp dir on reap/cleanup!
	ctlDir := ControlSocketDir(stateDir)
	victimID := "sl-victim0000000001"
	attackerID := "sl-attack0000000002"
	victimTmp, victimSock, _ := bindTempControlUnixSocket(t, ControlTempPrefix, ControlOwnerTagLease(victimID))
	if err := WriteControlPointerAtomic(ctlDir, attackerID+".json", ControlPointer{
		Socket:  victimSock,
		LeaseID: attackerID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLeaseControlSocket(stateDir, attackerID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("cross-lease spoofed pointer resolved with err=%v, want invalid_input", err)
	}
	_ = RemoveLeaseControlSocket(stateDir, attackerID)
	if _, err := os.Lstat(victimSock); err != nil {
		t.Fatalf("cross-lease cleanup deleted victim socket %s: %v", victimSock, err)
	}
	if _, err := os.Lstat(victimTmp); err != nil {
		t.Fatalf("cross-lease cleanup deleted victim temp dir %s: %v", victimTmp, err)
	}

	// Case D: Symlinked <stateDir>/ctl directory MUST NEVER be followed by
	// RemoveLeaseControlSocket or ReadAndReapLeases!
	symState := makeLongStateDir(t, 95)
	foreignDir := t.TempDir()
	foreignFile := filepath.Join(foreignDir, "sl-precious00000001.json")
	if err := os.WriteFile(foreignFile, []byte(`{"important":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreignDir, ControlSocketDir(symState)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(LeasesDir(symState), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = RemoveLeaseControlSocket(symState, "sl-precious00000001")
	if _, err := ReadAndReapLeases(symState, time.Now(), func(int) bool { return false }, true); err != nil {
		t.Fatalf("ReadAndReapLeases on symlinked ctl dir: %v", err)
	}
	if _, err := os.Stat(foreignFile); err != nil {
		t.Fatalf("symlinked ctl dir cleanup deleted foreign file %s: %v", foreignFile, err)
	}

	// Case E: SweepStaleControlPointers cleans dead ECONNREFUSED bctl pointers
	// while preserving live ones.
	liveID := "sl-live000000000001"
	deadID := "sl-dead000000000002"
	liveTmp, liveSock, _ := bindTempControlUnixSocket(t, BorrowControlTempPrefix, ControlOwnerTagBorrow(liveID))
	deadTmp, deadSock, deadLn := bindTempControlUnixSocket(t, BorrowControlTempPrefix, ControlOwnerTagBorrow(deadID))
	deadLn.SetUnlinkOnClose(false)
	_ = deadLn.Close()
	if err := WriteControlPointerAtomic(bctlDir, liveID+".json", ControlPointer{Socket: liveSock, LeaseID: liveID}); err != nil {
		t.Fatal(err)
	}
	if err := WriteControlPointerAtomic(bctlDir, deadID+".json", ControlPointer{Socket: deadSock, LeaseID: deadID}); err != nil {
		t.Fatal(err)
	}
	SweepStaleControlPointers(bctlDir, "", "", BorrowControlTempPrefix, false, testProbeDead)
	if _, err := os.Lstat(deadTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead bctl temp dir not swept: %v", err)
	}
	if _, err := os.Lstat(BorrowControlPointerFile(stateDir, deadID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead bctl pointer not swept: %v", err)
	}
	if _, err := os.Lstat(liveTmp); err != nil {
		t.Fatalf("live bctl temp dir was swept: %v", err)
	}
	if _, err := os.Lstat(BorrowControlPointerFile(stateDir, liveID)); err != nil {
		t.Fatalf("live bctl pointer was swept: %v", err)
	}

	// Case F: Legacy pre-v0.7.1 direct .sock fallback works ONLY when .json does not exist.
	shortState, err := os.MkdirTemp("/tmp", "ds-leg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortState) })
	legCtlDir := ControlSocketDir(shortState)
	if err := os.MkdirAll(legCtlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legID := "sl-legacy0000000001"
	legSock := LeaseControlSocket(shortState, legID)
	legLn, err := net.Listen("unix", legSock)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(legSock, 0o600)
	t.Cleanup(func() { _ = legLn.Close() })
	gotLeg, err := ResolveLeaseControlSocket(shortState, legID)
	if err != nil || gotLeg != legSock {
		t.Fatalf("legacy fallback ResolveLeaseControlSocket = (%q, %v), want (%q, nil)", gotLeg, err, legSock)
	}
	// If a spoofed .json pointer exists alongside legacy .sock, NEVER fall back!
	if err := WriteControlPointerAtomic(legCtlDir, legID+".json", ControlPointer{Socket: sentinel, LeaseID: legID}); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLeaseControlSocket(shortState, legID); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("spoofed .json fell back to legacy .sock! err=%v", err)
	}
}
