package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
)

// liveScreenServe runs a hermetic `screen serve --serial emulator-5554` under
// a real local lease (fake upstream adb, temp state root).
type liveScreenServe struct {
	dir     string
	leaseID string
	fence   uint64
	socket  string
	done    chan int
	errBuf  *bytes.Buffer
}

func startLiveScreenServe(t *testing.T, owner string) *liveScreenServe {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-uil-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	pr, pw := io.Pipe()
	s := &liveScreenServe{dir: dir, done: make(chan int, 1), errBuf: &bytes.Buffer{}}
	go func() {
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": dir, "PATH": "/usr/bin:/bin"}
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"screen", "serve", "--serial", "emulator-5554", "--owner", owner, "--json"},
			Getenv:  func(k string) string { return envMap[k] },
			Home:    dir,
			Cwd:     dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: s.errBuf},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel_Phone"}},
			}},
			IOS:            fakeEmptyIOSClient{},
			Proc:           proc.OS{},
			UpstreamDialer: fakeUp.dialer(),
		})
		_ = pw.Close()
		s.done <- code
	}()
	var doc struct {
		OK   bool `json:"ok"`
		Data struct {
			LeaseID string `json:"lease_id"`
			Fence   uint64 `json:"fence"`
			Socket  string `json:"socket"`
		} `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&doc); err != nil || !doc.OK {
		t.Fatalf("screen serve startup: %v %+v (stderr=%q)", err, doc, s.errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	s.leaseID, s.fence, s.socket = doc.Data.LeaseID, doc.Data.Fence, doc.Data.Socket
	t.Cleanup(func() {
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
		}
	})
	return s
}

func runScreenUIWithEnv(t *testing.T, dir string, envMap map[string]string, args ...string) *screenUIRun {
	t.Helper()
	pr, pw := io.Pipe()
	r := &screenUIRun{code: make(chan int, 1), errBuf: &bytes.Buffer{}}
	go func() {
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    append([]string{"screen", "ui", "--json", "--no-open"}, args...),
			Getenv:  func(k string) string { return envMap[k] },
			Home:    dir,
			Cwd:     dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: r.errBuf},
			Proc:    proc.OS{},
		})
		_ = pw.Close()
		r.code <- code
	}()
	if err := json.NewDecoder(pr).Decode(&r.doc); err != nil {
		t.Fatalf("decode screen ui envelope: %v (stderr=%q)", err, r.errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	return r
}

// uiClient is a same-origin page stand-in for the loopback API.
type uiClient struct {
	t      *testing.T
	origin string
	token  string
}

func newUIClient(t *testing.T, info screenUIInfo) *uiClient {
	t.Helper()
	m := bootURLRe.FindStringSubmatch(info.URL)
	if m == nil {
		t.Fatalf("no boot URL in %+v", info)
	}
	c := &uiClient{t: t, origin: info.Origin}
	code, body := c.do(http.MethodPost, "/api/session", `{"boot":"`+m[1]+`"}`)
	var sess struct {
		Token string `json:"token"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &sess) != nil || sess.Token == "" {
		t.Fatalf("session exchange: %d %s", code, body)
	}
	c.token = sess.Token
	return c
}

