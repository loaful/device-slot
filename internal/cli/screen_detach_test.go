package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/store"
)

// screenDetachSandbox is the offer sandbox (fake adb listing emulator-5554)
// plus a fake upstream ADB server the binary reaches through
// DEVICE_SLOT_ADB_PORT, so the detached worker runs scrcpy-server against
// it.
type screenDetachSandbox struct {
	*offerSandbox
	port string
}

func newScreenDetachSandbox(t *testing.T) *screenDetachSandbox {
	t.Helper()
	s := newOfferSandbox(t)
	up := startCLIFakeScreenUpstream(t, "emulator-5554")
	// Cleanups run last-in first: stop the workers before the fake
	// upstream waits for their connections to close.
	t.Cleanup(s.killWorkers)
	_, port, _ := net.SplitHostPort(up.ln.Addr().String())
	return &screenDetachSandbox{offerSandbox: s, port: port}
}

func (s *screenDetachSandbox) call(t *testing.T, args ...string) offerCall {
	t.Helper()
	return s.run(t, map[string]string{"DEVICE_SLOT_ADB_PORT": s.port}, args...)
}

func (s *screenDetachSandbox) callEnv() []string {
	return s.env(map[string]string{"DEVICE_SLOT_ADB_PORT": s.port})
}

func uiReleaseEnabled(t *testing.T, launchURL string) bool {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	idx := strings.Index(launchURL, "/#boot=")
	if idx < 0 {
		t.Fatalf("launch URL lacks #boot=: %q", launchURL)
	}
	origin := launchURL[:idx]
	sreq, _ := http.NewRequest(http.MethodPost, origin+"/api/session", strings.NewReader(`{"boot":"`+launchURL[idx+len("/#boot="):]+`"}`))
	sreq.Header.Set("Origin", origin)
	sreq.Header.Set("Sec-Fetch-Site", "same-origin")
	sreq.Header.Set("Content-Type", "application/json")
	sresp, err := client.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(sresp.Body).Decode(&sess)
	sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK || sess.Token == "" {
		t.Fatalf("POST /api/session = %d", sresp.StatusCode)
	}
	tok := sess.Token
	req, _ := http.NewRequest(http.MethodGet, origin+"/api/state", nil)
	req.Header.Set(screenui.HeaderSessionToken, tok)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st screenui.StateView
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil || st.Lease == nil {
		t.Fatalf("GET /api/state: %v %+v", err, st)
	}
	return st.Lease.Release
}

