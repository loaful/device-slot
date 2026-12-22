package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/loaful/device-slot/internal/adbcap"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

type fakeGUIMacTools struct {
	mu                   sync.Mutex
	openedURLs           []string
	openArgvs            [][]string
	openedCh             chan string
	openHoldUntilCtxDone bool
	infoDialogs          []string
	caffeinateArgvs      [][]string
	caffeinateCalls      atomic.Int32
	caffeinateActive     atomic.Int32
	caffeinateStopCh     chan struct{}
	caffeinateInstant    bool
	caffeinateErr        error
	caffeinateEntered    chan struct{}
	caffeinateGate       chan struct{}
}

func newFakeGUIMacTools() *fakeGUIMacTools {
	return &fakeGUIMacTools{
		openedCh:         make(chan string, 16),
		caffeinateStopCh: make(chan struct{}, 16),
	}
}

func (f *fakeGUIMacTools) Run(ctx context.Context, tool string, args ...string) (cli.MacToolResult, error) {
	return f.RunWithStart(ctx, nil, tool, args...)
}

func (f *fakeGUIMacTools) RunWithStart(ctx context.Context, onStart func(), tool string, args ...string) (cli.MacToolResult, error) {
	switch tool {
	case "caffeinate":
		f.caffeinateCalls.Add(1)
		f.mu.Lock()
		f.caffeinateArgvs = append(f.caffeinateArgvs, append([]string{tool}, args...))
		instant := f.caffeinateInstant
		startErr := f.caffeinateErr
		entered := f.caffeinateEntered
		gate := f.caffeinateGate
		f.mu.Unlock()
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
			}
		}
		if startErr != nil {
			select {
			case f.caffeinateStopCh <- struct{}{}:
			default:
			}
			return cli.MacToolResult{Exit: 1, Stderr: startErr.Error()}, startErr
		}
		if onStart != nil {
			onStart()
		}
		f.caffeinateActive.Add(1)
		defer func() {
			f.caffeinateActive.Add(-1)
			select {
			case f.caffeinateStopCh <- struct{}{}:
			default:
			}
		}()
		if instant {
			return cli.MacToolResult{Exit: 0}, nil
		}
		<-ctx.Done()
		return cli.MacToolResult{Exit: 143}, nil
	case "osascript":
		if len(args) >= 5 && args[0] == "-e" && args[2] == "device-slot-info-v1" {
			f.mu.Lock()
			f.infoDialogs = append(f.infoDialogs, args[3]+"\n"+args[4])
			f.mu.Unlock()
			return cli.MacToolResult{Stdout: "ok\n"}, nil
		}
	}
	return cli.MacToolResult{Exit: 1, Stderr: "unexpected tool " + tool}, nil
}

func (f *fakeGUIMacTools) RunWithInput(ctx context.Context, stdin io.Reader, tool string, args ...string) (cli.MacToolResult, error) {
	if tool == "osascript" && len(args) >= 4 && args[0] == "-l" && args[1] == "JavaScript" && strings.Contains(args[3], "openURL") {
		raw, _ := io.ReadAll(stdin)
		u := strings.TrimSpace(string(raw))
		f.mu.Lock()
		f.openedURLs = append(f.openedURLs, u)
		f.openArgvs = append(f.openArgvs, append([]string{tool}, args...))
		hold := f.openHoldUntilCtxDone
		f.mu.Unlock()
		select {
		case f.openedCh <- u:
		default:
		}
		if hold {
			<-ctx.Done()
			return cli.MacToolResult{Exit: 1, Stderr: ctx.Err().Error()}, ctx.Err()
		}
		return cli.MacToolResult{Stdout: "opened\n"}, nil
	}
	return f.Run(ctx, tool, args...)
}

type dynamicFakeADB struct {
	mu      sync.Mutex
	devices map[string]adb.DeviceInfo
}

func (d *dynamicFakeADB) FindBinary(func(string) string, string) (string, error) {
	return "/fake/adb", nil
}

func (d *dynamicFakeADB) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]adb.DeviceInfo, len(d.devices))
	for k, v := range d.devices {
		props := make(map[string]string, len(v.Props))
		for pk, pv := range v.Props {
			props[pk] = pv
		}
		v.Props = props
		out[k] = v
	}
	return out, nil
}

func (d *dynamicFakeADB) QueryEmulatorAVD(context.Context, string, string, string) string { return "" }

func (d *dynamicFakeADB) setDevices(devs map[string]adb.DeviceInfo) {
	d.mu.Lock()
	d.devices = devs
	d.mu.Unlock()
}

func guiExchangeBoot(t *testing.T, client *http.Client, launchURL string) (origin, sessionToken string) {
	t.Helper()
	idx := strings.Index(launchURL, "/#boot=")
	if idx < 0 {
		t.Fatalf("launchURL missing /#boot=: %q", launchURL)
	}
	origin = launchURL[:idx]
	bootTok := launchURL[idx+len("/#boot="):]
	req, err := http.NewRequest(http.MethodPost, origin+"/api/session", strings.NewReader(`{"boot":"`+bootTok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/session = %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return origin, out.Token
}

func guiGetStateErr(client *http.Client, origin, token string, waitVer uint64) (lendui.StateSnapshot, error) {
	u := origin + "/api/state"
	if waitVer > 0 {
		u += "?wait_version=" + strconv.FormatUint(waitVer, 10)
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return lendui.StateSnapshot{}, err
	}
	req.Header.Set(lendui.HeaderSessionToken, token)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := client.Do(req)
	if err != nil {
		return lendui.StateSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return lendui.StateSnapshot{}, fmt.Errorf("GET %s = %d: %s", u, resp.StatusCode, body)
	}
	var snap lendui.StateSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return lendui.StateSnapshot{}, err
	}
	return snap, nil
}

func guiGetState(t *testing.T, client *http.Client, origin, token string, waitVer uint64) lendui.StateSnapshot {
	t.Helper()
	snap, err := guiGetStateErr(client, origin, token, waitVer)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func guiWaitPending(t *testing.T, client *http.Client, origin, token string) lendui.StateSnapshot {
	t.Helper()
	snap := guiGetState(t, client, origin, token, 0)
	for i := 0; i < 20 && snap.Phase == lendui.PhaseConnecting; i++ {
		if len(snap.Devices) != 0 || snap.CallerLabel != "" || snap.CallerFingerprint != "" || snap.AdvisoryCommand != "" {
			t.Fatalf("connecting snapshot leaked pre-auth data: %+v", snap)
		}
		snap = guiGetState(t, client, origin, token, snap.Version)
	}
	if snap.Phase != lendui.PhasePending {
		t.Fatalf("expected pending phase after connecting, got %+v", snap)
	}
	return snap
}

func guiPostJSON(t *testing.T, client *http.Client, origin, token, path, body string) (int, lendui.StateSnapshot) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, origin+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(lendui.HeaderSessionToken, token)
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var snap lendui.StateSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&snap)
	return resp.StatusCode, snap
}

