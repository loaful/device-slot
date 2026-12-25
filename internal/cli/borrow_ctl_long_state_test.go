package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
)

func makeLongCLIStateDir(t *testing.T, label string, targetLen int) string {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, label)
	for len(dir) < targetLen {
		rem := targetLen - len(dir) - 1
		if rem <= 0 {
			break
		}
		seg := "device-slot-preview-long-state"
		if rem < len(seg) {
			seg = strings.Repeat("s", rem)
		}
		dir = filepath.Join(dir, seg)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBorrowHoldAndLendAcceptWithLongStateDir(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-LONG-STATE", "OTHER-PHONE", map[string]string{
		"ro.product.model": "Pixel_9",
	})

	// Both provider and caller use ~95-byte stateDirs reproducing macOS
	// $TMPDIR/device-slot-preview.XXXXXXXX where raw <stateDir>/{bctl,ctl}/<lease>.sock > 103 bytes.
	provState := makeLongCLIStateDir(t, "prov-preview", 95)
	provHome := t.TempDir()
	callState := makeLongCLIStateDir(t, "call-preview", 95)
	callHome := t.TempDir()

	if len(filepath.Join(borrowControlDir(callState), "sl-0123456789abcdef.sock")) <= 103 {
		t.Fatalf("test setup: raw bctl path unexpectedly <= 103 bytes")
	}
	if len(filepath.Join(store.ControlSocketDir(provState), "sl-0123456789abcdef.sock")) <= 103 {
		t.Fatalf("test setup: raw ctl path unexpectedly <= 103 bytes")
	}

	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}
	provEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": provState,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  provHome,
	}
	callEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": callState,
		"HOME":                  callHome,
	}
	provADB := borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		"USB-LONG-STATE": {Serial: "USB-LONG-STATE", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "21"}},
	}}

	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	borrowDone := make(chan int, 1)
	go func() {
		defer outW.Close()
		defer errW.Close()
		code := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "--broker", brokerURL, "--ttl", "2m", "--hold"},
			Getenv:  func(k string) string { return callEnv[k] },
			Environ: func() []string { return nil },
			Home:    callHome,
			Cwd:     callHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW},
		})
		borrowDone <- code
	}()

	errBr := bufio.NewReader(errR)
	linkLine, err := errBr.ReadString('\n')
	if err != nil {
		t.Fatalf("read lend_link: %v", err)
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
		t.Fatalf("parse lend_link: %v", err)
	}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, errBr)
	}()

	provDone := make(chan struct {
		code int
		out  string
	}, 1)
	go func() {
		var pOut bytes.Buffer
		c := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept"},
			Getenv:  func(k string) string { return provEnv[k] },
			Environ: func() []string { return nil },
			Home:    provHome,
			Cwd:     provHome,
			ADB:     provADB,
			LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-LONG-STATE", Rights: lend.RightsDebug, TTL: 90 * time.Second}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &pOut, Err: &bytes.Buffer{}},
		})
		provDone <- struct {
			code int
			out  string
		}{code: c, out: pOut.String()}
	}()

	holdLine, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow --hold output: %v", err)
	}
	var holdEnv struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal([]byte(holdLine), &holdEnv); err != nil || !holdEnv.OK {
		t.Fatalf("parse borrow --hold output %q: %v", holdLine, err)
	}
	info := holdEnv.Data
	if !strings.HasPrefix(info.ControlSocket, "/tmp/ds-bctl-") || !strings.HasSuffix(info.ControlSocket, "/c.sock") {
		t.Fatalf("borrow ControlSocket = %q, want /tmp/ds-bctl-*/c.sock", info.ControlSocket)
	}
	bctlTmpDir := filepath.Dir(info.ControlSocket)

	// Provider `lend status` resolves the live decoupled /tmp/ds-ctl-*/c.sock control socket.
	var statusOut bytes.Buffer
	statusCode := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "status"},
		Getenv:  func(k string) string { return provEnv[k] },
		Environ: func() []string { return nil },
		Home:    provHome,
		Cwd:     provHome,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &statusOut, Err: &bytes.Buffer{}},
	})
	if statusCode != 0 {
		t.Fatalf("lend status exit %d: %s", statusCode, statusOut.String())
	}
	var stEnv struct {
		OK   bool             `json:"ok"`
		Data lendStatusOutput `json:"data"`
	}
	if err := json.Unmarshal(statusOut.Bytes(), &stEnv); err != nil || !stEnv.OK || len(stEnv.Data.Active) != 1 {
		t.Fatalf("unexpected lend status: %s", statusOut.String())
	}
	provCtlSock := stEnv.Data.Active[0].ControlSocket
	if !strings.HasPrefix(provCtlSock, "/tmp/ds-ctl-") || !strings.HasSuffix(provCtlSock, "/c.sock") {
		t.Fatalf("provider ControlSocket = %q, want /tmp/ds-ctl-*/c.sock", provCtlSock)
	}
	ctlTmpDir := filepath.Dir(provCtlSock)

	// `borrow release --dry-run` resolves the decoupled bctl socket cleanly.
	var dryOut bytes.Buffer
	dryCode := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "borrow", "release", "--dry-run", "--lease", info.DeviceSlotLease},
		Getenv:  func(k string) string { return callEnv[k] },
		Environ: func() []string { return nil },
		Home:    callHome,
		Cwd:     callHome,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &dryOut, Err: &bytes.Buffer{}},
	})
	if dryCode != 0 || !strings.Contains(dryOut.String(), info.ControlSocket) {
		t.Fatalf("borrow release --dry-run = (%d, %s)", dryCode, dryOut.String())
	}

	// Real `borrow release` tears down both sides cleanly.
	var relOut bytes.Buffer
	relCode := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "borrow", "release", "--lease", info.DeviceSlotLease},
		Getenv:  func(k string) string { return callEnv[k] },
		Environ: func() []string { return nil },
		Home:    callHome,
		Cwd:     callHome,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &relOut, Err: &bytes.Buffer{}},
	})
	if relCode != 0 || !strings.Contains(relOut.String(), `"released":true`) || !strings.Contains(relOut.String(), `"confirmed":true`) {
		t.Fatalf("borrow release = (%d, %s)", relCode, relOut.String())
	}
	if bc := <-borrowDone; bc != 0 {
		t.Fatalf("borrow --hold exit %d, want 0", bc)
	}
	<-stderrDone
	pr := <-provDone
	if pr.code != 0 || !strings.Contains(pr.out, `"terminal_cause":"caller_released"`) {
		t.Fatalf("provider lend accept = (%d, %s)", pr.code, pr.out)
	}

	// Zero leftover files or dirs in stateDir/{bctl,ctl} OR /tmp/ds-{bctl,ctl}-*!
	if _, err := os.Lstat(bctlTmpDir); !os.IsNotExist(err) {
		t.Fatalf("leftover caller /tmp/ds-bctl-* dir: %s (err=%v)", bctlTmpDir, err)
	}
	if _, err := os.Lstat(borrowControlDir(callState)); !os.IsNotExist(err) {
		t.Fatalf("leftover caller bctl dir: %v", err)
	}
	if _, err := os.Lstat(ctlTmpDir); !os.IsNotExist(err) {
		t.Fatalf("leftover provider /tmp/ds-ctl-* dir: %s (err=%v)", ctlTmpDir, err)
	}
	if _, err := os.Lstat(store.ControlSocketDir(provState)); !os.IsNotExist(err) {
		t.Fatalf("leftover provider ctl dir: %v", err)
	}
}

