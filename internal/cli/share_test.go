package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

type fakeShareADBClient struct {
	devices map[string]adb.DeviceInfo
}

func (f fakeShareADBClient) FindBinary(func(string) string, string) (string, error) {
	return "/usr/bin/fake-adb", nil
}

func (f fakeShareADBClient) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	out := make(map[string]adb.DeviceInfo, len(f.devices))
	for k, v := range f.devices {
		out[k] = v
	}
	return out, nil
}

func (f fakeShareADBClient) QueryEmulatorAVD(context.Context, string, string, string) string {
	return ""
}

func sampleShareRequestJSON(t *testing.T, serial string, tid uint64, rights lend.Rights, brokerURL string, transport lend.TransportMode) string {
	t.Helper()
	cPub, _, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	xcPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(lend.ShareRequest{
		Serial:           serial,
		TransportID:      tid,
		Rights:           rights,
		TTLSec:           120,
		CallerPubKey:     cPub,
		CallerDataPubKey: xcPriv.PublicKey().Bytes(),
		Broker:           brokerURL,
		Transport:        transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func TestShareDisabledByDefaultAndSchemaExclusion(t *testing.T) {
	// 1. Missing config -> share_disabled (exit 6), zero state dir created.
	home := t.TempDir()
	var out, errOut bytes.Buffer
	code := execBorrowTestProc(envProcess("device-slot", []string{"share", "--dry-run", "--json"}, home, map[string]string{"HOME": home}, envelope.Streams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errOut,
	}))
	if code != envelope.ExitCode(envelope.CodeShareDisabled) {
		t.Fatalf("share disabled exit=%d want %d (out=%s err=%s)", code, envelope.ExitCode(envelope.CodeShareDisabled), out.String(), errOut.String())
	}
	var envResp struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &envResp); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, out.String())
	}
	if envResp.OK || envResp.Error.Code != string(envelope.CodeShareDisabled) {
		t.Fatalf("expected ok=false share_disabled, got %s", out.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".device-slot")); !os.IsNotExist(err) {
		t.Fatalf("disabled share created state dir: %v", err)
	}

	// 2. Existing lend/config.json without share_enabled: true -> still share_disabled.
	stateDir := filepath.Join(home, ".device-slot")
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = execBorrowTestProc(envProcess("device-slot", []string{"share", "--dry-run", "--json"}, home, map[string]string{"HOME": home}, envelope.Streams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errOut,
	}))
	if code != envelope.ExitCode(envelope.CodeShareDisabled) || !strings.Contains(out.String(), `"share_disabled"`) {
		t.Fatalf("share_enabled=false got code=%d out=%s", code, out.String())
	}

	// 3. device-slot schema exposes "share" with ONLY --dry-run (no argv secret flags);
	// adb-slot schema does NOT expose "share".
	dsReg := BuildFor("device-slot")
	shareVerb := dsReg.Find("share")
	if shareVerb == nil {
		t.Fatal("device-slot registry missing share verb")
	}
	if len(shareVerb.Flags) != 1 || shareVerb.Flags[0].Name != "dry-run" {
		t.Fatalf("share flags = %+v, want only --dry-run (no argv secrets)", shareVerb.Flags)
	}
	if BuildFor("adb-slot").Find("share") != nil {
		t.Fatal("adb-slot must not expose share verb")
	}
}

