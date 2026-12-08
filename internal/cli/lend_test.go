package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func startFakeCLILendUpstream(t *testing.T, serial string) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(nc net.Conn) {
				defer wg.Done()
				defer nc.Close()
				selected := ""
				for {
					req, err := adbproto.ReadMessage(nc)
					if err != nil {
						return
					}
					if selected == "" {
						switch req {
						case "host:tport:serial:" + serial:
							_ = adbproto.WriteOKAYTransport(nc, 1)
							selected = serial
							continue
						case "host-serial:" + serial + ":get-state":
							_ = adbproto.WriteOKAYData(nc, "device")
							return
						case "host-serial:" + serial + ":features":
							_ = adbproto.WriteOKAYData(nc, "cmd,shell_v2")
							return
						default:
							_ = adbproto.WriteFAIL(nc, "unexpected: "+req)
							return
						}
					}
					if cmd, ok := strings.CutPrefix(req, "shell:"); ok {
						_ = adbproto.WriteOKAY(nc)
						_, _ = nc.Write([]byte("cli-upstream:" + cmd + "\n"))
						return
					}
					_ = adbproto.WriteFAIL(nc, "unsupported: "+req)
					return
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return strconv.Itoa(port), port
}

func startFakeCLILendBroker(t *testing.T) (*broker.Server, string) {
	t.Helper()
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})
	return bs, ts.URL + "/slot"
}

func TestLendSetupCLIIdempotentIsolatedAndTruthfulADBHealth(t *testing.T) {
	state := shortCLIDir(t, "ds-lset-st-")
	home := shortCLIDir(t, "ds-lset-hm-")
	fakeADB := filepath.Join(home, "custom-adb")
	if err := os.WriteFile(fakeADB, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
	adbClient := failingADBClient{devices: map[string]adb.DeviceInfo{
		"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Emu"}},
		"USB-UNAUTH":    {Serial: "USB-UNAUTH", State: "unauthorized", Props: map[string]string{"model": "Pixel_8"}},
		"USB-OK":        {Serial: "USB-OK", State: "device", Props: map[string]string{"model": "Pixel_9"}},
	}}

	execLend := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    args,
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     adbClient,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		})
		return code, out.String()
	}

	// 1. --dry-run previews without creating lend/config.json.
	code, out := execLend("--json", "lend", "setup", "--broker", "https://relay.example.com/slot", "--adb-path", fakeADB, "--max-ttl", "45m", "--dry-run")
	if code != 0 {
		t.Fatalf("lend setup --dry-run exit %d: %s", code, out)
	}
	if !strings.Contains(out, `"dry_run":true`) || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("unexpected dry-run output: %s", out)
	}
	if _, err := os.Stat(lend.ConfigPath(state)); !os.IsNotExist(err) {
		t.Fatalf("--dry-run created lend/config.json")
	}

	// 2. Real setup writes lend/config.json (0600), NEVER touches v1 provider/config.json.
	code, out = execLend("--json", "lend", "setup", "--broker", "https://relay.example.com/slot", "--adb-path", fakeADB, "--max-ttl", "45m")
	if code != 0 {
		t.Fatalf("lend setup exit %d: %s", code, out)
	}
	if !strings.Contains(out, `"changed":true`) || strings.Contains(out, "emulator-5554") || !strings.Contains(out, `"state":"unauthorized"`) {
		t.Fatalf("unexpected lend setup output: %s", out)
	}
	if _, err := os.Stat(filepath.Join(provider.ProviderDir(state), "config.json")); !os.IsNotExist(err) {
		t.Fatalf("lend setup wrote v1 provider/config.json")
	}

	// 3. Re-running identical setup is idempotent (changed: false).
	code, out = execLend("--json", "lend", "setup", "--broker", "https://relay.example.com/slot", "--adb-path", fakeADB, "--max-ttl", "45m")
	if code != 0 || !strings.Contains(out, `"changed":false`) {
		t.Fatalf("idempotent lend setup = (%d, %s), want changed:false", code, out)
	}

	// 4. Discovery error surfaces cleanly as warning rather than collapsing.
	var errOut bytes.Buffer
	code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "setup"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		ADB:     failingADBClient{devicesErr: envelope.New(envelope.CodeAdbUnavailable, "adb daemon refused")},
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &errOut, Err: &bytes.Buffer{}},
	})
	if code != 0 || !strings.Contains(errOut.String(), "adb daemon refused") {
		t.Fatalf("adb health error collapsed: (%d, %s)", code, errOut.String())
	}
}

func TestLendAcceptRefusesNonTTYAndNeverLeaksInvitationInErrors(t *testing.T) {
	state := shortCLIDir(t, "ds-lacc-st-")
	home := shortCLIDir(t, "ds-lacc-hm-")
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}

	cases := []struct {
		name  string
		inTTY bool
		errTY bool
		args  []string
	}{
		{name: "piped_stdin", inTTY: false, errTY: true, args: []string{"lend", "accept"}},
		{name: "piped_stderr", inTTY: true, errTY: false, args: []string{"lend", "accept"}},
		{name: "no_input_flag", inTTY: true, errTY: true, args: []string{"--no-input", "lend", "accept"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    append([]string{"--json"}, tc.args...),
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				Streams: envelope.Streams{
					In:     strings.NewReader("device-slot://lend?v=2\n"),
					Out:    &out,
					Err:    &bytes.Buffer{},
					InTTY:  tc.inTTY,
					ErrTTY: tc.errTY,
				},
			})
			if code != 2 {
				t.Fatalf("%s exit %d, want 2: %s", tc.name, code, out.String())
			}
			if r := decodeEnv(t, out.String()); r.Error == nil || r.Error.Code != string(envelope.CodeUsageError) {
				t.Fatalf("%s error = %s, want usage_error", tc.name, out.String())
			}
		})
	}

	// Bad link error MUST NOT echo the raw link or secret seed!
	secretCanary := "SUPERSECRETSEEDCANARY999"
	var out bytes.Buffer
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}),
		Streams: envelope.Streams{
			In:  strings.NewReader("device-slot://lend?v=2&i=" + secretCanary + "\n"),
			Out: &out,
			Err: &bytes.Buffer{},
		},
	})
	if code != 2 {
		t.Fatalf("bad link exit %d, want 2: %s", code, out.String())
	}
	if strings.Contains(out.String(), secretCanary) {
		t.Fatalf("error message leaked raw invitation link/seed: %s", out.String())
	}
}