func TestLendAcceptGUIFullFlowHotPlugReopenStopAndCaffeinate(t *testing.T) {
	_, brokerURL := startFakeCLILendBroker(t)
	adbPort, _ := startFakeCLILendUpstream(t, "USB-GUI-1")
	state := shortCLIDir(t, "ds-lgui-st-")
	home := shortCLIDir(t, "ds-lgui-hm-")
	if _, err := lend.SaveConfig(state, lend.Config{
		Version: lend.ConfigVersion,
		Brokers: []string{brokerURL},
	}); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{
		"DEVICE_SLOT_STATE_DIR": state,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  home,
	}

	dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Emu"}},
		"USB-GUI-1":     {Serial: "USB-GUI-1", State: "unauthorized", Props: map[string]string{"model": "Pixel_9_Pro", "transport_id": "5"}},
	}}
	mac := newFakeGUIMacTools()

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo hi", lend.CallerOfferOptions{Transport: lend.TransportRelay, Kind: lend.KindFilterPhysical})
	if err != nil {
		t.Fatal(err)
	}
	link, err := sec.DirectURL()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	callerGrantCh := make(chan *lend.Grant, 1)
	go func() {
		g, werr := offer.WaitForGrant(ctx, nil)
		if werr != nil {
			t.Errorf("WaitForGrant: %v", werr)
			return
		}
		callerGrantCh <- g
	}()
	<-waiting

	workerDone := make(chan struct {
		code int
		out  string
	}, 1)
	go func() {
		var out, errBuf bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     dynADB,
			Mac:     mac,
			Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &errBuf},
		})
		workerDone <- struct {
			code int
			out  string
		}{code: code, out: out.String()}
	}()

	var launchURL1 string
	select {
	case launchURL1 = <-mac.openedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for lend page URL open")
	}
	// Verify the secret boot token and ephemeral port never appeared in argv.
	bootIdx := strings.Index(launchURL1, "/#boot=")
	if bootIdx < 0 {
		t.Fatalf("unexpected launch URL: %q", launchURL1)
	}
	bootTok1 := launchURL1[bootIdx+len("/#boot="):]
	originPrefix := launchURL1[:bootIdx]
	mac.mu.Lock()
	for _, argv := range mac.openArgvs {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, bootTok1) || strings.Contains(joined, originPrefix) {
			t.Fatalf("launch URL/token leaked into argv: %v", argv)
		}
	}
	mac.mu.Unlock()

	browser := &http.Client{Timeout: 5 * time.Second}
	origin, tok1 := guiExchangeBoot(t, browser, launchURL1)
	snap := guiWaitPending(t, browser, origin, tok1)
	if snap.Phase != lendui.PhasePending || !snap.KeepAwakeDefault || len(snap.Devices) != 1 || snap.Devices[0].Serial != "USB-GUI-1" || snap.Devices[0].State != "unauthorized" {
		t.Fatalf("unexpected initial pending snapshot: %+v", snap)
	}
	mac.mu.Lock()
	openedCount := len(mac.openedURLs)
	mac.mu.Unlock()
	if openedCount != 1 {
		t.Fatalf("expected single browser tab open across connecting->pending, got %d", openedCount)
	}
	if mac.caffeinateCalls.Load() != 0 {
		t.Fatalf("caffeinate started before Grant")
	}

	// Simulate authorizing the phone (transport_id changes 5 -> 1, matching fake upstream's transport_id 1), then the page refreshes.
	dynADB.setDevices(map[string]adb.DeviceInfo{
		"USB-GUI-1": {Serial: "USB-GUI-1", State: "device", Props: map[string]string{"model": "Pixel_9_Pro", "transport_id": "1"}},
	})
	stCode, snap := guiPostJSON(t, browser, origin, tok1, "/api/refresh", `{}`)
	if stCode != http.StatusOK || len(snap.Devices) != 1 || !snap.Devices[0].Ready {
		t.Fatalf("refresh after authorize = (%d, %+v)", stCode, snap)
	}

	// Grant with keep_awake=true using the refreshed selection_token.
	if snap.Devices[0].SelectionToken == "" {
		t.Fatalf("refresh snapshot missing selection_token: %+v", snap)
	}
	stCode, snap = guiPostJSON(t, browser, origin, tok1, "/api/grant", `{"serial":"USB-GUI-1","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":true}`)
	if stCode != http.StatusOK {
		t.Fatalf("POST /api/grant = %d (%+v)", stCode, snap)
	}

	g := <-callerGrantCh
	dialer, err := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{Route: g.DataRouteID,
		ExpectedHostPub:    g.HostPubKey,
		DisklessX25519Priv: sec.CallerDataPriv,
	}, tunnel.MuxConfig{DialData: dialer})
	if err != nil {
		t.Fatalf("DialCallerTransport: %v", err)
	}
	if err := tr.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
		_ = tr.Close()
		t.Fatalf("SendCommit: %v", err)
	}
	revCh := make(chan tunnel.TerminalNotice, 1)
	rs := adbcap.NewRemoteSessionWithOptions(g.Ticket, tr, adbcap.RemoteSessionOptions{
		OnOwnerRevoked: func(n tunnel.TerminalNotice) { revCh <- n },
	})
	defer rs.Close()
	defer tr.Close()

	stream, err := rs.OpenService(ctx, "shell:echo gui-lend-ok")
	if err != nil {
		t.Fatalf("OpenService: %v", err)
	}
	body, _ := io.ReadAll(stream)
	_ = stream.Close()
	if string(body) != "cli-upstream:echo gui-lend-ok\n" {
		t.Fatalf("adb data = %q", body)
	}

	// Verify caffeinate was started ONCE with exact -i -t <sec> -w <pid>.
	deadline := time.Now().Add(3 * time.Second)
	for mac.caffeinateCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if mac.caffeinateCalls.Load() != 1 || mac.caffeinateActive.Load() != 1 {
		t.Fatalf("caffeinate calls=%d active=%d, want 1/1", mac.caffeinateCalls.Load(), mac.caffeinateActive.Load())
	}
	mac.mu.Lock()
	kaArgs := append([]string(nil), mac.caffeinateArgvs[0]...)
	mac.mu.Unlock()
	wantPID := strconv.Itoa(os.Getpid())
	if len(kaArgs) != 6 || kaArgs[0] != "caffeinate" || kaArgs[1] != "-i" || kaArgs[2] != "-t" || kaArgs[4] != "-w" || kaArgs[5] != wantPID {
		t.Fatalf("caffeinate argv = %q, want [caffeinate -i -t <sec> -w %s]", kaArgs, wantPID)
	}
	if secs, err := strconv.Atoi(kaArgs[3]); err != nil || secs < 1 || secs > 125 {
		t.Fatalf("caffeinate -t %q out of expected lease deadline range", kaArgs[3])
	}

	// Simulate tab close after Grant -> reopen through LeaseControlSocket via `lend status --open --gui`.
	reopenMac := newFakeGUIMacTools()
	var statusOut bytes.Buffer
	sCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "status", "--open", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Mac:     reopenMac,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &statusOut, Err: &bytes.Buffer{}},
	})
	if sCode != 0 {
		t.Fatalf("lend status --open --gui exit %d: %s", sCode, statusOut.String())
	}
	var launchURL2 string
	select {
	case launchURL2 = <-reopenMac.openedCh:
	default:
		t.Fatalf("lend status --open did not open a fresh URL: %s", statusOut.String())
	}
	if launchURL2 == launchURL1 {
		t.Fatalf("reopen reused old #boot URL")
	}
	origin2, tok2 := guiExchangeBoot(t, browser, launchURL2)
	if origin2 != origin {
		t.Fatalf("reopen origin %q != %q", origin2, origin)
	}
	activeSnap := guiGetState(t, browser, origin2, tok2, 0)
	if activeSnap.Phase != lendui.PhaseActive || activeSnap.Active == nil || !activeSnap.KeepAwakeActive || activeSnap.Active.Serial != "USB-GUI-1" {
		t.Fatalf("reopened active snapshot = %+v", activeSnap)
	}

	// Stop from the reopened page -> revokes lease, notifies caller, stops caffeinate, closes listener.
	stCode, endedSnap := guiPostJSON(t, browser, origin2, tok2, "/api/stop", `{}`)
	if stCode != http.StatusOK || endedSnap.Phase != lendui.PhaseEnded || endedSnap.TerminalCause != lend.CauseOwnerRevoked {
		t.Fatalf("POST /api/stop = (%d, %+v)", stCode, endedSnap)
	}
	select {
	case n := <-revCh:
		if n.Cause != lend.CauseOwnerRevoked {
			t.Fatalf("caller revoke notice = %+v", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("caller did not receive owner_revoked")
	}

	wRes := <-workerDone
	if wRes.code != 0 || !strings.Contains(wRes.out, `"terminal_cause":"owner_revoked"`) {
		t.Fatalf("worker exit = (%d, %s)", wRes.code, wRes.out)
	}
	if mac.caffeinateActive.Load() != 0 || mac.caffeinateCalls.Load() != 1 {
		t.Fatalf("after exit caffeinate calls=%d active=%d, want 1/0", mac.caffeinateCalls.Load(), mac.caffeinateActive.Load())
	}
	if _, err := browser.Get(origin + "/"); err == nil {
		t.Fatal("lendui listener still open after worker exit")
	}
	if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
		t.Fatalf("control sockets left behind: %v", ents)
	}
}