func TestShareLendSetupGuardRefusesPhysicalAllowsEmulator(t *testing.T) {
	fakeADB := fakeShareADBClient{
		devices: map[string]adb.DeviceInfo{
			"USB-PHYS-1":    {Serial: "USB-PHYS-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "11"}},
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "sdk_gphone64", "transport_id": "12"}},
		},
	}

	runDry := func(t *testing.T, home, stateDir, serial string, tid uint64) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		p := envProcess("device-slot", []string{"share", "--dry-run", "--json"}, home, map[string]string{
			"HOME":                  home,
			"DEVICE_SLOT_STATE_DIR": stateDir,
		}, envelope.Streams{
			In:  strings.NewReader(sampleShareRequestJSON(t, serial, tid, lend.RightsInteract, "https://relay.example.com/slot", lend.TransportRelay)),
			Out: &out,
			Err: &errOut,
		})
		p.ADB = fakeADB
		return execBorrowTestProc(p), out.String()
	}

	// Case A: Clean executor host (share_enabled=true, no lend setup state) allows BOTH physical and emulator-*.
	t.Run("executor_host_allows_both", func(t *testing.T) {
		home := t.TempDir()
		stateDir := filepath.Join(home, "state")
		if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, ShareEnabled: true}); err != nil {
			t.Fatal(err)
		}
		if code, out := runDry(t, home, stateDir, "USB-PHYS-1", 11); code != 0 || !strings.Contains(out, `"ok":true`) {
			t.Fatalf("executor physical dry-run failed: code=%d out=%s", code, out)
		}
		if code, out := runDry(t, home, stateDir, "emulator-5554", 12); code != 0 || !strings.Contains(out, `"ok":true`) {
			t.Fatalf("executor emulator dry-run failed: code=%d out=%s", code, out)
		}
	})

	// Case B: macOS Approver.app exists -> physical REFUSED (guard_refused), emulator-* ALLOWED.
	t.Run("macos_applet_refuses_physical_allows_emulator", func(t *testing.T) {
		home := t.TempDir()
		stateDir := filepath.Join(home, "state")
		if _, err := lend.SaveConfig(stateDir, lend.Config{Version: 1, ShareEnabled: true}); err != nil {
			t.Fatal(err)
		}
		bundle := filepath.Join(home, "Applications", approverAppName)
		if err := os.MkdirAll(bundle, 0o755); err != nil {
			t.Fatal(err)
		}
		if code, out := runDry(t, home, stateDir, "USB-PHYS-1", 11); code != 6 || !strings.Contains(out, `"guard_refused"`) {
			t.Fatalf("physical with Approver.app should be refused with guard_refused, got code=%d out=%s", code, out)
		}
		if code, out := runDry(t, home, stateDir, "emulator-5554", 12); code != 0 || !strings.Contains(out, `"lend_setup_present":true`) {
			t.Fatalf("emulator-* with Approver.app should be allowed, got code=%d out=%s", code, out)
		}
	})

	// Case C: lend/config.json has lend setup brokers -> physical REFUSED, emulator-* ALLOWED.
	t.Run("lend_brokers_refuses_physical_allows_emulator", func(t *testing.T) {
		home := t.TempDir()
		stateDir := filepath.Join(home, "state")
		if _, err := lend.SaveConfig(stateDir, lend.Config{
			Version:      1,
			ShareEnabled: true,
			Brokers:      []string{"https://relay.example.com/slot"},
		}); err != nil {
			t.Fatal(err)
		}
		if code, out := runDry(t, home, stateDir, "USB-PHYS-1", 11); code != 6 || !strings.Contains(out, `"guard_refused"`) {
			t.Fatalf("physical with lend brokers should be refused with guard_refused, got code=%d out=%s", code, out)
		}
		if code, out := runDry(t, home, stateDir, "emulator-5554", 12); code != 0 || !strings.Contains(out, `"ok":true`) {
			t.Fatalf("emulator-* with lend brokers should be allowed, got code=%d out=%s", code, out)
		}
	})
}

