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
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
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
	srv, err := startBorrowControlServer(dir, "brw-lease1", borrowControlStatus{
		Serial: "R5CT", ExpiresUnix: expires.Unix(), ScreenSocket: screenSock,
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