func (c *uiClient) do(method, path, body string) (int, []byte) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.origin+path, strings.NewReader(body))
	req.Header.Set("Origin", c.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set(screenui.HeaderSessionToken, c.token)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (c *uiClient) state() screenui.StateView {
	c.t.Helper()
	code, b := c.do(http.MethodGet, "/api/state", "")
	var st screenui.StateView
	if code != http.StatusOK || json.Unmarshal(b, &st) != nil {
		c.t.Fatalf("state: %d %s", code, b)
	}
	return st
}

func TestScreenUIReleasesBoundLocalLease(t *testing.T) {
	serve := startLiveScreenServe(t, "ui-owner")
	ui := runScreenUIWithEnv(t, serve.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": serve.dir, "PATH": "/usr/bin:/bin"},
		"--serial", "emulator-5554", "--owner", "ui-owner")
	lease := ui.doc.Data.Lease
	if !ui.doc.OK || lease == nil || lease.Kind != screenUILeaseLocal || lease.LeaseID != serve.leaseID || lease.Note != "" {
		t.Fatalf("screen ui did not bind the local lease: %+v", ui.doc)
	}
	c := newUIClient(t, ui.doc.Data)
	st := c.state()
	if st.Lease == nil || !st.Lease.Release || st.Lease.LeaseID != serve.leaseID || st.Lease.ExpiresUnix <= st.NowUnix {
		t.Fatalf("state does not show a releasable lease with a future deadline: %+v", st)
	}

	code, b := c.do(http.MethodPost, "/api/release", "{}")
	if code != http.StatusOK {
		t.Fatalf("release: %d %s", code, b)
	}
	select {
	case got := <-serve.done:
		if got != 0 {
			t.Fatalf("screen serve exited %d after release (stderr=%q)", got, serve.errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("screen serve kept running after the page released its lease")
	}
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exited %d after release, want 0", got)
	}
	if _, err := os.Stat(filepath.Join(serve.dir, "leases", "emulator-5554.json")); !os.IsNotExist(err) {
		t.Fatalf("lease file survived release: %v", err)
	}
}

func TestScreenUIDoesNotOfferReleaseToAnotherOwner(t *testing.T) {
	serve := startLiveScreenServe(t, "holder")
	ui := runScreenUIWithEnv(t, serve.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": serve.dir, "DEVICE_SLOT_OWNER": "someone-else", "PATH": "/usr/bin:/bin"},
		"--serial", "emulator-5554")
	lease := ui.doc.Data.Lease
	if lease == nil || lease.Note == "" {
		t.Fatalf("expected a bound lease with a no-release note: %+v", ui.doc)
	}
	c := newUIClient(t, ui.doc.Data)
	st := c.state()
	if st.Lease == nil || st.Lease.Release || st.Lease.Note == "" || st.Lease.ExpiresUnix == 0 {
		t.Fatalf("state for another owner's lease: %+v", st)
	}
	if code, b := c.do(http.MethodPost, "/api/release", "{}"); code != http.StatusConflict {
		t.Fatalf("release by another owner: %d %s", code, b)
	}
	if _, err := os.Stat(serve.socket); err != nil {
		t.Fatalf("screen.sock vanished after a refused release: %v", err)
	}
	// Ending the screen session ends the page bridge too.
	if err := requestLeaseRevoke(serve); err != nil {
		t.Fatal(err)
	}
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exited %d after its session ended", got)
	}
}

func TestScreenUIBindsOnlyProvenSockets(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsInteract)
	// --socket plus an unrelated DEVICE_SLOT_LEASE: no lease is bound.
	ui := runScreenUIWithEnv(t, sock.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": sock.dir, "DEVICE_SLOT_LEASE": "sl-unrelated"},
		"--socket", sock.path)
	if ui.doc.Data.Lease != nil {
		t.Fatalf("bound an unproven lease: %+v", ui.doc.Data.Lease)
	}
	c := newUIClient(t, ui.doc.Data)
	if st := c.state(); st.Lease != nil {
		t.Fatalf("state shows an unproven lease: %+v", st)
	}
	sock.stop()
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exit %d", got)
	}
}

