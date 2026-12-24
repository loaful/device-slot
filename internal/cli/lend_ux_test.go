package cli_test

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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/lock"
)

func startWrappedFakeCLIBroker(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	b, err := broker.NewServer(broker.Config{PathPrefix: "/slot", BrokerID: "test-ux-broker"})
	if err != nil {
		t.Fatal(err)
	}
	var h http.Handler = b.Handler()
	if wrap != nil {
		h = wrap(h)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		_ = b.Close(context.Background())
		ts.Close()
	})
	return ts.URL + "/slot"
}

func decodeCLIError(t *testing.T, raw string) (code, msg, hint string) {
	t.Helper()
	var doc struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode error envelope %q: %v", raw, err)
	}
	if doc.OK || doc.Error == nil {
		t.Fatalf("expected error envelope, got %q", raw)
	}
	return doc.Error.Code, doc.Error.Message, doc.Error.Hint
}

func TestBorrowSameStateSelfOpenGuardCLIAndGUI(t *testing.T) {
	var hostDials atomic.Int32
	brokerURL := startWrappedFakeCLIBroker(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
				hostDials.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})

	sameState := shortCLIDir(t, "ds-self-a-")
	sameHome := shortCLIDir(t, "ds-self-ha-")
	otherState := shortCLIDir(t, "ds-self-b-")
	otherHome := shortCLIDir(t, "ds-self-hb-")
	if _, err := lend.SaveConfig(sameState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}, Transport: lend.TransportRelay}); err != nil {
		t.Fatal(err)
	}
	if _, err := lend.SaveConfig(otherState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}, Transport: lend.TransportRelay}); err != nil {
		t.Fatal(err)
	}

	dev := startPlaybookADB(t)
	_, adbPort, err := net.SplitHostPort(dev.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// Start `borrow --hold` in sameState.
	errR, errW := io.Pipe()
	outR, outW := io.Pipe()
	borrowDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		defer outW.Close()
		env := map[string]string{
			"DEVICE_SLOT_STATE_DIR": sameState,
			"HOME":                  sameHome,
			"PATH":                  os.Getenv("PATH"),
		}
		borrowDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "--broker", brokerURL, "--rights", "info", "--transport", "relay", "--ttl", "2m", "--hold"},
			Getenv:  func(k string) string { return env[k] },
			Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + sameHome} },
			Home:    sameHome,
			Cwd:     sameHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW},
		})
	}()

	// Wait for lend_link event.
	sc := bufio.NewScanner(errR)
	var linkLine string
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"event":"lend_link"`) {
			linkLine = sc.Text()
			break
		}
	}
	go func() {
		for sc.Scan() {
		}
	}()
	var linkEvt struct {
		DirectURL string `json:"direct_url"`
		RID       string `json:"rid"`
	}
	if err := json.Unmarshal([]byte(linkLine), &linkEvt); err != nil || linkEvt.DirectURL == "" || linkEvt.RID == "" {
		t.Fatalf("unexpected lend_link (%v): %q", err, linkLine)
	}

	// 1. CLI `lend accept` in the SAME state root refuses locally with zero broker host dials.
	var cliOut bytes.Buffer
	sameEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": sameState, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": sameHome}
	cliCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept"},
		Getenv:  func(k string) string { return sameEnv[k] },
		Environ: func() []string { return nil },
		Home:    sameHome,
		Cwd:     sameHome,
		ADB:     &dynamicFakeADB{},
		LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			t.Error("presenter must not run on own invitation")
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}),
		Streams: envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &cliOut, Err: &bytes.Buffer{}},
	})
	if cliCode != 6 {
		t.Fatalf("same-state CLI lend accept exit = %d, want 6 (out=%s)", cliCode, cliOut.String())
	}
	errCode, _, errHint := decodeCLIError(t, cliOut.String())
	if errCode != string(envelope.CodeLendOwnInvitation) {
		t.Fatalf("same-state CLI error.code = %q, want %q", errCode, envelope.CodeLendOwnInvitation)
	}
	if !strings.Contains(errHint, "这是你创建的邀请，请发给手机持有人") {
		t.Fatalf("same-state CLI hint = %q, want Chinese self-open guidance", errHint)
	}
	if got := hostDials.Load(); got != 0 {
		t.Fatalf("fake broker saw %d role=host dials after CLI same-state accept, want 0", got)
	}

	// 2. GUI `lend accept --gui` in the SAME state root also refuses locally with zero broker host dials and zero loopback page.
	mac := newFakeGUIMacTools()
	var guiOut bytes.Buffer
	guiCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return sameEnv[k] },
		Environ: func() []string { return nil },
		Home:    sameHome,
		Cwd:     sameHome,
		ADB:     &dynamicFakeADB{},
		Mac:     mac,
		Streams: envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &guiOut, Err: &bytes.Buffer{}},
	})
	if guiCode != 6 {
		t.Fatalf("same-state GUI lend accept exit = %d, want 6 (out=%s)", guiCode, guiOut.String())
	}
	errCode, _, _ = decodeCLIError(t, guiOut.String())
	if errCode != string(envelope.CodeLendOwnInvitation) {
		t.Fatalf("same-state GUI error.code = %q, want %q", errCode, envelope.CodeLendOwnInvitation)
	}
	if got := hostDials.Load(); got != 0 {
		t.Fatalf("fake broker saw %d role=host dials after GUI same-state accept, want 0", got)
	}
	mac.mu.Lock()
	openedCount := len(mac.openedURLs)
	dialogs := append([]string(nil), mac.infoDialogs...)
	mac.mu.Unlock()
	if openedCount != 0 {
		t.Fatalf("GUI self-open guard opened %d loopback URLs, want 0", openedCount)
	}
	if len(dialogs) != 1 || !strings.Contains(dialogs[0], "这是你创建的邀请，请发给手机持有人") {
		t.Fatalf("GUI self-open dialogs = %q, want 1 dialog with Chinese self-open copy", dialogs)
	}

	// 3. Another state root can still accept the SAME waiting rid and complete the lend!
	otherADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"USB-SELF-1": {Serial: "USB-SELF-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
	}}
	otherDone := make(chan int, 1)
	go func() {
		otherEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": otherState, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": otherHome}
		otherDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept"},
			Getenv:  func(k string) string { return otherEnv[k] },
			Environ: func() []string { return nil },
			Home:    otherHome,
			Cwd:     otherHome,
			ADB:     otherADB,
			LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:      lend.ActionGrant,
					Serial:      "USB-SELF-1",
					TransportID: 1,
					Rights:      lend.RightsInfo,
					TTL:         2 * time.Minute,
				}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()

	holdLine, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow --hold stdout: %v", err)
	}
	var holdEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			LeaseID string `json:"lease_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(holdLine), &holdEnv); err != nil || !holdEnv.OK || holdEnv.Data.LeaseID == "" {
		t.Fatalf("unexpected borrow --hold output (%v): %q", err, holdLine)
	}
	if got := hostDials.Load(); got != 1 {
		t.Fatalf("expected exactly 1 role=host dial from other state root, got %d", got)
	}

	// Release borrow --hold cleanly and verify outgoing offer lock is cleaned up.
	relCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "borrow", "release", "--lease", holdEnv.Data.LeaseID},
		Getenv:  func(k string) string { return sameEnv[k] },
		Environ: func() []string { return nil },
		Home:    sameHome,
		Cwd:     sameHome,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
	})
	if relCode != 0 {
		t.Fatalf("borrow release exit = %d, want 0", relCode)
	}
	if code := <-borrowDone; code != 0 {
		t.Fatalf("borrow --hold exit = %d, want 0", code)
	}
	if code := <-otherDone; code != 0 {
		t.Fatalf("other-state lend accept exit = %d, want 0", code)
	}
	lockPath := filepath.Join(lend.OutgoingOfferDir(sameState), lend.OutgoingOfferLockFilename(linkEvt.RID))
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("outgoing offer lock remained after borrow exit: %v", err)
	}
}

