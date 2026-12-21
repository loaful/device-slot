package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/store"
)

// cliScreenSock is a live hermetic screen session served on screen.sock.
type cliScreenSock struct {
	dir  string
	path string
	stop func()
}

func startCLIScreenSock(t *testing.T, rights screen.Rights) *cliScreenSock {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-cliui-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID: "sl-cliui1", Slot: "emulator-5554", Serial: "emulator-5554",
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
	srv, err := screen.StartSocketServer(screen.SocketServerConfig{Session: sess, StateDir: dir, LeaseID: "sl-cliui1"})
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

// fakeOpenMac records URLs opened through the stdin-only NSWorkspace opener.
type fakeOpenMac struct {
	mu     sync.Mutex
	stdins []string
	argvs  [][]string
	fail   bool
}

func (f *fakeOpenMac) Run(ctx context.Context, tool string, args ...string) (MacToolResult, error) {
	return MacToolResult{Exit: 1, Stderr: "unexpected tool"}, nil
}

func (f *fakeOpenMac) RunWithInput(ctx context.Context, stdin io.Reader, tool string, args ...string) (MacToolResult, error) {
	raw, _ := io.ReadAll(stdin)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stdins = append(f.stdins, strings.TrimSpace(string(raw)))
	f.argvs = append(f.argvs, append([]string{tool}, args...))
	if f.fail {
		return MacToolResult{Stdout: "failed\n"}, nil
	}
	return MacToolResult{Stdout: "opened\n"}, nil
}

type screenUIRun struct {
	code   chan int
	errBuf *bytes.Buffer
	doc    struct {
		OK       bool         `json:"ok"`
		Data     screenUIInfo `json:"data"`
		Warnings []string     `json:"warnings"`
	}
}

func runScreenUIAsync(t *testing.T, sock *cliScreenSock, mac MacTools, args ...string) *screenUIRun {
	t.Helper()
	pr, pw := io.Pipe()
	r := &screenUIRun{code: make(chan int, 1), errBuf: &bytes.Buffer{}}
	go func() {
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    append([]string{"screen", "ui", "--json"}, args...),
			Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": sock.dir}[k] },
			Home:    sock.dir,
			Cwd:     sock.dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: r.errBuf},
			Mac:     mac,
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

func (r *screenUIRun) wait(t *testing.T) int {
	t.Helper()
	select {
	case c := <-r.code:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("screen ui did not exit after its screen session ended")
		return -1
	}
}

var bootURLRe = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+/#boot=([A-Za-z0-9_-]{43})$`)

func TestScreenUIDryRunAndMissingSocket(t *testing.T) {
	dir := t.TempDir()
	reg := BuildFor(registry.DefaultProgram)
	run := func(args ...string) (int, map[string]any) {
		var out, errB bytes.Buffer
		code := Execute(reg, Process{
			Argv0:   "device-slot",
			Args:    append([]string{"screen", "ui", "--json"}, args...),
			Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": dir}[k] },
			Home:    dir,
			Cwd:     dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &out, Err: &errB},
		})
		var doc map[string]any
		_ = json.Unmarshal(out.Bytes(), &doc)
		return code, doc
	}
	code, doc := run("--socket", "rel/screen.sock", "--dry-run", "--no-open")
	data, _ := doc["data"].(map[string]any)
	if code != 0 || data["dry_run"] != true || data["socket"] != filepath.Join(dir, "rel", "screen.sock") || data["opened"] != false {
		t.Fatalf("dry-run code=%d doc=%v", code, doc)
	}
	// No live session: fails before binding a listener, with a screen error.
	code, doc = run("--socket", filepath.Join(dir, "missing.sock"), "--no-open")
	if code == 0 || doc["ok"] != false {
		t.Fatalf("missing socket code=%d doc=%v", code, doc)
	}
}

func TestScreenUINoOpenServesBridgeAndExitsWhenSessionEnds(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsInteract)
	run := runScreenUIAsync(t, sock, nil, "--socket", sock.path, "--no-open")
	info := run.doc.Data
	m := bootURLRe.FindStringSubmatch(info.URL)
	if !run.doc.OK || m == nil || info.Opened || info.Rights != screen.RightsInteract || info.Width == 0 || info.Socket != sock.path {
		t.Fatalf("unexpected screen ui envelope: %+v", run.doc)
	}
	if !strings.HasPrefix(info.URL, info.Origin+"/#boot=") {
		t.Fatalf("url %q not under origin %q", info.URL, info.Origin)
	}

	// Boot exchange, then an authenticated WebSocket reaches the live session.
	req, _ := http.NewRequest(http.MethodPost, info.Origin+"/api/session", strings.NewReader(`{"boot":"`+m[1]+`"}`))
	req.Header.Set("Origin", info.Origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sess)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || sess.Token == "" {
		t.Fatalf("session exchange status=%d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(info.Origin, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader:   http.Header{"Origin": []string{info.Origin}},
		Subprotocols: []string{screenui.WSSubprotocol, "auth." + sess.Token},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer ws.CloseNow()
	_, msg, err := ws.Read(ctx)
	if err != nil || len(msg) < 5 || msg[4] != byte(screen.RecordHello) || int(binary.BigEndian.Uint32(msg[:4])) != len(msg)-4 {
		t.Fatalf("first ws record: %v (%d bytes)", err, len(msg))
	}
	var hello screen.HelloMessage
	if err := json.Unmarshal(msg[5:], &hello); err != nil || hello.Protocol != screen.WireProtocol || hello.Rights != screen.RightsInteract {
		t.Fatalf("hello %+v err=%v", hello, err)
	}

	// Ending the screen session removes screen.sock; screen ui exits 0 and
	// its listener is gone.
	sock.stop()
	if code := run.wait(t); code != 0 {
		t.Fatalf("screen ui exit=%d, want 0 (stderr=%q)", code, run.errBuf.String())
	}
	if _, err := (&http.Client{Timeout: time.Second}).Get(info.Origin + "/"); err == nil {
		t.Fatal("screen ui listener still serving after exit")
	}
}

func TestScreenUIOpensBrowserViaStdinOnly(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsView)
	mac := &fakeOpenMac{}
	run := runScreenUIAsync(t, sock, mac, "--socket", sock.path)
	if !run.doc.OK || !run.doc.Data.Opened || run.doc.Data.URL != "" || run.doc.Data.Rights != screen.RightsView {
		t.Fatalf("unexpected envelope: %+v", run.doc)
	}
	mac.mu.Lock()
	stdins, argvs := append([]string(nil), mac.stdins...), mac.argvs
	mac.mu.Unlock()
	if len(stdins) != 1 || !bootURLRe.MatchString(stdins[0]) || !strings.HasPrefix(stdins[0], run.doc.Data.Origin) {
		t.Fatalf("opener stdin = %q, want one #boot= URL", stdins)
	}
	token := bootURLRe.FindStringSubmatch(stdins[0])[1]
	port := strings.TrimPrefix(run.doc.Data.Origin, "http://127.0.0.1:")
	for _, a := range argvs[0] {
		if strings.Contains(a, token) || strings.Contains(a, port) {
			t.Fatalf("launch URL leaked into opener argv: %q", argvs[0])
		}
	}
	sock.stop()
	if code := run.wait(t); code != 0 {
		t.Fatalf("screen ui exit=%d", code)
	}
}

func TestScreenUIPrintsURLWhenBrowserCannotOpen(t *testing.T) {
	for name, mac := range map[string]MacTools{"no mac tools": nil, "open fails": &fakeOpenMac{fail: true}} {
		t.Run(name, func(t *testing.T) {
			sock := startCLIScreenSock(t, screen.RightsInteract)
			run := runScreenUIAsync(t, sock, mac, "--socket", sock.path)
			if !run.doc.OK || run.doc.Data.Opened || !bootURLRe.MatchString(run.doc.Data.URL) || len(run.doc.Warnings) != 1 {
				t.Fatalf("unexpected envelope: %+v", run.doc)
			}
			sock.stop()
			if code := run.wait(t); code != 0 {
				t.Fatalf("screen ui exit=%d", code)
			}
		})
	}
}

// DEVICE_SLOT_SCREEN_SOCKET may be relative, as for the other screen verbs:
// it resolves against the working directory before the probe and the bridge.
func TestScreenUIAcceptsRelativeEnvSocket(t *testing.T) {
	sock := startCLIScreenSock(t, screen.RightsInteract)
	rel, err := filepath.Rel(sock.dir, sock.path)
	if err != nil || filepath.IsAbs(rel) {
		t.Fatalf("rel %q: %v", rel, err)
	}
	pr, pw := io.Pipe()
	errBuf := &bytes.Buffer{}
	done := make(chan int, 1)
	go func() {
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": sock.dir, "DEVICE_SLOT_SCREEN_SOCKET": rel}
		done <- Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"screen", "ui", "--json", "--no-open"},
			Getenv:  func(k string) string { return envMap[k] },
			Home:    sock.dir,
			Cwd:     sock.dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: errBuf},
		})
		_ = pw.Close()
	}()
	var doc struct {
		OK   bool         `json:"ok"`
		Data screenUIInfo `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&doc); err != nil || !doc.OK || doc.Data.Socket != sock.path || doc.Data.URL == "" {
		t.Fatalf("screen ui with relative env socket: %v %+v (stderr=%q)", err, doc, errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	sock.stop()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("screen ui did not exit")
	}
}

func TestScreenUIOneCommandDryRunAndConflicts(t *testing.T) {
	dir := t.TempDir()
	reg := BuildFor(registry.DefaultProgram)
	run := func(args ...string) (int, map[string]any) {
		var out, errB bytes.Buffer
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": dir, "PATH": "/usr/bin:/bin"}
		code := Execute(reg, Process{
			Argv0:   "device-slot",
			Args:    append([]string{"screen", "ui", "--json"}, args...),
			Getenv:  func(k string) string { return envMap[k] },
			Home:    dir,
			Cwd:     dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &out, Err: &errB},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel_Phone"}},
			}},
			IOS:  fakeEmptyIOSClient{},
			Proc: proc.OS{},
		})
		var doc map[string]any
		_ = json.Unmarshal(out.Bytes(), &doc)
		return code, doc
	}

	// One-command local dry-run resolves the slot without creating any lease.
	code, doc := run("--phone", "--dry-run", "--no-open")
	data, _ := doc["data"].(map[string]any)
	if code != 0 || doc["ok"] != true || data["dry_run"] != true || data["self_hosted"] != true || data["serial"] != "emulator-5554" || data["rights"] != "interact" {
		t.Fatalf("one-command dry-run code=%d doc=%v", code, doc)
	}
	if _, ok, err := store.ReadLeaseRaw(dir, "emulator-5554"); err != nil || ok {
		t.Fatalf("dry-run should not write lease: ok=%v err=%v", ok, err)
	}

	// Combining explicit attach flags (--socket / --lease) with one-command launch flags fails closed with usage_error (exit 2).
	for _, args := range [][]string{
		{"--socket", filepath.Join(dir, "screen.sock"), "--phone"},
		{"--lease", "sl-123", "--rights", "view"},
		{"--socket", filepath.Join(dir, "screen.sock"), "--ttl", "10m"},
	} {
		code, doc := run(args...)
		if code != 2 || doc["ok"] != false {
			t.Fatalf("conflict %v: got code=%d doc=%v, want exit 2", args, code, doc)
		}
	}
}

func TestScreenUIOneCommandLocalStartsServesAndReleasesViaBrowser(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ds-ui1cmd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	pr, pw := io.Pipe()
	errBuf := &bytes.Buffer{}
	done := make(chan int, 1)
	go func() {
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": dir, "PATH": "/usr/bin:/bin"}
		done <- Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"screen", "ui", "--phone", "--no-open", "--json"},
			Getenv:  func(k string) string { return envMap[k] },
			Home:    dir,
			Cwd:     dir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: errBuf},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel_Phone"}},
			}},
			IOS:            fakeEmptyIOSClient{},
			Proc:           proc.OS{},
			UpstreamDialer: fakeUp.dialer(),
		})
		_ = pw.Close()
	}()

	var doc struct {
		OK   bool         `json:"ok"`
		Data screenUIInfo `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&doc); err != nil {
		t.Fatalf("decode one-command screen ui envelope: %v (stderr=%q)", err, errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	info := doc.Data
	if !doc.OK || !info.SelfHosted || info.Serial != "emulator-5554" || info.LeaseID == "" || info.Rights != screen.RightsInteract || info.Width == 0 || !bootURLRe.MatchString(info.URL) {
		t.Fatalf("unexpected one-command screen ui envelope: %+v", doc)
	}

	// Authenticate, confirm lease release is offered, and verify WebSocket Hello arrives.
	client := newUIClient(t, info)
	st := client.state()
	if st.Lease == nil || st.Lease.LeaseID != info.LeaseID || !st.Lease.Release || st.Lease.ExpiresUnix <= 0 {
		t.Fatalf("unexpected /api/state on one-command local screen ui: %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(info.Origin, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader:   http.Header{"Origin": []string{info.Origin}},
		Subprotocols: []string{screenui.WSSubprotocol, "auth." + client.token},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	_, msg, err := ws.Read(ctx)
	if err != nil || len(msg) < 5 || msg[4] != byte(screen.RecordHello) {
		t.Fatalf("first ws record: %v (%d bytes)", err, len(msg))
	}
	_ = ws.CloseNow()

	// Clicking Release lease in the browser releases the local lease and stops screen ui cleanly.
	code, body := client.do(http.MethodPost, "/api/release", `{}`)
	var relSt screenui.StateView
	if code != http.StatusOK || json.Unmarshal(body, &relSt) != nil || !relSt.Released {
		t.Fatalf("POST /api/release: %d %s", code, body)
	}

	select {
	case exitCode := <-done:
		if exitCode != 0 {
			t.Fatalf("one-command screen ui exit=%d, want 0 (stderr=%q)", exitCode, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("one-command screen ui did not exit after browser Release")
	}

	if _, ok, err := store.ReadLeaseRaw(dir, "emulator-5554"); err != nil || ok {
		t.Fatalf("lease must be removed after browser Release: ok=%v err=%v", ok, err)
	}
	if _, err := (&http.Client{Timeout: time.Second}).Get(info.Origin + "/"); err == nil {
		t.Fatal("one-command screen ui listener still serving after exit")
	}
}

func TestScreenUIOneCommandSerialPrefersLiveAttach(t *testing.T) {
	serve := startLiveScreenServe(t, "owner-attach")
	ui := runScreenUIWithEnv(t, serve.dir, map[string]string{
		"DEVICE_SLOT_STATE_DIR": serve.dir,
	}, "--serial", "emulator-5554", "--owner", "owner-attach")
	if !ui.doc.OK || ui.doc.Data.SelfHosted || ui.doc.Data.Socket != serve.socket {
		t.Fatalf("expected attach mode when live screen.sock exists for --serial, got %+v", ui.doc)
	}
	// Browser Release tears down the attached serve session and exits both cleanly.
	client := newUIClient(t, ui.doc.Data)
	code, _ := client.do(http.MethodPost, "/api/release", `{}`)
	if code != http.StatusOK {
		t.Fatalf("POST /api/release on attached screen ui: %d", code)
	}
	if exitCode := ui.wait(t); exitCode != 0 {
		t.Fatalf("attached screen ui exit=%d, want 0", exitCode)
	}
}

type blockingOpenMac struct {
	enteredPath string
}

func (b *blockingOpenMac) Run(ctx context.Context, tool string, args ...string) (MacToolResult, error) {
	return MacToolResult{Exit: 1, Stderr: "unexpected tool"}, nil
}

func (b *blockingOpenMac) RunWithInput(ctx context.Context, stdin io.Reader, tool string, args ...string) (MacToolResult, error) {
	_, _ = io.ReadAll(stdin)
	if b.enteredPath != "" {
		_ = os.WriteFile(b.enteredPath, []byte("entered\n"), 0o600)
	}
	<-ctx.Done()
	return MacToolResult{}, ctx.Err()
}

// TestScreenUIOneCommandCtrlCDuringBrowserOpenReleasesLease exercises real
// SIGINT delivery in a subprocess while one-command `screen ui --phone` is
// blocked inside browser opening (after acquiring the local lease): the child
// must roll back its lease cleanly and exit 130 instead of dying with an
// orphaned lease on disk (review S4-1).
func TestScreenUIOneCommandCtrlCDuringBrowserOpenReleasesLease(t *testing.T) {
	if stateDir := os.Getenv("DEVICE_SLOT_TEST_SCREENUI_SIGINT_STATE"); stateDir != "" {
		enteredPath := os.Getenv("DEVICE_SLOT_TEST_SCREENUI_SIGINT_MARKER")
		fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir, "PATH": "/usr/bin:/bin"}
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"screen", "ui", "--phone", "--json"},
			Getenv:  func(k string) string { return envMap[k] },
			Home:    stateDir,
			Cwd:     stateDir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: io.Discard, Err: io.Discard},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel_Phone"}},
			}},
			IOS:            fakeEmptyIOSClient{},
			Proc:           proc.OS{},
			Mac:            &blockingOpenMac{enteredPath: enteredPath},
			UpstreamDialer: fakeUp.dialer(),
		})
		os.Exit(code)
	}

	dir, err := os.MkdirTemp("/tmp", "ds-uisig-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	marker := filepath.Join(dir, "opener-entered")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestScreenUIOneCommandCtrlCDuringBrowserOpenReleasesLease$")
	cmd.Env = append(
		os.Environ(),
		"DEVICE_SLOT_TEST_SCREENUI_SIGINT_STATE="+dir,
		"DEVICE_SLOT_TEST_SCREENUI_SIGINT_MARKER="+marker,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("subprocess never reached browser opener (output=%q)", out.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Confirm the lease is live before interrupting.
	if _, ok, err := store.ReadLeaseRaw(dir, "emulator-5554"); err != nil || !ok {
		t.Fatalf("expected active lease before SIGINT: ok=%v err=%v", ok, err)
	}

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}
	waitErr := cmd.Wait()
	var exitErr *exec.ExitError
	if waitErr == nil {
		t.Fatalf("expected exit 130 on SIGINT, got exit 0 (output=%q)", out.String())
	}
	if !strings.Contains(waitErr.Error(), "exit status 130") {
		if e, ok := waitErr.(*exec.ExitError); ok {
			exitErr = e
		}
		t.Fatalf("expected clean exit 130 (not uncaught signal), got err=%v exitErr=%v (output=%q)", waitErr, exitErr, out.String())
	}
	if rec, ok, err := store.ReadLeaseRaw(dir, "emulator-5554"); err != nil || ok {
		t.Fatalf("lease leaked after SIGINT during startup browser open: ok=%v rec=%+v err=%v", ok, rec, err)
	}
}