func TestBorrowControlStatusBindsHoldScreenSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ds-bst-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	screenSock := filepath.Join(dir, "brw", "screen.sock")
	expires := time.Now().Add(20 * time.Minute).Truncate(time.Second)
	released := make(chan struct{}, 1)
	var linkMu sync.Mutex
	link := lend.LinkStatus{State: "live", Path: "direct_p2p", Epoch: 1, RTTMs: 31}
	srv, err := startBorrowControlServer(dir, "brw-lease1", borrowControlStatus{
		Serial: "R5CT", ExpiresUnix: expires.Unix(), ScreenSocket: screenSock,
		linkFn: func() lend.LinkStatus { linkMu.Lock(); defer linkMu.Unlock(); return link },
	}, func() bool {
		released <- struct{}{}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	st, err := requestBorrowControlStatus(context.Background(), dir, "brw-lease1")
	if err != nil || st.LeaseID != "brw-lease1" || st.ExpiresUnix != expires.Unix() || st.ScreenSocket != screenSock || st.Serial != "R5CT" {
		t.Fatalf("status = %+v, %v", st, err)
	}
	// The live zero-secret link telemetry is read at each status call.
	if st.Link == nil || *st.Link != link {
		t.Fatalf("status link = %+v, want %+v", st.Link, link)
	}
	linkMu.Lock()
	link = lend.LinkStatus{State: "reconnecting", Path: "relay", Epoch: 2, Reconnects: 1}
	linkMu.Unlock()
	if st, err := requestBorrowControlStatus(context.Background(), dir, "brw-lease1"); err != nil || st.Link == nil || *st.Link != link {
		t.Fatalf("status link after a reconnect = %+v, %v", st.Link, err)
	}
	if _, err := requestBorrowControlStatus(context.Background(), dir, "brw-other"); envelope.As(err).Code != envelope.CodeNotFound {
		t.Fatalf("status of an unknown hold: %v", err)
	}

	env := &registry.Env{
		Program: registry.DefaultProgram,
		Getenv: func(k string) string {
			return map[string]string{"DEVICE_SLOT_STATE_DIR": dir, "DEVICE_SLOT_LEASE": "brw-lease1"}[k]
		},
		Home: dir,
	}
	in := registry.Input{}
	if got := resolveScreenUILease(env, in, filepath.Join(dir, "other.sock"), screen.RightsInteract); got != nil {
		t.Fatalf("bound a socket the hold does not serve: %+v", got)
	}
	lease := resolveScreenUILease(env, in, screenSock, screen.RightsInteract)
	if lease == nil || lease.Kind != screenUILeaseBorrow || lease.Serial != "R5CT" || lease.release == nil {
		t.Fatalf("borrow binding = %+v", lease)
	}
	if l, ok := lease.read(); !ok || !l.ExpiresAt.Equal(expires) {
		t.Fatalf("borrow lease read = %+v %v", l, ok)
	}
	if err := lease.release(context.Background()); err != nil {
		t.Fatalf("borrow release: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("release never reached the hold's control socket")
	}
}

// requestLeaseRevoke ends a live screen serve the way a takeover would.
func requestLeaseRevoke(s *liveScreenServe) error {
	return adbadapter.RequestControlRevoke(context.Background(), s.dir, s.leaseID, s.fence, envelope.CodePreempted)
}

// startBorrowHoldStub binds a bctl control socket that reports sock as its
// screen.sock and runs onRelease like a borrow --hold teardown would.
func startBorrowHoldStub(t *testing.T, stateDir, leaseID, sock string, onRelease func() bool) {
	t.Helper()
	srv, err := startBorrowControlServer(stateDir, leaseID, borrowControlStatus{
		Serial: "R5CT", ExpiresUnix: time.Now().Add(20 * time.Minute).Unix(), ScreenSocket: sock,
	}, onRelease)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
}

// A release ends the screen session, so screen.sock vanishes and screen ui
// shuts its server down while the release request is still in flight; the
// page must still get the release result.
func TestScreenUIReleaseSurvivesItsOwnSessionTeardown(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsInteract)
	released := make(chan struct{})
	startBorrowHoldStub(t, sock.dir, "brw-slow1", sock.path, func() bool {
		sock.stop() // the screen session ends first ...
		time.Sleep(1500 * time.Millisecond)
		close(released) // ... and the owner confirms only after teardown.
		return true
	})
	ui := runScreenUIWithEnv(t, sock.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": sock.dir, "DEVICE_SLOT_LEASE": "brw-slow1"},
		"--socket", sock.path)
	if l := ui.doc.Data.Lease; l == nil || l.Kind != screenUILeaseBorrow || l.Note != "" {
		t.Fatalf("borrow lease not bound: %+v", ui.doc.Data.Lease)
	}
	c := newUIClient(t, ui.doc.Data)
	if st := c.state(); st.Lease == nil || !st.Lease.Release {
		t.Fatalf("release not offered: %+v", st)
	}
	code, b := c.do(http.MethodPost, "/api/release", "{}")
	if code != http.StatusOK {
		t.Fatalf("release during teardown: %d %s", code, b)
	}
	select {
	case <-released:
	default:
		t.Fatal("release returned before the owner confirmed")
	}
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exit %d", got)
	}
}

func TestScreenUIViewSessionOffersNoRelease(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsView)
	var calls atomic.Int32
	startBorrowHoldStub(t, sock.dir, "brw-view1", sock.path, func() bool {
		calls.Add(1)
		return true
	})
	ui := runScreenUIWithEnv(t, sock.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": sock.dir, "DEVICE_SLOT_LEASE": "brw-view1"},
		"--socket", sock.path)
	if l := ui.doc.Data.Lease; l == nil || l.Note == "" {
		t.Fatalf("view session lease = %+v, want bound with a no-release note", l)
	}
	c := newUIClient(t, ui.doc.Data)
	st := c.state()
	if st.Lease == nil || st.Lease.Release || st.Lease.ExpiresUnix == 0 || st.Lease.Note == "" {
		t.Fatalf("view session state: %+v", st)
	}
	if code, b := c.do(http.MethodPost, "/api/release", "{}"); code != http.StatusConflict {
		t.Fatalf("view session release: %d %s", code, b)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("view session reached the hold's release %d times", n)
	}
	sock.stop()
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exit %d", got)
	}
}

