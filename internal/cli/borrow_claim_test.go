package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// recordingMac records dialogs (Run) and browser opens (RunWithInput).
type recordingMac struct {
	mu       sync.Mutex
	dialogs  []string
	opens    int
	failOpen bool // every browser open fails
	onOpen   func(input string)
}

func (m *recordingMac) Run(_ context.Context, tool string, args ...string) (MacToolResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dialogs = append(m.dialogs, tool+" "+strings.Join(args, " "))
	return MacToolResult{}, nil
}

func (m *recordingMac) RunWithInput(_ context.Context, stdin io.Reader, _ string, _ ...string) (MacToolResult, error) {
	var raw string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		raw = strings.TrimSpace(string(b))
	}
	m.mu.Lock()
	m.opens++
	fail := m.failOpen
	cb := m.onOpen
	m.mu.Unlock()
	if fail {
		return MacToolResult{Stdout: "no default browser"}, envelope.New(envelope.CodeInternal, "open failed")
	}
	if cb != nil {
		cb(raw)
	}
	return MacToolResult{Stdout: "opened"}, nil
}

// recordingDialer fails and records every broker dial (and so every DNS
// lookup, which the transport makes inside DialContext).
type recordingDialer struct {
	mu    sync.Mutex
	addrs []string
}

func (d *recordingDialer) client() *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		d.mu.Lock()
		d.addrs = append(d.addrs, addr)
		d.mu.Unlock()
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "test dialer refuses")
	}}}
}