func TestScreenUIBorrowHoldOnLongStateDir(t *testing.T) {
	longState := makeLongCLIStateDir(t, "screen-ui-preview", 95)
	leaseID := "sl-0123456789abcdef"
	if len(filepath.Join(borrowControlDir(longState), leaseID+".sock")) <= 103 {
		t.Fatalf("test setup: raw bctl path unexpectedly <= 103 bytes")
	}

	sock := startBorrowLayoutScreenSock(t, leaseID, screen.RightsInteract)
	var released atomic.Bool
	bctlSrv, err := startBorrowControlServer(longState, leaseID, borrowControlStatus{
		Serial:       "R5CT",
		ExpiresUnix:  time.Now().Add(20 * time.Minute).Unix(),
		ScreenSocket: sock.path,
	}, func() bool {
		released.Store(true)
		sock.stop()
		return true
	})
	if err != nil {
		t.Fatalf("startBorrowControlServer on %d-byte stateDir failed: %v", len(longState), err)
	}
	bctlTmpDir := filepath.Dir(bctlSrv.SocketPath())

	// 1. `screen ui --socket` alone binds countdown + release via decoupled bctl on ~95-byte stateDir.
	uiBySock := runScreenUIWithEnv(t, longState, map[string]string{"DEVICE_SLOT_STATE_DIR": longState}, "--socket", sock.path)
	if l := uiBySock.doc.Data.Lease; l == nil || l.Kind != screenUILeaseBorrow || l.LeaseID != leaseID || l.Note != "" {
		t.Fatalf("screen ui --socket on long stateDir did not bind borrow lease: %+v", uiBySock.doc.Data.Lease)
	}
	c1 := newUIClient(t, uiBySock.doc.Data)
	if st := c1.state(); st.Lease == nil || !st.Lease.Release || st.Lease.ExpiresUnix == 0 {
		t.Fatalf("screen ui --socket state = %+v, want countdown + release", st)
	}
	// Both UIs will exit once the second UI triggers release below.

	// 2. `screen ui --lease <id>` resolves screen.sock via decoupled bctl and releases through /api/release.
	uiByLease := runScreenUIWithEnv(t, longState, map[string]string{"DEVICE_SLOT_STATE_DIR": longState}, "--lease", leaseID)
	if !uiByLease.doc.OK || uiByLease.doc.Data.Socket != sock.path {
		t.Fatalf("screen ui --lease on long stateDir: %+v (stderr=%q)", uiByLease.doc, uiByLease.errBuf.String())
	}
	if l := uiByLease.doc.Data.Lease; l == nil || l.Kind != screenUILeaseBorrow || l.LeaseID != leaseID {
		t.Fatalf("screen ui --lease did not bind borrow lease: %+v", uiByLease.doc.Data.Lease)
	}
	c2 := newUIClient(t, uiByLease.doc.Data)
	if code, body := c2.do(http.MethodPost, "/api/release", "{}"); code != http.StatusOK {
		t.Fatalf("POST /api/release via long-state bctl = %d %s", code, body)
	}
	if !released.Load() {
		t.Fatalf("bctl release callback was not invoked")
	}
	if got := uiByLease.wait(t); got != 0 {
		t.Fatalf("uiByLease exit %d", got)
	}
	if got := uiBySock.wait(t); got != 0 {
		t.Fatalf("uiBySock exit %d", got)
	}

	if err := bctlSrv.Close(); err != nil {
		t.Fatalf("bctlSrv.Close: %v", err)
	}
	if _, err := os.Lstat(bctlTmpDir); !os.IsNotExist(err) {
		t.Fatalf("leftover /tmp/ds-bctl-* dir after Close: %s (err=%v)", bctlTmpDir, err)
	}
	if _, err := os.Lstat(borrowControlDir(longState)); !os.IsNotExist(err) {
		t.Fatalf("leftover bctl dir after Close: %v", err)
	}
}

