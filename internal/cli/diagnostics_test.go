package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestSchemaErrorsEveryCodeHasActionableDefaults(t *testing.T) {
	reg := BuildFor(registry.DefaultProgram)
	var out, errb bytes.Buffer
	code := Execute(reg, Process{
		Argv0:   registry.DefaultProgram,
		Args:    []string{"schema", "errors", "--json"},
		Getenv:  func(string) string { return "" },
		Environ: func() []string { return nil },
		Home:    t.TempDir(),
		Cwd:     t.TempDir(),
		Streams: envelope.Streams{Out: &out, Err: &errb},
	})
	if code != 0 || errb.Len() != 0 {
		t.Fatalf("schema errors failed: code=%d stderr=%q stdout=%s", code, errb.String(), out.String())
	}
	var doc struct {
		OK   bool `json:"ok"`
		Data struct {
			Codes  []envelope.CodeInfo                    `json:"codes"`
			Errors map[envelope.Code]envelope.CodeSummary `json:"errors"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || !doc.OK {
		t.Fatalf("parse schema errors: err=%v out=%s", err, out.String())
	}
	if len(doc.Data.Codes) == 0 || len(doc.Data.Codes) != len(doc.Data.Errors) {
		t.Fatalf("codes len=%d errors len=%d", len(doc.Data.Codes), len(doc.Data.Errors))
	}
	for _, c := range doc.Data.Codes {
		if c.Hint == "" {
			t.Errorf("schema errors code %q has empty hint", c.Code)
		}
		if c.NextAction == "" {
			t.Errorf("schema errors code %q has empty next_action", c.Code)
		}
		s, ok := doc.Data.Errors[c.Code]
		if !ok || s.Hint != c.Hint || s.NextAction != c.NextAction || s.Retryable != c.Retryable {
			t.Errorf("schema errors map[%q] = %+v, want hint=%q next_action=%q retryable=%v",
				c.Code, s, c.Hint, c.NextAction, c.Retryable)
		}
	}
}

func TestFallbackDiagnosticsZeroSecretAndActionable(t *testing.T) {
	zeroSecretRegexes := []*regexp.Regexp{
		regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}:[0-9a-f:]*:[0-9a-f]{1,4}\b`),
		regexp.MustCompile(`[0-9A-Za-z\]]:\d{2,5}\b|\b54321\b`),
		regexp.MustCompile(`(?i)(?:https?|wss?|stun|turn)://|stun:[a-z0-9.-]+`),
		regexp.MustCompile(`(?i)sentineluser`),
	}
	cases := []struct {
		reason       tunnel.FallbackReason
		wantContains []string
	}{
		{
			reason:       tunnel.FallbackICETimeout,
			wantContains: []string{"ice_timeout", "Fake-IP", "fake-ip-filter", "DIRECT", "--turn-uri", "--turn-secret-stdin", "--relay-max-fps", "--relay-bit-rate"},
		},
		{
			reason:       tunnel.FallbackUDPBlocked,
			wantContains: []string{"udp_blocked", "macOS", "SSH", "lend offer", "borrow --detach"},
		},
	}
	for _, tc := range cases {
		w := fallbackDiagnosticWarning(tc.reason)
		if w == "" {
			t.Fatalf("fallbackDiagnosticWarning(%q) returned empty string", tc.reason)
		}
		for _, needle := range tc.wantContains {
			if !strings.Contains(w, needle) {
				t.Errorf("warning for %q missing %q: %s", tc.reason, needle, w)
			}
		}
		for _, re := range zeroSecretRegexes {
			if m := re.FindString(w); m != "" {
				t.Errorf("warning for %q matched forbidden secret regex %s (%q): %s", tc.reason, re, m, w)
			}
		}
	}
	if w := fallbackDiagnosticWarning(tunnel.FallbackForcedRelay); w != "" {
		t.Fatalf("unexpected warning for forced_relay: %q", w)
	}

	// Verify every CLI flag advertised in fallback warnings is registered on its target verb (S1).
	reg := BuildFor(registry.DefaultProgram)
	hasFlag := func(verbPath []string, flagName string) bool {
		v := reg.Find(verbPath...)
		if v == nil {
			return false
		}
		for _, f := range v.Flags {
			if f.Name == flagName {
				return true
			}
		}
		return false
	}
	for _, check := range []struct {
		verb []string
		flag string
	}{
		{[]string{"lend", "setup"}, "turn-uri"},
		{[]string{"lend", "setup"}, "turn-secret-stdin"},
		{[]string{"borrow", "run"}, "relay-max-fps"},
		{[]string{"borrow", "run"}, "relay-bit-rate"},
	} {
		if !hasFlag(check.verb, check.flag) {
			t.Errorf("advertised flag --%s is not registered on %v", check.flag, check.verb)
		}
	}
	if strings.Contains(fallbackDiagnosticWarning(tunnel.FallbackICETimeout), "--turn-secret ") {
		t.Fatalf("ice_timeout warning must never advertise secret-in-argv flag --turn-secret")
	}

	// Unclaimed phase=offered reservations must not suppress recent ended fallback warnings (S4).
	recent := []lend.HistoryEntry{{
		LeaseID:     "sl-recent1",
		CloseReport: &lend.CloseReport{FallbackReason: tunnel.FallbackICETimeout},
	}}
	offeredOnly := []activeLendStatus{{LeaseID: "sl-offer1", Phase: store.LendPhaseOffered}}
	if got := lendStatusFallbackWarnings(offeredOnly, recent); len(got) != 1 || !strings.Contains(got[0], "ice_timeout") {
		t.Fatalf("offered-only active list suppressed recent warning: %v", got)
	}
	servingClean := []activeLendStatus{{LeaseID: "sl-live1", Phase: store.LendPhaseActive}}
	if got := lendStatusFallbackWarnings(servingClean, recent); len(got) != 0 {
		t.Fatalf("healthy active serving lend should not inherit stale recent warning: %v", got)
	}
}

