package cli_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/tsnetdirect"
	"github.com/loaful/device-slot/internal/tunnel"
)

type setupOut struct {
	OK   bool `json:"ok"`
	Data struct {
		Exists  bool                    `json:"exists"`
		Config  provider.ProviderConfig `json:"config"`
		Changed bool                    `json:"changed"`
		DryRun  bool                    `json:"dry_run"`
		Write   bool                    `json:"write"`
	} `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeSetup(t *testing.T, raw string) setupOut {
	t.Helper()
	var o setupOut
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return o
}

type serveDryRun struct {
	Data struct {
		HostID         string `json:"host_id"`
		HostIDSource   string `json:"host_id_source"`
		BrokerURL      string `json:"broker_url"`
		Mux            string `json:"mux"`
		ApprovalTTLSec int    `json:"approval_ttl_sec"`
		DirectEnabled  bool   `json:"direct_enabled"`
	} `json:"data"`
}

func TestProviderSetupConfigAndServePrecedence(t *testing.T) {
	state, home := shortCLIDir(t, "ds-setup-st-"), shortCLIDir(t, "ds-setup-h-")
	cfgPath := filepath.Join(state, "provider", "config.json")

	// No flags: read-only, creates nothing.
	code, out, _ := runNativeCLI(t, state, home, nil, "provider", "setup")
	if o := decodeSetup(t, out); code != 0 || o.Data.Exists || o.Data.Write {
		t.Fatalf("read-only setup: %d %s", code, out)
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Fatalf("read-only setup created %d entries", len(entries))
	}

	// Credential-bearing or plaintext non-loopback brokers are refused and
	// never echoed or stored.
	for _, bad := range []string{
		"https://owner:hunter2@relay.example.com/slot",
		"wss://relay.example.com/slot?token=hunter2",
		"wss://relay.example.com/slot#hunter2",
		"http://relay.example.com/slot",
	} {
		code, out, _ := runNativeCLI(t, state, home, nil, "provider", "setup", "--broker", bad)
		if code != 2 || strings.Contains(out, "hunter2") {
			t.Fatalf("setup --broker %q: exit %d out=%s", bad, code, out)
		}
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("refused setup wrote %s (%v)", cfgPath, err)
	}

	// --dry-run shows the change without writing.
	code, out, _ = runNativeCLI(t, state, home, nil, "provider", "setup", "--broker", "wss://relay.example.com/slot", "--dry-run")
	if o := decodeSetup(t, out); code != 0 || !o.Data.DryRun || !o.Data.Changed {
		t.Fatalf("dry-run setup: %d %s", code, out)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote %s", cfgPath)
	}

	// Write, then the same write again is changed:false.
	args := []string{"provider", "setup", "--broker", "wss://relay.example.com/slot", "--mux", "conn-per-stream", "--approval-ttl", "5m", "--executor", "shared-ci", "--slot", "SER1"}
	code, out, _ = runNativeCLI(t, state, home, nil, args...)
	if o := decodeSetup(t, out); code != 0 || !o.Data.Changed || o.Data.Config.ApprovalTTL != "5m0s" {
		t.Fatalf("setup write: %d %s", code, out)
	}
	if fi, err := os.Stat(cfgPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.json mode: %v %v", fi, err)
	}
	code, out, _ = runNativeCLI(t, state, home, nil, args...)
	if o := decodeSetup(t, out); code != 0 || o.Data.Changed {
		t.Fatalf("repeated setup: %d %s", code, out)
	}
	raw, _ := os.ReadFile(cfgPath)
	for _, forbidden := range []string{"ack", "confirm", "token", "key", "priv", "secret"} {
		if strings.Contains(strings.ToLower(string(raw)), forbidden) {
			t.Fatalf("config.json mentions %q: %s", forbidden, raw)
		}
	}

	serve := func(env map[string]string, extra ...string) serveDryRun {
		t.Helper()
		code, out, _ := runNativeCLI(t, state, home, env, append([]string{"provider", "serve", "--dry-run"}, extra...)...)
		if code != 0 {
			t.Fatalf("serve --dry-run %v: %d %s", extra, code, out)
		}
		var r serveDryRun
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	// config < environment < flag, per setting.
	if r := serve(nil); r.Data.BrokerURL != "wss://relay.example.com/slot" || r.Data.Mux != "conn-per-stream" || r.Data.ApprovalTTLSec != 300 || r.Data.DirectEnabled {
		t.Fatalf("config-only serve: %+v", r.Data)
	}
	envBroker := map[string]string{"DEVICE_SLOT_BROKER": "wss://env.example.com/slot"}
	if r := serve(envBroker); r.Data.BrokerURL != "wss://env.example.com/slot" {
		t.Fatalf("env must beat config: %+v", r.Data)
	}
	if r := serve(envBroker, "--broker", "wss://flag.example.com/slot", "--mux", "yamux", "--approval-ttl", "45s"); r.Data.BrokerURL != "wss://flag.example.com/slot" || r.Data.Mux != "yamux" || r.Data.ApprovalTTLSec != 45 {
		t.Fatalf("flags must beat env and config: %+v", r.Data)
	}
	code, out, _ = runNativeCLI(t, state, home, nil, "provider", "setup", "--direct", "--unset", "mux,approval_ttl")
	if o := decodeSetup(t, out); code != 0 || o.Data.Config.Mux != "" || o.Data.Config.ApprovalTTL != "" || o.Data.Config.Direct == nil || !*o.Data.Config.Direct {
		t.Fatalf("setup --direct --unset: %d %s", code, out)
	}
	if r := serve(nil); r.Data.Mux != string(tunnel.DefaultMuxMode) || r.Data.ApprovalTTLSec != 120 || !r.Data.DirectEnabled {
		t.Fatalf("built-in defaults after unset, direct from config: %+v", r.Data)
	}
	// A saved direct=true yields to an explicit --no-direct for one run.
	if r := serve(nil, "--no-direct"); r.Data.DirectEnabled {
		t.Fatalf("serve --no-direct must beat saved direct: %+v", r.Data)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "provider", "serve", "--dry-run", "--direct", "--no-direct"); code != 2 {
		t.Fatalf("serve --direct --no-direct: %d %s", code, out)
	}
	code, out, _ = runNativeCLI(t, state, home, nil, "provider", "setup", "--no-direct")
	if o := decodeSetup(t, out); code != 0 || o.Data.Config.Direct == nil || *o.Data.Config.Direct {
		t.Fatalf("setup --no-direct: %d %s", code, out)
	}
	if r := serve(nil); r.Data.DirectEnabled {
		t.Fatalf("--no-direct in config must keep serve relay-only: %+v", r.Data)
	}

	// A fresh host reports that its id will be generated; reading never mints one.
	if r := serve(nil); r.Data.HostID != "" || r.Data.HostIDSource != "generated on first serve" {
		t.Fatalf("fresh host id: %+v", r.Data)
	}
	if _, err := os.Stat(filepath.Join(state, "provider", "host_key.json")); !os.IsNotExist(err) {
		t.Fatal("serve --dry-run minted a host identity")
	}

	// Unknown keys in config.json fail closed for setup and serve alike.
	if err := os.WriteFile(cfgPath, []byte(`{"version":1,"broker":"wss://relay.example.com/slot","acknowledge_shared_uid":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"provider", "setup"}, {"provider", "serve", "--dry-run"}, {"provider", "share"}} {
		code, out, _ := runNativeCLI(t, state, home, nil, args...)
		if r := decodeEnv(t, out); code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) {
			t.Fatalf("%v with an unknown config key: %d %s", args, code, out)
		}
	}
}