func TestLendTTYPresenterConsentMatrixAndLiveStopAndStaleGeneration(t *testing.T) {
	_, brokerURL := startFakeCLILendBroker(t)
	adbPort, _ := startFakeCLILendUpstream(t, "USB-TTY-1")
	state := shortCLIDir(t, "ds-ltty-st-")
	home := shortCLIDir(t, "ds-ltty-hm-")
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
	adbClient := failingADBClient{devices: map[string]adb.DeviceInfo{
		"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Emu"}},
		"USB-UNAUTH":    {Serial: "USB-UNAUTH", State: "unauthorized", Props: map[string]string{"model": "Pixel_Unauth"}},
		"USB-TTY-1":     {Serial: "USB-TTY-1", State: "device", Props: map[string]string{"model": "Pixel_9_Pro"}},
	}}

	// 1. Verify Enter, Escape, "y", and EOF NEVER consent (rid stays unconsumed)
	// and consent prompt renders exact spec §6 disclosure + unauthorized hint.
	t.Run("non_consent_inputs_cancel_silently_and_render_spec_text", func(t *testing.T) {
		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell getprop", lend.CallerOfferOptions{})
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 8)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		go func() { _, _ = offer.WaitForGrant(ctx, nil) }()

		for _, tc := range []struct {
			name  string
			input string
		}{
			{name: "enter_default_cancel", input: link + "\n\n"},
			{name: "escape_cancels", input: link + "\n\x1b\n"},
			{name: "short_y_does_not_grant", input: link + "\ny\n"},
			{name: "eof_without_newline", input: link + "\ngrant"},
		} {
			<-waiting
			var out, errBuf bytes.Buffer
			code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:             "device-slot",
				Args:              []string{"--json", "lend", "accept"},
				Getenv:            func(k string) string { return envMap[k] },
				Environ:           func() []string { return nil },
				Home:              home,
				Cwd:               home,
				ADB:               adbClient,
				AllowSyntheticTTY: true,
				Streams: envelope.Streams{
					In:     strings.NewReader(tc.input),
					Out:    &out,
					Err:    &errBuf,
					InTTY:  true,
					ErrTTY: true,
				},
			})
			if code != 3 {
				t.Fatalf("%s exit %d, want 3 (lease_not_approved): out=%s err=%s", tc.name, code, out.String(), errBuf.String())
			}
			if offer.IsConsumed() {
				t.Fatalf("%s consumed rid unexpectedly", tc.name)
			}
			promptText := errBuf.String()
			for _, want := range []string{
				"[UNVERIFIED REMOTE CALLER]",
				sec.CallerFingerprint(),
				"Grant full ADB debugging on Pixel_9_Pro",
				"Anyone using the caller's computer account can install, run, and read app data on this phone until",
				"Apps installed or changes made remain after the lend ends.",
				"advisory and unverified",
				"unauthorized (accept the USB debugging prompt on the phone)",
			} {
				if !strings.Contains(promptText, want) {
					t.Errorf("%s prompt missing %q:\n%s", tc.name, want, promptText)
				}
			}
			if strings.Contains(promptText, "emulator-5554") {
				t.Errorf("%s prompt leaked emulator-5554:\n%s", tc.name, promptText)
			}
		}
	})

	// 2. Full TTY "grant\n" -> lend status lists live lend -> stale-generation
	// lend stop refused with fence_mismatch while leaving live lend intact ->
	// matching lend stop revokes cleanly -> history populated -> zero sockets!
	t.Run("tty_grant_status_stale_stop_and_real_stop", func(t *testing.T) {
		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo ok", lend.CallerOfferOptions{})
		link, err := sec.DirectURL()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 4)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		callerGrant := make(chan *lend.Grant, 1)
		go func() {
			g, werr := offer.WaitForGrant(ctx, nil)
			if werr != nil {
				t.Errorf("WaitForGrant: %v", werr)
				return
			}
			callerGrant <- g
		}()
		<-waiting

		acceptDone := make(chan struct {
			code int
			out  string
		}, 1)
		go func() {
			var out, errBuf bytes.Buffer
			code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:             "device-slot",
				Args:              []string{"--json", "lend", "accept"},
				Getenv:            func(k string) string { return envMap[k] },
				Environ:           func() []string { return nil },
				Home:              home,
				Cwd:               home,
				ADB:               adbClient,
				AllowSyntheticTTY: true,
				Streams: envelope.Streams{
					In:     strings.NewReader(link + "\ngrant\n"),
					Out:    &out,
					Err:    &errBuf,
					InTTY:  true,
					ErrTTY: true,
				},
			})
			acceptDone <- struct {
				code int
				out  string
			}{code: code, out: out.String()}
		}()

		g := <-callerGrant
		dialer, err := lend.NewLendDataDialer(brokerURL, g.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{
			ExpectedHostPub:    g.HostPubKey,
			DisklessX25519Priv: sec.CallerDataPriv,
		}, tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: dialer})
		if err != nil {
			t.Fatalf("DialCallerTransport: %v", err)
		}
		revNotice := make(chan tunnel.TerminalNotice, 1)
		rs := tunnel.NewRemoteSessionWithOptions(g.Ticket, tr, tunnel.RemoteSessionOptions{
			OnOwnerRevoked: func(n tunnel.TerminalNotice) { revNotice <- n },
		})
		defer rs.Close()
		defer tr.Close()

		// Confirm real data works over the TTY-granted lend.
		st, err := rs.OpenService(ctx, "shell:echo from-tty-lend")
		if err != nil {
			t.Fatalf("OpenService: %v", err)
		}
		body, _ := io.ReadAll(st)
		_ = st.Close()
		if string(body) != "cli-upstream:echo from-tty-lend\n" {
			t.Fatalf("unexpected data body: %q", string(body))
		}

		// Verify `lend status` shows the live lend from pool lease files.
		var statusOut bytes.Buffer
		sCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "status"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &statusOut, Err: &bytes.Buffer{}},
		})
		if sCode != 0 {
			t.Fatalf("lend status exit %d: %s", sCode, statusOut.String())
		}
		var statusEnv struct {
			Data struct {
				Active []struct {
					LeaseID string `json:"lease_id"`
					Serial  string `json:"serial"`
					Fence   uint64 `json:"fence"`
					Rights  string `json:"rights"`
				} `json:"active"`
			} `json:"data"`
		}
		if err := json.Unmarshal(statusOut.Bytes(), &statusEnv); err != nil {
			t.Fatalf("unmarshal lend status: %v", err)
		}
		if len(statusEnv.Data.Active) != 1 || statusEnv.Data.Active[0].LeaseID != g.Ticket.LeaseID || statusEnv.Data.Active[0].Fence != g.Ticket.Fence {
			t.Fatalf("unexpected active lends: %+v", statusEnv.Data.Active)
		}

		// Stale-generation `lend stop` (wrong fence / wrong lease) MUST fail with
		// fence_mismatch (exit 5) and leave the live lend running!
		for _, badArgs := range [][]string{
			{"--json", "lend", "stop", "USB-TTY-1", "--fence", strconv.FormatUint(g.Ticket.Fence+9, 10)},
			{"--json", "lend", "stop", "USB-TTY-1", "--lease", "sl-stale-gen"},
		} {
			var badOut bytes.Buffer
			bCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    badArgs,
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &badOut, Err: &bytes.Buffer{}},
			})
			if bCode != 5 {
				t.Fatalf("stale lend stop %v exit %d, want 5: %s", badArgs, bCode, badOut.String())
			}
			if r := decodeEnv(t, badOut.String()); r.Error == nil || r.Error.Code != string(envelope.CodeFenceMismatch) {
				t.Fatalf("stale lend stop %v = %s, want fence_mismatch", badArgs, badOut.String())
			}
		}

		// Live lend must STILL serve data after refused stale stops!
		st2, err := rs.OpenService(ctx, "shell:echo still-alive")
		if err != nil {
			t.Fatalf("live lend broken by stale stop: %v", err)
		}
		_, _ = io.ReadAll(st2)
		_ = st2.Close()

		// `--dry-run` stop previews without stopping.
		var dryOut bytes.Buffer
		dCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "stop", "USB-TTY-1", "--dry-run"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &dryOut, Err: &bytes.Buffer{}},
		})
		if dCode != 0 || !strings.Contains(dryOut.String(), `"dry_run":true`) || !strings.Contains(dryOut.String(), `"stopped":false`) {
			t.Fatalf("lend stop --dry-run = (%d, %s)", dCode, dryOut.String())
		}

		// Matching generation `lend stop` revokes via RequestControlRevoke!
		var stopOut bytes.Buffer
		stopCode := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "stop", "USB-TTY-1", "--lease", g.Ticket.LeaseID, "--fence", strconv.FormatUint(g.Ticket.Fence, 10)},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &stopOut, Err: &bytes.Buffer{}},
		})
		if stopCode != 0 || !strings.Contains(stopOut.String(), `"stopped":true`) {
			t.Fatalf("lend stop = (%d, %s)", stopCode, stopOut.String())
		}

		// Caller receives owner_revoked notice, worker exits 0 cleanly.
		select {
		case n := <-revNotice:
			if n.Cause != lend.CauseOwnerRevoked || n.LeaseID != g.Ticket.LeaseID || n.Fence != g.Ticket.Fence {
				t.Fatalf("unexpected owner_revoked notice: %+v", n)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller did not receive owner_revoked after lend stop")
		}
		ar := <-acceptDone
		if ar.code != 0 || !strings.Contains(ar.out, `"terminal_cause":"owner_revoked"`) {
			t.Fatalf("lend accept final = (%d, %s)", ar.code, ar.out)
		}

		// `lend status` now shows 0 active and 1 recent entry.
		statusOut.Reset()
		sCode = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "status"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &statusOut, Err: &bytes.Buffer{}},
		})
		if sCode != 0 || !strings.Contains(statusOut.String(), `"active":[]`) || !strings.Contains(statusOut.String(), `"cause":"owner_revoked"`) {
			t.Fatalf("post-stop lend status = (%d, %s)", sCode, statusOut.String())
		}
		if entries, err := os.ReadDir(store.ControlSocketDir(state)); err == nil && len(entries) > 0 {
			t.Fatalf("leftover control sockets after lend stop: %v", entries)
		}
	})
}