func TestGuardRefusedHintMatchesNonForceGuardSite(t *testing.T) {
	reg := BuildFor(registry.DefaultProgram)
	var out, errb bytes.Buffer
	code := Execute(reg, Process{
		Argv0:   registry.DefaultProgram,
		Args:    []string{"ios", "uninstall", "com.apple.Preferences", "--socket", "/tmp/fake-ios.sock", "--dry-run", "--json"},
		Getenv:  func(string) string { return "" },
		Environ: func() []string { return nil },
		Home:    t.TempDir(),
		Cwd:     t.TempDir(),
		Streams: envelope.Streams{Out: &out, Err: &errb},
	})
	if code != 6 {
		t.Fatalf("expected guard_refused exit 6, got code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	var doc struct {
		Error *envelope.Error `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Error == nil {
		t.Fatalf("parse error envelope: %v (%s)", err, out.String())
	}
	if doc.Error.Code != envelope.CodeGuardRefused {
		t.Fatalf("code = %s, want guard_refused", doc.Error.Code)
	}
	if strings.Contains(doc.Error.Hint, "--force") || strings.Contains(doc.Error.Hint, "agent harness") {
		t.Fatalf("non-force guard_refused got force-release hint: %+v", doc.Error)
	}
	if doc.Error.NextAction != "device-slot ios uninstall --help" {
		t.Fatalf("next_action = %q, want verb-specific help", doc.Error.NextAction)
	}
}

func TestBorrowConnectedAndLendStatusEmitFallbackDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reason       tunnel.FallbackReason
		wantContains []string
	}{
		{
			name:         "ice_timeout",
			reason:       tunnel.FallbackICETimeout,
			wantContains: []string{"Fake-IP", "--turn-uri", "--relay-max-fps"},
		},
		{
			name:         "udp_blocked",
			reason:       tunnel.FallbackUDPBlocked,
			wantContains: []string{"macOS", "SSH"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, brokerURL := startBorrowE2EBroker(t)
			adbPort := startBorrowE2EUpstreamADB(t, "USB-DIAG-1", "USB-OTHER", map[string]string{"ro.product.model": "Pixel_9"})
			ownerState := shortCLIStateDir(t, "ds-dgo-")
			callerState := shortCLIStateDir(t, "ds-dgc-")
			ownerHome := shortCLIStateDir(t, "ds-dgh-")
			callerHome := shortCLIStateDir(t, "ds-dgq-")

			if _, err := lend.SaveConfig(ownerState, lend.Config{
				Version:   lend.ConfigVersion,
				Brokers:   []string{brokerURL},
				Transport: lend.TransportAuto,
			}); err != nil {
				t.Fatal(err)
			}

			failDirect := &cliFakeFallbackDirect{
				reason:     tc.reason,
				callerAttr: &tunnel.PathAttribution{FallbackReason: tc.reason},
				hostAttr:   &tunnel.PathAttribution{FallbackReason: tc.reason},
			}
			reg := BuildFor(registry.DefaultProgram)

			// Start Caller: borrow --hold (auto transport, failing direct with tc.reason).
			var callerOut, callerErr diagSyncBuffer
			callerDone := make(chan int, 1)
			go func() {
				env := map[string]string{"DEVICE_SLOT_STATE_DIR": callerState, "HOME": callerHome}
				callerDone <- Execute(reg, Process{
					Argv0:          registry.DefaultProgram,
					Args:           []string{"--json", "borrow", "--broker", brokerURL, "--ttl", "2m", "--transport", "auto", "--no-stun", "--direct-timeout", "1s", "--hold"},
					Getenv:         func(k string) string { return env[k] },
					Environ:        func() []string { return nil },
					Home:           callerHome,
					Cwd:            callerHome,
					DirectProvider: failDirect,
					RelayAfter:     50 * time.Millisecond,
					Streams:        envelope.Streams{Out: &callerOut, Err: &callerErr},
				})
			}()

			// Wait for lend_link on Caller stderr.
			webURL := waitForEventField(t, &callerErr, "lend_link", "web_url", 5*time.Second)

			// Start Owner: lend accept.
			var ownerOut, ownerErr diagSyncBuffer
			ownerDone := make(chan int, 1)
			go func() {
				env := map[string]string{"DEVICE_SLOT_STATE_DIR": ownerState, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": ownerHome}
				ownerDone <- Execute(reg, Process{
					Argv0:   registry.DefaultProgram,
					Args:    []string{"--json", "lend", "accept"},
					Getenv:  func(k string) string { return env[k] },
					Environ: func() []string { return nil },
					Home:    ownerHome,
					Cwd:     ownerHome,
					ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
						"USB-DIAG-1": {Serial: "USB-DIAG-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "22"}},
					}},
					DirectProvider: failDirect,
					RelayAfter:     50 * time.Millisecond,
					LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
						return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-DIAG-1", Rights: lend.RightsDebug, TTL: 90 * time.Second}, nil
					}),
					Streams: envelope.Streams{In: strings.NewReader(webURL + "\n"), Out: &ownerOut, Err: &ownerErr},
				})
			}()

			// Wait for borrow_connected on Caller stderr and lend_active on Owner stderr.
			connLine := waitForEventLine(t, &callerErr, "borrow_connected", 10*time.Second)
			var connEv borrowConnectedEvent
			if err := json.Unmarshal([]byte(connLine), &connEv); err != nil {
				t.Fatalf("parse borrow_connected: %v (%s)", err, connLine)
			}
			if connEv.FallbackReason != tc.reason {
				t.Fatalf("borrow_connected fallback_reason = %q, want %q", connEv.FallbackReason, tc.reason)
			}
			if connEv.Hint == "" || len(connEv.Warnings) == 0 {
				t.Fatalf("borrow_connected missing hint/warnings: %+v", connEv)
			}
			for _, needle := range tc.wantContains {
				if !strings.Contains(connEv.Hint, needle) {
					t.Errorf("borrow_connected hint missing %q: %s", needle, connEv.Hint)
				}
			}

			activeLine := waitForEventLine(t, &ownerErr, "lend_active", 10*time.Second)
			for _, needle := range tc.wantContains {
				if !strings.Contains(activeLine, needle) {
					t.Errorf("lend_active missing %q: %s", needle, activeLine)
				}
			}

			// Verify borrow --hold stdout envelope carries warnings too.
			var holdDoc struct {
				OK       bool           `json:"ok"`
				Data     borrowHoldInfo `json:"data"`
				Warnings []string       `json:"warnings"`
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				raw := strings.TrimSpace(callerOut.String())
				if raw != "" {
					if err := json.Unmarshal([]byte(raw), &holdDoc); err == nil && holdDoc.OK {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !holdDoc.OK || len(holdDoc.Warnings) == 0 {
				t.Fatalf("borrow --hold envelope missing fallback warnings: out=%s", callerOut.String())
			}

			// While active: `lend status` reports active path/fallback_reason and warnings.
			checkLendStatus := func(label string, expectActive bool) {
				t.Helper()
				var stOut, stErr bytes.Buffer
				env := map[string]string{"DEVICE_SLOT_STATE_DIR": ownerState, "HOME": ownerHome}
				rc := Execute(reg, Process{
					Argv0:   registry.DefaultProgram,
					Args:    []string{"lend", "status", "--json"},
					Getenv:  func(k string) string { return env[k] },
					Environ: func() []string { return nil },
					Home:    ownerHome,
					Cwd:     ownerHome,
					Streams: envelope.Streams{Out: &stOut, Err: &stErr},
				})
				if rc != 0 {
					t.Fatalf("%s lend status exit=%d out=%s err=%s", label, rc, stOut.String(), stErr.String())
				}
				var stDoc struct {
					OK       bool             `json:"ok"`
					Data     lendStatusOutput `json:"data"`
					Warnings []string         `json:"warnings"`
				}
				if err := json.Unmarshal(stOut.Bytes(), &stDoc); err != nil || !stDoc.OK {
					t.Fatalf("%s parse lend status: err=%v out=%s", label, err, stOut.String())
				}
				if expectActive {
					if len(stDoc.Data.Active) != 1 || stDoc.Data.Active[0].FallbackReason != tc.reason {
						t.Fatalf("%s active lends = %+v, want 1 active with fallback=%q", label, stDoc.Data.Active, tc.reason)
					}
				} else if len(stDoc.Data.Recent) == 0 {
					t.Fatalf("%s expected recent history entry", label)
				}
				joined := strings.Join(stDoc.Warnings, "\n")
				for _, needle := range tc.wantContains {
					if !strings.Contains(joined, needle) {
						t.Errorf("%s lend status warnings missing %q: %v", label, needle, stDoc.Warnings)
					}
				}
			}
			// Wait briefly for async recordActiveLendFallback persistence after lend_active.
			waitActive := time.Now().Add(3 * time.Second)
			for time.Now().Before(waitActive) {
				var stOut, stErr bytes.Buffer
				env := map[string]string{"DEVICE_SLOT_STATE_DIR": ownerState, "HOME": ownerHome}
				if Execute(reg, Process{
					Argv0:   registry.DefaultProgram,
					Args:    []string{"lend", "status", "--json"},
					Getenv:  func(k string) string { return env[k] },
					Environ: func() []string { return nil },
					Home:    ownerHome,
					Cwd:     ownerHome,
					Streams: envelope.Streams{Out: &stOut, Err: &stErr},
				}) == 0 {
					var stDoc struct {
						Data lendStatusOutput `json:"data"`
					}
					if json.Unmarshal(stOut.Bytes(), &stDoc) == nil && len(stDoc.Data.Active) == 1 && stDoc.Data.Active[0].FallbackReason == tc.reason {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			checkLendStatus("active", true)

			// Release the borrow cleanly and verify `lend status` still emits the warning from recent history.
			var relOut, relErr bytes.Buffer
			relEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": callerState, "HOME": callerHome}
			if rc := Execute(reg, Process{
				Argv0:   registry.DefaultProgram,
				Args:    []string{"borrow", "release", "--lease", holdDoc.Data.LeaseID, "--json"},
				Getenv:  func(k string) string { return relEnv[k] },
				Environ: func() []string { return nil },
				Home:    callerHome,
				Cwd:     callerHome,
				Streams: envelope.Streams{Out: &relOut, Err: &relErr},
			}); rc != 0 {
				t.Fatalf("borrow release exit=%d out=%s err=%s", rc, relOut.String(), relErr.String())
			}
			select {
			case <-callerDone:
			case <-time.After(10 * time.Second):
				t.Fatal("caller did not finish")
			}
			select {
			case <-ownerDone:
			case <-time.After(10 * time.Second):
				t.Fatal("owner did not finish")
			}
			checkLendStatus("recent", false)
		})
	}
}

func TestScreenAndCleanupFailureHintsIncludeDiagnosticPaths(t *testing.T) {
	stateDir := shortCLIStateDir(t, "ds-dcp-")
	home := t.TempDir()
	serial := "USB-PARK-1"
	wantCleanupPath := store.CleanupPendingFile(stateDir, serial)
	wantAuditPath := store.AuditLogPath(stateDir)

	// 1. Slot lease against a cleanup_pending parked slot names concrete cleanup_pending + audit.jsonl paths.
	if err := store.WriteCleanupPending(stateDir, serial, "unconfirmed reverse removal", time.Now()); err != nil {
		t.Fatal(err)
	}
	reg := BuildFor(registry.DefaultProgram)
	var out, errb bytes.Buffer
	env := map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir, "HOME": home}
	code := Execute(reg, Process{
		Argv0:   registry.DefaultProgram,
		Args:    []string{"lease", "--serial", serial, "--owner", "tester", "--json"},
		Getenv:  func(k string) string { return env[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
			serial: {Serial: serial, State: "device", Props: map[string]string{"model": "Pixel"}},
		}},
		Streams: envelope.Streams{Out: &out, Err: &errb},
	})
	if code != 5 {
		t.Fatalf("lease parked slot exit=%d want 5; out=%s err=%s", code, out.String(), errb.String())
	}
	var errDoc struct {
		Error *envelope.Error `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &errDoc); err != nil || errDoc.Error == nil {
		t.Fatalf("parse lease error: %v (%s)", err, out.String())
	}
	if errDoc.Error.Code != envelope.CodeCleanupPending {
		t.Fatalf("code = %s, want cleanup_pending", errDoc.Error.Code)
	}
	if !strings.Contains(errDoc.Error.Hint, wantCleanupPath) || !strings.Contains(errDoc.Error.Hint, wantAuditPath) {
		t.Fatalf("lease cleanup_pending hint missing concrete paths:\n got: %s\nwant: %s and %s", errDoc.Error.Hint, wantCleanupPath, wantAuditPath)
	}

	// 2. HostBridge.MarkCleanupPending with <stateDir>/rev names concrete paths.
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:   "sl-diag1",
			Slot:      serial,
			Serial:    serial,
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(5 * time.Minute),
		},
		Policy:        adbproto.FullPolicy(),
		DialUpstream:  adbbridge.DefaultUpstreamDialer("5037"),
		RevSocketRoot: store.RevSocketDir(stateDir),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	cpErr := envelope.As(bridge.MarkCleanupPending("reverse list failed"))
	if !strings.Contains(cpErr.Hint, wantCleanupPath) || !strings.Contains(cpErr.Hint, wantAuditPath) {
		t.Fatalf("bridge MarkCleanupPending hint missing concrete paths: %s", cpErr.Hint)
	}

	// 3. screen.StartSession on a parked slot names concrete paths.
	_, sessErr := screen.StartSession(context.Background(), screen.SessionConfig{
		Bridge:   bridge,
		StateDir: stateDir,
		Rights:   screen.RightsView,
	})
	if sessErr == nil {
		t.Fatal("expected screen.StartSession on parked slot to fail")
	}
	se := envelope.As(sessErr)
	if !strings.Contains(se.Hint, wantCleanupPath) || !strings.Contains(se.Hint, wantAuditPath) {
		t.Fatalf("screen.StartSession hint missing concrete paths: %s", se.Hint)
	}
	_ = os.Remove(wantCleanupPath)
}

type diagSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *diagSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *diagSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForEventLine(t *testing.T, buf *diagSyncBuffer, eventName string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(buf.String(), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil && m["event"] == eventName {
				return line
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for event %q in stderr:\n%s", eventName, buf.String())
	return ""
}

func waitForEventField(t *testing.T, buf *diagSyncBuffer, eventName, field string, timeout time.Duration) string {
	t.Helper()
	line := waitForEventLine(t, buf, eventName, timeout)
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("unmarshal %s: %v", eventName, err)
	}
	v, _ := m[field].(string)
	if v == "" {
		t.Fatalf("event %s missing field %q: %s", eventName, field, line)
	}
	return v
}