// TestScreenServeDetachWithUI witnesses spec §9.14 on the real binary: one
// command exits 0 within 2 s under captured pipes and under $(...), the
// worker (not the parent) holds the lease and the WebUI, the envelope keeps
// `socket` and adds owner, expires_at, screen_ui_url, and stop_argv, the UI's
// Release button is enabled with an omitted --owner, and stop_argv as
// printed ends the worker and releases the lease while keeping the fence.
func TestScreenServeDetachWithUI(t *testing.T) {
	s := newScreenDetachSandbox(t)
	c := s.call(t, "--json", "screen", "serve", "--serial", "emulator-5554", "--ui", "--no-open", "--detach")
	d := offerData(t, c)
	if c.took > 2*time.Second {
		timed(t, "screen serve --detach took %s, want at most 2 s", c.took)
	}
	for _, k := range []string{"socket", "lease_id", "fence", "owner", "expires_at", "screen_ui_url", "stop_argv"} {
		if d[k] == nil {
			t.Fatalf("envelope lacks %q: %v", k, d)
		}
	}
	if d["screen_ui_opened"] != false || !strings.Contains(d["screen_ui_url"].(string), "/#boot=") {
		t.Fatalf("ui fields = %v %v", d["screen_ui_opened"], d["screen_ui_url"])
	}
	owner := d["owner"].(string)
	if !strings.HasPrefix(owner, "exec-") {
		t.Fatalf("owner = %q, want the worker's ephemeral owner", owner)
	}
	rec, ok := s.lease(t, "emulator-5554")
	if !ok || rec.LeaseID != d["lease_id"] || rec.PID == nil || !pidAlive(*rec.PID) || rec.Owner != owner {
		t.Fatalf("lease = %+v (ok %v)", rec, ok)
	}
	worker := *rec.PID
	if got := liveDetachedWorkers(t, s.deviceSlot); len(got) != 1 || got[0] != strconv.Itoa(worker) {
		t.Fatalf("liveDetachedWorkers = %v, want [%d]", got, worker)
	}
	if _, err := os.Stat(d["socket"].(string)); err != nil {
		t.Fatalf("screen.sock: %v", err)
	}
	if !uiReleaseEnabled(t, d["screen_ui_url"].(string)) {
		t.Fatal("UI Release is disabled for an interact serve with an omitted --owner")
	}

	// $(...) shape: a second slot is busy, so run it against a fresh
	// sandbox to measure only the capture.
	s2 := newScreenDetachSandbox(t)
	for _, shape := range []string{"shell", "python"} {
		out := captureDetached(t, shape, s2.callEnv(), s2.deviceSlot, "--json", "screen", "serve", "--serial", "emulator-5554", "--ui", "--no-open", "--detach")
		if out == "" {
			continue
		}
		if !strings.Contains(out, `"stop_argv"`) {
			t.Fatalf("capture %s printed no stop_argv: %s", shape, out)
		}
		stopDetached(t, s2, parseJSONStrict(t, out, "")["data"].(map[string]any))
	}

	stop := d["stop_argv"].([]any)
	argv := make([]string, len(stop))
	for i, a := range stop {
		argv[i] = a.(string)
	}
	if argv[0] != "device-slot" || argv[1] != "release" || argv[2] != "emulator-5554" || argv[3] != "--owner" || argv[4] != owner {
		t.Fatalf("stop_argv = %v", argv)
	}
	fenceBefore, _ := store.ReadFence(s.stateDir, "emulator-5554")
	stopCmd := exec.Command(s.deviceSlot, append([]string{"--json"}, argv[1:]...)...)
	stopCmd.Env = s.callEnv()
	if out, err := stopCmd.CombinedOutput(); err != nil {
		t.Fatalf("stop_argv: %v %s", err, out)
	}
	waitFor(t, 5*time.Second, func() bool { return !pidAlive(worker) })
	if _, ok := s.lease(t, "emulator-5554"); ok {
		t.Fatal("lease survived stop_argv")
	}
	if fenceAfter, _ := store.ReadFence(s.stateDir, "emulator-5554"); fenceAfter < fenceBefore {
		t.Fatalf("fence went back: %d -> %d", fenceBefore, fenceAfter)
	}
}

// TestScreenServeDetachViewRightsAndShot: a view serve shows no UI Release
// button, and --detach without --ui serves screen.sock for `screen shot`.
func TestScreenServeDetachViewRightsAndShot(t *testing.T) {
	s := newScreenDetachSandbox(t)
	d := offerData(t, s.call(t, "--json", "screen", "serve", "--serial", "emulator-5554", "--ui", "--no-open", "--detach", "--rights", "view"))
	if uiReleaseEnabled(t, d["screen_ui_url"].(string)) {
		t.Fatal("UI Release is enabled for a view serve")
	}
	stopDetached(t, s, d)

	d = offerData(t, s.call(t, "--json", "screen", "serve", "--serial", "emulator-5554", "--detach"))
	if d["screen_ui_url"] != nil || d["screen_ui_opened"] != nil || d["stop_argv"] == nil {
		t.Fatalf("headless detach envelope = %v", d)
	}
	shot := filepath.Join(s.tmp, "shot.h264")
	c := s.call(t, "--json", "screen", "shot", "--serial", "emulator-5554", "-o", shot, "--format", "h264")
	if c.code != 0 {
		t.Fatalf("screen shot against the detached serve: %s %s", c.stdout, c.stderr)
	}
	if fi, err := os.Stat(shot); err != nil || fi.Size() == 0 {
		t.Fatalf("shot file: %v", err)
	}
	stopDetached(t, s, d)
}