func TestLendStatusReadOnlyAndLegacyAdbSlotExcludesLend(t *testing.T) {
	// Missing stateDir stays untouched by `lend status`.
	state := filepath.Join(shortCLIDir(t, "ds-lstat-ro-"), "never-created")
	home := shortCLIDir(t, "ds-lstat-hm-")
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
	var out bytes.Buffer
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "status"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
	})
	if code != 0 || !strings.Contains(out.String(), `"active":[]`) {
		t.Fatalf("lend status on missing stateDir = (%d, %s)", code, out.String())
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("read-only lend status created stateDir: %v", err)
	}

	// Legacy `adb-slot` MUST NOT expose `lend` group or verbs.
	legacyReg := cli.BuildFor("adb-slot")
	if legacyReg.Find("lend.accept") != nil || legacyReg.Find("lend.setup") != nil || legacyReg.Find("lend.status") != nil || legacyReg.Find("lend.stop") != nil {
		t.Fatalf("legacy adb-slot exposed lend verbs")
	}
	if _, err := legacyReg.SchemaOf("lend"); err == nil {
		t.Fatalf("legacy adb-slot exposed lend schema")
	}
}

func TestLendSameSlotExclusivityWithLocalLeaseExecAndPoolServe(t *testing.T) {
	_, brokerURL := startFakeCLILendBroker(t)
	wsBrokerURL := "ws" + strings.TrimPrefix(brokerURL, "http")
	adbPort, _ := startFakeCLILendUpstream(t, "USB-EXCL-CLI")
	state := shortCLIDir(t, "ds-lexcl-st-")
	home := shortCLIDir(t, "ds-lexcl-hm-")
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
	adbClient := failingADBClient{devices: map[string]adb.DeviceInfo{
		"USB-EXCL-CLI": {Serial: "USB-EXCL-CLI", State: "device", Props: map[string]string{"model": "Pixel_Excl"}},
	}}

	runCLI := func(presenter lend.Presenter, stdin string, args ...string) (int, string) {
		var out bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:         "device-slot",
			Args:          args,
			Getenv:        func(k string) string { return envMap[k] },
			Environ:       func() []string { return nil },
			Home:          home,
			Cwd:           home,
			ADB:           adbClient,
			LendPresenter: presenter,
			Streams:       envelope.Streams{In: strings.NewReader(stdin), Out: &out, Err: &bytes.Buffer{}},
		})
		return code, out.String()
	}

	// Start a real pool-mode provider.Daemon on the SAME stateDir + broker!
	pStore, err := provider.OpenStore(state, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pStore.EnsureHostIdentity("mac-excl-1"); err != nil {
		t.Fatal(err)
	}
	callerPub, callerPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pStore.EnrollPrincipal("ci-bot", callerPub, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := pStore.EnrollExecutor(provider.ExecutorProfile{
		Name:  "iso-ci",
		Trust: isolation.TrustIsolatedNetwork,
		Slots: []string{"USB-EXCL-CLI"},
		IsolationReport: &isolation.ProbeReport{
			Executor:                "iso-ci",
			TestedAt:                "2026-12-07T12:00:00Z",
			TestedBy:                "owner",
			InboundSocketIsolated:   true,
			InboundLoopbackIsolated: true,
			OutboundReverseIsolated: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     state,
		HostID:       "mac-excl-1",
		BrokerURL:    wsBrokerURL,
		DialUpstream: adbbridge.DefaultUpstreamDialer(adbPort),
		Slots: []provider.HostSlot{{
			Serial:   "USB-EXCL-CLI",
			Platform: "android",
			Kind:     "physical",
			Online:   true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := daemon.Start(ctx); err != nil {
		_ = daemon.Close()
		t.Fatal(err)
	}
	defer daemon.Close()
	if err := daemon.WaitBrokerConnected(ctx); err != nil {
		t.Fatal(err)
	}
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       wsBrokerURL,
		Principal:       "ci-bot",
		PrivKey:         callerPriv,
		ExpectedHostPub: daemon.HostPubKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	// 1. Hold USB-EXCL-CLI with local `device-slot lease` -> lend accept refused!
	code, out := runCLI(nil, "", "--json", "lease", "--slot", "USB-EXCL-CLI", "--owner", "local-agent", "--ttl", "2m")
	if code != 0 {
		t.Fatalf("local lease exit %d: %s", code, out)
	}
	sec1, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer1, _ := lend.NewCallerOffer(sec1, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	link1, _ := sec1.DirectURL()
	w1 := make(chan struct{}, 2)
	offer1.OnWaiting = func() {
		select {
		case w1 <- struct{}{}:
		default:
		}
	}
	offer1Ctx, offer1Cancel := context.WithCancel(ctx)
	go func() { _, _ = offer1.WaitForGrant(offer1Ctx, nil) }()
	<-w1

	code, out = runCLI(lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
		return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-EXCL-CLI", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
	}), link1+"\n", "--json", "lend", "accept")
	offer1Cancel()
	if code != 5 {
		t.Fatalf("lend accept over local lease exit %d, want 5: %s", code, out)
	}
	if r := decodeEnv(t, out); r.Error == nil || r.Error.Code != string(envelope.CodeHeldByOther) {
		t.Fatalf("lend accept over local lease = %s, want held_by_other", out)
	}

	// Release local lease -> now lend accept succeeds!
	code, out = runCLI(nil, "", "--json", "release", "USB-EXCL-CLI", "--owner", "local-agent")
	if code != 0 {
		t.Fatalf("local release exit %d: %s", code, out)
	}

	// 2. Live lend holds USB-EXCL-CLI -> local lease, local exec, AND pool serve
	// remote Acquire MUST ALL fail with held_by_other!
	sec2, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer2, _ := lend.NewCallerOffer(sec2, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{})
	link2, _ := sec2.DirectURL()
	w2 := make(chan struct{}, 2)
	offer2.OnWaiting = func() {
		select {
		case w2 <- struct{}{}:
		default:
		}
	}
	grant2Ch := make(chan *lend.Grant, 1)
	go func() {
		g, werr := offer2.WaitForGrant(ctx, nil)
		if werr != nil {
			t.Errorf("WaitForGrant 2: %v", werr)
			return
		}
		grant2Ch <- g
	}()
	<-w2

	accept2Done := make(chan int, 1)
	go func() {
		c, _ := runCLI(lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-EXCL-CLI", Rights: lend.RightsDebug, TTL: 60 * time.Second}, nil
		}), link2+"\n", "--json", "lend", "accept")
		accept2Done <- c
	}()

	g2 := <-grant2Ch
	dialer2, err := lend.NewLendDataDialer(brokerURL, g2.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr2, err := tunnel.DialCallerTransport(ctx, g2.Ticket, tunnel.CallerAuth{
		ExpectedHostPub:    g2.HostPubKey,
		DisklessX25519Priv: sec2.CallerDataPriv,
	}, tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: dialer2})
	if err != nil {
		t.Fatal(err)
	}
	rs2 := tunnel.NewRemoteSession(g2.Ticket, tr2)
	defer rs2.Close()
	defer tr2.Close()

	// Verify local lease refused (no_free_slot, exit 5).
	code, out = runCLI(nil, "", "--json", "lease", "--slot", "USB-EXCL-CLI", "--owner", "other-local", "--ttl", "1m")
	if code != 5 || decodeEnv(t, out).Error.Code != string(envelope.CodeNoFreeSlot) {
		t.Fatalf("local lease during live lend = (%d, %s), want no_free_slot", code, out)
	}
	// Verify local exec refused (no_free_slot, exit 5).
	code, out = runCLI(nil, "", "--json", "exec", "--slot", "USB-EXCL-CLI", "--owner", "other-exec", "--", "/usr/bin/true")
	if code != 5 || decodeEnv(t, out).Error.Code != string(envelope.CodeNoFreeSlot) {
		t.Fatalf("local exec during live lend = (%d, %s), want no_free_slot", code, out)
	}
	// Verify pool serve (provider.Daemon) remote Acquire refused with held_by_other!
	if _, aerr := rc.Acquire(ctx, "mac-excl-1", provider.SignedControlRequest{
		Slot:     "USB-EXCL-CLI",
		Executor: "iso-ci",
		Profile:  adbproto.ProfileFull,
		TTLSec:   60,
	}); aerr == nil || envelope.As(aerr).Code != envelope.CodeHeldByOther {
		t.Fatalf("pool serve Acquire during live lend = %v, want held_by_other", aerr)
	}

	// Stop live lend via `lend stop` -> now pool serve Acquire SUCCEEDS with higher fence!
	code, out = runCLI(nil, "", "--json", "lend", "stop", "USB-EXCL-CLI")
	if code != 0 {
		t.Fatalf("lend stop exit %d: %s", code, out)
	}
	if ac := <-accept2Done; ac != 0 {
		t.Fatalf("lend accept 2 exit %d, want 0", ac)
	}

	poolGrant, err := rc.Acquire(ctx, "mac-excl-1", provider.SignedControlRequest{
		Slot:     "USB-EXCL-CLI",
		Executor: "iso-ci",
		Profile:  adbproto.ProfileFull,
		TTLSec:   60,
	})
	if err != nil {
		t.Fatalf("pool serve Acquire after lend stop: %v", err)
	}
	if poolGrant.Ticket.Fence <= g2.Ticket.Fence {
		t.Fatalf("pool fence %d did not advance past lend fence %d", poolGrant.Ticket.Fence, g2.Ticket.Fence)
	}

	// 3. While pool serve holds USB-EXCL-CLI, lend accept Grant MUST fail with held_by_other!
	sec3, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer3, _ := lend.NewCallerOffer(sec3, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	link3, _ := sec3.DirectURL()
	w3 := make(chan struct{}, 2)
	offer3.OnWaiting = func() {
		select {
		case w3 <- struct{}{}:
		default:
		}
	}
	offer3Ctx, offer3Cancel := context.WithCancel(ctx)
	go func() { _, _ = offer3.WaitForGrant(offer3Ctx, nil) }()
	<-w3

	code, out = runCLI(lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
		return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-EXCL-CLI", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
	}), link3+"\n", "--json", "lend", "accept")
	offer3Cancel()
	if code != 5 || decodeEnv(t, out).Error.Code != string(envelope.CodeHeldByOther) {
		t.Fatalf("lend accept over pool serve lease = (%d, %s), want held_by_other", code, out)
	}

	// Release pool serve lease cleanly.
	if _, err := rc.Release(ctx, "mac-excl-1", "USB-EXCL-CLI", poolGrant.Ticket.LeaseID, poolGrant.Ticket.Fence); err != nil {
		t.Fatalf("pool release: %v", err)
	}
}

// S2-7 proof: concurrent mutating `lend setup` calls (removing a broker vs
// changing --max-ttl) MUST serialize load/merge/save so neither silently
// overwrites the other's update.
func TestLendSetupConcurrentMutationsSerialized(t *testing.T) {
	for iter := 0; iter < 10; iter++ {
		state := shortCLIDir(t, "ds-lset-conc-")
		home := shortCLIDir(t, "ds-lset-chm-")
		brokerA := "https://broker-a.example.com/slot"
		brokerB := "https://broker-b.example.com/slot"
		if _, err := lend.SaveConfig(state, lend.Config{
			Version:   lend.ConfigVersion,
			Brokers:   []string{brokerA, brokerB},
			MaxTTLSec: 1800,
		}); err != nil {
			t.Fatal(err)
		}
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		adbClient := failingADBClient{devices: map[string]adb.DeviceInfo{}}

		run := func(args ...string) int {
			var out bytes.Buffer
			return cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    args,
				Getenv:  func(k string) string { return envMap[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				ADB:     adbClient,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
			})
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var c1, c2 int
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			c1 = run("--json", "lend", "setup", "--remove-broker", brokerA)
		}()
		go func() {
			defer wg.Done()
			<-start
			c2 = run("--json", "lend", "setup", "--max-ttl", "20m")
		}()
		close(start)
		wg.Wait()

		if c1 != 0 || c2 != 0 {
			t.Fatalf("iter %d: concurrent lend setup codes = (%d, %d)", iter, c1, c2)
		}
		cfg, ok, err := lend.LoadConfig(state)
		if err != nil || !ok {
			t.Fatalf("iter %d: LoadConfig = (%+v, %v, %v)", iter, cfg, ok, err)
		}
		if len(cfg.Brokers) != 1 || cfg.Brokers[0] != brokerB {
			t.Fatalf("iter %d: removed broker A was resurrected! brokers=%v", iter, cfg.Brokers)
		}
		if cfg.MaxTTLSec != 1200 {
			t.Fatalf("iter %d: max_ttl_sec = %d, want 1200", iter, cfg.MaxTTLSec)
		}
	}
}

// S2-2 remaining proof: if echo suppression cannot be established on stdin
// (e.g. non-TTY/synthetic stream without the explicit Go-only test seam, or
// termios ioctl failure), shipped `lend accept` MUST fail closed BEFORE
// printing "input hidden" or reading any bytes from stdin.
func TestLendAcceptRefusesWhenEchoSuppressionUnavailable(t *testing.T) {
	state := shortCLIDir(t, "ds-lecho-st-")
	home := shortCLIDir(t, "ds-lecho-hm-")
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}

	// Case 1: Reader with synthetic InTTY/ErrTTY=true but NO real TTY fd and
	// without AllowSyntheticTTY -> MUST refuse before prompting!
	var out, errBuf bytes.Buffer
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Streams: envelope.Streams{
			In:     strings.NewReader("device-slot://lend?v=2&i=SHOULDNOTREAD\n"),
			Out:    &out,
			Err:    &errBuf,
			InTTY:  true,
			ErrTTY: true,
		},
	})
	if code == 0 {
		t.Fatalf("lend accept unexpectedly succeeded without echo suppression: %s", out.String())
	}
	if strings.Contains(errBuf.String(), "input hidden") {
		t.Fatalf("lend accept printed 'input hidden' prompt despite unavailable echo suppression: %q", errBuf.String())
	}
	if r := decodeEnv(t, out.String()); r.Error == nil || r.Error.Code != string(envelope.CodeCapabilityUnsupported) {
		t.Fatalf("err = %s, want capability_unsupported", out.String())
	}

	// Case 2: Real *os.File pipe with synthetic InTTY=true -> ioctl fails -> MUST refuse!
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	out.Reset()
	errBuf.Reset()
	code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept"},
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Streams: envelope.Streams{
			In:     pr,
			Out:    &out,
			Err:    &errBuf,
			InTTY:  true,
			ErrTTY: true,
		},
	})
	if code != 5 || decodeEnv(t, out.String()).Error.Code != string(envelope.CodeCapabilityUnsupported) {
		t.Fatalf("pipe fd ioctl failure = (%d, %s), want 5 capability_unsupported", code, out.String())
	}
	if strings.Contains(errBuf.String(), "input hidden") {
		t.Fatalf("prompt printed despite termios ioctl failure: %q", errBuf.String())
	}
}