func TestLendAcceptGUICallerReleasedKeepAwakeOffAndNoRearm(t *testing.T) {
	t.Run("caller_released_display_and_keep_awake_off_from_setup", func(t *testing.T) {
		_, brokerURL := startFakeCLILendBroker(t)
		adbPort, _ := startFakeCLILendUpstream(t, "USB-GUI-CR")
		state := shortCLIDir(t, "ds-lcr-st-")
		home := shortCLIDir(t, "ds-lcr-hm-")
		off := false
		if _, err := lend.SaveConfig(state, lend.Config{
			Version:   lend.ConfigVersion,
			Brokers:   []string{brokerURL},
			KeepAwake: &off,
		}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": home}
		dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
			"USB-GUI-CR": {Serial: "USB-GUI-CR", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
		}}
		mac := newFakeGUIMacTools()

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo cr", lend.CallerOfferOptions{Transport: lend.TransportRelay})
		link, _ := sec.DirectURL()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		grantCh := make(chan *lend.Grant, 1)
		go func() {
			g, werr := offer.WaitForGrant(ctx, nil)
			if werr == nil {
				grantCh <- g
			}
		}()
		<-waiting

		workerDone := make(chan int, 1)
		go func() {
			var out bytes.Buffer
			workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     dynADB,
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &bytes.Buffer{}},
			})
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 8 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiWaitPending(t, browser, origin, tok)
		if snap.KeepAwakeDefault {
			t.Fatal("expected keep_awake_default=false from lend/config.json")
		}
		if len(snap.Devices) != 1 || snap.Devices[0].SelectionToken == "" {
			t.Fatalf("missing selection_token: %+v", snap)
		}
		if code, _ := guiPostJSON(t, browser, origin, tok, "/api/grant", `{"serial":"USB-GUI-CR","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":false}`); code != http.StatusOK {
			t.Fatalf("grant status = %d", code)
		}

		g := <-grantCh
		dialer, _ := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
		tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{Route: g.DataRouteID,
			ExpectedHostPub:    g.HostPubKey,
			DisklessX25519Priv: sec.CallerDataPriv,
		}, tunnel.MuxConfig{DialData: dialer})
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatal(err)
		}
		rs := adbcap.NewRemoteSession(g.Ticket, tr)
		defer rs.Close()
		defer tr.Close()

		// Wait until page transitions to active, then hold long-poll waiting for caller_released.
		var actSnap lendui.StateSnapshot
		for i := 0; i < 40; i++ {
			actSnap = guiGetState(t, browser, origin, tok, 0)
			if actSnap.Phase == lendui.PhaseActive {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if actSnap.Phase != lendui.PhaseActive || actSnap.KeepAwakeActive {
			t.Fatalf("unexpected active snap: %+v", actSnap)
		}
		if mac.caffeinateCalls.Load() != 0 {
			t.Fatalf("caffeinate ran despite keep_awake=false")
		}

		type pollResult struct {
			snap lendui.StateSnapshot
			err  error
		}
		endedCh := make(chan pollResult, 1)
		go func() {
			cur := actSnap
			for i := 0; i < 6; i++ {
				s, perr := guiGetStateErr(browser, origin, tok, cur.Version)
				if perr != nil {
					endedCh <- pollResult{err: perr}
					return
				}
				cur = s
				if s.Phase == lendui.PhaseEnded {
					endedCh <- pollResult{snap: s}
					return
				}
			}
			endedCh <- pollResult{snap: cur}
		}()
		time.Sleep(40 * time.Millisecond)
		if err := rs.NotifyCallerReleased(ctx, "done"); err != nil {
			t.Fatalf("NotifyCallerReleased: %v", err)
		}

		var endedSnap lendui.StateSnapshot
		select {
		case res := <-endedCh:
			if res.err != nil {
				t.Fatalf("long-poll for caller_released: %v", res.err)
			}
			endedSnap = res.snap
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for caller_released snapshot")
		}
		if endedSnap.Phase != lendui.PhaseEnded || endedSnap.TerminalCause != lend.CauseCallerReleased {
			t.Fatalf("caller-released page snapshot = %+v", endedSnap)
		}
		if code := <-workerDone; code != 0 {
			t.Fatalf("worker exit = %d, want 0", code)
		}
		if mac.caffeinateCalls.Load() != 0 {
			t.Fatalf("caffeinate ran unexpectedly: %d", mac.caffeinateCalls.Load())
		}
	})

	t.Run("caffeinate_early_exit_is_never_rearmed", func(t *testing.T) {
		_, brokerURL := startFakeCLILendBroker(t)
		adbPort, _ := startFakeCLILendUpstream(t, "USB-GUI-KA")
		state := shortCLIDir(t, "ds-lka-st-")
		home := shortCLIDir(t, "ds-lka-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": home}
		dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
			"USB-GUI-KA": {Serial: "USB-GUI-KA", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
		}}
		mac := newFakeGUIMacTools()
		mac.caffeinateInstant = true // exits immediately on its own

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo ka", lend.CallerOfferOptions{Transport: lend.TransportRelay})
		link, _ := sec.DirectURL()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		grantCh := make(chan *lend.Grant, 1)
		go func() {
			if g, err := offer.WaitForGrant(ctx, nil); err == nil {
				grantCh <- g
			}
		}()
		<-waiting

		workerDone := make(chan int, 1)
		go func() {
			workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     dynADB,
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiWaitPending(t, browser, origin, tok)
		if len(snap.Devices) != 1 || snap.Devices[0].SelectionToken == "" {
			t.Fatalf("missing selection_token: %+v", snap)
		}
		if code, _ := guiPostJSON(t, browser, origin, tok, "/api/grant", `{"serial":"USB-GUI-KA","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":true}`); code != http.StatusOK {
			t.Fatalf("grant status = %d", code)
		}
		g := <-grantCh
		dialer, _ := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
		tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{Route: g.DataRouteID, ExpectedHostPub: g.HostPubKey, DisklessX25519Priv: sec.CallerDataPriv}, tunnel.MuxConfig{DialData: dialer})
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatal(err)
		}
		rs := adbcap.NewRemoteSession(g.Ticket, tr)
		defer rs.Close()
		defer tr.Close()

		<-mac.caffeinateStopCh
		// Truthful UI update: active page must report keep_awake_active=false, keep_awake_status="ended" (S5).
		var kaSnap lendui.StateSnapshot
		for i := 0; i < 40; i++ {
			kaSnap = guiGetState(t, browser, origin, tok, 0)
			if kaSnap.Phase == lendui.PhaseActive && !kaSnap.KeepAwakeActive && kaSnap.KeepAwakeStatus == lendui.KeepAwakeEnded {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if kaSnap.Phase != lendui.PhaseActive || kaSnap.KeepAwakeActive || kaSnap.KeepAwakeStatus != lendui.KeepAwakeEnded {
			t.Fatalf("after early caffeinate exit state = %+v, want active with keep_awake_status=ended", kaSnap)
		}
		if mac.caffeinateCalls.Load() != 1 {
			t.Fatalf("caffeinate was re-armed: calls=%d, want 1", mac.caffeinateCalls.Load())
		}
		_ = rs.NotifyCallerReleased(ctx, "done")
		if code := <-workerDone; code != 0 {
			t.Fatalf("worker exit = %d", code)
		}
		if mac.caffeinateCalls.Load() != 1 {
			t.Fatalf("caffeinate calls after exit = %d, want 1", mac.caffeinateCalls.Load())
		}
	})

	t.Run("caffeinate_start_failure_reports_unavailable", func(t *testing.T) {
		_, brokerURL := startFakeCLILendBroker(t)
		adbPort, _ := startFakeCLILendUpstream(t, "USB-GUI-KAF")
		state := shortCLIDir(t, "ds-lkaf-st-")
		home := shortCLIDir(t, "ds-lkaf-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "DEVICE_SLOT_ADB_PORT": adbPort, "HOME": home}
		dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
			"USB-GUI-KAF": {Serial: "USB-GUI-KAF", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
		}}
		mac := newFakeGUIMacTools()
		mac.caffeinateErr = io.EOF
		mac.caffeinateEntered = make(chan struct{}, 1)
		mac.caffeinateGate = make(chan struct{})

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo kaf", lend.CallerOfferOptions{Transport: lend.TransportRelay})
		link, _ := sec.DirectURL()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		grantCh := make(chan *lend.Grant, 1)
		go func() {
			if g, err := offer.WaitForGrant(ctx, nil); err == nil {
				grantCh <- g
			}
		}()
		<-waiting

		workerDone := make(chan int, 1)
		go func() {
			workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     dynADB,
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiWaitPending(t, browser, origin, tok)
		if code, _ := guiPostJSON(t, browser, origin, tok, "/api/grant", `{"serial":"USB-GUI-KAF","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":true}`); code != http.StatusOK {
			t.Fatalf("grant status = %d", code)
		}
		g := <-grantCh
		dialer, _ := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
		tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{Route: g.DataRouteID, ExpectedHostPub: g.HostPubKey, DisklessX25519Priv: sec.CallerDataPriv}, tunnel.MuxConfig{DialData: dialer})
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatal(err)
		}
		rs := adbcap.NewRemoteSession(g.Ticket, tr)
		defer rs.Close()
		defer tr.Close()

		// Pause BEFORE caffeinate can start/fail and verify /api/state reports
		// keep_awake_active=false, keep_awake_status="starting" (never flashing active, S5).
		<-mac.caffeinateEntered
		preStartSnap := guiGetState(t, browser, origin, tok, 0)
		if preStartSnap.Phase != lendui.PhaseActive || preStartSnap.KeepAwakeActive || preStartSnap.KeepAwakeStatus != lendui.KeepAwakeStarting {
			t.Fatalf("before caffeinate starts: phase=%s keep_awake_active=%v status=%s, want active/false/starting",
				preStartSnap.Phase, preStartSnap.KeepAwakeActive, preStartSnap.KeepAwakeStatus)
		}
		close(mac.caffeinateGate)

		<-mac.caffeinateStopCh
		var kaSnap lendui.StateSnapshot
		for i := 0; i < 40; i++ {
			kaSnap = guiGetState(t, browser, origin, tok, 0)
			if kaSnap.Phase == lendui.PhaseActive && !kaSnap.KeepAwakeActive && kaSnap.KeepAwakeStatus == lendui.KeepAwakeUnavailable {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if kaSnap.Phase != lendui.PhaseActive || kaSnap.KeepAwakeActive || kaSnap.KeepAwakeStatus != lendui.KeepAwakeUnavailable {
			t.Fatalf("after caffeinate start error state = %+v, want active with keep_awake_status=unavailable", kaSnap)
		}
		if mac.caffeinateCalls.Load() != 1 {
			t.Fatalf("caffeinate calls = %d, want 1", mac.caffeinateCalls.Load())
		}
		_ = rs.NotifyCallerReleased(ctx, "done")
		if code := <-workerDone; code != 0 {
			t.Fatalf("worker exit = %d", code)
		}
	})
}