// TestScreenServeDetachHonorsWait: the parent's bound is --wait + 20 s, so
// a slot freed after 21 s still serves within --wait 30s.
func TestScreenServeDetachHonorsWait(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 21 s for a busy slot")
	}
	s := newScreenDetachSandbox(t)
	first := offerData(t, s.call(t, "--json", "screen", "serve", "--serial", "emulator-5554", "--detach"))
	type result struct {
		c   offerCall
		err error
	}
	done := make(chan result, 1)
	go func() {
		cmd := exec.Command(s.deviceSlot, "--json", "screen", "serve", "--serial", "emulator-5554", "--detach", "--wait", "30s")
		cmd.Env = s.callEnv()
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		start := time.Now()
		err := cmd.Run()
		done <- result{offerCall{stdout: out.String(), stderr: errb.String(), took: time.Since(start)}, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("second serve returned while the slot was busy: %v %s %s", r.err, r.c.stdout, r.c.stderr)
	case <-time.After(21 * time.Second):
	}
	stopDetached(t, s, first)
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("second serve after the slot freed: %v %s %s", r.err, r.c.stdout, r.c.stderr)
		}
		second := parseJSONStrict(t, r.c.stdout, r.c.stderr)
		if asMap(t, second["data"])["lease_id"] == first["lease_id"] {
			t.Fatal("second serve reused the first lease")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("second serve never acquired the freed slot")
	}
}

func stopDetached(t *testing.T, s *screenDetachSandbox, d map[string]any) {
	t.Helper()
	stop := d["stop_argv"].([]any)
	args := []string{"--json"}
	for _, a := range stop[1:] {
		args = append(args, a.(string))
	}
	if c := s.call(t, args...); c.code != 0 {
		t.Fatalf("stop_argv: %s %s", c.stdout, c.stderr)
	}
	// Whoever waits for the slot may have it at once: this lease is what ends.
	waitFor(t, 5*time.Second, func() bool {
		rec, ok := s.lease(t, "emulator-5554")
		return !ok || rec.LeaseID != d["lease_id"]
	})
}

// TestScreenServeUIForeground: --ui without --detach keeps the foreground
// contract plus the UI; the browser opens through the stdin launch path
// (never argv), and the Release button ends the serve.
func TestScreenServeUIForeground(t *testing.T) {
	shortDir, err := os.MkdirTemp("/tmp", "ds-sui-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	mac := &recordingMac{}
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	go func() {
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0: "device-slot",
			Args:  []string{"--json", "screen", "serve", "--serial", "emulator-5554", "--ui"},
			Getenv: func(k string) string {
				return map[string]string{"DEVICE_SLOT_STATE_DIR": shortDir, "PATH": "/usr/bin:/bin"}[k]
			},
			Home:    shortDir,
			Cwd:     shortDir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: io.Discard},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device"},
			}},
			IOS:            fakeEmptyIOSClient{},
			Proc:           proc.OS{},
			Mac:            mac,
			UpstreamDialer: fakeUp.dialer(),
		})
		_ = pw.Close()
		done <- code
	}()
	var doc struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&doc); err != nil || !doc.OK {
		t.Fatalf("envelope: %v %+v", err, doc)
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	if doc.Data["screen_ui_opened"] != true || doc.Data["screen_ui_url"] != nil || doc.Data["stop_argv"] != nil || doc.Data["socket"] == nil {
		t.Fatalf("foreground --ui envelope = %v", doc.Data)
	}
	if mac.opens != 1 || len(mac.dialogs) != 0 {
		t.Fatalf("browser opens %d, dialogs %v", mac.opens, mac.dialogs)
	}
	// Release from the CLI under the serve's own owner ends the serve.
	var out bytes.Buffer
	code := Execute(BuildFor(registry.DefaultProgram), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "release", "emulator-5554", "--owner", doc.Data["owner"].(string), "--lease", doc.Data["lease_id"].(string)},
		Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": shortDir}[k] },
		Home:    shortDir,
		Cwd:     shortDir,
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &out, Err: io.Discard},
	})
	if code != 0 {
		t.Fatalf("release: %s", out.String())
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("screen serve --ui exited %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("screen serve --ui did not end after release")
	}
}