type fakeLendMacTools struct {
	*fakeToolchain
	mu          sync.Mutex
	openedURLs  []string
	openArgvs   [][]string
	infoDialogs []string
	openFail    bool
	dialogFail  bool
}

func (f *fakeLendMacTools) Run(ctx context.Context, tool string, args ...string) (cli.MacToolResult, error) {
	if tool == "osascript" && len(args) >= 5 && args[0] == "-e" && args[2] == "device-slot-info-v1" {
		if f.dialogFail {
			return cli.MacToolResult{Exit: 1, Stderr: "no desktop session"}, nil
		}
		f.mu.Lock()
		f.infoDialogs = append(f.infoDialogs, args[3]+"\n"+args[4])
		f.mu.Unlock()
		return cli.MacToolResult{Stdout: "ok\n"}, nil
	}
	return f.fakeToolchain.Run(ctx, tool, args...)
}

func (f *fakeLendMacTools) RunWithInput(ctx context.Context, stdin io.Reader, tool string, args ...string) (cli.MacToolResult, error) {
	if tool == "osascript" && len(args) >= 4 && args[0] == "-l" && args[1] == "JavaScript" && strings.Contains(args[3], "openURL") {
		raw, _ := io.ReadAll(stdin)
		f.mu.Lock()
		f.openedURLs = append(f.openedURLs, strings.TrimSpace(string(raw)))
		f.openArgvs = append(f.openArgvs, append([]string{tool}, args...))
		f.mu.Unlock()
		if f.openFail {
			return cli.MacToolResult{Stdout: "failed\n"}, nil
		}
		return cli.MacToolResult{Stdout: "opened\n"}, nil
	}
	return f.Run(ctx, tool, args...)
}