// runServeUntilReady runs a real `provider serve` in-process, waits for its
// result line, stops it with SIGINT, and returns that line's data.
func runServeUntilReady(t *testing.T, state, home, brokerURL string, extra ...string) (int, map[string]any) {
	t.Helper()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() {
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home, "PATH": os.Getenv("PATH")}
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    append([]string{"provider", "serve", "--broker", brokerURL}, extra...),
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     staticADBClient{serials: []string{"SER1"}},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: io.Discard},
		})
		_ = outW.Close()
		done <- code
	}()
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		if sc.Scan() {
			line <- sc.Text()
		}
		close(line)
		for sc.Scan() {
		}
	}()
	var first string
	select {
	case first = <-line:
	case code := <-done:
		return code, nil
	case <-time.After(20 * time.Second):
		t.Fatal("provider serve printed nothing")
	}
	var env struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(first), &env); err != nil {
		t.Fatalf("decode serve line %q: %v", first, err)
	}
	if !env.OK {
		return <-done, env.Data
	}
	// The result line is written just before serve starts waiting for SIGINT.
	time.Sleep(300 * time.Millisecond)
	_ = unix.Kill(os.Getpid(), unix.SIGINT)
	select {
	case code := <-done:
		return code, env.Data
	case <-time.After(20 * time.Second):
		t.Fatal("provider serve did not stop on SIGINT")
	}
	return 0, nil
}