// --socket alone at a local lease's standard path binds that lease.
func TestScreenUIBindsLocalLeaseFromSocketPathAlone(t *testing.T) {
	serve := startLiveScreenServe(t, "path-owner")
	t.Cleanup(func() { _ = requestLeaseRevoke(serve) }) // ends serve even when an assertion fails
	ui := runScreenUIWithEnv(t, serve.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": serve.dir, "PATH": "/usr/bin:/bin"},
		"--socket", serve.socket, "--owner", "path-owner")
	if l := ui.doc.Data.Lease; l == nil || l.Kind != screenUILeaseLocal || l.LeaseID != serve.leaseID || l.Note != "" {
		t.Fatalf("socket-only screen ui did not bind the local lease: %+v", ui.doc.Data.Lease)
	}
	c := newUIClient(t, ui.doc.Data)
	if st := c.state(); st.Lease == nil || !st.Lease.Release || st.Lease.ExpiresUnix == 0 {
		t.Fatalf("socket-only state: %+v", st)
	}
	if err := requestLeaseRevoke(serve); err != nil {
		t.Fatal(err)
	}
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exit %d", got)
	}
}

// --lease alone for a borrow --hold finds the hold's screen.sock through its
// private control socket.
func TestScreenUIFindsBorrowSocketFromLeaseAlone(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsInteract)
	startBorrowHoldStub(t, sock.dir, "brw-byid1", sock.path, func() bool { return true })
	ui := runScreenUIWithEnv(t, sock.dir, map[string]string{"DEVICE_SLOT_STATE_DIR": sock.dir}, "--lease", "brw-byid1")
	if !ui.doc.OK || ui.doc.Data.Socket != sock.path {
		t.Fatalf("screen ui --lease <borrow id>: %+v (stderr=%q)", ui.doc, ui.errBuf.String())
	}
	if l := ui.doc.Data.Lease; l == nil || l.Kind != screenUILeaseBorrow || l.LeaseID != "brw-byid1" {
		t.Fatalf("borrow lease not bound: %+v", ui.doc.Data.Lease)
	}
	sock.stop()
	if got := ui.wait(t); got != 0 {
		t.Fatalf("screen ui exit %d", got)
	}
}

// startBorrowLayoutScreenSock serves a live screen.sock at the exact ephemeral
// path shape `borrow --hold` creates: `/tmp/ds-brw-*/leases/<leaseID>/screen.sock`.
func startBorrowLayoutScreenSock(t *testing.T, leaseID string, rights screen.Rights) *cliScreenSock {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-brw-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID: leaseID, Slot: "emulator-5554", Serial: "emulator-5554",
			Fence: 1, Profile: adbproto.ProfileFull, TransportID: 1,
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       fakeUp.dialer(),
		RevSocketRoot:      filepath.Join(dir, "rev"),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := screen.StartSession(context.Background(), screen.SessionConfig{Bridge: bridge, StateDir: dir, Rights: rights})
	if err != nil {
		_ = bridge.Close()
		t.Fatal(err)
	}
	srv, err := screen.StartSocketServer(screen.SocketServerConfig{Session: sess, StateDir: dir, LeaseID: leaseID})
	if err != nil {
		_ = sess.Close()
		_ = bridge.Close()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = srv.Close()
			_ = sess.Close()
			_ = bridge.Close()
		})
	}
	t.Cleanup(stop)
	return &cliScreenSock{dir: dir, path: srv.SocketPath(), stop: stop}
}