func TestLendAcceptGUITabCloseBeforeGrantAndPlatformGates(t *testing.T) {
	// 1. Off darwin (Mac == nil) -> exit 5 capability_unsupported.
	state := shortCLIDir(t, "ds-lgate-st-")
	home := shortCLIDir(t, "ds-lgate-hm-")
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
	var out bytes.Buffer
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Streams: envelope.Streams{In: strings.NewReader("device-slot://lend?v=2\n"), Out: &out, Err: &bytes.Buffer{}},
	})
	if code != 5 || decodeEnv(t, out.String()).Error.Code != string(envelope.CodeCapabilityUnsupported) {
		t.Fatalf("off-darwin lend accept --gui = (%d, %s), want 5 capability_unsupported", code, out.String())
	}

	// 2. --no-input -> exit 2 usage_error.
	mac := newFakeGUIMacTools()
	out.Reset()
	code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "--no-input", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Mac:     mac,
		Streams: envelope.Streams{In: strings.NewReader("device-slot://lend?v=2\n"), Out: &out, Err: &bytes.Buffer{}},
	})
	if code != 2 || decodeEnv(t, out.String()).Error.Code != string(envelope.CodeUsageError) {
		t.Fatalf("--no-input lend accept --gui = (%d, %s), want 2 usage_error", code, out.String())
	}

	// 3. Untrusted broker -> zero loopback listener, inert setup dialog (never echoes attacker URL or shell metacharacters, S4).
	untrustedBroker := "https://untrusted.example.test/slot;id$(whoami)"
	secUntrusted, err := lend.NewCallerSecret(untrustedBroker, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	untrustedLink, err := secUntrusted.DirectURL()
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Mac:     mac,
		Streams: envelope.Streams{In: strings.NewReader(untrustedLink + "\n"), Out: &out, Err: &bytes.Buffer{}},
	})
	var envUntrusted struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code       string `json:"code"`
			Message    string `json:"message"`
			NextAction string `json:"next_action"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &envUntrusted); err != nil {
		t.Fatalf("decode untrusted broker envelope %q: %v", out.String(), err)
	}
	if code != 6 || envUntrusted.Error == nil || envUntrusted.Error.Code != string(envelope.CodeGuardRefused) || len(mac.openedURLs) != 0 {
		t.Fatalf("untrusted broker = (%d, opened=%v, %s)", code, mac.openedURLs, out.String())
	}
	if envUntrusted.Error.NextAction != "device-slot lend setup --broker <team-broker-url>" {
		t.Fatalf("untrusted broker next_action = %q, want inert placeholder", envUntrusted.Error.NextAction)
	}
	if len(mac.infoDialogs) != 1 || !strings.Contains(mac.infoDialogs[0], "lend setup --broker <team-broker-url>") {
		t.Fatalf("untrusted broker dialog = %q", mac.infoDialogs)
	}
	if strings.Contains(mac.infoDialogs[0], "untrusted.example.test") || strings.Contains(mac.infoDialogs[0], "whoami") {
		t.Fatalf("untrusted broker dialog echoed attacker URL/metacharacters: %q", mac.infoDialogs[0])
	}

	// 4. Tab close before Grant: sends nothing, expires on offer deadline without consuming rid.
	_, brokerURL := startFakeCLILendBroker(t)
	if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var clockMu sync.Mutex
	curTime := now
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	var monoNs atomic.Int64
	nowMono := func() time.Duration { return time.Duration(monoNs.Load()) }

	secExp, _ := lend.NewCallerSecret(brokerURL, 15*time.Second, now)
	offerExp, _ := lend.NewCallerOffer(secExp, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{Transport: lend.TransportRelay})
	expLink, _ := secExp.DirectURL()
	waiting := make(chan struct{}, 2)
	offerExp.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	octx, ocancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer ocancel()
	go func() { _, _ = offerExp.WaitForGrant(octx, nil) }()
	<-waiting

	macExp := newFakeGUIMacTools()
	dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"USB-EXP": {Serial: "USB-EXP", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
	}}
	workerDone := make(chan int, 1)
	go func() {
		workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Now:     nowFn,
			NowMono: nowMono,
			ADB:     dynADB,
			Mac:     macExp,
			Streams: envelope.Streams{In: strings.NewReader(expLink + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()

	u := <-macExp.openedCh
	browser := &http.Client{Timeout: 5 * time.Second}
	origin, tok := guiExchangeBoot(t, browser, u)
	_ = guiWaitPending(t, browser, origin, tok)
	// Tab closes (sends nothing!) -> advance monotonic + wall clock past offer deadline + skew.
	clockMu.Lock()
	curTime = curTime.Add(3 * time.Minute)
	clockMu.Unlock()
	monoNs.Add(int64(3 * time.Minute))

	if exitCode := <-workerDone; exitCode != 3 {
		t.Fatalf("tab-close-before-grant expiry exit = %d, want 3 (device_code_expired)", exitCode)
	}
	if offerExp.IsConsumed() {
		t.Fatal("tab close before Grant consumed rid")
	}
	if macExp.caffeinateCalls.Load() != 0 {
		t.Fatal("caffeinate ran despite no Grant")
	}
	if _, err := browser.Get(origin + "/"); err == nil {
		t.Fatal("listener stayed open after offer expiry")
	}
}

func TestLendAcceptGUIConnectingPrePickerErrorsAndCancel(t *testing.T) {
	t.Run("broker_unreachable_in_loopback_page", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		brokerURL := dead.URL + "/slot"
		dead.Close()

		state := shortCLIDir(t, "ds-lbu-st-")
		home := shortCLIDir(t, "ds-lbu-hm-")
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

		workerDone := make(chan int, 1)
		go func() {
			workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     &dynamicFakeADB{},
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
		}()

		var launchURL string
		select {
		case launchURL = <-mac.openedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for connecting loopback page launch")
		}

		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiGetState(t, browser, origin, tok, 0)
		for i := 0; i < 10 && snap.Phase == lendui.PhaseConnecting; i++ {
			snap = guiGetState(t, browser, origin, tok, snap.Version)
		}
		if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != "broker_unreachable" {
			t.Fatalf("broker unreachable page snapshot = %+v, want ended/broker_unreachable", snap)
		}

		if code := <-workerDone; code == 0 {
			t.Fatal("expected non-zero exit code for unreachable broker")
		}
		mac.mu.Lock()
		dialogs := len(mac.infoDialogs)
		opened := len(mac.openedURLs)
		mac.mu.Unlock()
		if dialogs != 0 || opened != 1 {
			t.Fatalf("opened=%d dialogs=%d, want 1/0 (error delivered in loopback page without osascript alert)", opened, dialogs)
		}
		if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
			t.Fatalf("leftover control sockets: %v", ents)
		}
	})

	t.Run("caller_gone_in_loopback_page", func(t *testing.T) {
		_, brokerURL := startFakeCLILendBroker(t)
		state := shortCLIDir(t, "ds-lcg-st-")
		home := shortCLIDir(t, "ds-lcg-hm-")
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

		workerDone := make(chan int, 1)
		go func() {
			workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     &dynamicFakeADB{},
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiGetState(t, browser, origin, tok, 0)
		for i := 0; i < 10 && snap.Phase == lendui.PhaseConnecting; i++ {
			snap = guiGetState(t, browser, origin, tok, snap.Version)
		}
		if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != "caller_gone" {
			t.Fatalf("caller gone page snapshot = %+v, want ended/caller_gone", snap)
		}
		if code := <-workerDone; code == 0 {
			t.Fatal("expected non-zero exit code for caller gone")
		}
		mac.mu.Lock()
		dialogs := len(mac.infoDialogs)
		mac.mu.Unlock()
		if dialogs != 0 {
			t.Fatalf("expected 0 osascript alerts when caller gone delivered in loopback page, got %d", dialogs)
		}
		if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
			t.Fatalf("leftover control sockets: %v", ents)
		}
	})

	t.Run("tls_pin_failure_in_loopback_page", func(t *testing.T) {
		_, brokerURL := startFakeCLILendBroker(t)
		state := shortCLIDir(t, "ds-ltls-st-")
		home := shortCLIDir(t, "ds-ltls-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		mac := newFakeGUIMacTools()

		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		otherSec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}

		// Rogue caller serves the same rid with a mismatched Ed25519 key -> triggers TLS 1.3 pin failure.
		rogueSec := *sec
		rogueSec.CallerPriv = otherSec.CallerPriv
		rogueOffer, err := lend.NewCallerOffer(&rogueSec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{Transport: lend.TransportRelay})
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 2)
		rogueOffer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		octx, ocancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ocancel()
		go func() { _, _ = rogueOffer.WaitForGrant(octx, nil) }()
		<-waiting

		workerDone := make(chan int, 1)
		go func() {
			workerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     &dynamicFakeADB{},
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiGetState(t, browser, origin, tok, 0)
		for i := 0; i < 10 && snap.Phase == lendui.PhaseConnecting; i++ {
			snap = guiGetState(t, browser, origin, tok, snap.Version)
		}
		if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != "tls_pin_failed" {
			t.Fatalf("tls pin failure snapshot = %+v, want ended/tls_pin_failed", snap)
		}
		if code := <-workerDone; code == 0 {
			t.Fatal("expected non-zero exit code for TLS pin mismatch")
		}
		mac.mu.Lock()
		dialogs := len(mac.infoDialogs)
		mac.mu.Unlock()
		if dialogs != 0 {
			t.Fatalf("expected 0 osascript alerts on TLS pin failure, got %d", dialogs)
		}
		if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
			t.Fatalf("leftover control sockets: %v", ents)
		}
	})

	t.Run("connecting_409_and_cancel_aborts_cleanly", func(t *testing.T) {
		dialReached := make(chan struct{}, 1)
		releaseDial := make(chan struct{})
		slowBroker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case dialReached <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-releaseDial:
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer func() {
			close(releaseDial)
			slowBroker.Close()
		}()
		brokerURL := slowBroker.URL + "/slot"

		state := shortCLIDir(t, "ds-lcx-st-")
		home := shortCLIDir(t, "ds-lcx-hm-")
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

		workerDone := make(chan struct {
			code int
			out  string
		}, 1)
		go func() {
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
			workerDone <- struct {
				code int
				out  string
			}{code: code, out: out.String()}
		}()

		launchURL := <-mac.openedCh
		<-dialReached

		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		snap := guiGetState(t, browser, origin, tok, 0)
		if snap.Phase != lendui.PhaseConnecting || len(snap.Devices) != 0 || snap.CallerLabel != "" || snap.CallerFingerprint != "" {
			t.Fatalf("unexpected connecting snapshot: %+v", snap)
		}
		for _, tc := range []struct {
			path string
			body string
		}{
			{"/api/grant", `{"serial":"USB-1","selection_token":"tok","rights":"debug","ttl_sec":120}`},
			{"/api/deny", `{}`},
			{"/api/refresh", `{}`},
			{"/api/stop", `{}`},
		} {
			code, _ := guiPostJSON(t, browser, origin, tok, tc.path, tc.body)
			if code != http.StatusConflict {
				t.Fatalf("POST %s during connecting = %d, want 409 Conflict", tc.path, code)
			}
		}

		// Duplicate click while worker is still in connecting reopens the same loopback page without error dialog.
		dupMac := newFakeGUIMacTools()
		var dupOut bytes.Buffer
		dupCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     &dynamicFakeADB{},
			Mac:     dupMac,
			Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &dupOut, Err: &bytes.Buffer{}},
		})
		if dupCode != 0 || !strings.Contains(dupOut.String(), `"terminal_cause":"reopened"`) {
			t.Fatalf("duplicate click during connecting = (%d, %s), want exit 0 reopened", dupCode, dupOut.String())
		}
		dupMac.mu.Lock()
		dupDialogs := len(dupMac.infoDialogs)
		dupOpened := append([]string(nil), dupMac.openedURLs...)
		dupMac.mu.Unlock()
		if dupDialogs != 0 || len(dupOpened) != 1 {
			t.Fatalf("duplicate click during connecting opened=%v dialogs=%d, want 1/0", dupOpened, dupDialogs)
		}
		dupOrigin, dupTok := guiExchangeBoot(t, browser, dupOpened[0])
		if dupOrigin != origin {
			t.Fatalf("reopened connecting origin %q != %q", dupOrigin, origin)
		}
		dupSnap := guiGetState(t, browser, dupOrigin, dupTok, 0)
		if dupSnap.Phase != lendui.PhaseConnecting || len(dupSnap.Devices) != 0 {
			t.Fatalf("reopened connecting snapshot = %+v", dupSnap)
		}

		code, cancelSnap := guiPostJSON(t, browser, dupOrigin, dupTok, "/api/cancel", `{}`)
		if code != http.StatusOK || cancelSnap.Phase != lendui.PhaseEnded || cancelSnap.TerminalCause != "cancelled" {
			t.Fatalf("POST /api/cancel during connecting = (%d, %+v)", code, cancelSnap)
		}

		wRes := <-workerDone
		if wRes.code == 0 || decodeEnv(t, wRes.out).Error.Code != string(envelope.CodeLeaseNotApproved) {
			t.Fatalf("cancel connecting exit = (%d, %s), want lease_not_approved", wRes.code, wRes.out)
		}
		mac.mu.Lock()
		dialogs := len(mac.infoDialogs)
		mac.mu.Unlock()
		if dialogs != 0 {
			t.Fatalf("expected 0 osascript dialogs on connecting cancel, got %d", dialogs)
		}
		if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
			t.Fatalf("leftover control sockets after connecting cancel: %v", ents)
		}
	})

	// S2 regression: Cancel accepted by an already-visible connecting page while
	// the desktop opener child has not returned yet MUST exit as normal
	// lease_not_approved with zero error dialogs and zero broker requests.
	t.Run("cancel_during_connecting_while_opener_still_running", func(t *testing.T) {
		var brokerHits atomic.Int32
		brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			brokerHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer brokerSrv.Close()
		brokerURL := brokerSrv.URL + "/slot"

		state := shortCLIDir(t, "ds-ls2-st-")
		home := shortCLIDir(t, "ds-ls2-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		mac := newFakeGUIMacTools()
		mac.openHoldUntilCtxDone = true
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}

		workerDone := make(chan struct {
			code int
			out  string
		}, 1)
		go func() {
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
			workerDone <- struct {
				code int
				out  string
			}{code: code, out: out.String()}
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		code, cancelSnap := guiPostJSON(t, browser, origin, tok, "/api/cancel", `{}`)
		if code != http.StatusOK || cancelSnap.Phase != lendui.PhaseEnded || cancelSnap.TerminalCause != "cancelled" {
			t.Fatalf("POST /api/cancel while opener running = (%d, %+v)", code, cancelSnap)
		}

		wRes := <-workerDone
		if wRes.code == 0 || decodeEnv(t, wRes.out).Error.Code != string(envelope.CodeLeaseNotApproved) {
			t.Fatalf("worker exit = (%d, %s), want lease_not_approved", wRes.code, wRes.out)
		}
		if brokerHits.Load() != 0 {
			t.Fatalf("broker received %d hits after connecting cancel, want 0", brokerHits.Load())
		}
		mac.mu.Lock()
		dialogs := len(mac.infoDialogs)
		mac.mu.Unlock()
		if dialogs != 0 {
			t.Fatalf("expected 0 osascript alerts on connecting cancel while opener running, got %d", dialogs)
		}
		if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
			t.Fatalf("leftover control sockets: %v", ents)
		}
	})

	// S5 regression: offer expiry while desktop opener is still running MUST keep
	// the authenticated connecting loopback page open for terminal delivery
	// (200 OK ended/offer_expired), with zero alert dialogs and zero broker requests.
	t.Run("offer_expiry_during_connecting_while_opener_still_running", func(t *testing.T) {
		var brokerHits atomic.Int32
		brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			brokerHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer brokerSrv.Close()
		brokerURL := brokerSrv.URL + "/slot"

		state := shortCLIDir(t, "ds-ls5-st-")
		home := shortCLIDir(t, "ds-ls5-hm-")
		if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		baseWall := time.Now().UTC()
		var clockMu sync.Mutex
		curWall := baseWall
		nowFn := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curWall
		}
		var monoNs atomic.Int64
		nowMono := func() time.Duration { return time.Duration(monoNs.Load()) }

		mac := newFakeGUIMacTools()
		mac.openHoldUntilCtxDone = true
		sec, err := lend.NewCallerSecret(brokerURL, 15*time.Second, baseWall)
		if err != nil {
			t.Fatal(err)
		}
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}

		workerDone := make(chan struct {
			code int
			out  string
		}, 1)
		go func() {
			var out bytes.Buffer
			code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept", "--gui"},
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				Now:     nowFn,
				NowMono: nowMono,
				ADB:     &dynamicFakeADB{},
				Mac:     mac,
				Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out, Err: &bytes.Buffer{}},
			})
			workerDone <- struct {
				code int
				out  string
			}{code: code, out: out.String()}
		}()

		launchURL := <-mac.openedCh
		browser := &http.Client{Timeout: 5 * time.Second}
		origin, tok := guiExchangeBoot(t, browser, launchURL)
		initSnap := guiGetState(t, browser, origin, tok, 0)
		if initSnap.Phase != lendui.PhaseConnecting {
			t.Fatalf("initial phase = %q, want connecting", initSnap.Phase)
		}

		type pollRes struct {
			snap lendui.StateSnapshot
			err  error
		}
		endedCh := make(chan pollRes, 1)
		go func() {
			s, perr := guiGetStateErr(browser, origin, tok, initSnap.Version)
			endedCh <- pollRes{snap: s, err: perr}
		}()
		time.Sleep(40 * time.Millisecond)

		// Advance monotonic clock past the offer deadline while opener is still blocked.
		monoNs.Add(int64(3 * time.Minute))

		select {
		case res := <-endedCh:
			if res.err != nil {
				t.Fatalf("connecting long-poll on offer expiry failed: %v", res.err)
			}
			if res.snap.Phase != lendui.PhaseEnded || res.snap.TerminalCause != "offer_expired" {
				t.Fatalf("offer expiry connecting snapshot = %+v, want ended/offer_expired", res.snap)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for offer_expired snapshot")
		}

		wRes := <-workerDone
		if wRes.code != 3 || decodeEnv(t, wRes.out).Error.Code != string(envelope.CodeDeviceCodeExpired) {
			t.Fatalf("worker exit = (%d, %s), want 3 device_code_expired", wRes.code, wRes.out)
		}
		if brokerHits.Load() != 0 {
			t.Fatalf("broker received %d hits after offer expiry, want 0", brokerHits.Load())
		}
		mac.mu.Lock()
		dialogs := len(mac.infoDialogs)
		mac.mu.Unlock()
		if dialogs != 0 {
			t.Fatalf("expected 0 osascript alerts on offer expiry while connecting page open, got %d", dialogs)
		}
		if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
			t.Fatalf("leftover control sockets: %v", ents)
		}
	})
}

func TestLendAcceptGUIDuplicateClickReopensExistingPageAcrossPhases(t *testing.T) {
	srv, brokerURL := startFakeCLILendBroker(t)
	_ = srv
	adbPort, _ := startFakeCLILendUpstream(t, "USB-DUP-1")
	state := shortCLIDir(t, "ds-ldup-st-")
	home := shortCLIDir(t, "ds-ldup-hm-")
	if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{
		"DEVICE_SLOT_STATE_DIR": state,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  home,
	}
	dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"USB-DUP-1": {Serial: "USB-DUP-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
	}}

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo dup", lend.CallerOfferOptions{Transport: lend.TransportRelay})
	if err != nil {
		t.Fatal(err)
	}
	link, err := sec.DirectURL()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	grantCh := make(chan *lend.Grant, 1)
	go func() {
		if g, werr := offer.WaitForGrant(ctx, nil); werr == nil {
			grantCh <- g
		}
	}()
	<-waiting

	mac1 := newFakeGUIMacTools()
	worker1Done := make(chan int, 1)
	go func() {
		worker1Done <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     dynADB,
			Mac:     mac1,
			Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()

	launchURL1 := <-mac1.openedCh
	browser := &http.Client{Timeout: 5 * time.Second}
	origin1, tok1 := guiExchangeBoot(t, browser, launchURL1)
	pendingSnap := guiWaitPending(t, browser, origin1, tok1)

	// Duplicate click #1 during pending phase -> reopens Worker 1's single loopback page with ZERO error dialog!
	mac2 := newFakeGUIMacTools()
	var out2 bytes.Buffer
	code2 := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		ADB:     dynADB,
		Mac:     mac2,
		Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out2, Err: &bytes.Buffer{}},
	})
	if code2 != 0 || !strings.Contains(out2.String(), `"terminal_cause":"reopened"`) {
		t.Fatalf("duplicate click during pending = (%d, %s), want exit 0 reopened", code2, out2.String())
	}
	mac2.mu.Lock()
	dialogs2 := len(mac2.infoDialogs)
	opened2 := append([]string(nil), mac2.openedURLs...)
	mac2.mu.Unlock()
	if dialogs2 != 0 || len(opened2) != 1 {
		t.Fatalf("duplicate click during pending opened=%v dialogs=%d, want 1/0", opened2, dialogs2)
	}
	if opened2[0] == launchURL1 {
		t.Fatal("duplicate reopen reused initial #boot URL")
	}
	origin2, tok2 := guiExchangeBoot(t, browser, opened2[0])
	if origin2 != origin1 {
		t.Fatalf("reopened pending origin %q != %q", origin2, origin1)
	}
	reopenedPending := guiGetState(t, browser, origin2, tok2, 0)
	if reopenedPending.Phase != lendui.PhasePending || len(reopenedPending.Devices) != 1 {
		t.Fatalf("reopened pending snapshot = %+v", reopenedPending)
	}

	// Grant phone -> Worker 1 enters active phase.
	if stCode, _ := guiPostJSON(t, browser, origin2, tok2, "/api/grant", `{"serial":"USB-DUP-1","selection_token":"`+pendingSnap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":false}`); stCode != http.StatusOK {
		t.Fatalf("grant status = %d", stCode)
	}
	g := <-grantCh
	dialer, _ := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
	tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{Route: g.DataRouteID,
		ExpectedHostPub:    g.HostPubKey,
		DisklessX25519Priv: sec.CallerDataPriv,
	}, tunnel.MuxConfig{DialData: dialer})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
		t.Fatal(err)
	}
	rs := adbcap.NewRemoteSession(g.Ticket, tr)
	defer rs.Close()
	defer tr.Close()

	var actSnap lendui.StateSnapshot
	for i := 0; i < 40; i++ {
		actSnap = guiGetState(t, browser, origin2, tok2, 0)
		if actSnap.Phase == lendui.PhaseActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if actSnap.Phase != lendui.PhaseActive {
		t.Fatalf("expected active phase, got %+v", actSnap)
	}

	// Duplicate click #2 during active phase -> reopens Worker 1's active loopback page with ZERO error dialog!
	mac3 := newFakeGUIMacTools()
	var out3 bytes.Buffer
	code3 := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		ADB:     dynADB,
		Mac:     mac3,
		Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &out3, Err: &bytes.Buffer{}},
	})
	if code3 != 0 || !strings.Contains(out3.String(), `"terminal_cause":"reopened"`) {
		t.Fatalf("duplicate click during active = (%d, %s), want exit 0 reopened", code3, out3.String())
	}
	mac3.mu.Lock()
	dialogs3 := len(mac3.infoDialogs)
	opened3 := append([]string(nil), mac3.openedURLs...)
	mac3.mu.Unlock()
	if dialogs3 != 0 || len(opened3) != 1 {
		t.Fatalf("duplicate click during active opened=%v dialogs=%d, want 1/0", opened3, dialogs3)
	}
	origin3, tok3 := guiExchangeBoot(t, browser, opened3[0])
	if origin3 != origin1 {
		t.Fatalf("reopened active origin %q != %q", origin3, origin1)
	}
	reopenedActive := guiGetState(t, browser, origin3, tok3, 0)
	if reopenedActive.Phase != lendui.PhaseActive || reopenedActive.Active == nil || reopenedActive.Active.Serial != "USB-DUP-1" {
		t.Fatalf("reopened active snapshot = %+v", reopenedActive)
	}

	// Stop from the reopened active page -> Worker 1 exits cleanly and removes rid + lease sockets.
	if stCode, ended := guiPostJSON(t, browser, origin3, tok3, "/api/stop", `{}`); stCode != http.StatusOK || ended.Phase != lendui.PhaseEnded {
		t.Fatalf("POST /api/stop = (%d, %+v)", stCode, ended)
	}
	if code := <-worker1Done; code != 0 {
		t.Fatalf("worker1 exit = %d, want 0", code)
	}
	if ents, _ := os.ReadDir(store.ControlSocketDir(state)); len(ents) != 0 {
		t.Fatalf("leftover control sockets after duplicate-reopen flow: %v", ents)
	}
}

// S1 regression: clicking the original invitation link AFTER its 5-minute offer
// window has expired MUST still reopen a still-active 10-minute lend on that
// trusted broker with zero alert dialog, zero broker request, and zero new
// listener; once the worker exits, the same expired link fails closed with
// device_code_expired.
func TestLendAcceptGUIExpiredOriginalLinkReopensStillActiveLend(t *testing.T) {
	_, brokerURL := startFakeCLILendBroker(t)
	adbPort, _ := startFakeCLILendUpstream(t, "USB-EXP-REOPEN")
	state := shortCLIDir(t, "ds-lexr-st-")
	home := shortCLIDir(t, "ds-lexr-hm-")
	if _, err := lend.SaveConfig(state, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{
		"DEVICE_SLOT_STATE_DIR": state,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  home,
	}
	dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"USB-EXP-REOPEN": {Serial: "USB-EXP-REOPEN", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "1"}},
	}}

	baseWall := time.Now().UTC()
	var clockMu sync.Mutex
	curWall := baseWall
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curWall
	}
	var monoNs atomic.Int64
	nowMono := func() time.Duration { return time.Duration(monoNs.Load()) }

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, baseWall)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 10*time.Minute, "adb shell echo ok", lend.CallerOfferOptions{Transport: lend.TransportRelay})
	if err != nil {
		t.Fatal(err)
	}
	link, err := sec.DirectURL()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	grantCh := make(chan *lend.Grant, 1)
	go func() {
		if g, werr := offer.WaitForGrant(ctx, nil); werr == nil {
			grantCh <- g
		}
	}()
	<-waiting

	mac1 := newFakeGUIMacTools()
	worker1Done := make(chan int, 1)
	go func() {
		worker1Done <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Now:     nowFn,
			NowMono: nowMono,
			ADB:     dynADB,
			Mac:     mac1,
			Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()

	launchURL1 := <-mac1.openedCh
	browser := &http.Client{Timeout: 5 * time.Second}
	origin1, tok1 := guiExchangeBoot(t, browser, launchURL1)
	pendingSnap := guiWaitPending(t, browser, origin1, tok1)

	if stCode, _ := guiPostJSON(t, browser, origin1, tok1, "/api/grant", `{"serial":"USB-EXP-REOPEN","selection_token":"`+pendingSnap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":600,"keep_awake":false}`); stCode != http.StatusOK {
		t.Fatalf("grant status = %d", stCode)
	}
	g := <-grantCh
	dialer, _ := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
	tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{Route: g.DataRouteID,
		ExpectedHostPub:    g.HostPubKey,
		DisklessX25519Priv: sec.CallerDataPriv,
	}, tunnel.MuxConfig{DialData: dialer})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
		t.Fatal(err)
	}
	rs := adbcap.NewRemoteSession(g.Ticket, tr)
	defer rs.Close()
	defer tr.Close()

	var actSnap lendui.StateSnapshot
	for i := 0; i < 40; i++ {
		actSnap = guiGetState(t, browser, origin1, tok1, 0)
		if actSnap.Phase == lendui.PhaseActive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if actSnap.Phase != lendui.PhaseActive {
		t.Fatalf("expected active phase, got %+v", actSnap)
	}

	// Advance Provider clock 7m02s: offer (5m + 1m skew) is expired, while 10m lease is still active!
	clockMu.Lock()
	curWall = curWall.Add(7*time.Minute + 2*time.Second)
	clockMu.Unlock()
	monoNs.Add(int64(7*time.Minute + 2*time.Second))

	macReopen := newFakeGUIMacTools()
	var reopenOut bytes.Buffer
	reopenCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Now:     nowFn,
		NowMono: nowMono,
		ADB:     dynADB,
		Mac:     macReopen,
		Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &reopenOut, Err: &bytes.Buffer{}},
	})
	if reopenCode != 0 || !strings.Contains(reopenOut.String(), `"terminal_cause":"reopened"`) {
		t.Fatalf("expired original link while lease active = (%d, %s), want exit 0 reopened", reopenCode, reopenOut.String())
	}
	macReopen.mu.Lock()
	reopenDialogs := len(macReopen.infoDialogs)
	reopenOpened := append([]string(nil), macReopen.openedURLs...)
	macReopen.mu.Unlock()
	if reopenDialogs != 0 || len(reopenOpened) != 1 {
		t.Fatalf("reopen opened=%v dialogs=%d, want 1/0", reopenOpened, reopenDialogs)
	}
	origin2, tok2 := guiExchangeBoot(t, browser, reopenOpened[0])
	if origin2 != origin1 {
		t.Fatalf("reopen origin %q != %q", origin2, origin1)
	}
	if s2 := guiGetState(t, browser, origin2, tok2, 0); s2.Phase != lendui.PhaseActive {
		t.Fatalf("reopened active state = %+v", s2)
	}

	// S6 regression: an out-of-range future deadline (+13m ahead) with the same active
	// rid and trusted broker MUST fail closed with invalid_input, NOT reopen the page.
	futureSec := *sec
	futureSec.ExpiresAt = curWall.Add(13 * time.Minute)
	futureLink, err := futureSec.DirectURL()
	if err != nil {
		t.Fatal(err)
	}
	macFuture := newFakeGUIMacTools()
	var futOut bytes.Buffer
	futCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Now:     nowFn,
		NowMono: nowMono,
		ADB:     dynADB,
		Mac:     macFuture,
		Streams: envelope.Streams{In: strings.NewReader(futureLink + "\n"), Out: &futOut, Err: &bytes.Buffer{}},
	})
	if futCode == 0 || decodeEnv(t, futOut.String()).Error.Code != string(envelope.CodeInvalidInput) {
		t.Fatalf("future-invalid link while lease active = (%d, %s), want invalid_input", futCode, futOut.String())
	}
	macFuture.mu.Lock()
	futOpened := len(macFuture.openedURLs)
	futDialogs := len(macFuture.infoDialogs)
	macFuture.mu.Unlock()
	if futOpened != 0 || futDialogs != 1 {
		t.Fatalf("future-invalid link opened=%d dialogs=%d, want 0/1", futOpened, futDialogs)
	}

	// Stop the active lend; now re-clicking the expired link MUST fail closed with device_code_expired.
	if stCode, _ := guiPostJSON(t, browser, origin2, tok2, "/api/stop", `{}`); stCode != http.StatusOK {
		t.Fatalf("stop status = %d", stCode)
	}
	if code := <-worker1Done; code != 0 {
		t.Fatalf("worker1 exit = %d, want 0", code)
	}

	macExpired := newFakeGUIMacTools()
	var expOut bytes.Buffer
	expCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept", "--gui"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Now:     nowFn,
		NowMono: nowMono,
		ADB:     dynADB,
		Mac:     macExpired,
		Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &expOut, Err: &bytes.Buffer{}},
	})
	if expCode != 3 || decodeEnv(t, expOut.String()).Error.Code != string(envelope.CodeDeviceCodeExpired) {
		t.Fatalf("expired link after worker exit = (%d, %s), want 3 device_code_expired", expCode, expOut.String())
	}
	macExpired.mu.Lock()
	expOpened := len(macExpired.openedURLs)
	expDialogs := len(macExpired.infoDialogs)
	macExpired.mu.Unlock()
	if expOpened != 0 || expDialogs != 1 {
		t.Fatalf("expired link after worker exit opened=%d dialogs=%d, want 0/1", expOpened, expDialogs)
	}
}