func TestProviderServeReusesPersistedHostID(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/slot"

	// First serve names the host; a later serve without --host reuses it
	// (before the fix it fell back to "host" and failed with "cannot switch").
	state, home := shortCLIDir(t, "ds-hid-st-"), shortCLIDir(t, "ds-hid-h-")
	if code, data := runServeUntilReady(t, state, home, brokerURL, "--host", "mac-a"); code != 0 || data["host_id"] != "mac-a" {
		t.Fatalf("first serve: exit %d %v", code, data)
	}
	code, data := runServeUntilReady(t, state, home, brokerURL)
	if code != 0 || data["host_id"] != "mac-a" || data["host_id_source"] != "host_key.json" {
		t.Fatalf("second serve without --host: exit %d %v", code, data)
	}
	// An explicit different --host still refuses to switch an initialized host.
	if code, _ := runServeUntilReady(t, state, home, brokerURL, "--host", "mac-b"); code != 2 {
		t.Fatalf("switching host id: exit %d, want 2", code)
	}

	// A fresh host without --host gets a generated host-<hex> id, kept after.
	fresh, freshHome := shortCLIDir(t, "ds-hid-fr-"), shortCLIDir(t, "ds-hid-fh-")
	code, data = runServeUntilReady(t, fresh, freshHome, brokerURL)
	id, _ := data["host_id"].(string)
	if code != 0 || !regexp.MustCompile(`^host-[0-9a-f]{8}$`).MatchString(id) {
		t.Fatalf("fresh serve: exit %d %v", code, data)
	}
	if code, data := runServeUntilReady(t, fresh, freshHome, brokerURL); code != 0 || data["host_id"] != id {
		t.Fatalf("fresh host id not reused: exit %d %v", code, data)
	}
}