func TestLeaseIDFromBorrowSocketPath(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{"valid borrow socket", "/tmp/ds-brw-123456/leases/sl-abc123/screen.sock", "sl-abc123"},
		{"valid with redundant slashes", "/tmp/ds-brw-xyz//leases/sl-99/screen.sock", "sl-99"},
		{"empty ds-brw suffix", "/tmp/ds-brw-/leases/sl-abc/screen.sock", ""},
		{"wrong temp root", "/var/tmp/ds-brw-123/leases/sl-abc/screen.sock", ""},
		{"non-borrow prefix", "/tmp/ds-cliui-123/leases/sl-abc/screen.sock", ""},
		{"wrong subdir", "/tmp/ds-brw-123/other/sl-abc/screen.sock", ""},
		{"wrong socket filename", "/tmp/ds-brw-123/leases/sl-abc/adb.sock", ""},
		{"extra nesting", "/tmp/ds-brw-123/leases/sl-abc/sub/screen.sock", ""},
		{"invalid lease id", "/tmp/ds-brw-123/leases/bad id/screen.sock", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := leaseIDFromBorrowSocketPath(tc.path); got != tc.want {
				t.Fatalf("leaseIDFromBorrowSocketPath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
	if realTmp, err := filepath.EvalSymlinks("/tmp"); err == nil && filepath.Clean(realTmp) != "/tmp" {
		aliasPath := filepath.Join(realTmp, "ds-brw-123456", "leases", "sl-alias1", "screen.sock")
		if got := leaseIDFromBorrowSocketPath(aliasPath); got != "sl-alias1" {
			t.Fatalf("leaseIDFromBorrowSocketPath(%q) = %q, want sl-alias1", aliasPath, got)
		}
		badPrefix := filepath.Clean(realTmp) + "2/ds-brw-123456/leases/sl-alias1/screen.sock"
		if got := leaseIDFromBorrowSocketPath(badPrefix); got != "" {
			t.Fatalf("leaseIDFromBorrowSocketPath(%q) = %q, want empty", badPrefix, got)
		}
	}
}

// F11: `screen ui --socket <borrow screen.sock>` without --lease, --serial/--slot,
// or DEVICE_SLOT_LEASE/ADB_SLOT_LEASE env vars must prove and bind the same
// borrow lease (countdown + release) via bctl as passing --lease.
func TestScreenUIBindsBorrowLeaseFromSocketPathAlone(t *testing.T) {
	stateDir, err := os.MkdirTemp("/tmp", "ds-brwst-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	const leaseID = "sl-brwsolo1"
	sock := startBorrowLayoutScreenSock(t, leaseID, screen.RightsInteract)
	expires := time.Now().Add(20 * time.Minute).Truncate(time.Second)
	released := make(chan struct{}, 1)
	srv, err := startBorrowControlServer(stateDir, leaseID, borrowControlStatus{
		Serial: "R5CT", ExpiresUnix: expires.Unix(), ScreenSocket: sock.path,
	}, func() bool {
		sock.stop()
		released <- struct{}{}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Clean environment: only DEVICE_SLOT_STATE_DIR, no DEVICE_SLOT_LEASE / ADB_SLOT_LEASE.
	cleanEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}

	// First inspect the --lease baseline on the same borrow hold.
	byLease := runScreenUIWithEnv(t, stateDir, cleanEnv, "--lease", leaseID)
	if !byLease.doc.OK || byLease.doc.Data.Socket != sock.path {
		t.Fatalf("screen ui --lease baseline: %+v (stderr=%q)", byLease.doc, byLease.errBuf.String())
	}
	byLeaseClient := newUIClient(t, byLease.doc.Data)
	byLeaseState := byLeaseClient.state()

	// Now run --socket alone without --lease or lease env vars.
	bySock := runScreenUIWithEnv(t, stateDir, cleanEnv, "--socket", sock.path)
	if !bySock.doc.OK || bySock.doc.Data.Socket != sock.path {
		t.Fatalf("screen ui --socket alone: %+v (stderr=%q)", bySock.doc, bySock.errBuf.String())
	}
	gotLease := bySock.doc.Data.Lease
	wantLease := byLease.doc.Data.Lease
	if gotLease == nil || wantLease == nil {
		t.Fatalf("lease missing: bySock=%+v byLease=%+v", gotLease, wantLease)
	}
	if gotLease.Kind != screenUILeaseBorrow || gotLease.Kind != wantLease.Kind ||
		gotLease.LeaseID != leaseID || gotLease.LeaseID != wantLease.LeaseID ||
		gotLease.Serial != "R5CT" || gotLease.Serial != wantLease.Serial ||
		gotLease.Note != "" || gotLease.Note != wantLease.Note {
		t.Fatalf("bySock lease %+v != byLease lease %+v", gotLease, wantLease)
	}

	bySockClient := newUIClient(t, bySock.doc.Data)
	bySockState := bySockClient.state()
	if bySockState.Lease == nil || byLeaseState.Lease == nil {
		t.Fatalf("state lease missing: bySock=%+v byLease=%+v", bySockState.Lease, byLeaseState.Lease)
	}
	if bySockState.Lease.LeaseID != byLeaseState.Lease.LeaseID ||
		bySockState.Lease.Serial != byLeaseState.Lease.Serial ||
		bySockState.Lease.ExpiresUnix != expires.Unix() ||
		bySockState.Lease.ExpiresUnix != byLeaseState.Lease.ExpiresUnix ||
		!bySockState.Lease.Release || bySockState.Lease.Release != byLeaseState.Lease.Release {
		t.Fatalf("bySock state lease %+v != byLease state lease %+v", bySockState.Lease, byLeaseState.Lease)
	}

	// Release through the --socket-only UI must release the hold and end both UIs.
	code, body := bySockClient.do(http.MethodPost, "/api/release", "{}")
	if code != http.StatusOK {
		t.Fatalf("POST /api/release via --socket-only UI: %d %s", code, body)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("release from --socket-only UI never reached bctl")
	}
	if got := bySock.wait(t); got != 0 {
		t.Fatalf("bySock screen ui exit %d", got)
	}
	if got := byLease.wait(t); got != 0 {
		t.Fatalf("byLease screen ui exit %d", got)
	}
}

func TestScreenUIBorrowSocketAlonePreservesViewAndSecurityChecks(t *testing.T) {
	t.Run("view rights stay read-only without release", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwvw-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		sock := startBorrowLayoutScreenSock(t, "sl-brwview1", screen.RightsView)
		var calls atomic.Int32
		startBorrowHoldStub(t, stateDir, "sl-brwview1", sock.path, func() bool {
			calls.Add(1)
			return true
		})

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}, "--socket", sock.path)
		if l := ui.doc.Data.Lease; l == nil || l.Kind != screenUILeaseBorrow || l.LeaseID != "sl-brwview1" || l.Note == "" {
			t.Fatalf("view borrow --socket alone lease = %+v, want bound with no-release note", l)
		}
		c := newUIClient(t, ui.doc.Data)
		st := c.state()
		if st.Lease == nil || st.Lease.Release || st.Lease.ExpiresUnix == 0 || st.Lease.Note == "" {
			t.Fatalf("view borrow --socket alone state = %+v", st)
		}
		if code, b := c.do(http.MethodPost, "/api/release", "{}"); code != http.StatusConflict {
			t.Fatalf("view release: %d %s", code, b)
		}
		if calls.Load() != 0 {
			t.Fatalf("view release reached bctl %d times", calls.Load())
		}
		sock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})

	t.Run("spoofed ds-brw dir with same lease id is rejected", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwsp-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		realSock := startBorrowLayoutScreenSock(t, "sl-brwspoof1", screen.RightsInteract)
		fakeSock := startBorrowLayoutScreenSock(t, "sl-brwspoof1", screen.RightsInteract)
		startBorrowHoldStub(t, stateDir, "sl-brwspoof1", realSock.path, func() bool { return true })

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}, "--socket", fakeSock.path)
		if ui.doc.Data.Lease != nil {
			t.Fatalf("bound lease for spoofed ds-brw socket: %+v", ui.doc.Data.Lease)
		}
		c := newUIClient(t, ui.doc.Data)
		if st := c.state(); st.Lease != nil {
			t.Fatalf("state bound lease for spoofed socket: %+v", st.Lease)
		}
		fakeSock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})

	t.Run("unrelated DEVICE_SLOT_LEASE overrides and fails closed", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwun-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		sock := startBorrowLayoutScreenSock(t, "sl-brwreal1", screen.RightsInteract)
		startBorrowHoldStub(t, stateDir, "sl-brwreal1", sock.path, func() bool { return true })

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
			"DEVICE_SLOT_LEASE":     "sl-unrelated",
		}, "--socket", sock.path)
		if ui.doc.Data.Lease != nil {
			t.Fatalf("bound borrow lease despite unrelated DEVICE_SLOT_LEASE: %+v", ui.doc.Data.Lease)
		}
		sock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})

	t.Run("missing bctl socket stays unbound", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwmb-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		sock := startBorrowLayoutScreenSock(t, "sl-brwnobctl", screen.RightsInteract)

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}, "--socket", sock.path)
		if ui.doc.Data.Lease != nil {
			t.Fatalf("bound borrow lease without bctl socket: %+v", ui.doc.Data.Lease)
		}
		sock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})

	t.Run("malformed DEVICE_SLOT_LEASE fails closed instead of falling back", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwml-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		sock := startBorrowLayoutScreenSock(t, "sl-brwmal1", screen.RightsInteract)
		startBorrowHoldStub(t, stateDir, "sl-brwmal1", sock.path, func() bool { return true })

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
			"DEVICE_SLOT_LEASE":     "bad id with spaces",
		}, "--socket", sock.path)
		if ui.doc.Data.Lease != nil {
			t.Fatalf("bound borrow lease despite malformed DEVICE_SLOT_LEASE: %+v", ui.doc.Data.Lease)
		}
		c := newUIClient(t, ui.doc.Data)
		if st := c.state(); st.Lease != nil {
			t.Fatalf("state bound lease despite malformed DEVICE_SLOT_LEASE: %+v", st.Lease)
		}
		sock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})

	t.Run("malformed ADB_SLOT_LEASE fails closed instead of falling back", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwma-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		sock := startBorrowLayoutScreenSock(t, "sl-brwmal2", screen.RightsInteract)
		startBorrowHoldStub(t, stateDir, "sl-brwmal2", sock.path, func() bool { return true })

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
			"ADB_SLOT_LEASE":        "bad/id",
		}, "--socket", sock.path)
		if ui.doc.Data.Lease != nil {
			t.Fatalf("bound borrow lease despite malformed ADB_SLOT_LEASE: %+v", ui.doc.Data.Lease)
		}
		sock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})

	t.Run("non-existent --serial fails closed instead of falling back", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwns-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		sock := startBorrowLayoutScreenSock(t, "sl-brwser1", screen.RightsInteract)
		startBorrowHoldStub(t, stateDir, "sl-brwser1", sock.path, func() bool { return true })

		ui := runScreenUIWithEnv(t, stateDir, map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
		}, "--socket", sock.path, "--serial", "no-such-serial")
		if ui.doc.Data.Lease != nil {
			t.Fatalf("bound borrow lease despite non-existent --serial: %+v", ui.doc.Data.Lease)
		}
		c := newUIClient(t, ui.doc.Data)
		if st := c.state(); st.Lease != nil {
			t.Fatalf("state bound lease despite non-existent --serial: %+v", st.Lease)
		}
		sock.stop()
		if got := ui.wait(t); got != 0 {
			t.Fatalf("screen ui exit %d", got)
		}
	})
}