func TestBorrowControlSecurityAndStaleCleanup(t *testing.T) {
	longState := makeLongCLIStateDir(t, "bctl-sec", 95)
	leaseID := "sl-sec0123456789abc"
	bctlDir := borrowControlDir(longState)
	if err := os.MkdirAll(bctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ptrPath := borrowControlPointerFile(longState, leaseID)

	// Start an attacker socket outside /tmp/ds-bctl-* to prove it is NEVER dialed or deleted.
	evilSock := filepath.Join("/tmp", "ds-evil-bctl-"+leaseID+".sock")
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

	runRelease := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := Execute(BuildFor("device-slot"), Process{
			Argv0: "device-slot",
			Args:  append([]string{"--json", "borrow", "release", "--lease", leaseID}, args...),
			Getenv: func(k string) string {
				if k == "DEVICE_SLOT_STATE_DIR" {
					return longState
				}
				return ""
			},
			Environ: func() []string { return nil },
			Home:    t.TempDir(),
			Cwd:     t.TempDir(),
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		})
		return code, out.String()
	}

	// 1. Spoofed pointer pointing to /tmp/evil.sock fails closed and never dials evilSock.
	if err := store.WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  evilSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	if code, out := runRelease(); code != 2 || !strings.Contains(out, `"invalid_input"`) {
		t.Fatalf("spoofed borrow release = (%d, %s), want 2 invalid_input", code, out)
	}
	if evilDialed.Load() {
		t.Fatalf("spoofed pointer dialed %s!", evilSock)
	}

	// 2. Mismatched lease_id fails closed.
	if err := store.WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  "/tmp/ds-bctl-fake123/c.sock",
		LeaseID: "sl-other9999999999",
	}); err != nil {
		t.Fatal(err)
	}
	if code, out := runRelease(); code != 2 || !strings.Contains(out, `"invalid_input"`) {
		t.Fatalf("mismatched lease_id release = (%d, %s), want 2 invalid_input", code, out)
	}

	// 3. Wrong permissions (0644) fail closed on resolve.
	if err := os.Chmod(ptrPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runRelease(); code != 2 || !strings.Contains(out, `"invalid_input"`) {
		t.Fatalf("0644 pointer release = (%d, %s), want 2 invalid_input", code, out)
	}

	// 4. Symlink pointer fails closed on BOTH resolve AND startBorrowControlServer.
	symTarget := filepath.Join(t.TempDir(), "sym.json")
	if err := os.WriteFile(symTarget, []byte(`{"socket":"`+evilSock+`","lease_id":"`+leaseID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(ptrPath)
	if err := os.Symlink(symTarget, ptrPath); err != nil {
		t.Fatal(err)
	}
	if code, out := runRelease(); code != 2 || !strings.Contains(out, `"invalid_input"`) {
		t.Fatalf("symlink pointer release = (%d, %s), want 2 invalid_input", code, out)
	}
	if _, err := startBorrowControlServer(longState, leaseID, borrowControlStatus{}, func() bool { return true }); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("symlink pointer startBorrowControlServer = %v, want invalid_input", err)
	}
	_ = os.Remove(ptrPath)

	// 5. Stale/spoofed regular pointer pointing to evilSock does NOT block a fresh bind
	// AND never deletes or dials evilSock!
	if err := store.WriteControlPointerAtomic(bctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  evilSock,
		LeaseID: leaseID,
	}); err != nil {
		t.Fatal(err)
	}
	srv, err := startBorrowControlServer(longState, leaseID, borrowControlStatus{Serial: "R5CT", ExpiresUnix: time.Now().Add(time.Minute).Unix()}, func() bool { return true })
	if err != nil {
		t.Fatalf("startBorrowControlServer blocked by stale pointer: %v", err)
	}
	srvTmp := filepath.Dir(srv.SocketPath())
	if code, out := runRelease(); code != 0 || !strings.Contains(out, `"released":true`) {
		t.Fatalf("fresh borrow release after stale pointer = (%d, %s)", code, out)
	}
	_ = srv.Close()
	if evilDialed.Load() {
		t.Fatalf("fresh bind dialed spoofed socket %s!", evilSock)
	}
	if _, err := os.Stat(evilSock); err != nil {
		t.Fatalf("stale pointer cleanup deleted arbitrary socket %s: %v", evilSock, err)
	}
	if _, err := os.Lstat(srvTmp); !os.IsNotExist(err) {
		t.Fatalf("leftover /tmp/ds-bctl-* dir: %s", srvTmp)
	}
	if _, err := os.Lstat(bctlDir); !os.IsNotExist(err) {
		t.Fatalf("leftover bctl dir: %v", err)
	}
}
