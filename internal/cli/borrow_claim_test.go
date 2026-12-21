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
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// recordingMac records dialogs (Run) and browser opens (RunWithInput).
type recordingMac struct {
	mu      sync.Mutex
	dialogs []string
	opens   int
}

func (m *recordingMac) Run(_ context.Context, tool string, args ...string) (MacToolResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dialogs = append(m.dialogs, tool+" "+strings.Join(args, " "))
	return MacToolResult{}, nil
}

func (m *recordingMac) RunWithInput(context.Context, io.Reader, string, ...string) (MacToolResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opens++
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
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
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