// envAwareFakeADB simulates stripped-PATH GUI lookup vs shell lookup without
// relying on the host's /opt/homebrew/bin/adb.
type envAwareFakeADB struct {
	shellPath   string
	guiPath     string
	devicesErr  error
	onlyPort    string // if non-empty, Devices succeeds only for this port
	devices     map[string]adb.DeviceInfo
	deviceCalls *int
}

func (e envAwareFakeADB) FindBinary(getenv func(string) string, _ string) (string, error) {
	if getenv != nil && getenv("PATH") == "/usr/bin:/bin:/usr/sbin:/sbin" && getenv("ADB_PATH") == "" {
		if e.guiPath != "" {
			return e.guiPath, nil
		}
		return "", envelope.New(envelope.CodeAdbUnavailable, "adb not on GUI PATH")
	}
	if getenv != nil && getenv("ADB_PATH") != "" {
		return getenv("ADB_PATH"), nil
	}
	if e.shellPath != "" {
		return e.shellPath, nil
	}
	return "", envelope.New(envelope.CodeAdbUnavailable, "adb not found")
}

func (e envAwareFakeADB) Devices(_ context.Context, adbPath, port string) (map[string]adb.DeviceInfo, error) {
	if e.deviceCalls != nil {
		*e.deviceCalls++
	}
	if e.onlyPort != "" && port != e.onlyPort {
		return nil, envelope.New(envelope.CodeAdbUnavailable, "adb daemon not listening on port %s", port)
	}
	if adbPath == "/usr/bin/false" || e.devicesErr != nil {
		if e.devicesErr != nil {
			return nil, e.devicesErr
		}
		return nil, envelope.New(envelope.CodeAdbUnavailable, "adb devices failed: exit status 1")
	}
	return e.devices, nil
}