type shareOut struct {
	OK    bool `json:"ok"`
	Data  map[string]any
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestProviderShareCard(t *testing.T) {
	hostState, hostHome := shortCLIDir(t, "ds-share-st-"), shortCLIDir(t, "ds-share-h-")
	share := func(args ...string) (int, shareOut, string) {
		t.Helper()
		code, out, _ := runNativeCLI(t, hostState, hostHome, nil, append([]string{"provider", "share"}, args...)...)
		var o shareOut
		if err := json.Unmarshal([]byte(out), &o); err != nil {
			t.Fatalf("decode share %q: %v", out, err)
		}
		for _, leak := range []string{hostState, hostHome, "priv", "pending", "principal", "token"} {
			if strings.Contains(out, leak) {
				t.Fatalf("share card leaks %q: %s", leak, out)
			}
		}
		return code, o, out
	}

	// Offline with nothing set up: not ready, availability unknown, next serve.
	code, o, _ := share()
	if code != 0 || o.Data["ready"] != false || o.Data["availability"] != "unknown" || o.Data["source"] != "offline" ||
		o.Data["next_action"] != "device-slot provider serve" {
		t.Fatalf("empty offline card: %d %+v", code, o.Data)
	}

	fakeADB := startCLIFakeADBUpstream(t)
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/slot"
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "setup", "--broker", "wss://config.example.com/slot", "--approval-ttl", "9m"); code != 0 {
		t.Fatalf("setup: %s", out)
	}
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     hostState,
		HostID:       "mac-share-01",
		BrokerURL:    brokerURL,
		DialUpstream: fakeADB.dialer(),
		Slots: []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
			{Serial: "SER2", Platform: "android", Kind: "physical", Online: true},
		},
		ApprovalTTL:      5 * time.Minute,
		ReconnectBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:  "iso-ci",
		Trust: isolation.TrustIsolatedNetwork,
		Slots: []string{"SER1"},
		IsolationReport: &isolation.ProbeReport{
			Executor: "iso-ci", TestedAt: time.Now().UTC().Format(time.RFC3339), TestedBy: "owner",
			InboundSocketIsolated: true, InboundLoopbackIsolated: true, OutboundReverseIsolated: true,
		},
		MaxTTLSec: 1800,
	}); err != nil {
		t.Fatal(err)
	}

	// Offline with a host identity and one executor: still not ready.
	code, o, _ = share()
	if code != 0 || o.Data["ready"] != false || o.Data["source"] != "offline" || o.Data["host_id"] != "mac-share-01" ||
		o.Data["broker"] != "wss://config.example.com/slot" || o.Data["slot"] != "SER1" || o.Data["approval_ttl_sec"] != float64(540) {
		t.Fatalf("offline card: %d %+v", code, o.Data)
	}

	if err := daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := daemon.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatal(err)
	}

	// Live, connected, not draining, executor enrolled, slot permitted and
	// free: ready, with the daemon's effective approval TTL (not config's)
	// and the live broker (not config's).
	pub := base64.StdEncoding.EncodeToString(daemon.HostPubKey())
	code, o, raw := share()
	if code != 0 || o.Data["ready"] != true || o.Data["source"] != "live" || o.Data["availability"] != "free" ||
		o.Data["approval_ttl_sec"] != float64(300) || o.Data["broker"] != brokerURL || o.Data["host_pub"] != pub ||
		o.Data["host_pub_fp"] != tunnel.KeyFingerprint(daemon.HostPubKey()) || o.Data["slot"] != "SER1" {
		t.Fatalf("live card: %d %s", code, raw)
	}
	exec, _ := o.Data["caller_exec"].(string)
	for _, want := range []string{"--device-code", "--transport relay", "--broker " + brokerURL, "--host mac-share-01", "--host-pub " + pub, "--executor iso-ci", "--slot SER1", "--ttl 10m"} {
		if !strings.Contains(exec, want) {
			t.Fatalf("caller_exec %q lacks %q", exec, want)
		}
	}
	// The card's exec line is a diskless device-code request: the owner sees
	// the unverified-caller audience, and max_ttl_sec is what the host grants
	// to that request (the enrollment's 1800s is not its cap).
	ex, _ := o.Data["executor"].(map[string]any)
	if ex["audience"] != tunnel.UnverifiedDisklessLabel || ex["max_ttl_sec"] != float64(provider.MaxSharedUIDMaxTTL/time.Second) {
		t.Fatalf("iso-ci card executor: %+v", ex)
	}
	maxTTL := int(ex["max_ttl_sec"].(float64))
	ch, err := provider.StartDeviceCode(context.Background(), provider.DeviceCodeRequest{
		BrokerURL: brokerURL, TargetHost: "mac-share-01", ExpectedHostPub: daemon.HostPubKey(),
		Executor: "iso-ci", Slot: "SER1", Profile: "full", OneShotExec: true, TTLSec: maxTTL,
	})
	if err != nil {
		t.Fatalf("device-code request at the card's max_ttl_sec %d: %v", maxTTL, err)
	}
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "deny", ch.RequestID); code != 0 {
		t.Fatalf("deny probe request: %s", out)
	}

	// A slot the executor may not use, or one that is not attached: not ready.
	if _, o, _ := share("--slot", "SER2"); o.Data["ready"] != false {
		t.Fatalf("unpermitted slot card: %+v", o.Data)
	}
	if _, o, _ := share("--executor", "nobody"); o.Data["ready"] != false {
		t.Fatalf("unknown executor card: %+v", o.Data)
	}

	// A slot leased right now: not ready, availability leased.
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "lease", "--slot", "SER1", "--owner", "local-dev"); code != 0 {
		t.Fatalf("local lease: %d %s", code, out)
	}
	if _, o, _ := share(); o.Data["ready"] != false || o.Data["availability"] != "leased" {
		t.Fatalf("leased slot card: %+v", o.Data)
	}
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "release", "SER1", "--owner", "local-dev"); code != 0 {
		t.Fatalf("local release: %d %s", code, out)
	}
	if _, o, _ := share(); o.Data["ready"] != true {
		t.Fatalf("released slot card: %+v", o.Data)
	}

	// Draining: not ready.
	if _, err := daemon.Drain(context.Background(), time.Second, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, o, _ := share(); o.Data["ready"] != false {
		t.Fatalf("draining card: %+v", o.Data)
	}
	daemon.Undrain("owner")
	if _, o, _ := share(); o.Data["ready"] != true {
		t.Fatalf("undrained card: %+v", o.Data)
	}

	// Unreadable cleanup state: the request path would refuse, so the card
	// is not ready and the slot is not free.
	cpDir := filepath.Join(hostState, "cleanup_pending")
	if err := os.RemoveAll(cpDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cpDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, o, raw := share(); o.Data["ready"] != false || o.Data["availability"] != "unknown" || !strings.Contains(raw, "provider status") {
		t.Fatalf("unreadable cleanup state card: %s", raw)
	}
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "status"); code != 0 || !strings.Contains(out, `"state_error"`) || !strings.Contains(out, "cleanup_pending") {
		t.Fatalf("provider status must carry the state diagnostic: %d %s", code, out)
	}
	// The owner follows the card's pointer at a terminal: the text status
	// shows the slot and why its state is unknown.
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "--pretty", "provider", "status"); code != 0 || !strings.Contains(out, "slot SER1: unknown (") || !strings.Contains(out, "cleanup_pending") {
		t.Fatalf("text provider status must show the state diagnostic: %d %s", code, out)
	}
	if err := os.Remove(cpDir); err != nil {
		t.Fatal(err)
	}
	if _, o, _ := share(); o.Data["ready"] != true {
		t.Fatalf("card after cleanup state is readable again: %+v", o.Data)
	}
}