func TestLendGUIErrorMapping409_429_404_AndLocalDuplicate(t *testing.T) {
	var injectedStatus atomic.Int32
	brokerURL := startWrappedFakeCLIBroker(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
				if st := injectedStatus.Load(); st > 0 {
					if st == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "1")
					}
					http.Error(w, "injected broker status", int(st))
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})

	runBrokerStatusInGUI := func(t *testing.T, status int, wantExit int, wantCode envelope.Code, wantCause string) {
		t.Helper()
		injectedStatus.Store(int32(status))
		state := shortCLIDir(t, "ds-err-st-")
		home := shortCLIDir(t, "ds-err-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		mac := newFakeGUIMacTools()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     &dynamicFakeADB{},
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &bytes.Buffer{}},
			})
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiGetState(t, browser, origin, tok, 0)
		for i := 0; i < 15 && snap.Phase == lendui.PhaseConnecting; i++ {
			snap = guiGetState(t, browser, origin, tok, snap.Version)
		}
		if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != wantCause {
			t.Fatalf("status %d page snapshot = (phase=%q cause=%q), want (ended, %q)", status, snap.Phase, snap.TerminalCause, wantCause)
		}
		if status == http.StatusConflict {
			if strings.Contains(snap.TerminalDetail, "繁忙") || strings.Contains(strings.ToLower(snap.TerminalDetail), "busy") {
				t.Fatalf("409 terminal_detail must not mention busy/繁忙: %q", snap.TerminalDetail)
			}
		}
		if status == http.StatusTooManyRequests {
			if strings.Contains(snap.TerminalDetail, "占用") || strings.Contains(strings.ToLower(snap.TerminalDetail), "occupied") {
				t.Fatalf("429 terminal_detail must not mention occupied/占用: %q", snap.TerminalDetail)
			}
		}

		code := <-done
		if code != wantExit {
			t.Fatalf("status %d exit = %d, want %d (out=%s)", status, code, wantExit, out.String())
		}
		gotCode, _, _ := decodeCLIError(t, out.String())
		if gotCode != string(wantCode) {
			t.Fatalf("status %d error.code = %q, want %q", status, gotCode, wantCode)
		}
	}

	t.Run("broker_409_lend_route_occupied", func(t *testing.T) {
		runBrokerStatusInGUI(t, http.StatusConflict, 5, envelope.CodeLendRouteOccupied, "lend_route_occupied")
	})
	t.Run("broker_429_broker_rate_limited", func(t *testing.T) {
		runBrokerStatusInGUI(t, http.StatusTooManyRequests, 1, envelope.CodeBrokerRateLimited, "broker_rate_limited")
	})
	t.Run("broker_404_caller_gone", func(t *testing.T) {
		runBrokerStatusInGUI(t, http.StatusNotFound, 4, envelope.CodeNotFound, "caller_gone")
	})

	t.Run("local_duplicate_without_reopen_socket_shows_distinct_dialog", func(t *testing.T) {
		injectedStatus.Store(0)
		state := shortCLIDir(t, "ds-dup-st-")
		home := shortCLIDir(t, "ds-dup-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}
		// Hold owner rid lock directly (simulating another local CLI worker with no reopen socket).
		ownerHandle, err := lock.TryAcquireNamed(lend.LendDir(state), lend.RIDLockFilename(sec.RID), "already open")
		if err != nil {
			t.Fatal(err)
		}
		defer ownerHandle.Release()

		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		mac := newFakeGUIMacTools()
		var out bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     &dynamicFakeADB{},
			Mac:     mac,
			Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &bytes.Buffer{}},
		})
		if code != 5 {
			t.Fatalf("local duplicate exit = %d, want 5 (out=%s)", code, out.String())
		}
		gotCode, _, _ := decodeCLIError(t, out.String())
		if gotCode != string(envelope.CodeResourceLocked) {
			t.Fatalf("local duplicate error.code = %q, want %q", gotCode, envelope.CodeResourceLocked)
		}
		mac.mu.Lock()
		dialogs := append([]string(nil), mac.infoDialogs...)
		mac.mu.Unlock()
		if len(dialogs) != 1 || !strings.Contains(dialogs[0], "此邀请已在本地打开") {
			t.Fatalf("local duplicate dialogs = %q, want distinct local-duplicate copy", dialogs)
		}
	})
}