func TestShareAndBorrowGrantStdinRelayScreenAndEOFRevoke(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	serial := "emulator-5554"
	up := startCLIFakeScreenUpstream(t, serial)

	hostHome, err := os.MkdirTemp("/tmp", "ds-shh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-shc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	hostStateDir := filepath.Join(hostHome, "s")
	callerStateDir := filepath.Join(callerHome, "s")
	if _, err := lend.SaveConfig(hostStateDir, lend.Config{
		Version:      1,
		ShareEnabled: true,
		Brokers:      []string{brokerURL}, // even with lend setup state present, emulator-* is allowed!
	}); err != nil {
		t.Fatal(err)
	}

	// Start Caller: `borrow --grant-stdin --hold --json`
	borrowInR, borrowInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowInR.Close()
	borrowOutR, borrowOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowOutR.Close()
	borrowErrR, borrowErrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowErrR.Close()

	borrowDone := make(chan int, 1)
	go func() {
		defer borrowOutW.Close()
		defer borrowErrW.Close()
		borrowDone <- execBorrowTestProc(envProcess("device-slot", []string{
			"borrow", "--grant-stdin", "--hold", "--json",
		}, callerHome, map[string]string{
			"HOME":                  callerHome,
			"DEVICE_SLOT_STATE_DIR": callerStateDir,
			"PATH":                  os.Getenv("PATH"),
		}, envelope.Streams{In: borrowInR, Out: borrowOutW, Err: borrowErrW}))
	}()

	// Read `caller_ready` public keys from Caller's stderr.
	borrowErrScan := bufio.NewScanner(borrowErrR)
	if !borrowErrScan.Scan() {
		t.Fatal("expected caller_ready event on borrow stderr")
	}
	var ready struct {
		Event            string `json:"event"`
		CallerPubKey     []byte `json:"caller_pub_key"`
		CallerDataPubKey []byte `json:"caller_data_pub_key"`
	}
	if err := json.Unmarshal(borrowErrScan.Bytes(), &ready); err != nil || ready.Event != "caller_ready" {
		t.Fatalf("decode caller_ready: err=%v line=%s", err, borrowErrScan.Text())
	}

	// Start Host: `device-slot share --json` with open stdin pipe.
	shareInR, shareInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareInR.Close()
	shareOutR, shareOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareOutR.Close()
	shareErrR, shareErrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareErrR.Close()

	shareDone := make(chan int, 1)
	go func() {
		defer shareOutW.Close()
		defer shareErrW.Close()
		p := envProcess("device-slot", []string{"share", "--json"}, hostHome, map[string]string{
			"HOME":                  hostHome,
			"DEVICE_SLOT_STATE_DIR": hostStateDir,
			"PATH":                  os.Getenv("PATH"),
		}, envelope.Streams{In: shareInR, Out: shareOutW, Err: shareErrW})
		p.ADB = fakeShareADBClient{
			devices: map[string]adb.DeviceInfo{
				serial: {Serial: serial, State: "device", Props: map[string]string{"model": "Pixel_Emu", "transport_id": "1"}},
			},
		}
		p.UpstreamDialer = up.dialer()
		shareDone <- execBorrowTestProc(p)
	}()

	reqBytes, err := json.Marshal(lend.ShareRequest{
		Serial:           serial,
		TransportID:      1,
		Rights:           lend.RightsInteract,
		TTLSec:           120,
		CallerPubKey:     ready.CallerPubKey,
		CallerDataPubKey: ready.CallerDataPubKey,
		Broker:           brokerURL,
		Transport:        lend.TransportRelay,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shareInW.Write(append(reqBytes, '\n')); err != nil {
		t.Fatal(err)
	}

	// Read full signed ShareGrant JSON envelope from `share` stdout and forward verbatim to Caller stdin.
	shareOutScan := bufio.NewScanner(shareOutR)
	if !shareOutScan.Scan() {
		t.Fatal("expected share grant JSON envelope on stdout")
	}
	grantEnvelopeLine := shareOutScan.Text()
	if !strings.Contains(grantEnvelopeLine, `"host_sig"`) || !strings.Contains(grantEnvelopeLine, `"host_eph_pub"`) {
		t.Fatalf("share stdout missing signed ticket fields: %s", grantEnvelopeLine)
	}
	if _, err := borrowInW.Write([]byte(grantEnvelopeLine + "\n")); err != nil {
		t.Fatal(err)
	}
	_ = borrowInW.Close()

	// Caller connects over relay and emits borrow --hold envelope on stdout.
	borrowOutScan := bufio.NewScanner(borrowOutR)
	if !borrowOutScan.Scan() {
		t.Fatal("expected borrow --hold envelope on stdout")
	}
	var holdResp struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal(borrowOutScan.Bytes(), &holdResp); err != nil || !holdResp.OK {
		t.Fatalf("borrow --hold response: err=%v line=%s", err, borrowOutScan.Text())
	}
	if holdResp.Data.Path != "relay" || holdResp.Data.DeviceSlotScreenSocket == "" || holdResp.Data.ADBServerSocket != "" {
		t.Fatalf("unexpected interact hold info: %+v", holdResp.Data)
	}

	// Run `screen shot --format h264` and `screen tap` over the remote share screen.sock!
	shotPath := filepath.Join(t.TempDir(), "share.h264")
	var shotOut, shotErr bytes.Buffer
	if code := execBorrowTestProc(envProcess("device-slot", []string{
		"screen", "shot", "-o", shotPath, "--format", "h264", "--json",
	}, callerHome, map[string]string{
		"HOME":                      callerHome,
		"DEVICE_SLOT_SCREEN_SOCKET": holdResp.Data.DeviceSlotScreenSocket,
		"PATH":                      os.Getenv("PATH"),
	}, envelope.Streams{Out: &shotOut, Err: &shotErr})); code != 0 {
		t.Fatalf("share screen shot failed: code=%d out=%s err=%s", code, shotOut.String(), shotErr.String())
	}
	if raw, rerr := os.ReadFile(shotPath); rerr != nil || len(raw) == 0 {
		t.Fatalf("share screen shot file empty: len=%d err=%v", len(raw), rerr)
	}
	var tapOut, tapErr bytes.Buffer
	if code := execBorrowTestProc(envProcess("device-slot", []string{
		"screen", "tap", "400", "900", "--json",
	}, callerHome, map[string]string{
		"HOME":                      callerHome,
		"DEVICE_SLOT_SCREEN_SOCKET": holdResp.Data.DeviceSlotScreenSocket,
		"PATH":                      os.Getenv("PATH"),
	}, envelope.Streams{Out: &tapOut, Err: &tapErr})); code != 0 {
		t.Fatalf("share screen tap failed: code=%d out=%s err=%s", code, tapOut.String(), tapErr.String())
	}

	// Close `share` stdin (EOF) -> revokes barrier, notifies Caller, tears down screen, releases lease!
	_ = shareInW.Close()

	select {
	case code := <-shareDone:
		if code != 0 {
			t.Fatalf("share exit=%d want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for share exit after stdin EOF")
	}
	select {
	case code := <-borrowDone:
		if code != 0 {
			t.Fatalf("borrow exit=%d want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for borrow exit after share stdin EOF")
	}

	// Verify lease released, fence preserved, and audit recorded.
	if _, ok, err := store.ReadLeaseRaw(hostStateDir, serial); err != nil || ok {
		t.Fatalf("expected share lease released, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(store.FenceFile(hostStateDir, serial)); err != nil {
		t.Fatalf("expected monotonic fence persisted: %v", err)
	}
	auditRaw, err := os.ReadFile(store.AuditLogPath(hostStateDir))
	if err != nil {
		t.Fatalf("read audit.jsonl: %v", err)
	}
	if !strings.Contains(string(auditRaw), `"event":"share_granted"`) || !strings.Contains(string(auditRaw), `"event":"share_ended"`) {
		t.Fatalf("audit.jsonl missing share events:\n%s", auditRaw)
	}
}

func TestShareAndBorrowGrantStdinDirectQUICAndViewRefusesInput(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	serial := "USB-SHARE-DIR1"
	up := startCLIFakeScreenUpstream(t, serial)

	hostHome, err := os.MkdirTemp("/tmp", "ds-shdh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-shdc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	hostStateDir := filepath.Join(hostHome, "s")
	callerStateDir := filepath.Join(callerHome, "s")
	if _, err := lend.SaveConfig(hostStateDir, lend.Config{
		Version:      1,
		ShareEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	loopDirect := &p2p.Provider{AllowLoopbackForTest: true}

	borrowInR, borrowInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowInR.Close()
	borrowOutR, borrowOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowOutR.Close()
	borrowErrR, borrowErrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowErrR.Close()

	borrowDone := make(chan int, 1)
	go func() {
		defer borrowOutW.Close()
		defer borrowErrW.Close()
		p := envProcess("device-slot", []string{
			"borrow", "--grant-stdin", "--transport", "direct", "--no-stun", "--hold", "--json",
		}, callerHome, map[string]string{
			"HOME":                  callerHome,
			"DEVICE_SLOT_STATE_DIR": callerStateDir,
			"PATH":                  os.Getenv("PATH"),
		}, envelope.Streams{In: borrowInR, Out: borrowOutW, Err: borrowErrW})
		p.DirectProvider = loopDirect
		borrowDone <- execBorrowTestProc(p)
	}()

	borrowErrScan := bufio.NewScanner(borrowErrR)
	if !borrowErrScan.Scan() {
		t.Fatal("expected caller_ready on borrow stderr")
	}
	var ready struct {
		CallerPubKey     []byte `json:"caller_pub_key"`
		CallerDataPubKey []byte `json:"caller_data_pub_key"`
	}
	if err := json.Unmarshal(borrowErrScan.Bytes(), &ready); err != nil {
		t.Fatalf("decode caller_ready: %v", err)
	}

	shareInR, shareInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareInR.Close()
	shareOutR, shareOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareOutR.Close()
	shareErrR, shareErrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareErrR.Close()

	shareDone := make(chan int, 1)
	go func() {
		defer shareOutW.Close()
		defer shareErrW.Close()
		p := envProcess("device-slot", []string{"share", "--json"}, hostHome, map[string]string{
			"HOME":                  hostHome,
			"DEVICE_SLOT_STATE_DIR": hostStateDir,
			"PATH":                  os.Getenv("PATH"),
		}, envelope.Streams{In: shareInR, Out: shareOutW, Err: shareErrW})
		p.ADB = fakeShareADBClient{
			devices: map[string]adb.DeviceInfo{
				serial: {Serial: serial, State: "device", Props: map[string]string{"model": "Pixel_Direct", "transport_id": "1"}},
			},
		}
		p.UpstreamDialer = up.dialer()
		p.DirectProvider = loopDirect
		shareDone <- execBorrowTestProc(p)
	}()

	noSTUN := false
	reqBytes, err := json.Marshal(lend.ShareRequest{
		Serial:           serial,
		TransportID:      1,
		Rights:           lend.RightsView,
		TTLSec:           120,
		CallerPubKey:     ready.CallerPubKey,
		CallerDataPubKey: ready.CallerDataPubKey,
		Broker:           brokerURL,
		Transport:        lend.TransportDirect,
		STUN:             &noSTUN,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shareInW.Write(append(reqBytes, '\n')); err != nil {
		t.Fatal(err)
	}

	shareOutScan := bufio.NewScanner(shareOutR)
	if !shareOutScan.Scan() {
		t.Fatal("expected share grant envelope on stdout")
	}
	if _, err := borrowInW.Write([]byte(shareOutScan.Text() + "\n")); err != nil {
		t.Fatal(err)
	}
	_ = borrowInW.Close()

	borrowOutScan := bufio.NewScanner(borrowOutR)
	if !borrowOutScan.Scan() {
		t.Fatal("expected borrow --hold envelope on stdout")
	}
	var holdResp struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal(borrowOutScan.Bytes(), &holdResp); err != nil || !holdResp.OK {
		t.Fatalf("borrow --hold direct response: err=%v line=%s", err, borrowOutScan.Text())
	}
	if holdResp.Data.Path != "direct_lan" {
		t.Fatalf("expected direct_lan path, got %+v", holdResp.Data)
	}

	// Under `view` rights: `screen shot` succeeds, `screen tap` is refused!
	shotPath := filepath.Join(t.TempDir(), "direct-view.h264")
	var shotOut, shotErr bytes.Buffer
	if code := execBorrowTestProc(envProcess("device-slot", []string{
		"screen", "shot", "-o", shotPath, "--format", "h264", "--json",
	}, callerHome, map[string]string{
		"HOME":                      callerHome,
		"DEVICE_SLOT_SCREEN_SOCKET": holdResp.Data.DeviceSlotScreenSocket,
		"PATH":                      os.Getenv("PATH"),
	}, envelope.Streams{Out: &shotOut, Err: &shotErr})); code != 0 {
		t.Fatalf("direct view screen shot failed: code=%d out=%s err=%s", code, shotOut.String(), shotErr.String())
	}
	var tapOut, tapErr bytes.Buffer
	if code := execBorrowTestProc(envProcess("device-slot", []string{
		"screen", "tap", "100", "100", "--json",
	}, callerHome, map[string]string{
		"HOME":                      callerHome,
		"DEVICE_SLOT_SCREEN_SOCKET": holdResp.Data.DeviceSlotScreenSocket,
		"PATH":                      os.Getenv("PATH"),
	}, envelope.Streams{Out: &tapOut, Err: &tapErr})); code == 0 {
		t.Fatalf("expected screen tap to be refused under view rights, got code=0 out=%s", tapOut.String())
	}

	// Release via `borrow release` and verify both Caller and Host exit 0 cleanly.
	var relOut, relErr bytes.Buffer
	if code := execBorrowTestProc(envProcess("device-slot", []string{
		"borrow", "release", "--lease", holdResp.Data.DeviceSlotLease, "--json",
	}, callerHome, map[string]string{
		"HOME":                  callerHome,
		"DEVICE_SLOT_STATE_DIR": callerStateDir,
	}, envelope.Streams{Out: &relOut, Err: &relErr})); code != 0 {
		t.Fatalf("borrow release failed: code=%d out=%s err=%s", code, relOut.String(), relErr.String())
	}
	_ = shareInW.Close()

	select {
	case code := <-borrowDone:
		if code != 0 {
			t.Fatalf("direct borrow exit=%d want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for direct borrow exit")
	}
	select {
	case code := <-shareDone:
		if code != 0 {
			t.Fatalf("direct share exit=%d want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for direct share exit")
	}
}

func TestShareDebugCommandModeInjectsADBAndScreenSockets(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	serial := "emulator-5556"
	up := startCLIFakeScreenUpstream(t, serial)

	hostHome, err := os.MkdirTemp("/tmp", "ds-shdbg-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-shdbc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	hostStateDir := filepath.Join(hostHome, "s")
	if _, err := lend.SaveConfig(hostStateDir, lend.Config{Version: 1, ShareEnabled: true}); err != nil {
		t.Fatal(err)
	}

	borrowInR, borrowInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowInR.Close()
	var borrowOut bytes.Buffer
	borrowErrR, borrowErrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer borrowErrR.Close()

	borrowDone := make(chan int, 1)
	go func() {
		defer borrowErrW.Close()
		borrowDone <- execBorrowTestProc(envProcess("device-slot", []string{
			"borrow", "--grant-stdin", "--",
			"sh", "-c", `test -n "$ADB_SERVER_SOCKET" && test -n "$DEVICE_SLOT_SCREEN_SOCKET" && printf 'ok:%s\n' "$ANDROID_SERIAL"`,
		}, callerHome, map[string]string{
			"HOME": callerHome,
			"PATH": os.Getenv("PATH"),
		}, envelope.Streams{In: borrowInR, Out: &borrowOut, Err: borrowErrW}))
	}()

	borrowErrScan := bufio.NewScanner(borrowErrR)
	if !borrowErrScan.Scan() {
		t.Fatal("expected caller_ready on borrow stderr")
	}
	var ready struct {
		CallerPubKey     []byte `json:"caller_pub_key"`
		CallerDataPubKey []byte `json:"caller_data_pub_key"`
	}
	if err := json.Unmarshal(borrowErrScan.Bytes(), &ready); err != nil {
		t.Fatalf("decode caller_ready: %v", err)
	}

	shareInR, shareInW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareInR.Close()
	shareOutR, shareOutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareOutR.Close()
	shareErrR, shareErrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shareErrR.Close()

	shareDone := make(chan int, 1)
	go func() {
		defer shareOutW.Close()
		defer shareErrW.Close()
		p := envProcess("device-slot", []string{"share", "--json"}, hostHome, map[string]string{
			"HOME":                  hostHome,
			"DEVICE_SLOT_STATE_DIR": hostStateDir,
			"PATH":                  os.Getenv("PATH"),
		}, envelope.Streams{In: shareInR, Out: shareOutW, Err: shareErrW})
		p.ADB = fakeShareADBClient{
			devices: map[string]adb.DeviceInfo{
				serial: {Serial: serial, State: "device", Props: map[string]string{"model": "Pixel_Debug", "transport_id": "2"}},
			},
		}
		p.UpstreamDialer = up.dialer()
		shareDone <- execBorrowTestProc(p)
	}()

	reqBytes, err := json.Marshal(lend.ShareRequest{
		Serial:           serial,
		TransportID:      2,
		Rights:           lend.RightsDebug,
		TTLSec:           120,
		CallerPubKey:     ready.CallerPubKey,
		CallerDataPubKey: ready.CallerDataPubKey,
		Broker:           brokerURL,
		Transport:        lend.TransportRelay,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = shareInW.Write(append(reqBytes, '\n'))

	shareOutScan := bufio.NewScanner(shareOutR)
	if !shareOutScan.Scan() {
		t.Fatal("expected share grant envelope on stdout")
	}
	_, _ = borrowInW.Write([]byte(shareOutScan.Text() + "\n"))
	_ = borrowInW.Close()

	select {
	case code := <-borrowDone:
		if code != 0 {
			t.Fatalf("debug command-mode borrow exit=%d out=%s", code, borrowOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for debug borrow command")
	}
	if strings.TrimSpace(borrowOut.String()) != "ok:"+serial {
		t.Fatalf("child stdout = %q, want ok:%s", borrowOut.String(), serial)
	}
	_ = shareInW.Close()
	select {
	case code := <-shareDone:
		if code != 0 {
			t.Fatalf("share exit=%d want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for share exit")
	}
}