// serveFakeHostStatus answers host.sock "status" with st, so share can be
// tested without a daemon or any outbound dial.
func serveFakeHostStatus(t *testing.T, stateDir string, st provider.HostStatus) {
	t.Helper()
	sock := provider.HostControlSocket(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := json.Marshal(provider.HostControlResp{OK: true, Data: data})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(c).ReadString('\n')
			_, _ = c.Write(append(resp, '\n'))
			_ = c.Close()
		}
	}()
}

func fakeLiveStatus(brokerURL string) provider.HostStatus {
	pub := make([]byte, 32)
	pub[0] = 1
	return provider.HostStatus{
		HostID:            "mac-share-03",
		HostPub:           base64.StdEncoding.EncodeToString(pub),
		BrokerURL:         brokerURL,
		ConnectedToBroker: true,
		ApprovalTTLSec:    120,
		Slots:             []provider.HostSlotStatus{{Serial: "SER1", Platform: "android", Kind: "physical", Online: true, State: "free"}},
		Executors:         []provider.ExecutorProfile{{Name: "shared-ci", Trust: isolation.TrustSharedUID, Slots: []string{"SER1"}, MaxTTLSec: 900}},
	}
}

// A host serving a credential-bearing broker URL never prints it on a card.
func TestProviderShareRefusesCredentialBearingBroker(t *testing.T) {
	for _, broker := range []string{
		"ws://owner:hunter2@127.0.0.1:9/slot",
		"ws://127.0.0.1:9/slot?token=hunter2",
		"ws://127.0.0.1:9/slot?",
		"ws://127.0.0.1:9/slot#hunter2",
		"ws://relay.example.com/slot",
		"wss://:443/slot",
	} {
		hostState, hostHome := shortCLIDir(t, "ds-shcr-st-"), shortCLIDir(t, "ds-shcr-h-")
		serveFakeHostStatus(t, hostState, fakeLiveStatus(broker))
		code, out, errOut := runNativeCLI(t, hostState, hostHome, nil, "provider", "share")
		r := decodeEnv(t, out)
		if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) || strings.Contains(out+errOut, "hunter2") || strings.Contains(out, "relay.example.com") {
			t.Fatalf("share with broker %q: exit %d out=%s", broker, code, out)
		}
	}
	// '@' inside the path is not userinfo.
	hostState, hostHome := shortCLIDir(t, "ds-shcr-st-"), shortCLIDir(t, "ds-shcr-h-")
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "setup", "--broker", "wss://relay.example.com/team@lab/slot", "--dry-run"); code != 0 {
		t.Fatalf("setup with '@' in the broker path: %d %s", code, out)
	}
}

// The card's exec line and export lines survive a POSIX shell word for word,
// whatever the broker URL holds (IPv6 brackets, path metacharacters).
func TestProviderShareCardIsShellSafe(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	brokerURL := "ws://[::1]:8080/team@lab/a*b;c/slot"
	hostState, hostHome := shortCLIDir(t, "ds-shq-st-"), shortCLIDir(t, "ds-shq-h-")
	st := fakeLiveStatus(brokerURL)
	serveFakeHostStatus(t, hostState, st)

	code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "share")
	var o shareOut
	if err := json.Unmarshal([]byte(out), &o); err != nil || code != 0 || o.Data["ready"] != true {
		t.Fatalf("share: %d %s", code, out)
	}
	line, _ := o.Data["caller_exec"].(string)
	cmdline, found := strings.CutSuffix(line, " -- <command>")
	if !found {
		t.Fatalf("caller_exec does not end with the <command> placeholder: %q", line)
	}
	got, err := exec.Command(sh, "-c", "set -f; printf '%s\\n' "+cmdline).Output()
	if err != nil {
		t.Fatalf("sh rejected caller_exec %q: %v", line, err)
	}
	want := []string{"device-slot", "--json", "exec", "--device-code", "--transport", "relay", "--broker", brokerURL,
		"--host", st.HostID, "--host-pub", st.HostPub, "--executor", "shared-ci", "--slot", "SER1", "--ttl", "10m", "--wait", "3m"}
	if strings.Join(want, "\n")+"\n" != string(got) {
		t.Fatalf("caller_exec words:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}

	// The text card's export lines set exactly the card's values.
	code, text, _ := runNativeCLI(t, hostState, hostHome, nil, "--pretty", "provider", "share")
	if code != 0 {
		t.Fatalf("share text: %d %s", code, text)
	}
	var exports []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "export ") {
			exports = append(exports, l)
		}
	}
	got, err = exec.Command(sh, "-c", strings.Join(exports, "; ")+`; printf '%s\n%s\n' "$DEVICE_SLOT_BROKER" "$DEVICE_SLOT_HOST_PUB"`).Output()
	if err != nil || string(got) != brokerURL+"\n"+st.HostPub+"\n" {
		t.Fatalf("export lines %q gave %q (%v)", exports, got, err)
	}
}