func TestLendGUIUnattendedPickerEndToEnd(t *testing.T) {
	t.Run("no_poll_timeout_ends_as_silent_cancel_and_rid_stays_reenterable", func(t *testing.T) {
		var callerReentered atomic.Int32
		reenteredCh := make(chan struct{}, 4)
		brokerURL := startWrappedFakeCLIBroker(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					if callerReentered.Add(1) >= 2 {
						// Signal right after next.ServeHTTP registers the re-entered caller.
						go func() {
							time.Sleep(25 * time.Millisecond)
							select {
							case reenteredCh <- struct{}{}:
							default:
							}
						}()
					}
				}
				next.ServeHTTP(w, r)
			})
		})
		callerState, callerHome := shortCLIDir(t, "ds-unat-c-"), shortCLIDir(t, "ds-unat-hc-")
		hostState, hostHome := shortCLIDir(t, "ds-unat-p-"), shortCLIDir(t, "ds-unat-hp-")
		if _, err := lend.SaveConfig(hostState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}, Transport: lend.TransportRelay}); err != nil {
			t.Fatal(err)
		}
		dev := startPlaybookADB(t)
		_, adbPort, err := net.SplitHostPort(dev.ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		// Start borrow --hold in callerState.
		errR, errW := io.Pipe()
		outR, outW := io.Pipe()
		borrowDone := make(chan int, 1)
		callerEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": callerState, "HOME": callerHome, "PATH": os.Getenv("PATH")}
		go func() {
			defer errW.Close()
			defer outW.Close()
			borrowDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "borrow", "--broker", brokerURL, "--rights", "info", "--transport", "relay", "--ttl", "2m", "--hold"},
				Getenv:  func(k string) string { return callerEnv[k] },
				Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callerHome} },
				Home:    callerHome,
				Cwd:     callerHome,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW},
			})
		}()

		sc := bufio.NewScanner(errR)
		var linkLine string
		for sc.Scan() {
			if strings.Contains(sc.Text(), `"event":"lend_link"`) {
				linkLine = sc.Text()
				break
			}
		}
		go func() {
			for sc.Scan() {
			}
		}()
		var linkEvt struct {
			DirectURL string `json:"direct_url"`
		}
		if err := json.Unmarshal([]byte(linkLine), &linkEvt); err != nil || linkEvt.DirectURL == "" {
			t.Fatalf("lend_link parse failed (%v): %q", err, linkLine)
		}

		// The timeout runs from the opening of the page and whenever no poll does.
		// It is far above what a busy machine needs until the host has joined the
		// caller (one that cancels before that leaves the caller waiting where it
		// is) and between two polls; internal/lendui tests many timeouts in a row.
		const unattended = 3 * time.Second

		// First lend accept --gui: browser receives launchURL and NEVER polls /api/state -> the unattended policy silently cancels!
		hostADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
			"USB-UNAT-1": {Serial: "USB-UNAT-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
		}}
		hostEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": hostState, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": hostHome}
		mac1 := newFakeGUIMacTools()
		var out1 bytes.Buffer
		firstDone := make(chan int, 1)
		go func() {
			firstDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:                  "device-slot",
				Args:                   []string{"--json", "lend", "accept", "--gui"},
				Getenv:                 func(k string) string { return hostEnv[k] },
				Environ:                func() []string { return nil },
				Home:                   hostHome,
				Cwd:                    hostHome,
				ADB:                    hostADB,
				Mac:                    mac1,
				LendUIUnattendedPicker: &lendui.UnattendedPickerPolicy{Enabled: true, Timeout: unattended},
				Streams:                envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &out1, Err: &bytes.Buffer{}},
			})
		}()

		select {
		case <-mac1.openedCh:
		case <-time.After(time.Minute):
			t.Fatal("timed out waiting for first lend page open")
		}
		// Do NOT poll /api/state -> first accept must silently cancel cleanly (zero alert dialog).
		select {
		case code1 := <-firstDone:
			if code1 != 3 {
				t.Fatalf("first unattended accept exit = %d, want 3 (out=%s)", code1, out1.String())
			}
			gotCode, _, _ := decodeCLIError(t, out1.String())
			if gotCode != string(envelope.CodeLeaseNotApproved) {
				t.Fatalf("first unattended accept code = %q, want %q", gotCode, envelope.CodeLeaseNotApproved)
			}
		case <-time.After(time.Minute):
			t.Fatal("first unattended lend accept did not auto-cancel")
		}
		mac1.mu.Lock()
		d1 := len(mac1.infoDialogs)
		mac1.mu.Unlock()
		if d1 != 0 {
			t.Fatalf("expected 0 alert dialogs on silent unattended cancel, got %d", d1)
		}

		// Wait for Caller to re-enter /v1/lend on the exact same unconsumed rid after silent cancel.
		select {
		case <-reenteredCh:
		case <-time.After(time.Minute):
			t.Fatal("caller did not re-enter /v1/lend on the same rid after unattended silent cancel")
		}

		// Second lend accept --gui on the SAME link: rid is STILL re-enterable!
		// Polls that go on for longer than the timeout keep it open, then Grant succeeds.
		mac2 := newFakeGUIMacTools()
		secondDone := make(chan int, 1)
		go func() {
			secondDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:                  "device-slot",
				Args:                   []string{"--json", "lend", "accept", "--gui"},
				Getenv:                 func(k string) string { return hostEnv[k] },
				Environ:                func() []string { return nil },
				Home:                   hostHome,
				Cwd:                    hostHome,
				ADB:                    hostADB,
				Mac:                    mac2,
				LendUIUnattendedPicker: &lendui.UnattendedPickerPolicy{Enabled: true, Timeout: unattended},
				LendUILongPollMaxWait:  300 * time.Millisecond,
				Streams:                envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
		}()

		launchURL2 := <-mac2.openedCh
		browser := &http.Client{Timeout: time.Minute}
		origin2, tok2 := guiExchangeBoot(t, browser, launchURL2)
		snap2 := guiWaitPending(t, browser, origin2, tok2)

		keepDeadline := time.Now().Add(unattended + 500*time.Millisecond)
		for time.Now().Before(keepDeadline) {
			snap2 = guiGetState(t, browser, origin2, tok2, snap2.Version)
			if snap2.Phase != lendui.PhasePending {
				t.Fatalf("picker with continuing polls left pending: phase=%q cause=%q", snap2.Phase, snap2.TerminalCause)
			}
		}

		// Grant on the re-entered rid and verify borrow --hold completes!
		if stCode, _ := guiPostJSON(t, browser, origin2, tok2, "/api/grant",
			`{"serial":"USB-UNAT-1","selection_token":"`+snap2.Devices[0].SelectionToken+`","rights":"info","ttl_sec":120,"keep_awake":false}`); stCode != 200 {
			t.Fatalf("POST /api/grant status = %d, want 200", stCode)
		}
		holdLine, err := bufio.NewReader(outR).ReadString('\n')
		if err != nil {
			t.Fatalf("read borrow --hold stdout after re-entry: %v", err)
		}
		var holdEnv struct {
			OK   bool `json:"ok"`
			Data struct {
				LeaseID string `json:"lease_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(holdLine), &holdEnv); err != nil || !holdEnv.OK || holdEnv.Data.LeaseID == "" {
			t.Fatalf("unexpected borrow --hold output (%v): %q", err, holdLine)
		}
		if relCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "release", "--lease", holdEnv.Data.LeaseID},
			Getenv:  func(k string) string { return callerEnv[k] },
			Environ: func() []string { return nil },
			Home:    callerHome,
			Cwd:     callerHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		}); relCode != 0 {
			t.Fatalf("borrow release exit = %d, want 0", relCode)
		}
		if code := <-borrowDone; code != 0 {
			t.Fatalf("borrow --hold exit = %d, want 0", code)
		}
		if code := <-secondDone; code != 0 {
			t.Fatalf("second lend accept --gui exit = %d, want 0", code)
		}
	})
}