func (e envAwareFakeADB) QueryEmulatorAVD(context.Context, string, string, string) string { return "" }

func TestLendSetupMacOSAppletKeepAwakeAndGUIADB(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	keg, opt := homebrewLayout(t, filepath.Join(root, "brew"))
	customADB := filepath.Join(root, "custom-sdk", "adb")
	if err := os.MkdirAll(filepath.Dir(customADB), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customADB, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tc := &fakeToolchain{t: t}
	mac := &fakeLendMacTools{fakeToolchain: tc}

	runSetup := func(macTools cli.MacTools, adbClient adb.Client, extraEnv map[string]string, args ...string) (int, string) {
		t.Helper()
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home, "PATH": filepath.Dir(customADB) + ":/usr/bin:/bin"}
		for k, v := range extraEnv {
			envMap[k] = v
		}
		var out bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:      "device-slot",
			Args:       append([]string{"--json", "lend", "setup"}, args...),
			Getenv:     func(k string) string { return envMap[k] },
			Environ:    func() []string { return nil },
			Home:       home,
			Cwd:        home,
			ADB:        adbClient,
			Mac:        macTools,
			Executable: func() (string, error) { return keg, nil },
			Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		})
		return code, out.String()
	}

	// 1. Off darwin (mac == nil): cross-platform config works, applet reports capability_unsupported + next_action.
	code, out := runSetup(nil, envAwareFakeADB{shellPath: customADB}, nil, "--broker", "https://relay.example.com/slot", "--keep-awake", "off", "--dry-run")
	if code != 0 {
		t.Fatalf("off-darwin lend setup exit %d: %s", code, out)
	}
	var offDoc struct {
		OK   bool `json:"ok"`
		Data struct {
			KeepAwake bool `json:"keep_awake"`
			Applet    struct {
				Supported  bool   `json:"supported"`
				ErrorCode  string `json:"error_code"`
				NextAction string `json:"next_action"`
			} `json:"applet"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &offDoc); err != nil || !offDoc.OK {
		t.Fatalf("parse off-darwin output: %v (%s)", err, out)
	}
	if offDoc.Data.KeepAwake || offDoc.Data.Applet.Supported || offDoc.Data.Applet.ErrorCode != string(envelope.CodeCapabilityUnsupported) || offDoc.Data.Applet.NextAction == "" {
		t.Fatalf("unexpected off-darwin setup data: %+v", offDoc.Data)
	}

	// 2. macOS --dry-run with broken ADB (/usr/bin/false): exits 0, plans applet, writes NOTHING, does NOT auto-record broken adb.
	code, out = runSetup(mac, envAwareFakeADB{devicesErr: envelope.New(envelope.CodeAdbUnavailable, "adb broken")}, map[string]string{"ADB_PATH": "/usr/bin/false"}, "--broker", "https://broker.example.test", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run broken adb exit %d: %s", code, out)
	}
	if !strings.Contains(out, `"applet"`) || strings.Contains(out, `"/usr/bin/false","brokers"`) {
		t.Fatalf("unexpected broken adb dry-run output: %s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "Applications")); !os.IsNotExist(err) {
		t.Fatalf("--dry-run created ~/Applications")
	}
	if _, err := os.Stat(lend.ConfigPath(state)); !os.IsNotExist(err) {
		t.Fatalf("--dry-run created lend/config.json")
	}

	// 3. macOS --dry-run with working non-standard adb (invisible to GUI PATH): plans auto-recording adb_path + applet, writes nothing.
	adbNonStd := envAwareFakeADB{
		shellPath: customADB,
		guiPath:   "",
		devices:   map[string]adb.DeviceInfo{"USB-1": {Serial: "USB-1", State: "device", Props: map[string]string{"model": "Pixel_9"}}},
	}
	code, out = runSetup(mac, adbNonStd, nil, "--broker", "https://broker.example.test", "--keep-awake", "off", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run non-standard adb exit %d: %s", code, out)
	}
	if !strings.Contains(out, customADB) || !strings.Contains(out, `"changed":true`) || !strings.Contains(out, opt) {
		t.Fatalf("dry-run missing planned non-standard adb or opt CLI: %s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "Applications")); !os.IsNotExist(err) {
		t.Fatalf("--dry-run created ~/Applications")
	}

	// 4. Real macOS lend setup: writes config (keep_awake=false, auto-recorded adb_path), installs applet bound to opt link.
	code, out = runSetup(mac, adbNonStd, nil, "--broker", "https://broker.example.test", "--keep-awake", "off")
	if code != 0 {
		t.Fatalf("real lend setup exit %d: %s", code, out)
	}
	cfg, existed, err := lend.LoadConfig(state)
	if err != nil || !existed || cfg.ADBPath != customADB || cfg.EffectiveKeepAwake() {
		t.Fatalf("saved lend config = (%+v, %v, %v)", cfg, existed, err)
	}
	if _, err := os.Stat(filepath.Join(home, "Applications", "device-slot Approver.app")); err != nil {
		t.Fatalf("applet not installed: %v", err)
	}
	tc.take()

	// 5. Repeat identical lend setup is idempotent (changed: false, no osacompile/lsregister).
	code, out = runSetup(mac, adbNonStd, nil, "--broker", "https://broker.example.test", "--keep-awake", "off")
	if code != 0 || !strings.Contains(out, `"changed":false`) {
		t.Fatalf("repeat lend setup = (%d, %s), want changed:false", code, out)
	}
	for _, r := range tc.take() {
		if r[0] == "osacompile" || r[0] == "lsregister" {
			t.Fatalf("idempotent repeat lend setup ran %v", r)
		}
	}

	// 6. Invalid --keep-awake fails with exit 2 usage_error.
	code, out = runSetup(mac, adbNonStd, nil, "--keep-awake", "maybe")
	if code != 2 || decodeEnv(t, out).Error.Code != string(envelope.CodeUsageError) {
		t.Fatalf("bad keep-awake = (%d, %s), want 2 usage_error", code, out)
	}

	// 7. --clear-adb-path clears adb_path without re-auto-recording it.
	code, out = runSetup(mac, adbNonStd, nil, "--clear-adb-path")
	if code != 0 {
		t.Fatalf("clear-adb-path exit %d: %s", code, out)
	}
	cfg, _, err = lend.LoadConfig(state)
	if err != nil || cfg.ADBPath != "" {
		t.Fatalf("expected cleared adb_path, got %+v (%v)", cfg, err)
	}
}

func TestLendStatusOpenReopenAndNothingLentDialog(t *testing.T) {
	state := shortCLIDir(t, "ds-lsto-st-")
	home := shortCLIDir(t, "ds-lsto-hm-")
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}

	runStatus := func(macTools cli.MacTools, args ...string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    append([]string{"--json", "lend", "status"}, args...),
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			Mac:     macTools,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		})
		return code, out.String()
	}

	// --gui without --open -> exit 2 usage_error.
	if code, out := runStatus(&fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}}, "--gui"); code != 2 || decodeEnv(t, out).Error.Code != string(envelope.CodeUsageError) {
		t.Fatalf("--gui alone = (%d, %s), want 2 usage_error", code, out)
	}

	// --open off darwin -> exit 5 capability_unsupported.
	if code, out := runStatus(nil, "--open"); code != 5 || decodeEnv(t, out).Error.Code != string(envelope.CodeCapabilityUnsupported) {
		t.Fatalf("--open off darwin = (%d, %s), want 5 capability_unsupported", code, out)
	}

	// Nothing lent + --open --gui -> shows native dialog saying nothing is lent (including recent history if present).
	if err := lend.AppendHistory(state, lend.HistoryEntry{
		LeaseID:   "sl-prev-1",
		Serial:    "USB-PREV",
		Model:     "Pixel_9",
		Fence:     1,
		Rights:    lend.RightsDebug,
		CallerFP:  "abcdef0123456789",
		Broker:    "https://broker.example.test",
		Cause:     lend.CauseCallerReleased,
		StartedAt: time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		EndedAt:   time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339),
		ExpiresAt: time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	mac := &fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}}
	if code, out := runStatus(mac, "--open", "--gui"); code != 0 {
		t.Fatalf("--open --gui nothing lent exit %d: %s", code, out)
	}
	if len(mac.infoDialogs) != 1 || !strings.Contains(mac.infoDialogs[0], "Nothing is currently being lent") || !strings.Contains(mac.infoDialogs[0], "caller_released") {
		t.Fatalf("expected nothing-lent dialog with last history, got %q", mac.infoDialogs)
	}

	// Active lend with ControlServer reopen handler: mints fresh #boot= URL and opens via stdin (never argv or stdout).
	pid := os.Getpid()
	now := time.Now().UTC()
	const bootToken = "FRESHBOOTTOKEN0123456789abcdef0123456789abc"
	wantURL := "http://127.0.0.1:45678/#boot=" + bootToken
	ctl, err := adbadapter.StartControlServerWithOptions(state, "sl-live-1", 3, adbadapter.ControlOptions{
		OnRevoke: func(envelope.Code) error { return nil },
		OnReopen: func() (string, error) { return wantURL, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	if err := store.WriteLeaseAtomic(state, "USB-LIVE", store.LeaseRecord{
		LeaseID:      "sl-live-1",
		Serial:       "USB-LIVE",
		Slot:         "USB-LIVE",
		Platform:     "android",
		Kind:         "physical",
		Owner:        "lend:fp",
		Principal:    tunnel.UnverifiedRemoteCallerLabel,
		PID:          &pid,
		Fence:        3,
		Transport:    "lend",
		Profile:      "full",
		Scoped:       true,
		Lend:         &store.LendLeaseMeta{Rights: "debug", CallerFP: "fp", Broker: "https://broker.example.test", Model: "Pixel_9"},
		CreatedAt:    now.Format(time.RFC3339),
		TTLSec:       600,
		ExpiresEpoch: now.Add(10 * time.Minute).Unix(),
		ExpiresAt:    now.Add(10 * time.Minute).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	mac2 := &fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}}
	code, out := runStatus(mac2, "--open", "--gui")
	if code != 0 {
		t.Fatalf("--open active lend exit %d: %s", code, out)
	}
	if len(mac2.infoDialogs) != 0 {
		t.Fatalf("unexpected info dialog when active lend opened: %v", mac2.infoDialogs)
	}
	if len(mac2.openedURLs) != 1 || mac2.openedURLs[0] != wantURL {
		t.Fatalf("opened URLs = %q, want [%q]", mac2.openedURLs, wantURL)
	}
	for _, argv := range mac2.openArgvs {
		if strings.Contains(strings.Join(argv, " "), bootToken) {
			t.Fatalf("#boot token leaked into argv: %v", argv)
		}
	}
	if strings.Contains(out, bootToken) {
		t.Fatalf("#boot token leaked into stdout JSON: %s", out)
	}

	// Regression S2a: browser open failure exits non-zero and shows reopen-failure dialog (never claims terminal-only).
	macFailOpen := &fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}, openFail: true}
	code, out = runStatus(macFailOpen, "--open", "--gui")
	if code == 0 {
		t.Fatalf("browser open failure exited 0: %s", out)
	}
	if len(macFailOpen.infoDialogs) != 1 || !strings.Contains(macFailOpen.infoDialogs[0], "Could not reopen") || strings.Contains(macFailOpen.infoDialogs[0], "terminal lend") {
		t.Fatalf("browser open failure dialog = %q, want reopen failure", macFailOpen.infoDialogs)
	}

	// Regression S2b: unreachable live lease socket exits non-zero (resource_locked) and shows reopen-failure dialog.
	_ = ctl.Close()
	macUnreach := &fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}}
	code, out = runStatus(macUnreach, "--open", "--gui")
	if code != 5 || decodeEnv(t, out).Error.Code != string(envelope.CodeResourceLocked) {
		t.Fatalf("unreachable socket = (%d, %s), want 5 resource_locked", code, out)
	}
	if len(macUnreach.infoDialogs) != 1 || !strings.Contains(macUnreach.infoDialogs[0], "Could not reopen") || strings.Contains(macUnreach.infoDialogs[0], "terminal lend") {
		t.Fatalf("unreachable socket dialog = %q, want reopen failure", macUnreach.infoDialogs)
	}

	// Regression S2c: genuine headless lend (OnReopen == nil -> capability_unsupported) shows terminal-only dialog and exits 0.
	headlessCtl, err := adbadapter.StartControlServer(state, "sl-live-1", 3, func(envelope.Code) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer headlessCtl.Close()
	macHeadless := &fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}}
	code, out = runStatus(macHeadless, "--open", "--gui")
	if code != 0 {
		t.Fatalf("headless --open --gui exit %d: %s", code, out)
	}
	if len(macHeadless.infoDialogs) != 1 || !strings.Contains(macHeadless.infoDialogs[0], "terminal lend") {
		t.Fatalf("headless dialog = %q, want terminal lend message", macHeadless.infoDialogs)
	}

	// Regression S2d: fallback dialog failure surfaces error instead of exiting 0.
	macDialogErr := &fakeLendMacTools{fakeToolchain: &fakeToolchain{t: t}, dialogFail: true}
	code, out = runStatus(macDialogErr, "--open", "--gui")
	if code == 0 {
		t.Fatalf("fallback dialog failure exited 0: %s", out)
	}
}

// TestLendSetupGUIEnvPortIsolationAndInvalidInputNoADB covers review findings
// S1 and S3:
//  1. GUI ADB health evaluates under the applet's stripped env + port 5037
//     independently from shell DEVICE_SLOT_ADB_PORT, and does not auto-record
//     an adb that only works on a shell-only port.
//  2. Invalid CLI input (e.g. insecure remote http broker) fails BEFORE
//     running any adb probe.
func TestLendSetupGUIEnvPortIsolationAndInvalidInputNoADB(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	keg, _ := homebrewLayout(t, filepath.Join(root, "brew"))

	// Real executable script that succeeds ONLY when invoked with -P 45671 AND
	// SHELL_ONLY_FLAG=1, failing under the applet's stripped env (-P 5037).
	portOnlyADB := filepath.Join(root, "port-only-adb")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-P\" ] && [ \"$2\" = \"45671\" ] && [ \"$SHELL_ONLY_FLAG\" = \"1\" ]; then\n" +
		"  printf 'List of devices attached\\nUSB-PORT\\tdevice model:Pixel_9\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo 'adb server unreachable on default port' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(portOnlyADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	tc := &fakeToolchain{t: t}
	mac := &fakeLendMacTools{fakeToolchain: tc}
	envMap := map[string]string{
		"DEVICE_SLOT_STATE_DIR": state,
		"HOME":                  home,
		"ADB_PATH":              portOnlyADB,
		"DEVICE_SLOT_ADB_PORT":  "45671",
		"SHELL_ONLY_FLAG":       "1",
		"PATH":                  "/usr/bin:/bin",
	}
	// Case 1 (hermetic): shell adb works only on port 45671 (not applet default
	// 5037) -> probeNonStandardLendADB MUST NOT auto-record it, and gui_available
	// MUST be false while shell available is true.
	var out bytes.Buffer
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:      "device-slot",
		Args:       []string{"--json", "lend", "setup", "--dry-run", "--broker", "https://broker.example.test"},
		Getenv:     func(k string) string { return envMap[k] },
		Environ:    func() []string { return []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SHELL_ONLY_FLAG=1"} },
		Home:       home,
		Cwd:        home,
		Mac:        mac,
		ADB:        envAwareFakeADB{shellPath: portOnlyADB, onlyPort: "45671", devices: map[string]adb.DeviceInfo{"USB-PORT": {Serial: "USB-PORT", State: "device"}}},
		Executable: func() (string, error) { return keg, nil },
		Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
	})
	if code != 0 {
		t.Fatalf("lend setup exit %d: %s", code, out.String())
	}
	var doc struct {
		OK   bool `json:"ok"`
		Data struct {
			Config struct {
				ADBPath string `json:"adb_path"`
			} `json:"config"`
			ADB struct {
				Available    bool   `json:"available"`
				GUIAvailable *bool  `json:"gui_available"`
				GUIError     string `json:"gui_error"`
			} `json:"adb"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || !doc.OK {
		t.Fatalf("decode output: %v (%s)", err, out.String())
	}
	if !doc.Data.ADB.Available {
		t.Fatalf("expected shell adb.available=true: %s", out.String())
	}
	if doc.Data.ADB.GUIAvailable == nil || *doc.Data.ADB.GUIAvailable {
		t.Fatalf("expected adb.gui_available=false under stripped applet env/port 5037: %s", out.String())
	}
	if doc.Data.Config.ADBPath != "" {
		t.Fatalf("must not auto-record shell-only adb_path %q that fails under applet env", doc.Data.Config.ADBPath)
	}

	// Case 2 (real adb.Runner with explicit --adb-path pointing at portOnlyADB,
	// never touching real adb or port 5037): proves production guiADBClientFor
	// strips SHELL_ONLY_FLAG and uses default port 5037 instead of copying
	// shell health from port 45671.
	out.Reset()
	code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:      "device-slot",
		Args:       []string{"--json", "lend", "setup", "--dry-run", "--adb-path", portOnlyADB},
		Getenv:     func(k string) string { return envMap[k] },
		Environ:    func() []string { return []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SHELL_ONLY_FLAG=1"} },
		Home:       home,
		Cwd:        home,
		Mac:        mac,
		Executable: func() (string, error) { return keg, nil },
		Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
	})
	if code != 0 {
		t.Fatalf("explicit --adb-path setup exit %d: %s", code, out.String())
	}
	doc = struct {
		OK   bool `json:"ok"`
		Data struct {
			Config struct {
				ADBPath string `json:"adb_path"`
			} `json:"config"`
			ADB struct {
				Available    bool   `json:"available"`
				GUIAvailable *bool  `json:"gui_available"`
				GUIError     string `json:"gui_error"`
			} `json:"adb"`
		} `json:"data"`
	}{}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || !doc.OK {
		t.Fatalf("decode explicit output: %v (%s)", err, out.String())
	}
	if !doc.Data.ADB.Available || doc.Data.ADB.GUIAvailable == nil || *doc.Data.ADB.GUIAvailable || doc.Data.ADB.GUIError == "" {
		t.Fatalf("explicit --adb-path must report gui_available=false when applet env fails: %s", out.String())
	}

	// Regression S3: invalid broker URL must fail BEFORE any adb probe executes.
	var adbCalls int
	out.Reset()
	code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:      "device-slot",
		Args:       []string{"--json", "lend", "setup", "--dry-run", "--broker", "http://broker.example.test"},
		Getenv:     func(k string) string { return envMap[k] },
		Environ:    func() []string { return nil },
		Home:       home,
		Cwd:        home,
		Mac:        mac,
		ADB:        envAwareFakeADB{shellPath: portOnlyADB, deviceCalls: &adbCalls},
		Executable: func() (string, error) { return keg, nil },
		Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
	})
	if code != 2 || decodeEnv(t, out.String()).Error.Code != string(envelope.CodeInvalidInput) {
		t.Fatalf("invalid broker = (%d, %s), want 2 invalid_input", code, out.String())
	}
	if adbCalls != 0 {
		t.Fatalf("invalid broker invoked adb %d time(s), want 0", adbCalls)
	}
}