// A refused setup creates nothing under the state root.
func TestProviderSetupRefusalCreatesNothing(t *testing.T) {
	for _, args := range [][]string{{"--unset", "bogus"}, {"--broker", "wss://:443/slot"}, {"--direct", "--no-direct"}} {
		root := shortCLIDir(t, "ds-setr-")
		state, home := filepath.Join(root, "state"), shortCLIDir(t, "ds-setr-h-")
		if code, out, _ := runNativeCLI(t, state, home, nil, append([]string{"provider", "setup"}, args...)...); code != 2 {
			t.Fatalf("setup %v: %d %s", args, code, out)
		}
		if _, err := os.Stat(state); !os.IsNotExist(err) {
			entries, _ := os.ReadDir(state)
			t.Fatalf("refused setup %v created the state root (%v)", args, entries)
		}
	}
}

// Concurrent setups that set different keys keep both.
func TestProviderSetupConcurrentWritesKeepEveryKey(t *testing.T) {
	for round := 0; round < 20; round++ {
		state, home := shortCLIDir(t, "ds-setc-st-"), shortCLIDir(t, "ds-setc-h-")
		var wg sync.WaitGroup
		for _, args := range [][]string{{"--broker", "wss://relay.example.com/slot"}, {"--approval-ttl", "5m"}} {
			wg.Add(1)
			go func(args []string) {
				defer wg.Done()
				if code, out, _ := runNativeCLI(t, state, home, nil, append([]string{"provider", "setup"}, args...)...); code != 0 {
					t.Errorf("setup %v: %d %s", args, code, out)
				}
			}(args)
		}
		wg.Wait()
		cfg, _, err := provider.LoadProviderConfig(state)
		if err != nil || cfg.Broker == "" || cfg.ApprovalTTL == "" {
			t.Fatalf("round %d: concurrent setups lost a key: %+v %v", round, cfg, err)
		}
	}
}

// An unsupported first `serve --direct` refuses before writing a host identity.
func TestProviderServeDirectRefusalWritesNoIdentity(t *testing.T) {
	if tsnetdirect.HardenedBuild() {
		t.Skip("hardened build: --direct is supported here")
	}
	state, home := shortCLIDir(t, "ds-sdir-st-"), shortCLIDir(t, "ds-sdir-h-")
	code, out, _ := runNativeCLI(t, state, home, nil, "provider", "serve", "--broker", "ws://127.0.0.1:9/slot", "--direct", "--host", "temporary-id")
	if code != 5 {
		t.Fatalf("serve --direct on an untagged build: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(state, "provider", "host_key.json")); !os.IsNotExist(err) {
		t.Fatalf("refused serve --direct wrote host_key.json (%v)", err)
	}
}

// The offline card reads only host_key.json, config.json, and executors.json.
func TestProviderShareOfflineIgnoresPrincipals(t *testing.T) {
	state, home := shortCLIDir(t, "ds-shp-st-"), shortCLIDir(t, "ds-shp-h-")
	if code, out, _ := runNativeCLI(t, state, home, nil, "provider", "setup", "--broker", "wss://relay.example.com/slot"); code != 0 {
		t.Fatalf("setup: %s", out)
	}
	if err := os.WriteFile(filepath.Join(state, "provider", "principals.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "provider", "share"); code != 0 {
		t.Fatalf("offline share with an unrelated corrupt principals.json: %d %s", code, out)
	}
}