func runScreenUIWithEnvAndCwd(t *testing.T, home, cwd string, envMap map[string]string, args ...string) *screenUIRun {
	t.Helper()
	pr, pw := io.Pipe()
	r := &screenUIRun{code: make(chan int, 1), errBuf: &bytes.Buffer{}}
	go func() {
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    append([]string{"screen", "ui", "--json", "--no-open"}, args...),
			Getenv:  func(k string) string { return envMap[k] },
			Home:    home,
			Cwd:     cwd,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: r.errBuf},
			Proc:    proc.OS{},
		})
		_ = pw.Close()
		r.code <- code
	}()
	if err := json.NewDecoder(pr).Decode(&r.doc); err != nil {
		t.Fatalf("decode screen ui envelope: %v (stderr=%q)", err, r.errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	return r
}

// S3-F1: relative --socket / DEVICE_SLOT_SCREEN_SOCKET and the OS /tmp symlink
// alias (macOS /private/tmp) must bind the same borrow lease via bctl without
// weakening spoof rejection.
func TestScreenUIBorrowSocketRelativeAndTmpAlias(t *testing.T) {
	t.Run("relative --socket and DEVICE_SLOT_SCREEN_SOCKET bind borrow lease", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwrel-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		const leaseID = "sl-brwrel1"
		sock := startBorrowLayoutScreenSock(t, leaseID, screen.RightsInteract)
		expires := time.Now().Add(20 * time.Minute).Truncate(time.Second)
		released := make(chan struct{}, 1)
		srv, err := startBorrowControlServer(stateDir, leaseID, borrowControlStatus{
			Serial: "R5CT", ExpiresUnix: expires.Unix(), ScreenSocket: sock.path,
		}, func() bool {
			sock.stop()
			released <- struct{}{}
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		// Use the EvalSymlinks-resolved cwd (on macOS `/private/tmp/ds-brw-.../leases/<id>`),
		// matching what os.Getwd() returns inside a borrow socket directory.
		cwd, err := filepath.EvalSymlinks(filepath.Dir(sock.path))
		if err != nil {
			cwd = filepath.Dir(sock.path)
		}

		uiFlag := runScreenUIWithEnvAndCwd(t, stateDir, cwd, map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
		}, "--socket", "screen.sock")
		if !uiFlag.doc.OK || uiFlag.doc.Data.Lease == nil || uiFlag.doc.Data.Lease.Kind != screenUILeaseBorrow ||
			uiFlag.doc.Data.Lease.LeaseID != leaseID || uiFlag.doc.Data.Lease.Note != "" {
			t.Fatalf("relative --socket did not bind borrow lease: %+v", uiFlag.doc)
		}
		cFlag := newUIClient(t, uiFlag.doc.Data)
		if st := cFlag.state(); st.Lease == nil || !st.Lease.Release || st.Lease.ExpiresUnix != expires.Unix() {
			t.Fatalf("relative --socket state = %+v", st.Lease)
		}

		uiEnv := runScreenUIWithEnvAndCwd(t, stateDir, cwd, map[string]string{
			"DEVICE_SLOT_STATE_DIR":     stateDir,
			"DEVICE_SLOT_SCREEN_SOCKET": "screen.sock",
		})
		if !uiEnv.doc.OK || uiEnv.doc.Data.Lease == nil || uiEnv.doc.Data.Lease.Kind != screenUILeaseBorrow ||
			uiEnv.doc.Data.Lease.LeaseID != leaseID || uiEnv.doc.Data.Lease.Note != "" {
			t.Fatalf("relative DEVICE_SLOT_SCREEN_SOCKET did not bind borrow lease: %+v", uiEnv.doc)
		}
		cEnv := newUIClient(t, uiEnv.doc.Data)
		if st := cEnv.state(); st.Lease == nil || !st.Lease.Release || st.Lease.ExpiresUnix != expires.Unix() {
			t.Fatalf("relative DEVICE_SLOT_SCREEN_SOCKET state = %+v", st.Lease)
		}
		if code, body := cEnv.do(http.MethodPost, "/api/release", "{}"); code != http.StatusOK {
			t.Fatalf("release via relative DEVICE_SLOT_SCREEN_SOCKET: %d %s", code, body)
		}
		select {
		case <-released:
		case <-time.After(5 * time.Second):
			t.Fatal("release never reached bctl")
		}
		if got := uiEnv.wait(t); got != 0 {
			t.Fatalf("uiEnv exit %d", got)
		}
		if got := uiFlag.wait(t); got != 0 {
			t.Fatalf("uiFlag exit %d", got)
		}
	})

	t.Run("OS /tmp symlink alias binds real borrow socket and rejects spoofed dir", func(t *testing.T) {
		realTmp, err := filepath.EvalSymlinks("/tmp")
		if err != nil || filepath.Clean(realTmp) == "/tmp" {
			t.Skip("/tmp is not a symlink alias on this platform")
		}
		stateDir, err := os.MkdirTemp("/tmp", "ds-brwal-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		const leaseID = "sl-brwalias1"
		realSock := startBorrowLayoutScreenSock(t, leaseID, screen.RightsInteract)
		fakeSock := startBorrowLayoutScreenSock(t, leaseID, screen.RightsInteract)
		expires := time.Now().Add(20 * time.Minute).Truncate(time.Second)
		released := make(chan struct{}, 1)
		srv, err := startBorrowControlServer(stateDir, leaseID, borrowControlStatus{
			Serial: "R5CT", ExpiresUnix: expires.Unix(), ScreenSocket: realSock.path,
		}, func() bool {
			realSock.stop()
			released <- struct{}{}
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		toAlias := func(p string) string {
			rest, ok := strings.CutPrefix(filepath.Clean(p), "/tmp/")
			if !ok {
				t.Fatalf("expected /tmp/ prefix in %q", p)
			}
			return filepath.Join(realTmp, rest)
		}

		// Spoofed ds-brw-* dir under /private/tmp still fails closed.
		uiFake := runScreenUIWithEnv(t, stateDir, map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}, "--socket", toAlias(fakeSock.path))
		if uiFake.doc.Data.Lease != nil {
			t.Fatalf("bound lease for spoofed alias socket: %+v", uiFake.doc.Data.Lease)
		}
		fakeSock.stop()
		if got := uiFake.wait(t); got != 0 {
			t.Fatalf("uiFake exit %d", got)
		}

		// Real borrow socket via /private/tmp alias binds countdown and release.
		uiReal := runScreenUIWithEnv(t, stateDir, map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}, "--socket", toAlias(realSock.path))
		if !uiReal.doc.OK || uiReal.doc.Data.Lease == nil || uiReal.doc.Data.Lease.Kind != screenUILeaseBorrow ||
			uiReal.doc.Data.Lease.LeaseID != leaseID || uiReal.doc.Data.Lease.Note != "" {
			t.Fatalf("alias --socket did not bind borrow lease: %+v", uiReal.doc)
		}
		c := newUIClient(t, uiReal.doc.Data)
		if st := c.state(); st.Lease == nil || !st.Lease.Release || st.Lease.ExpiresUnix != expires.Unix() {
			t.Fatalf("alias --socket state = %+v", st.Lease)
		}
		if code, body := c.do(http.MethodPost, "/api/release", "{}"); code != http.StatusOK {
			t.Fatalf("release via alias --socket: %d %s", code, body)
		}
		select {
		case <-released:
		case <-time.After(5 * time.Second):
			t.Fatal("release never reached bctl")
		}
		if got := uiReal.wait(t); got != 0 {
			t.Fatalf("uiReal exit %d", got)
		}
	})
}