// TestScreenServeForegroundEnvelopeUnchanged: without --ui or --detach the
// envelope carries none of the new keys, and --no-open needs --ui.
func TestScreenServeForegroundEnvelopeUnchanged(t *testing.T) {
	s := newScreenDetachSandbox(t)
	cmd := exec.Command(s.deviceSlot, "--json", "screen", "serve", "--serial", "emulator-5554")
	cmd.Env = s.callEnv()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var doc struct {
		Data map[string]any `json:"data"`
	}
	if err := json.NewDecoder(stdout).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"owner", "expires_at", "screen_ui_opened", "screen_ui_url", "stop_argv"} {
		if _, ok := doc.Data[k]; ok {
			t.Fatalf("foreground envelope gained %q: %v", k, doc.Data)
		}
	}
	if rec, ok := s.lease(t, "emulator-5554"); !ok || rec.PID == nil || *rec.PID != cmd.Process.Pid {
		t.Fatalf("foreground lease = %+v", rec)
	}
	_ = cmd.Process.Signal(os.Interrupt)
	_ = cmd.Wait()
	if c := s.call(t, "--json", "screen", "serve", "--serial", "emulator-5554", "--no-open"); c.code != 2 {
		t.Fatalf("--no-open without --ui = %d %s", c.code, c.stdout)
	}
}

// TestScreenServeDetachUIReleaseAndUnpublished: the UI's Release button ends
// a detached worker and its lease (keeping the fence), and a launcher whose
// stdout is closed leaves no lease and no worker behind.
func TestScreenServeDetachUIReleaseAndUnpublished(t *testing.T) {
	s := newScreenDetachSandbox(t)
	d := offerData(t, s.call(t, "--json", "screen", "serve", "--serial", "emulator-5554", "--ui", "--no-open", "--detach"))
	rec, ok := s.lease(t, "emulator-5554")
	if !ok || rec.PID == nil {
		t.Fatalf("lease = %+v", rec)
	}
	worker := *rec.PID
	fenceBefore, _ := store.ReadFence(s.stateDir, "emulator-5554")
	launchURL := d["screen_ui_url"].(string)
	idx := strings.Index(launchURL, "/#boot=")
	origin := launchURL[:idx]
	client := &http.Client{Timeout: 15 * time.Second}
	sreq, _ := http.NewRequest(http.MethodPost, origin+"/api/session", strings.NewReader(`{"boot":"`+launchURL[idx+len("/#boot="):]+`"}`))
	sreq.Header.Set("Origin", origin)
	sreq.Header.Set("Sec-Fetch-Site", "same-origin")
	sreq.Header.Set("Content-Type", "application/json")
	sresp, err := client.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(sresp.Body).Decode(&sess)
	sresp.Body.Close()
	rreq, _ := http.NewRequest(http.MethodPost, origin+"/api/release", strings.NewReader(`{}`))
	rreq.Header.Set("Origin", origin)
	rreq.Header.Set("Sec-Fetch-Site", "same-origin")
	rreq.Header.Set("Content-Type", "application/json")
	rreq.Header.Set(screenui.HeaderSessionToken, sess.Token)
	rresp, err := client.Do(rreq)
	if err != nil {
		t.Fatal(err)
	}
	var st screenui.StateView
	_ = json.NewDecoder(rresp.Body).Decode(&st)
	rresp.Body.Close()
	if rresp.StatusCode != http.StatusOK || !st.Released {
		t.Fatalf("POST /api/release = %d %+v", rresp.StatusCode, st)
	}
	waitFor(t, 5*time.Second, func() bool { return !pidAlive(worker) })
	if _, ok := s.lease(t, "emulator-5554"); ok {
		t.Fatal("lease survived the UI release")
	}
	if fenceAfter, _ := store.ReadFence(s.stateDir, "emulator-5554"); fenceAfter < fenceBefore {
		t.Fatalf("fence went back: %d -> %d", fenceBefore, fenceAfter)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	cmd := exec.Command(s.deviceSlot, "--json", "screen", "serve", "--serial", "emulator-5554", "--detach")
	cmd.Env = s.callEnv()
	cmd.Stdout = w
	runErr := cmd.Run()
	_ = w.Close()
	if runErr == nil {
		t.Fatal("the launcher reported success with a closed stdout")
	}
	waitFor(t, 5*time.Second, func() bool { _, ok := s.lease(t, "emulator-5554"); return !ok })
	waitFor(t, 5*time.Second, func() bool { return len(liveDetachedWorkers(t, s.deviceSlot)) == 0 })
	if fenceAfter, _ := store.ReadFence(s.stateDir, "emulator-5554"); fenceAfter <= fenceBefore {
		t.Fatalf("the unpublished serve never took a new fence: %d -> %d", fenceBefore, fenceAfter)
	}
}