func mintClaimURL(t *testing.T, broker string, terms lend.OfferTerms, window time.Duration, now time.Time) string {
	t.Helper()
	sec, err := lend.NewOfferSecret(broker, window, terms, now)
	if err != nil {
		t.Fatal(err)
	}
	u, err := sec.ClaimURL()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestBorrowClaimRefusesBeforeAnyIO witnesses spec §9.5 and the §9.13 info
// ruling: a link for an untrusted broker, an expired link, and a no-screen
// offer opened with --gui each exit non-zero with zero dials (so zero DNS),
// zero browser launches (so the loopback UI never started), and, on the
// applet path, one native dialog that never quotes the link.
func TestBorrowClaimRefusesBeforeAnyIO(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	trusted := "https://relay.example.com/slot"
	screenTerms := lend.OfferTerms{Rights: lend.RightsInteract, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, RequireScreen: true, TTL: 15 * time.Minute}
	infoTerms := lend.OfferTerms{Rights: lend.RightsInfo, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, TTL: 15 * time.Minute}
	cases := []struct {
		name     string
		link     string
		args     []string
		now      time.Time
		wantCode envelope.Code
		dialog   string
	}{
		{"untrusted broker", mintClaimURL(t, "https://untrusted.example.net/slot", screenTerms, 5*time.Minute, now), []string{"--ui"}, now, envelope.CodeGuardRefused, ""},
		{"untrusted broker gui", mintClaimURL(t, "https://untrusted.example.net/slot", screenTerms, 5*time.Minute, now), []string{"--gui"}, now, envelope.CodeGuardRefused, "not configured on this Mac"},
		{"expired gui", mintClaimURL(t, trusted, screenTerms, 10*time.Second, now), []string{"--gui"}, now.Add(time.Minute), envelope.CodeDeviceCodeExpired, "expired"},
		{"info offer gui", mintClaimURL(t, trusted, infoTerms, 5*time.Minute, now), []string{"--gui"}, now, envelope.CodeCapabilityUnsupported, "borrow claim --hold"},
		{"info offer ui", mintClaimURL(t, trusted, infoTerms, 5*time.Minute, now), []string{"--ui"}, now, envelope.CodeUsageError, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, Brokers: []string{trusted}}); err != nil {
				t.Fatal(err)
			}
			mac := &recordingMac{}
			dialer := &recordingDialer{}
			var out, errb bytes.Buffer
			clock := tc.now
			code := Execute(Build(), Process{
				Argv0:            "device-slot",
				Args:             append([]string{"--json", "borrow", "claim"}, tc.args...),
				Getenv:           func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}[k] },
				Home:             t.TempDir(),
				Cwd:              t.TempDir(),
				Now:              func() time.Time { return clock },
				Streams:          envelope.Streams{In: strings.NewReader(tc.link + "\n"), Out: &out, Err: &errb},
				Mac:              mac,
				BrokerHTTPClient: dialer.client(),
			})
			var env struct {
				Error struct {
					Code envelope.Code `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal(out.Bytes(), &env)
			if code == 0 || env.Error.Code != tc.wantCode {
				t.Fatalf("exit %d, envelope %s", code, out.String())
			}
			if len(dialer.addrs) != 0 || mac.opens != 0 {
				t.Fatalf("network or browser before the checks: dials %v, opens %d", dialer.addrs, mac.opens)
			}
			if strings.Contains(out.String()+errb.String(), tc.link) || strings.Contains(strings.Join(mac.dialogs, "\n"), tc.link) {
				t.Fatal("the claim link was echoed")
			}
			if tc.dialog == "" {
				if len(mac.dialogs) != 0 {
					t.Fatalf("dialog on the CLI path: %v", mac.dialogs)
				}
				return
			}
			if len(mac.dialogs) != 1 || !strings.Contains(mac.dialogs[0], tc.dialog) || strings.Contains(mac.dialogs[0], "untrusted.example.net") {
				t.Fatalf("dialogs = %v", mac.dialogs)
			}
		})
	}
}

// TestBorrowClaimRecordingDialerSeesTheClaimDial is the positive control
// for TestBorrowClaimRefusesBeforeAnyIO: a trusted, unexpired link does
// reach the injected dialer, so "zero dials" there means no dial, not a
// client that sits off the claim's dial path.
func TestBorrowClaimRecordingDialerSeesTheClaimDial(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	trusted := "https://relay.example.com/slot"
	link := mintClaimURL(t, trusted, lend.OfferTerms{Rights: lend.RightsInfo, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, TTL: 15 * time.Minute}, 5*time.Minute, now)
	stateDir := t.TempDir()
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, Brokers: []string{trusted}}); err != nil {
		t.Fatal(err)
	}
	dialer := &recordingDialer{}
	var out bytes.Buffer
	code := Execute(Build(), Process{
		Argv0:            "device-slot",
		Args:             []string{"--json", "borrow", "claim", "--hold"},
		Getenv:           func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}[k] },
		Home:             t.TempDir(),
		Cwd:              t.TempDir(),
		Now:              func() time.Time { return now },
		Streams:          envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: io.Discard},
		Mac:              &recordingMac{},
		BrokerHTTPClient: dialer.client(),
	})
	if code == 0 || len(dialer.addrs) == 0 || dialer.addrs[0] != "relay.example.com:443" {
		t.Fatalf("exit %d, dials %v: %s", code, dialer.addrs, out.String())
	}
}

// TestBorrowClaimEndToEnd witnesses the Offer-to-Claim flow on the real
// binary with a loopback broker and fakes: `lend offer` on the Provider,
// `borrow claim --hold` on the Caller with the link piped on stdin, the
// endpoints envelope, `borrow release`, and the Provider's history; a
// second claim of the same link fails.
func TestBorrowClaimEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		offer []string
		want  string // hold envelope key that must be present
	}{
		{"info", []string{"--rights", "info", "--no-screen"}, "adb_server_socket"},
		{"interact", nil, "device_slot_screen_socket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOfferSandbox(t)
			d := offerData(t, s.run(t, nil, append([]string{"--json", "lend", "offer", "--platform", "android", "--kind", "physical"}, tc.offer...)...))
			claimURL := d["claim_url"].(string)

			callerState := shortCLIStateDir(t, "ds-clm-")
			if _, err := lend.SaveConfig(callerState, lend.Config{Version: 1, Brokers: []string{s.broker}}); err != nil {
				t.Fatal(err)
			}
			callerEnv := s.envList("", map[string]string{"DEVICE_SLOT_STATE_DIR": callerState})
			cmd := exec.Command(s.deviceSlot, "--json", "borrow", "claim", "--hold", "--transport", "relay", "--no-stun")
			cmd.Env = callerEnv
			cmd.Stdin = strings.NewReader(claimURL + "\n")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			stderr := &lockedBuffer{}
			cmd.Stderr = stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			lineCh := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(stdout).ReadString('\n')
				lineCh <- line
				_, _ = io.Copy(io.Discard, stdout)
			}()
			var line string
			select {
			case line = <-lineCh:
			case <-time.After(20 * time.Second):
				t.Fatalf("no hold envelope; stderr: %s", stderr.String())
			}
			var hold struct {
				OK   bool           `json:"ok"`
				Data map[string]any `json:"data"`
				Meta struct {
					Command string `json:"command"`
				} `json:"meta"`
			}
			if err := json.Unmarshal([]byte(line), &hold); err != nil || !hold.OK || hold.Meta.Command != "borrow.claim" {
				t.Fatalf("hold envelope = %q (%v); stderr %s", line, err, stderr.String())
			}
			if hold.Data["device_slot_lease"] != d["lease_id"] || hold.Data[tc.want] == nil {
				t.Fatalf("hold data = %v", hold.Data)
			}
			if strings.Contains(line+stderr.String(), claimURL) {
				t.Fatal("the claim link was echoed")
			}
			rec, _ := s.lease(t, "USB-OFFER-1")
			if rec.Lend == nil || rec.Lend.Phase != store.LendPhaseActive {
				t.Fatalf("provider lease = %+v", rec.Lend)
			}

			// A second open of the same link in this state root reports
			// already-open and never claims twice.
			dup := exec.Command(s.deviceSlot, "--json", "borrow", "claim", "--hold", "--transport", "relay", "--no-stun")
			dup.Env = callerEnv
			dup.Stdin = strings.NewReader(claimURL + "\n")
			if out, err := dup.Output(); err == nil || !strings.Contains(string(out), `"already_leased"`) {
				t.Fatalf("duplicate claim in the same state root: %v %s", err, out)
			}

			// The link is spent: a second claim from another state root fails.
			other := shortCLIStateDir(t, "ds-clm2-")
			if _, err := lend.SaveConfig(other, lend.Config{Version: 1, Brokers: []string{s.broker}}); err != nil {
				t.Fatal(err)
			}
			second := exec.Command(s.deviceSlot, "--json", "borrow", "claim", "--hold", "--transport", "relay", "--no-stun")
			second.Env = s.envList("", map[string]string{"DEVICE_SLOT_STATE_DIR": other})
			second.Stdin = strings.NewReader(claimURL + "\n")
			if out, err := second.Output(); err == nil {
				t.Fatalf("a second claim succeeded: %s", out)
			}

			rel := exec.Command(s.deviceSlot, "--json", "borrow", "release", "--lease", d["lease_id"].(string))
			rel.Env = callerEnv
			if out, err := rel.CombinedOutput(); err != nil {
				t.Fatalf("borrow release: %v %s", err, out)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("borrow claim exited %v; stderr %s", err, stderr.String())
				}
			case <-time.After(15 * time.Second):
				t.Fatal("borrow claim did not end after release")
			}
			waitFor(t, 5*time.Second, func() bool {
				h := historyOf(t, s)
				return len(h) > 0 && h[0].LeaseID == d["lease_id"] && h[0].Cause == lend.CauseCallerReleased
			})
			if _, ok := s.lease(t, "USB-OFFER-1"); ok {
				t.Fatal("the provider lease survived the release")
			}
			if entries, _ := os.ReadDir(callerState); len(entries) == 0 {
				t.Fatal("caller state root unused")
			}
		})
	}
}

// TestBorrowClaimDetach: `borrow claim --detach` exits 0 once a worker
// claimed the offer, never carries the link in the worker's argv, serves
// wait and release by request id, and a refused link spawns nothing.
func TestBorrowClaimDetach(t *testing.T) {
	s := newOfferSandbox(t)
	d := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--rights", "info", "--no-screen"))
	claimURL := d["claim_url"].(string)
	callerState := shortCLIStateDir(t, "ds-cld-")
	if _, err := lend.SaveConfig(callerState, lend.Config{Version: 1, Brokers: []string{s.broker}, Transport: lend.TransportRelay}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, pid := range liveDetachedWorkers(t, s.deviceSlot) {
			if n, err := strconv.Atoi(pid); err == nil {
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})
	callerEnv := s.envList("", map[string]string{"DEVICE_SLOT_STATE_DIR": callerState})
	run := func(stdin string, args ...string) offerCall {
		cmd := exec.Command(s.deviceSlot, args...)
		cmd.Env = callerEnv
		cmd.Stdin = strings.NewReader(stdin)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		start := time.Now()
		err := cmd.Run()
		c := offerCall{stdout: out.String(), stderr: errb.String(), took: time.Since(start)}
		if ee, ok := err.(*exec.ExitError); ok {
			c.code = ee.ExitCode()
		}
		return c
	}

	// A refused link (expired) fails in the launcher and spawns nothing.
	expired := mintClaimURL(t, s.broker, lend.OfferTerms{Rights: lend.RightsInfo, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, TTL: 15 * time.Minute}, 10*time.Second, time.Now().Add(-time.Hour))
	if c := run(expired+"\n", "--json", "borrow", "claim", "--detach"); c.code == 0 || !strings.Contains(c.stdout, `"device_code_expired"`) {
		t.Fatalf("expired claim --detach = %d %s", c.code, c.stdout)
	}
	if w := liveDetachedWorkers(t, s.deviceSlot); len(w) != 1 { // the lend offer worker only
		t.Fatalf("workers after a refused claim = %v", w)
	}

	c := run(claimURL+"\n", "--json", "borrow", "claim", "--detach")
	out := offerData(t, c)
	if c.took > 2*time.Second || strings.Contains(c.stdout+c.stderr, claimURL) {
		t.Fatalf("claim --detach took %s or echoed the link", c.took)
	}
	id := out["request_id"].(string)
	if !store.ValidBorrowRequestID(id) || out["rights"] != "info" || out["screen"] != false {
		t.Fatalf("claim --detach output = %v", out)
	}
	for _, pid := range liveDetachedWorkers(t, s.deviceSlot) {
		argv, _ := exec.Command("ps", "-ww", "-o", "command=", "-p", pid).Output()
		if strings.Contains(string(argv), claimURL) || strings.Contains(string(argv), "claim#") {
			t.Fatalf("worker %s argv carries the link: %s", pid, argv)
		}
	}
	hold := offerData(t, run("", "--json", "borrow", "wait", "--request", id, "--timeout", "20s"))
	if hold["lease_id"] != d["lease_id"] || hold["adb_server_socket"] == nil {
		t.Fatalf("wait = %v", hold)
	}
	rel := offerData(t, run("", "--json", "borrow", "release", "--request", id))
	if rel["outcome"] != "released" {
		t.Fatalf("release = %v", rel)
	}
	waitFor(t, 5*time.Second, func() bool {
		h := historyOf(t, s)
		return len(h) > 0 && h[0].LeaseID == d["lease_id"] && h[0].Cause == lend.CauseCallerReleased
	})
	assertNoSecretsUnderDir(t, callerState, claimURL)
}

// TestBorrowClaimDryRunText: the text renderer handles the dry-run preview.
func TestBorrowClaimDryRunText(t *testing.T) {
	now := time.Now()
	trusted := "https://relay.example.com/slot"
	link := mintClaimURL(t, trusted, lend.OfferTerms{Rights: lend.RightsInteract, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, RequireScreen: true, TTL: 15 * time.Minute}, 5*time.Minute, now)
	stateDir := t.TempDir()
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, Brokers: []string{trusted}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := Execute(Build(), Process{
		Argv0:   "device-slot",
		Args:    []string{"--pretty", "borrow", "claim", "--hold", "--dry-run"},
		Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}[k] },
		Home:    t.TempDir(),
		Cwd:     t.TempDir(),
		Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: io.Discard},
	})
	if code != 0 || !strings.Contains(out.String(), "dry-run borrow claim: android emulator rights=interact") || strings.Contains(out.String(), link) {
		t.Fatalf("exit %d: %q", code, out.String())
	}
}

// lockedBuffer is a bytes.Buffer a test can read while os/exec's copy
// goroutine still writes a live child's output into it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestBorrowClaimGUIBrowserFailureLeavesNoInvisibleLease witnesses spec §4.5:
// on the applet path (no terminal), a browser that will not open ends the
// claim before the link is used: zero broker dials, a native dialog naming
// the Terminal fallback, and no #boot= URL anywhere the user cannot see.
func TestBorrowClaimGUIBrowserFailureLeavesNoInvisibleLease(t *testing.T) {
	now := time.Now()
	trusted := "https://relay.example.com/slot"
	terms := lend.OfferTerms{Rights: lend.RightsInteract, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, RequireScreen: true, TTL: 15 * time.Minute}
	link := mintClaimURL(t, trusted, terms, 5*time.Minute, now)
	stateDir := t.TempDir()
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, Brokers: []string{trusted}}); err != nil {
		t.Fatal(err)
	}
	mac := &recordingMac{failOpen: true}
	dialer := &recordingDialer{}
	var out, errb bytes.Buffer
	code := Execute(Build(), Process{
		Argv0:            "device-slot",
		Args:             []string{"--json", "borrow", "claim", "--gui"},
		Getenv:           func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}[k] },
		Home:             t.TempDir(),
		Cwd:              t.TempDir(),
		Now:              time.Now,
		Streams:          envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &errb},
		Mac:              mac,
		BrokerHTTPClient: dialer.client(),
	})
	if code == 0 {
		t.Fatalf("a failed browser open exited 0: %s", out.String())
	}
	if len(dialer.addrs) != 0 {
		t.Fatalf("the claim dialed the broker after the browser failed: %v", dialer.addrs)
	}
	if mac.opens != 1 || len(mac.dialogs) != 1 || !strings.Contains(mac.dialogs[0], "borrow claim --ui") {
		t.Fatalf("opens %d, dialogs %v", mac.opens, mac.dialogs)
	}
	all := out.String() + errb.String() + strings.Join(mac.dialogs, "\n")
	if strings.Contains(all, "#boot=") || strings.Contains(all, link) {
		t.Fatalf("a bearer URL leaked: %s", all)
	}
	if entries, _ := os.ReadDir(store.LeasesDir(stateDir)); len(entries) != 0 {
		t.Fatalf("a lease file was left: %v", entries)
	}
}

// TestBorrowHoldTextShowsTheUIFallback: when no browser opened the WebUI,
// text mode prints its launch URL as a shell comment, so the KEY=VALUE
// lines stay eval-safe and the URL is not evaluated.
func TestBorrowHoldTextShowsTheUIFallback(t *testing.T) {
	const url = "http://127.0.0.1:49152/#boot=abc&x=1"
	for _, info := range []borrowHoldInfo{
		{AndroidSerial: "emulator-5554", DeviceSlotLease: "sl-1", DeviceSlotScreenSocket: "/tmp/s.sock", ScreenUIURL: url},
		{Platform: tunnel.PlatformIOS, DeviceKind: "simulator", DeviceSlotLease: "sl-1", DeviceSlotScreenSocket: "/tmp/s.sock", ScreenUIURL: url},
	} {
		text := textBorrowHold(info)
		if !strings.Contains(text, "# screen ui: open "+url) {
			t.Fatalf("no fallback line:\n%s", text)
		}
		out, err := exec.Command("/bin/sh", "-c", `eval "$1" && printf '%s' "$DEVICE_SLOT_LEASE"`, "sh", text).CombinedOutput()
		if err != nil || string(out) != "sl-1" {
			t.Fatalf("eval of the text output = %q, %v", out, err)
		}
		info.ScreenUIURL = ""
		if strings.Contains(textBorrowHold(info), "screen ui") {
			t.Fatal("a fallback line with no URL")
		}
	}
}

// TestBorrowClaimGUIClaimNotFoundDeliversEndToBrowser verifies that when
// `borrow claim --gui` opens the loopback screen WebUI and the broker then
// returns 404 not_found (the remote offer already ended or was claimed), the
// server delivers the real `not_found` end state to the opening tab before
// closing instead of dropping the server and causing a misleading
// "Picture disconnected" screen, and returns a claim-specific next_action.
func TestBorrowClaimGUIClaimNotFoundDeliversEndToBrowser(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"ok":false,"code":"not_found","error":"no caller waiting for lend invitation"}`))
	}))
	defer ts.Close()

	brokerURL := ts.URL + "/slot"
	now := time.Now()
	terms := lend.OfferTerms{Rights: lend.RightsView, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, RequireScreen: true, TTL: 15 * time.Minute}
	link := mintClaimURL(t, brokerURL, terms, 5*time.Minute, now)

	stateDir := t.TempDir()
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, Brokers: []string{brokerURL}}); err != nil {
		t.Fatal(err)
	}

	gotStateCh := make(chan screenui.StateView, 1)
	gotErrCh := make(chan error, 1)
	mac := &recordingMac{
		onOpen: func(launchURL string) {
			// Simulate a browser tab finishing launch slightly after lend.Claim
			// already returned 404, exchanging #boot= and fetching /api/state.
			go func() {
				time.Sleep(40 * time.Millisecond)
				origin, frag, ok := strings.Cut(launchURL, "/#boot=")
				if !ok || origin == "" || frag == "" {
					gotErrCh <- envelope.New(envelope.CodeInternal, "unexpected launch URL")
					return
				}
				client := &http.Client{Timeout: 3 * time.Second}
				req, _ := http.NewRequest(http.MethodPost, origin+"/api/session", strings.NewReader(`{"boot":"`+frag+`"}`))
				req.Header.Set("Origin", origin)
				req.Header.Set("Sec-Fetch-Site", "same-origin")
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					gotErrCh <- err
					return
				}
				var ex struct {
					Token string `json:"token"`
				}
				err = json.NewDecoder(resp.Body).Decode(&ex)
				_ = resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK || ex.Token == "" {
					gotErrCh <- envelope.New(envelope.CodeInternal, "session exchange failed: status=%d err=%v", resp.StatusCode, err)
					return
				}
				sreq, _ := http.NewRequest(http.MethodGet, origin+"/api/state", nil)
				sreq.Header.Set(screenui.HeaderSessionToken, ex.Token)
				sresp, err := client.Do(sreq)
				if err != nil {
					gotErrCh <- err
					return
				}
				var st screenui.StateView
				err = json.NewDecoder(sresp.Body).Decode(&st)
				_ = sresp.Body.Close()
				if err != nil {
					gotErrCh <- err
					return
				}
				gotStateCh <- st
			}()
		},
	}

	var out, errb bytes.Buffer
	code := Execute(Build(), Process{
		Argv0:            "device-slot",
		Args:             []string{"--json", "borrow", "claim", "--gui"},
		Getenv:           func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}[k] },
		Home:             t.TempDir(),
		Cwd:              t.TempDir(),
		Now:              time.Now,
		Streams:          envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &errb},
		Mac:              mac,
		BrokerHTTPClient: ts.Client(),
	})
	if code == 0 {
		t.Fatalf("expected non-zero exit on 404 claim, got 0: %s", out.String())
	}

	select {
	case err := <-gotErrCh:
		t.Fatalf("simulated browser failed to read terminal state: %v", err)
	case st := <-gotStateCh:
		if st.End == nil || st.End.Code != string(envelope.CodeNotFound) {
			t.Fatalf("browser /api/state end = %+v, want code=not_found", st.End)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("browser never observed /api/state")
	}

	var envOut struct {
		Error struct {
			Code       string `json:"code"`
			Hint       string `json:"hint"`
			NextAction string `json:"next_action"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &envOut); err != nil {
		t.Fatalf("decode CLI envelope: %v (%s)", err, out.String())
	}
	if envOut.Error.Code != string(envelope.CodeNotFound) {
		t.Fatalf("CLI error code = %q, want not_found", envOut.Error.Code)
	}
	if envOut.Error.NextAction == "device-slot ls" || !strings.Contains(envOut.Error.Hint, "lend offer") {
		t.Fatalf("unexpected claim not_found hint/next_action: hint=%q next_action=%q", envOut.Error.Hint, envOut.Error.NextAction)
	}
}
