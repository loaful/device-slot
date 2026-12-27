package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

type borrowTestADBClient struct {
	devices map[string]adb.DeviceInfo
}

func (b borrowTestADBClient) FindBinary(func(string) string, string) (string, error) {
	return "/fake/adb", nil
}

func (b borrowTestADBClient) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	return b.devices, nil
}

func (b borrowTestADBClient) QueryEmulatorAVD(context.Context, string, string, string) string {
	return ""
}

func startBorrowE2EBroker(t *testing.T) (*broker.Server, string) {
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

func startBorrowE2EUpstreamADB(t *testing.T, serial, otherSerial string, props map[string]string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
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
						case "host:version":
							_ = adbproto.WriteOKAYData(nc, adbproto.ProtocolVersion)
							return
						case "host:devices":
							_ = adbproto.WriteOKAYData(nc, fmt.Sprintf("%s\tdevice\n%s\tdevice\n", serial, otherSerial))
							return
						case "host-serial:" + serial + ":get-state":
							_ = adbproto.WriteOKAYData(nc, "device")
							return
						case "host-serial:" + serial + ":features":
							_ = adbproto.WriteOKAYData(nc, "cmd")
							return
						case "host:tport:serial:" + serial:
							_ = adbproto.WriteOKAYTransport(nc, 17)
							selected = serial
							continue
						default:
							_ = adbproto.WriteFAIL(nc, "unexpected host req: "+req)
							return
						}
					}
					if key, ok := strings.CutPrefix(req, "shell:getprop "); ok {
						_ = adbproto.WriteOKAY(nc)
						if v, exists := props[key]; exists {
							_, _ = nc.Write([]byte(v + "\n"))
						}
						return
					}
					if cmd, ok := strings.CutPrefix(req, "shell:"); ok {
						_ = adbproto.WriteOKAY(nc)
						if arg, ok := strings.CutPrefix(strings.TrimSpace(cmd), "echo "); ok {
							_, _ = nc.Write([]byte(strings.Trim(arg, "'\"") + "\n"))
							return
						}
						_, _ = nc.Write([]byte("ran:" + cmd + "\n"))
						return
					}
					_ = adbproto.WriteFAIL(nc, "unsupported service: "+req)
					return
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return port
}

func runStockADBCmd(t *testing.T, adbBin, sockEnv, serial string, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbBin, args...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"ADB_SERVER_SOCKET=" + sockEnv,
		"ANDROID_SERIAL=" + serial,
	}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	if err == nil {
		return 0, out.String(), errOut.String()
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), out.String(), errOut.String()
	}
	t.Fatalf("exec adb %v: %v", args, err)
	return -1, "", ""
}

func assertNoSecretsUnderDir(t *testing.T, dir string, forbidden ...string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSocket != 0 || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		s := string(raw)
		for _, tok := range forbidden {
			if tok != "" && strings.Contains(s, tok) {
				t.Errorf("secret/link token leaked on disk in %s", path)
			}
		}
		return nil
	})
}

func TestBorrowCommandModeRealADBAndExitPropagationAndZeroSecrets(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-E2E-CMD", "OTHER-PHONE", map[string]string{
		"ro.product.model": "Pixel_9_Pro",
	})

	provState := shortCLIStateDir(t, "ds-e2e-pst-")
	provHome := shortCLIStateDir(t, "ds-e2e-phm-")
	callState := shortCLIStateDir(t, "ds-e2e-cst-")
	callHome := shortCLIStateDir(t, "ds-e2e-chm-")

	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}

	// Build a child script that verifies ADB_SERVER_SOCKET, runs real stock adb
	// commands, verifies OTHER-PHONE is hidden, and exits with custom status 7.
	childScript := filepath.Join(callHome, "run-child.sh")
	scriptBody := fmt.Sprintf(`#!/bin/sh
set -e
test -n "$ADB_SERVER_SOCKET"
test "$ANDROID_SERIAL" = "USB-E2E-CMD"
test -n "$DEVICE_SLOT_LEASE"
"%s" devices
"%s" shell echo hello-command-mode
exit 7
`, adbBin, adbBin)
	if err := os.WriteFile(childScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	// Pipe stderr of borrow so we read the exact JSON lend_link event live!
	errR, errW := io.Pipe()
	var callOut bytes.Buffer
	callEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": callState,
		"HOME":                  callHome,
		"PATH":                  os.Getenv("PATH"),
	}
	borrowDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		code := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"borrow", "--broker", brokerURL, "--open-origin", "https://open.example.com", "--ttl", "2m", "--", childScript},
			Getenv:  func(k string) string { return callEnv[k] },
			Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callHome} },
			Home:    callHome,
			Cwd:     callHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &callOut, Err: errW},
		})
		borrowDone <- code
	}()

	// Read the single JSON lend_link event from borrow's stderr.
	linkLine, err := bufio.NewReader(errR).ReadString('\n')
	if err != nil {
		t.Fatalf("read lend_link event: %v", err)
	}
	// Drain any remaining stderr concurrently so errW never blocks.
	var extraErr bytes.Buffer
	errDrainDone := make(chan struct{})
	go func() {
		defer close(errDrainDone)
		_, _ = io.Copy(&extraErr, errR)
	}()

	if strings.Contains(linkLine, `\u0026`) {
		t.Fatalf("lend_link event escaped '&' as \\u0026: %s", linkLine)
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
		t.Fatalf("parse lend_link event %q: %v", linkLine, err)
	}
	if linkEv.Event != "lend_link" ||
		!strings.HasPrefix(linkEv.WebURL, "https://open.example.com/open#v=2&") ||
		!strings.HasPrefix(linkEv.DirectURL, "device-slot://lend?v=2&") ||
		linkEv.CallerFingerprint == "" {
		t.Fatalf("unexpected lend_link event: %+v", linkEv)
	}

	// Provider runs `lend accept` with the emitted web URL!
	provEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": provState,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  provHome,
	}
	provADB := borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		"USB-E2E-CMD": {Serial: "USB-E2E-CMD", State: "device", Props: map[string]string{"model": "Pixel_9_Pro", "transport_id": "17"}},
	}}
	var provOut bytes.Buffer
	provCode := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept"},
		Getenv:  func(k string) string { return provEnv[k] },
		Environ: func() []string { return nil },
		Home:    provHome,
		Cwd:     provHome,
		ADB:     provADB,
		LendPresenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
			if p.CallerFingerprint != linkEv.CallerFingerprint {
				t.Errorf("provider saw fingerprint %q, caller emitted %q", p.CallerFingerprint, linkEv.CallerFingerprint)
			}
			return lend.ConsentSelection{
				Action: lend.ActionGrant,
				Serial: "USB-E2E-CMD",
				Rights: lend.RightsDebug,
				TTL:    90 * time.Second,
			}, nil
		}),
		Streams: envelope.Streams{In: strings.NewReader(linkEv.WebURL + "\n"), Out: &provOut, Err: &bytes.Buffer{}},
	})
	borrowCode := <-borrowDone
	<-errDrainDone

	if borrowCode != 7 {
		t.Fatalf("borrow child exit = %d, want 7\nout=%s\nerr=%s", borrowCode, callOut.String(), extraErr.String())
	}
	if !strings.Contains(callOut.String(), "USB-E2E-CMD\tdevice") ||
		strings.Contains(callOut.String(), "OTHER-PHONE") ||
		!strings.Contains(callOut.String(), "hello-command-mode") {
		t.Fatalf("unexpected child stdout:\n%s", callOut.String())
	}
	if provCode != 0 || !strings.Contains(provOut.String(), `"terminal_cause":"caller_released"`) {
		t.Fatalf("provider lend accept = (%d, %s)", provCode, provOut.String())
	}

	// Zero leftover sockets/leases on Provider and zero files on Caller state root!
	if entries, err := os.ReadDir(store.ControlSocketDir(provState)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover provider ctl sockets: %v", entries)
	}
	if entries, err := os.ReadDir(store.LeasesDir(provState)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover provider leases: %v", entries)
	}
	if _, err := os.Stat(borrowControlDir(callState)); !os.IsNotExist(err) {
		t.Fatalf("command mode created caller bctl dir")
	}
	assertNoSecretsUnderDir(t, provState, linkEv.DirectURL, linkEv.WebURL)
	assertNoSecretsUnderDir(t, callState, linkEv.DirectURL, linkEv.WebURL)
}

func TestBorrowTaskModeHoldSeparateInvocationsAndReleaseAndOwnerStop(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-E2E-HOLD", "OTHER-PHONE", map[string]string{
		"ro.product.model": "Pixel_9",
	})

	provState := shortCLIStateDir(t, "ds-hold-pst-")
	provHome := shortCLIStateDir(t, "ds-hold-phm-")
	callState := shortCLIStateDir(t, "ds-hold-cst-")
	callHome := shortCLIStateDir(t, "ds-hold-chm-")

	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}
	provEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": provState,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  provHome,
	}
	callEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": callState,
		"HOME":                  callHome,
	}
	provADB := borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		"USB-E2E-HOLD": {Serial: "USB-E2E-HOLD", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "17"}},
	}}

	// Subtest 1: `borrow --hold` -> multiple separate stock adb invocations ->
	// forward/reverse refused -> `borrow release` without --lease refused ->
	// `borrow release --lease <id>` releases cleanly!
	t.Run("separate_invocations_and_explicit_borrow_release", func(t *testing.T) {
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()

		borrowDone := make(chan int, 1)
		go func() {
			defer outW.Close()
			defer errW.Close()
			code := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "borrow", "--broker", brokerURL, "--ttl", "2m", "--hold"},
				Getenv:  func(k string) string { return callEnv[k] },
				Environ: func() []string { return nil },
				Home:    callHome,
				Cwd:     callHome,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW},
			})
			borrowDone <- code
		}()

		errBr := bufio.NewReader(errR)
		linkLine, err := errBr.ReadString('\n')
		if err != nil {
			t.Fatalf("read lend_link: %v", err)
		}
		var linkEv lendLinkEvent
		if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
			t.Fatalf("parse lend_link: %v", err)
		}

		// Drain remaining stderr lines (borrow_ended).
		var stderrRest bytes.Buffer
		stderrDone := make(chan struct{})
		go func() {
			defer close(stderrDone)
			_, _ = io.Copy(&stderrRest, errBr)
		}()

		// Provider accepts in background.
		provDone := make(chan struct {
			code int
			out  string
		}, 1)
		go func() {
			var pOut bytes.Buffer
			c := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept"},
				Getenv:  func(k string) string { return provEnv[k] },
				Environ: func() []string { return nil },
				Home:    provHome,
				Cwd:     provHome,
				ADB:     provADB,
				LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-E2E-HOLD", Rights: lend.RightsDebug, TTL: 90 * time.Second}, nil
				}),
				Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &pOut, Err: &bytes.Buffer{}},
			})
			provDone <- struct {
				code int
				out  string
			}{code: c, out: pOut.String()}
		}()

		// Read post-Grant JSON envelope from borrow --hold stdout!
		holdLine, err := bufio.NewReader(outR).ReadString('\n')
		if err != nil {
			t.Fatalf("read borrow --hold output: %v", err)
		}
		var holdEnv struct {
			OK   bool           `json:"ok"`
			Data borrowHoldInfo `json:"data"`
		}
		if err := json.Unmarshal([]byte(holdLine), &holdEnv); err != nil || !holdEnv.OK {
			t.Fatalf("parse borrow --hold output %q: %v", holdLine, err)
		}
		info := holdEnv.Data
		if info.AndroidSerial != "USB-E2E-HOLD" || info.DeviceSlotLease == "" || !strings.HasPrefix(info.ADBServerSocket, "localfilesystem:") {
			t.Fatalf("unexpected borrow --hold info: %+v", info)
		}

		// Verify 0500 adapter lease dir and 0600 adb.sock!
		sockPath := strings.TrimPrefix(info.ADBServerSocket, "localfilesystem:")
		dirFI, err := os.Stat(filepath.Dir(sockPath))
		if err != nil || dirFI.Mode().Perm() != 0o500 {
			t.Fatalf("adapter lease dir mode = (%v, %v), want 0500", dirFI.Mode().Perm(), err)
		}
		sockFI, err := os.Stat(sockPath)
		if err != nil || sockFI.Mode().Perm() != 0o600 {
			t.Fatalf("adapter socket mode = (%v, %v), want 0600", sockFI.Mode().Perm(), err)
		}

		// Separate stock adb invocation #1: `adb devices`
		c1, o1, e1 := runStockADBCmd(t, adbBin, info.ADBServerSocket, info.AndroidSerial, "devices")
		if c1 != 0 || !strings.Contains(o1, "USB-E2E-HOLD\tdevice") || strings.Contains(o1, "OTHER-PHONE") {
			t.Fatalf("adb devices = (%d, %q, %q)", c1, o1, e1)
		}
		// Separate stock adb invocation #2: `adb shell echo step-1`
		c2, o2, e2 := runStockADBCmd(t, adbBin, info.ADBServerSocket, info.AndroidSerial, "shell", "echo", "step-1")
		if c2 != 0 || strings.TrimSpace(o2) != "step-1" {
			t.Fatalf("adb shell step-1 = (%d, %q, %q)", c2, o2, e2)
		}
		// Separate stock adb invocation #3: `adb shell echo step-2`
		c3, o3, e3 := runStockADBCmd(t, adbBin, info.ADBServerSocket, info.AndroidSerial, "shell", "echo", "step-2")
		if c3 != 0 || strings.TrimSpace(o3) != "step-2" {
			t.Fatalf("adb shell step-2 = (%d, %q, %q)", c3, o3, e3)
		}
		// Forward & reverse MUST be refused under debug rights!
		if cf, _, _ := runStockADBCmd(t, adbBin, info.ADBServerSocket, info.AndroidSerial, "forward", "tcp:0", "tcp:8080"); cf == 0 {
			t.Fatalf("adb forward unexpectedly succeeded under lend debug rights")
		}
		if cr, _, _ := runStockADBCmd(t, adbBin, info.ADBServerSocket, info.AndroidSerial, "reverse", "tcp:8080", "tcp:8080"); cr == 0 {
			t.Fatalf("adb reverse unexpectedly succeeded under lend debug rights")
		}

		// `borrow release` without --lease or DEVICE_SLOT_LEASE MUST fail (no attach-to-latest!).
		var noLeaseOut bytes.Buffer
		noLeaseCode := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "release"},
			Getenv:  func(k string) string { return callEnv[k] },
			Environ: func() []string { return nil },
			Home:    callHome,
			Cwd:     callHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &noLeaseOut, Err: &bytes.Buffer{}},
		})
		if noLeaseCode != 2 {
			t.Fatalf("borrow release without lease exit %d, want 2: %s", noLeaseCode, noLeaseOut.String())
		}

		// Explicit `borrow release --lease <id>` releases cleanly and host confirms!
		var relOut bytes.Buffer
		relCode := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "release", "--lease", info.DeviceSlotLease},
			Getenv:  func(k string) string { return callEnv[k] },
			Environ: func() []string { return nil },
			Home:    callHome,
			Cwd:     callHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &relOut, Err: &bytes.Buffer{}},
		})
		if relCode != 0 || !strings.Contains(relOut.String(), `"released":true`) {
			t.Fatalf("borrow release = (%d, %s)", relCode, relOut.String())
		}

		if bc := <-borrowDone; bc != 0 {
			t.Fatalf("borrow --hold exit %d, want 0", bc)
		}
		<-stderrDone
		pr := <-provDone
		if pr.code != 0 || !strings.Contains(pr.out, `"terminal_cause":"caller_released"`) {
			t.Fatalf("provider lend accept = (%d, %s)", pr.code, pr.out)
		}

		// Zero leftover sockets, leases, or adapter dirs!
		if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
			t.Fatalf("adapter socket not removed: %v", err)
		}
		if _, err := os.Stat(info.ControlSocket); !os.IsNotExist(err) {
			t.Fatalf("borrow control socket not removed: %v", err)
		}
		if entries, err := os.ReadDir(store.ControlSocketDir(provState)); err == nil && len(entries) > 0 {
			t.Fatalf("leftover provider ctl sockets: %v", entries)
		}
		assertNoSecretsUnderDir(t, provState, linkEv.DirectURL, linkEv.WebURL)
		assertNoSecretsUnderDir(t, callState, linkEv.DirectURL, linkEv.WebURL)
	})

	// Subtest 2: Provider `lend stop` revokes an active `borrow --hold` session!
	t.Run("provider_lend_stop_ends_borrow_hold", func(t *testing.T) {
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()

		borrowDone := make(chan int, 1)
		go func() {
			defer outW.Close()
			defer errW.Close()
			code := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "borrow", "--broker", brokerURL, "--ttl", "2m", "--hold"},
				Getenv:  func(k string) string { return callEnv[k] },
				Environ: func() []string { return nil },
				Home:    callHome,
				Cwd:     callHome,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW},
			})
			borrowDone <- code
		}()

		errBr := bufio.NewReader(errR)
		linkLine, err := errBr.ReadString('\n')
		if err != nil {
			t.Fatalf("read lend_link: %v", err)
		}
		var linkEv lendLinkEvent
		_ = json.Unmarshal([]byte(linkLine), &linkEv)

		var stderrRest bytes.Buffer
		stderrDone := make(chan struct{})
		go func() {
			defer close(stderrDone)
			_, _ = io.Copy(&stderrRest, errBr)
		}()

		provDone := make(chan int, 1)
		go func() {
			c := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept"},
				Getenv:  func(k string) string { return provEnv[k] },
				Environ: func() []string { return nil },
				Home:    provHome,
				Cwd:     provHome,
				ADB:     provADB,
				LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-E2E-HOLD", Rights: lend.RightsDebug, TTL: 90 * time.Second}, nil
				}),
				Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
			provDone <- c
		}()

		holdLine, err := bufio.NewReader(outR).ReadString('\n')
		if err != nil {
			t.Fatalf("read borrow --hold output: %v", err)
		}
		var holdEnv struct {
			Data borrowHoldInfo `json:"data"`
		}
		_ = json.Unmarshal([]byte(holdLine), &holdEnv)

		// Provider runs `lend stop USB-E2E-HOLD`!
		var stopOut bytes.Buffer
		stopCode := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "stop", "USB-E2E-HOLD"},
			Getenv:  func(k string) string { return provEnv[k] },
			Environ: func() []string { return nil },
			Home:    provHome,
			Cwd:     provHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &stopOut, Err: &bytes.Buffer{}},
		})
		if stopCode != 0 || !strings.Contains(stopOut.String(), `"stopped":true`) {
			t.Fatalf("lend stop = (%d, %s)", stopCode, stopOut.String())
		}

		if bc := <-borrowDone; bc != 0 {
			t.Fatalf("borrow --hold after owner stop exit %d, want 0", bc)
		}
		<-stderrDone
		if pc := <-provDone; pc != 0 {
			t.Fatalf("lend accept after owner stop exit %d, want 0", pc)
		}
		if !strings.Contains(stderrRest.String(), `"cause":"owner_revoked"`) {
			t.Fatalf("borrow --hold stderr missing owner_revoked event: %s", stderrRest.String())
		}
		if _, err := os.Stat(holdEnv.Data.ControlSocket); !os.IsNotExist(err) {
			t.Fatalf("borrow control socket not removed after owner stop: %v", err)
		}
	})
}

func TestBorrowRightsInfoDenyCancelReclick(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-E2E-INFO", "OTHER-PHONE", map[string]string{
		"ro.product.model": "Pixel_Info_9",
	})
	provState := shortCLIStateDir(t, "ds-info-pst-")
	provHome := shortCLIStateDir(t, "ds-info-phm-")
	callHome := shortCLIStateDir(t, "ds-info-chm-")
	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}
	provEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": provState,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
		"HOME":                  provHome,
	}
	provADB := borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		"USB-E2E-INFO": {Serial: "USB-E2E-INFO", State: "device", Props: map[string]string{"model": "Pixel_Info_9", "transport_id": "17"}},
	}}

	// 1. RightsInfo + Cancel-then-reclick: first lend accept cancels (no duplicate
	// lend_link event emitted!), second lend accept grants info rights; real
	// stock adb get-state & getprop model succeed while `adb shell id` fails!
	t.Run("info_rights_with_cancel_then_reclick", func(t *testing.T) {
		infoScript := filepath.Join(callHome, "check-info.sh")
		body := fmt.Sprintf(`#!/bin/sh
set -e
STATE=$("%s" get-state)
test "$STATE" = "device"
MODEL=$("%s" shell getprop ro.product.model | tr -d '\r\n')
test "$MODEL" = "Pixel_Info_9"
if "%s" shell id >/dev/null 2>&1; then
  echo "ESCALATION_ALLOWED"
  exit 99
fi
echo "INFO_OK:$MODEL"
`, adbBin, adbBin, adbBin)
		if err := os.WriteFile(infoScript, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}

		errR, errW := io.Pipe()
		var callOut bytes.Buffer
		borrowDone := make(chan int, 1)
		go func() {
			defer errW.Close()
			code := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"borrow", "--broker", brokerURL, "--rights", "info", "--ttl", "2m", "--", infoScript},
				Getenv:  func(k string) string { return map[string]string{"HOME": callHome, "PATH": os.Getenv("PATH")}[k] },
				Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callHome} },
				Home:    callHome,
				Cwd:     callHome,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &callOut, Err: errW},
			})
			borrowDone <- code
		}()

		errBr := bufio.NewReader(errR)
		linkLine, err := errBr.ReadString('\n')
		if err != nil {
			t.Fatalf("read lend_link: %v", err)
		}
		var linkEv lendLinkEvent
		_ = json.Unmarshal([]byte(linkLine), &linkEv)

		var extraErr bytes.Buffer
		errDone := make(chan struct{})
		go func() {
			defer close(errDone)
			_, _ = io.Copy(&extraErr, errBr)
		}()

		// First attempt: Cancel silently.
		var cancelOut, cancelErr bytes.Buffer
		cCancel := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept"},
			Getenv:  func(k string) string { return provEnv[k] },
			Environ: func() []string { return nil },
			Home:    provHome,
			Cwd:     provHome,
			ADB:     provADB,
			LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionCancel}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &cancelOut, Err: &cancelErr},
		})
		if cCancel != 3 {
			t.Fatalf("cancel lend accept exit %d, want 3: %s%s", cCancel, cancelOut.String(), cancelErr.String())
		}

		// Brief pause for Caller to re-enter /v1/lend wait, then second attempt grants!
		time.Sleep(150 * time.Millisecond)
		cGrant := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept"},
			Getenv:  func(k string) string { return provEnv[k] },
			Environ: func() []string { return nil },
			Home:    provHome,
			Cwd:     provHome,
			ADB:     provADB,
			LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-E2E-INFO", Rights: lend.RightsInfo, TTL: 60 * time.Second}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
		bc := <-borrowDone
		<-errDone
		if cGrant != 0 || bc != 0 || !strings.Contains(callOut.String(), "INFO_OK:Pixel_Info_9") {
			t.Fatalf("info grant = (prov=%d, borrow=%d, out=%q, err=%q)", cGrant, bc, callOut.String(), extraErr.String())
		}
		if strings.Contains(extraErr.String(), `"event":"lend_link"`) {
			t.Fatalf("cancel-then-reclick emitted duplicate lend_link event: %s", extraErr.String())
		}
	})

	// 2. Deny: borrow exits 3 (`lease_not_approved`).
	t.Run("deny_exits_3_lease_not_approved", func(t *testing.T) {
		errR, errW := io.Pipe()
		var callOut bytes.Buffer
		borrowDone := make(chan int, 1)
		go func() {
			defer errW.Close()
			code := Execute(BuildFor("device-slot"), Process{
				Argv0: "device-slot",
				Args:  []string{"--json", "borrow", "--broker", brokerURL, "--hold"},
				Getenv: func(k string) string {
					return map[string]string{"HOME": callHome, "DEVICE_SLOT_STATE_DIR": shortCLIStateDir(t, "ds-deny-cs-")}[k]
				},
				Environ: func() []string { return nil },
				Home:    callHome,
				Cwd:     callHome,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &callOut, Err: errW},
			})
			borrowDone <- code
		}()
		linkLine, _ := bufio.NewReader(errR).ReadString('\n')
		go func() { _, _ = io.Copy(io.Discard, errR) }()
		var linkEv lendLinkEvent
		_ = json.Unmarshal([]byte(linkLine), &linkEv)

		_ = Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept"},
			Getenv:  func(k string) string { return provEnv[k] },
			Environ: func() []string { return nil },
			Home:    provHome,
			Cwd:     provHome,
			ADB:     provADB,
			LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionDeny, Reason: "not now"}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
		bc := <-borrowDone
		if bc != 3 || !strings.Contains(callOut.String(), `"code":"lease_not_approved"`) {
			t.Fatalf("borrow after deny = (%d, %s), want exit 3 lease_not_approved", bc, callOut.String())
		}
	})
}

// TestLendBorrowRealBinaryPTYEndToEnd runs the full two-state-root flow with
// the real compiled `device-slot` binary, a loopback Go broker, a fake upstream
// ADB TCP server, real stock `adb`, and a real pty-driven TTY consent session
// on `lend accept`. When DEVICE_SLOT_WRITE_EVIDENCE is set to a file path, it
// writes the recorded transcript directly to that evidence artifact.
func TestLendBorrowRealBinaryPTYEndToEnd(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 required for PTY-driven E2E test: %v", err)
	}
	adbBin := requireRealADBBinary(t)
	bin := testBinaries(t)
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-PTY-E2E", "OTHER-PHONE", map[string]string{
		"ro.product.model":         "Pixel_9_Pro",
		"ro.build.version.release": "15",
		"ro.build.version.sdk":     "35",
	})

	provState := shortCLIStateDir(t, "ds-pty-pst-")
	provHome := shortCLIStateDir(t, "ds-pty-phm-")
	callState := shortCLIStateDir(t, "ds-pty-cst-")
	callHome := shortCLIStateDir(t, "ds-pty-chm-")

	// Fake adb script for Provider discovery (lists USB-PTY-E2E + unauthorized + emulator).
	fakeADB := filepath.Join(provHome, "fake-adb")
	fakeADBBody := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "devices" ]; then
    printf 'List of devices attached\n'
    printf 'emulator-5554          device product:sdk model:Emu device:emu transport_id:1\n'
    printf 'USB-PTY-E2E            device product:panther model:Pixel_9_Pro device:panther transport_id:17\n'
    exit 0
  fi
done
exit 1
`
	if err := os.WriteFile(fakeADB, []byte(fakeADBBody), 0o755); err != nil {
		t.Fatal(err)
	}

	driver := `
import fcntl, json, os, pty, select, subprocess, sys, termios, time, urllib.parse

bin_path, adb_bin, fake_adb, broker_url, adb_port, prov_state, prov_home, call_state, call_home = sys.argv[1:10]
rec = {"steps": []}

def run_json(label, env_map, args):
    p = subprocess.run([bin_path] + args, env=env_map, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=15)
    rec["steps"].append({"label": label, "cmd": "device-slot " + " ".join(args), "exit": p.returncode, "stdout": p.stdout.strip(), "stderr": p.stderr.strip()})
    return p

prov_env = os.environ.copy()
prov_env.update({"DEVICE_SLOT_STATE_DIR": prov_state, "DEVICE_SLOT_ADB_PORT": adb_port, "HOME": prov_home, "ADB_PATH": fake_adb})
call_env = os.environ.copy()
call_env.update({"DEVICE_SLOT_STATE_DIR": call_state, "HOME": call_home})

# 1. Provider configures trusted broker and adb_path (hermetic: relay + no-stun, zero host interface/STUN network access).
prov_env["QUIC_GO_LOG_LEVEL"] = "bogus"
call_env["QUIC_GO_LOG_LEVEL"] = "bogus"
p = run_json("provider_lend_setup", prov_env, ["--json", "lend", "setup", "--broker", broker_url, "--adb-path", fake_adb, "--max-ttl", "30m", "--transport", "relay", "--no-stun"])
assert p.returncode == 0 and p.stderr == "", p.stdout + p.stderr

# 2. Caller starts borrow --hold --kind physical (task mode) and emits lend_link on stderr.
borrow_proc = subprocess.Popen(
    [bin_path, "--json", "borrow", "--broker", broker_url, "--kind", "physical", "--transport", "relay", "--no-stun", "--ttl", "5m", "--hold"],
    env=call_env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, bufsize=1,
)
link_line = borrow_proc.stderr.readline().strip()
assert link_line, "missing lend_link event"
link_ev = json.loads(link_line)
assert link_ev["event"] == "lend_link"
rec["steps"].append({"label": "caller_borrow_lend_link", "cmd": f"device-slot --json borrow --broker <loopback-broker> --ttl 5m --hold", "stderr_event": link_ev})

# 3. Provider runs lend accept inside a real PTY with ECHO enabled initially;
#    verifies pasted link is NOT echoed, consent prompt renders, then types "grant\n".
master, slave = pty.openpty()
attrs = termios.tcgetattr(slave)
attrs[3] |= termios.ECHO
termios.tcsetattr(slave, termios.TCSANOW, attrs)
def attach_ctty():
    os.setsid()
    fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

pty_proc = subprocess.Popen(
    [bin_path, "lend", "accept"],
    env=prov_env, stdin=slave, stdout=slave, stderr=slave, close_fds=True, preexec_fn=attach_ctty,
)
pty_buf = bytearray()
pasted = False
granted = False
deadline = time.time() + 15.0
while time.time() < deadline and not granted:
    r, _, _ = select.select([master], [], [], 0.05)
    if r:
        chunk = os.read(master, 4096)
        if not chunk:
            break
        pty_buf.extend(chunk)
        txt = pty_buf.decode("utf-8", errors="replace")
        if (not pasted) and "Paste click-to-lend invitation link" in txt:
            os.write(master, (link_ev["direct_url"] + "\n").encode())
            pasted = True
        elif pasted and (not granted) and 'Type "grant"' in txt:
            assert link_ev["direct_url"] not in txt, "invitation link echoed on PTY!"
            os.write(master, b"grant\n")
            granted = True
assert granted, "PTY did not reach grant prompt: " + pty_buf.decode("utf-8", errors="replace")

# 4. Caller receives post-Grant JSON envelope on stdout.
hold_line = borrow_proc.stdout.readline().strip()
assert hold_line, "missing borrow --hold stdout envelope"
hold_env = json.loads(hold_line)
assert hold_env["ok"] is True
hold_data = hold_env["data"]
rec["steps"].append({"label": "caller_borrow_hold_ready", "stdout_envelope": hold_env})

# 5. Provider inspects live lend via lend status.
p = run_json("provider_lend_status_active", prov_env, ["--json", "lend", "status"])
assert p.returncode == 0
st_active = json.loads(p.stdout)
assert len(st_active["data"]["active"]) == 1

# 6. Caller executes two separate real stock adb commands over the scoped adapter.
adb_env = os.environ.copy()
adb_env["ADB_SERVER_SOCKET"] = hold_data["adb_server_socket"]
adb_env["ANDROID_SERIAL"] = hold_data["android_serial"]
for idx, adb_args in enumerate([["devices"], ["shell", "echo", "pty-e2e-step-1"], ["shell", "echo", "pty-e2e-step-2"]], 1):
    ap = subprocess.run([adb_bin] + adb_args, env=adb_env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=10)
    assert ap.returncode == 0, f"adb {adb_args} failed: {ap.stdout} {ap.stderr}"
    rec["steps"].append({"label": f"caller_stock_adb_{idx}", "cmd": "adb " + " ".join(adb_args), "exit": ap.returncode, "stdout": ap.stdout.strip()})

# 7. Caller explicitly releases via borrow release --lease <id>.
p = run_json("caller_borrow_release", call_env, ["--json", "borrow", "release", "--lease", hold_data["device_slot_lease"]])
assert p.returncode == 0
rel_doc = json.loads(p.stdout)
assert rel_doc["data"]["released"] is True and rel_doc["data"]["confirmed"] is True

borrow_rc = borrow_proc.wait(timeout=10)
borrow_stderr_lines = [ln.strip() for ln in borrow_proc.stderr.read().splitlines() if ln.strip()]
assert borrow_rc == 0, f"borrow --hold rc={borrow_rc}"
assert len(borrow_stderr_lines) == 2, f"expected borrow_connected + borrow_ended JSON lines on stderr, got: {borrow_stderr_lines!r}"
conn_ev = json.loads(borrow_stderr_lines[0])
ended_ev = json.loads(borrow_stderr_lines[1])
assert conn_ev["event"] == "borrow_connected" and conn_ev["path"] in ("direct_lan", "direct_p2p", "relay"), f"unexpected borrow_connected: {conn_ev}"
assert hold_data.get("path") == conn_ev["path"], f"hold path {hold_data.get('path')} != {conn_ev['path']}"
assert ended_ev["event"] == "borrow_ended" and ended_ev["path"] == conn_ev["path"], f"unexpected borrow_ended: {ended_ev}"
for ev_name, ev_obj in [("hold", hold_data), ("connected", conn_ev), ("ended", ended_ev)]:
    blob = json.dumps(ev_obj)
    for forbidden in ("candidate:", "stun:", "ufrag", "raddr"):
        assert forbidden not in blob, f"raw p2p detail {forbidden!r} leaked into {ev_name}: {blob}"
rec["steps"].append({"label": "caller_borrow_connected", "stderr_event": conn_ev})
rec["steps"].append({"label": "caller_borrow_ended", "exit": borrow_rc, "stderr_event": ended_ev})

# Drain remaining PTY output and wait for lend accept to exit cleanly.
end_deadline = time.time() + 10.0
while time.time() < end_deadline:
    r, _, _ = select.select([master], [], [], 0.05)
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            break
        if not chunk:
            break
        pty_buf.extend(chunk)
    if pty_proc.poll() is not None:
        break
pty_rc = pty_proc.wait(timeout=5)
after_attrs = termios.tcgetattr(master)
echo_restored = bool(after_attrs[3] & termios.ECHO)
os.close(master)
os.close(slave)
assert pty_rc == 0, f"lend accept PTY rc={pty_rc}"
assert echo_restored, "PTY ECHO was not restored"
pty_text = pty_buf.decode("utf-8", errors="replace")
assert link_ev["direct_url"] not in pty_text, "secret link leaked to PTY output!"
seed_vals = urllib.parse.parse_qs(urllib.parse.urlparse(link_ev["direct_url"]).query).get("i", [])
assert len(seed_vals) == 1 and len(seed_vals[0]) >= 32, f"unexpected seed in direct_url: {seed_vals}"
assert seed_vals[0] not in pty_text, "standalone invitation seed i= leaked to PTY output!"
rec["pty_transcript"] = pty_text.replace("\r\n", "\n").strip()

# Verify published caller adapter socket, ephemeral /tmp/ds-brw-* root, caller bctl
# socket, and provider ctl socket are all completely removed after release.
adapter_sock = hold_data["adb_server_socket"].removeprefix("localfilesystem:")
adapter_root = os.path.dirname(os.path.dirname(os.path.dirname(adapter_sock)))
assert os.path.basename(adapter_root).startswith("ds-brw-"), f"unexpected adapter root {adapter_root}"
assert not os.path.lexists(adapter_sock), f"adapter socket leaked: {adapter_sock}"
assert not os.path.lexists(adapter_root), f"adapter root leaked: {adapter_root}"
assert not os.path.lexists(hold_data["control_socket"]), f"caller bctl socket leaked: {hold_data['control_socket']}"
prov_ctl_sock = st_active["data"]["active"][0]["control_socket"]
assert not os.path.lexists(prov_ctl_sock), f"provider ctl socket leaked: {prov_ctl_sock}"

# 8. Provider inspects post-release lend status (0 active, 1 recent caller_released).
p = run_json("provider_lend_status_after", prov_env, ["--json", "lend", "status"])
assert p.returncode == 0
st_after = json.loads(p.stdout)
assert len(st_after["data"]["active"]) == 0
assert len(st_after["data"]["recent"]) == 1 and st_after["data"]["recent"][0]["cause"] == "caller_released"
assert st_after["data"]["recent"][0].get("path") == conn_ev["path"], f"history path {st_after['data']['recent'][0].get('path')} != {conn_ev['path']}"
hist_blob = json.dumps(st_after["data"]["recent"][0])
for forbidden in ("candidate:", "stun:", "ufrag", "raddr"):
    assert forbidden not in hist_blob, f"raw p2p detail {forbidden!r} leaked into history: {hist_blob}"

print(json.dumps(rec))
`
	var out, errOut bytes.Buffer
	cmd := exec.Command(py, "-c", driver, bin, adbBin, fakeADB, brokerURL, adbPort, provState, provHome, callState, callHome)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("real-binary PTY E2E failed: %v\nstdout=%s\nstderr=%s", err, out.String(), errOut.String())
	}

	// Verify zero leftover sockets/leases/per-rid locks across BOTH state roots.
	if entries, err := os.ReadDir(store.ControlSocketDir(provState)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover provider ctl sockets: %v", entries)
	}
	if entries, err := os.ReadDir(store.LeasesDir(provState)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover provider leases: %v", entries)
	}
	if entries, err := os.ReadDir(borrowControlDir(callState)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover caller bctl sockets: %v", entries)
	}
	if entries, err := os.ReadDir(lend.LendDir(provState)); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "rid-") {
				t.Fatalf("leftover provider rid lock: %s", e.Name())
			}
		}
	}

	// Optional evidence recorder for docs/evidence/lend-e2e-run.md.
	if evPath := strings.TrimSpace(os.Getenv("DEVICE_SLOT_WRITE_EVIDENCE")); evPath != "" {
		writeEvidenceArtifact(t, evPath, out.Bytes())
	}
}

func writeEvidenceArtifact(t *testing.T, path string, rawJSON []byte) {
	t.Helper()
	var rec struct {
		Steps         []map[string]any `json:"steps"`
		PTYTranscript string           `json:"pty_transcript"`
	}
	if err := json.Unmarshal(rawJSON, &rec); err != nil {
		t.Fatalf("parse evidence record: %v", err)
	}
	var b strings.Builder
	b.WriteString("# Hermetic Two-State-Root Click-to-Lend E2E Run\n\n")
	b.WriteString("- **Binary**: hardened `device-slot` (`internal/cli` `TestLendBorrowRealBinaryPTYEndToEnd`)\n")
	b.WriteString("- **Consent method**: **pty-driven TTY session** (`python3 pty.openpty()` + `TIOCSCTTY` driving real `device-slot lend accept`, verifying hidden `ECHO` while pasting the invitation link, exact spec §6 consent text, explicit `grant`, and restored `termios.ECHO` on exit)\n")
	b.WriteString("- **Topology**: two isolated state roots (`provState` and `callState`), loopback Go broker (`/slot/v1/lend` + `/slot/v1/room`), hermetic fake upstream ADB TCP server (`USB-PTY-E2E`, `Pixel_9_Pro`, `transport_id=17`), and real stock `adb` client\n")
	b.WriteString("- **Post-run checks**: 0 active lends, 1 `caller_released` history record, both processes exited 0, 0 leftover provider `ctl` sockets/leases/per-`rid` lock files, 0 leftover caller `bctl` sockets or `/tmp/ds-brw-*` adapter socket roots, and zero direct URL or standalone `i=` seed echo on the PTY\n\n")

	b.WriteString("## Recorded Commands and JSON Events\n\n")
	for i, step := range rec.Steps {
		label, _ := step["label"].(string)
		fmt.Fprintf(&b, "### %d. `%s`\n\n", i+1, label)
		if cmdStr, ok := step["cmd"].(string); ok && cmdStr != "" {
			fmt.Fprintf(&b, "Command: `%s`\n\n", cmdStr)
		}
		if exitVal, ok := step["exit"]; ok {
			fmt.Fprintf(&b, "Exit: `%v`\n\n", exitVal)
		}
		for _, k := range []string{"stderr_event", "stdout_envelope"} {
			if v, ok := step[k]; ok {
				pretty := marshalPrettyNoEscape(v)
				// Redact ephemeral secret seed `i=` in the recorded markdown evidence so no synthetic token looks like a secret.
				txt := redactEvidenceSecrets(pretty)
				fmt.Fprintf(&b, "```json\n%s\n```\n\n", txt)
			}
		}
		if outStr, ok := step["stdout"].(string); ok && outStr != "" {
			txt := redactEvidenceSecrets(outStr)
			lang := "text"
			if strings.HasPrefix(txt, "{") {
				var obj any
				if json.Unmarshal([]byte(txt), &obj) == nil {
					txt = redactEvidenceSecrets(marshalPrettyNoEscape(obj))
					lang = "json"
				}
			}
			fmt.Fprintf(&b, "```%s\n%s\n```\n\n", lang, txt)
		}
	}

	b.WriteString("## Provider PTY Session Transcript (`device-slot lend accept`)\n\n")
	b.WriteString("Notice the pasted invitation link never appears in the terminal transcript because `lend accept` disables `ECHO` before prompting and restores it immediately after reading the single invitation line.\n\n")
	b.WriteString("```text\n")
	b.WriteString(redactEvidenceSecrets(rec.PTYTranscript))
	b.WriteString("\n```\n")

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func marshalPrettyNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return strings.TrimRight(buf.String(), "\n")
}

func redactEvidenceSecrets(s string) string {
	// Mask `i=<base64>` seed value while preserving URL structure
	// (`v=2&b=...&r=...&c=...&i=<redacted>&x=...`).
	out := s
	for _, needle := range []string{"&i=", `\u0026i=`} {
		pos := 0
		for {
			idx := strings.Index(out[pos:], needle)
			if idx < 0 {
				break
			}
			start := pos + idx + len(needle)
			end := start
			for end < len(out) && out[end] != '&' && out[end] != '\\' && out[end] != '"' && out[end] != '\n' && out[end] != ' ' {
				end++
			}
			out = out[:start] + "<redacted>" + out[end:]
			pos = start + len("<redacted>")
		}
	}
	return out
}

// TestBorrowHoldSplitWallMonotonicDeadlines proves that `borrow --hold` enforces
// BOTH wall and monotonic deadlines independently: a backward wall clock jump
// still expires via the monotonic clock, and a forward wall clock jump expires
// immediately even while monotonic stays frozen.
func TestBorrowHoldSplitWallMonotonicDeadlines(t *testing.T) {
	cases := []struct {
		name      string
		stepClock func(wallMu *sync.Mutex, wallNow *time.Time, monoNs *atomic.Int64)
	}{
		{
			name: "backward_wall_jump_expires_on_monotonic",
			stepClock: func(wallMu *sync.Mutex, wallNow *time.Time, monoNs *atomic.Int64) {
				wallMu.Lock()
				*wallNow = wallNow.Add(-2 * time.Hour)
				wallMu.Unlock()
				monoNs.Add(int64(45 * time.Second))
			},
		},
		{
			name: "forward_wall_jump_expires_immediately",
			stepClock: func(wallMu *sync.Mutex, wallNow *time.Time, monoNs *atomic.Int64) {
				wallMu.Lock()
				*wallNow = wallNow.Add(5 * time.Minute)
				wallMu.Unlock()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, brokerURL := startBorrowE2EBroker(t)
			adbPort := startBorrowE2EUpstreamADB(t, "USB-CLK-1", "", nil)
			provState := shortCLIStateDir(t, "ds-clk-p-")
			callState := shortCLIStateDir(t, "ds-clk-c-")
			if _, err := lend.SaveConfig(provState, lend.Config{
				Version:   lend.ConfigVersion,
				Brokers:   []string{brokerURL},
				MaxTTLSec: 1800,
				Transport: lend.TransportRelay,
			}); err != nil {
				t.Fatal(err)
			}

			var (
				wallMu  sync.Mutex
				wallNow = time.Now().UTC()
				monoNs  atomic.Int64
			)
			readWall := func() time.Time {
				wallMu.Lock()
				defer wallMu.Unlock()
				return wallNow
			}
			readMono := func() time.Duration {
				return time.Duration(monoNs.Load())
			}

			linkR, linkW := io.Pipe()
			holdOutR, holdOutW := io.Pipe()
			borrowDone := make(chan int, 1)
			go func() {
				code := Execute(BuildFor("device-slot"), Process{
					Argv0:   "device-slot",
					Args:    []string{"--json", "borrow", "--broker", brokerURL, "--ttl", "30s", "--hold"},
					Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": callState}[k] },
					Environ: func() []string { return nil },
					Home:    callState,
					Cwd:     callState,
					Now:     readWall,
					NowMono: readMono,
					Streams: envelope.Streams{In: strings.NewReader(""), Out: holdOutW, Err: linkW},
				})
				_ = holdOutW.Close()
				_ = linkW.Close()
				borrowDone <- code
			}()

			errReader := bufio.NewReader(linkR)
			linkLine, err := errReader.ReadString('\n')
			if err != nil {
				t.Fatalf("read lend_link: %v", err)
			}
			var linkEv lendLinkEvent
			if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
				t.Fatalf("parse lend_link %q: %v", linkLine, err)
			}

			provDone := make(chan int, 1)
			go func() {
				var pout, perr bytes.Buffer
				provEnv := map[string]string{
					"DEVICE_SLOT_STATE_DIR": provState,
					"DEVICE_SLOT_ADB_PORT":  adbPort,
				}
				code := Execute(BuildFor("device-slot"), Process{
					Argv0:   "device-slot",
					Args:    []string{"lend", "accept"},
					Getenv:  func(k string) string { return provEnv[k] },
					Environ: func() []string { return nil },
					Home:    provState,
					Cwd:     provState,
					ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
						"USB-CLK-1": {Serial: "USB-CLK-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "17"}},
					}},
					LendPresenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
						return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-CLK-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
					}),
					Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &pout, Err: &perr},
				})
				provDone <- code
			}()

			connLine, err := errReader.ReadString('\n')
			if err != nil {
				t.Fatalf("read borrow_connected: %v", err)
			}
			var connEv borrowConnectedEvent
			if err := json.Unmarshal([]byte(connLine), &connEv); err != nil || connEv.Event != "borrow_connected" {
				t.Fatalf("invalid borrow_connected: %v raw=%q", err, connLine)
			}

			outLine, err := bufio.NewReader(holdOutR).ReadString('\n')
			if err != nil {
				t.Fatalf("read borrow --hold ready envelope: %v", err)
			}
			var holdEnv struct {
				OK   bool           `json:"ok"`
				Data borrowHoldInfo `json:"data"`
			}
			if err := json.Unmarshal([]byte(outLine), &holdEnv); err != nil || !holdEnv.OK {
				t.Fatalf("invalid hold envelope: %v raw=%q", err, outLine)
			}

			// Advance/jump the split clock so the deadline trips.
			tc.stepClock(&wallMu, &wallNow, &monoNs)

			endedLine, err := errReader.ReadString('\n')
			if err != nil {
				t.Fatalf("read borrow_ended after clock trip: %v", err)
			}
			var endedEv borrowEndedEvent
			if err := json.Unmarshal([]byte(endedLine), &endedEv); err != nil {
				t.Fatalf("parse borrow_ended: %v raw=%q", err, endedLine)
			}
			if endedEv.Event != "borrow_ended" || endedEv.Cause != lend.CauseExpired {
				t.Fatalf("borrow_ended=%+v, want cause=expired", endedEv)
			}
			if code := <-borrowDone; code != 0 {
				t.Fatalf("borrow --hold exit=%d, want 0", code)
			}
			<-provDone

			// Verify zero leftover sockets in bctl or adapter dir.
			if _, err := os.Lstat(holdEnv.Data.ControlSocket); !os.IsNotExist(err) {
				t.Fatalf("bctl socket survived deadline expiry: %v", err)
			}
			sockPath := strings.TrimPrefix(holdEnv.Data.ADBServerSocket, "localfilesystem:")
			if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
				t.Fatalf("adapter socket survived deadline expiry: %v", err)
			}
		})
	}
}

// shortLinkGrace ends a lost lease after 30 s instead of the shipped 2 min.
func shortLinkGrace(t *testing.T) {
	t.Helper()
	lab := leaseHook
	leaseHook = func(c *leaseconn.Config) { c.Grace = 30 * time.Second }
	t.Cleanup(func() { leaseHook = lab })
}

// TestBorrowHoldLostTerminalFrameReportsReleaseUnconfirmed places a controllable
// TCP blackhole proxy in front of the loopback broker. After Grant succeeds and
// a real stock `adb` command runs, the proxy stops forwarding frames to simulate
// a lost `caller_released` frame; `borrow release` must still tear down locally
// within the release budget, return confirmed=false ("release unconfirmed"), and
// leave zero sockets behind.
func TestBorrowHoldLostTerminalFrameReportsReleaseUnconfirmed(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a minute")
	}
	shortLinkGrace(t)
	t.Run("before_the_loss_is_detected", func(t *testing.T) { runBorrowReleaseOverBlackhole(t, false) })
	t.Run("while_reconnecting", func(t *testing.T) { runBorrowReleaseOverBlackhole(t, true) })
}

func runBorrowReleaseOverBlackhole(t *testing.T, reconnecting bool) {
	t.Helper()
	adbBin := requireRealADBBinary(t)
	_, realBrokerURL := startBorrowE2EBroker(t)
	realAddr := strings.TrimPrefix(strings.TrimSuffix(realBrokerURL, "/slot"), "http://")

	var blackhole atomic.Bool
	blackholeUnblock := make(chan struct{})
	var unblockOnce sync.Once
	releaseProxy := func() { unblockOnce.Do(func() { close(blackholeUnblock) }) }
	t.Cleanup(releaseProxy)

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyLn.Close() })
	go func() {
		for {
			cliConn, aerr := proxyLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				srvConn, derr := net.DialTimeout("tcp", realAddr, 2*time.Second)
				if derr != nil {
					return
				}
				defer srvConn.Close()
				pipe := func(dst, src net.Conn) {
					buf := make([]byte, 4096)
					for {
						n, rerr := src.Read(buf)
						if n > 0 {
							if blackhole.Load() {
								// Hold connection open silently until test cleanup
								// so frames are lost in flight without TCP RST.
								<-blackholeUnblock
								return
							}
							if _, werr := dst.Write(buf[:n]); werr != nil {
								return
							}
						}
						if rerr != nil {
							return
						}
					}
				}
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); defer srvConn.Close(); defer c.Close(); pipe(srvConn, c) }()
				go func() { defer wg.Done(); defer srvConn.Close(); defer c.Close(); pipe(c, srvConn) }()
				wg.Wait()
			}(cliConn)
		}
	}()
	proxyBrokerURL := fmt.Sprintf("http://%s/slot", proxyLn.Addr().String())

	adbPort := startBorrowE2EUpstreamADB(t, "USB-LOST-1", "", nil)
	provState := shortCLIStateDir(t, "ds-lost-p-")
	callState := shortCLIStateDir(t, "ds-lost-c-")
	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{proxyBrokerURL},
		MaxTTLSec: 1800,
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}

	linkR, linkW := io.Pipe()
	holdOutR, holdOutW := io.Pipe()
	borrowDone := make(chan int, 1)
	go func() {
		code := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "--broker", proxyBrokerURL, "--transport", "relay", "--ttl", "2m", "--hold"},
			Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": callState}[k] },
			Environ: func() []string { return nil },
			Home:    callState,
			Cwd:     callState,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: holdOutW, Err: linkW},
		})
		_ = holdOutW.Close()
		_ = linkW.Close()
		borrowDone <- code
	}()

	errReader := bufio.NewReader(linkR)
	linkLine, err := errReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read lend_link: %v", err)
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
		t.Fatalf("parse lend_link %q: %v", linkLine, err)
	}

	provDone := make(chan int, 1)
	go func() {
		var pout, perr bytes.Buffer
		provEnv := map[string]string{
			"DEVICE_SLOT_STATE_DIR": provState,
			"DEVICE_SLOT_ADB_PORT":  adbPort,
		}
		code := Execute(BuildFor("device-slot"), Process{
			Argv0:   "device-slot",
			Args:    []string{"lend", "accept"},
			Getenv:  func(k string) string { return provEnv[k] },
			Environ: func() []string { return nil },
			Home:    provState,
			Cwd:     provState,
			ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
				"USB-LOST-1": {Serial: "USB-LOST-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "17"}},
			}},
			LendPresenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-LOST-1", Rights: lend.RightsDebug, TTL: 2 * time.Minute}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &pout, Err: &perr},
		})
		provDone <- code
	}()

	connLine, err := errReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow_connected: %v", err)
	}
	var connEv borrowConnectedEvent
	if err := json.Unmarshal([]byte(connLine), &connEv); err != nil || connEv.Event != "borrow_connected" || connEv.Path != string(tunnel.PathRelay) {
		t.Fatalf("invalid borrow_connected: %v raw=%q", err, connLine)
	}

	outLine, err := bufio.NewReader(holdOutR).ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow --hold ready: %v", err)
	}
	var holdEnv struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal([]byte(outLine), &holdEnv); err != nil || !holdEnv.OK {
		t.Fatalf("parse hold envelope: %v raw=%q", err, outLine)
	}

	// Prove real stock adb works before blackholing.
	if rc, out, serr := runStockADBCmd(t, adbBin, holdEnv.Data.ADBServerSocket, holdEnv.Data.AndroidSerial, "shell", "echo", "before-loss"); rc != 0 || strings.TrimSpace(out) != "before-loss" {
		t.Fatalf("pre-blackhole adb failed: rc=%d out=%q err=%q", rc, out, serr)
	}

	// Blackhole all broker frames so caller_released is lost in flight!
	blackhole.Store(true)
	if reconnecting {
		// An open command makes the carrier active: its loss is declared in
		// 3-5 s and ends the command.
		start := time.Now()
		if rc, _, _ := runStockADBCmd(t, adbBin, holdEnv.Data.ADBServerSocket, holdEnv.Data.AndroidSerial, "shell", "echo", "during-loss"); rc == 0 {
			t.Fatal("adb answered through a blackhole")
		}
		t.Logf("the loss ended the open command after %v", time.Since(start).Round(time.Millisecond))
	}

	var relOut, relErr bytes.Buffer
	relCode := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "borrow", "release", "--lease", holdEnv.Data.DeviceSlotLease},
		Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": callState}[k] },
		Environ: func() []string { return nil },
		Home:    callState,
		Cwd:     callState,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &relOut, Err: &relErr},
	})
	if relCode != 0 {
		t.Fatalf("borrow release under lost frame exited %d: out=%s err=%s", relCode, relOut.String(), relErr.String())
	}
	var relResp struct {
		OK   bool                `json:"ok"`
		Data borrowReleaseOutput `json:"data"`
	}
	if err := json.Unmarshal(relOut.Bytes(), &relResp); err != nil || !relResp.OK {
		t.Fatalf("parse borrow release resp: %v raw=%s", err, relOut.String())
	}
	if !relResp.Data.Released || relResp.Data.Confirmed {
		t.Fatalf("borrow release under lost frame=%+v, want released=true confirmed=false", relResp.Data)
	}

	endedLine, err := errReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow_ended: %v", err)
	}
	var endedEv borrowEndedEvent
	if err := json.Unmarshal([]byte(endedLine), &endedEv); err != nil {
		t.Fatalf("parse borrow_ended: %v", err)
	}
	if endedEv.Cause != lend.CauseCallerReleased || endedEv.ReleaseConfirmed == nil || *endedEv.ReleaseConfirmed {
		t.Fatalf("borrow_ended=%+v, want cause=caller_released release_confirmed=false", endedEv)
	}
	if code := <-borrowDone; code != 0 {
		t.Fatalf("borrow --hold exit=%d, want 0", code)
	}

	// Caller sockets and dirs are cleaned up immediately despite lost terminal frame.
	if _, err := os.Lstat(holdEnv.Data.ControlSocket); !os.IsNotExist(err) {
		t.Fatalf("bctl socket leaked after lost-frame release: %v", err)
	}
	sockPath := strings.TrimPrefix(holdEnv.Data.ADBServerSocket, "localfilesystem:")
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("adapter socket leaked after lost-frame release: %v", err)
	}

	// Unblock proxy so the host side sees TCP disconnect and finishes cleanly too.
	releaseProxy()
	<-provDone
	if entries, err := os.ReadDir(store.LeasesDir(provState)); err == nil && len(entries) > 0 {
		t.Fatalf("provider lease leaked after disconnect: %v", entries)
	}
}

// S3-2 proof: multiline shell programs, long UTF-8 args, and private child
// flags never cause borrow (dry-run or live) to reject valid child argv, child
// receives exact argv intact, and private args are not copied into AdvisoryCommand.
func TestBorrowCommandModeMultilineAndUTF8Args(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-ML-1", "", nil)
	provState := shortCLIStateDir(t, "ds-ml-p-")
	callState := shortCLIStateDir(t, "ds-ml-c-")
	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		MaxTTLSec: 1800,
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}

	secretArg := "TOP_SECRET_ARG_TOKEN_98765"
	multilineScript := "printf 'line1\\n'\nprintf 'line2-🚀-" + strings.Repeat("界", 200) + "\\n'\n"
	args := []string{"borrow", "--broker", brokerURL, "--ttl", "2m", "--", "/bin/sh", "-c", multilineScript, "--", secretArg}

	// 1. Dry-run agrees with live and succeeds.
	var dryOut, dryErr bytes.Buffer
	dryArgs := append([]string{"--json", "borrow", "--dry-run"}, args[1:]...)
	if code := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    dryArgs,
		Getenv:  func(k string) string { return map[string]string{"PATH": os.Getenv("PATH"), "HOME": callState}[k] },
		Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} },
		Home:    callState,
		Cwd:     callState,
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &dryOut, Err: &dryErr},
	}); code != 0 {
		t.Fatalf("borrow --dry-run multiline exited %d: out=%s err=%s", code, dryOut.String(), dryErr.String())
	}

	// 2. Live command mode succeeds and preserves exact multiline UTF-8 script
	// while never leaking secretArg into Request.AdvisoryCommand.
	errR, errW := io.Pipe()
	var callOut bytes.Buffer
	borrowDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		code := Execute(BuildFor("device-slot"), Process{
			Argv0: "device-slot",
			Args:  args,
			Getenv: func(k string) string {
				return map[string]string{"PATH": os.Getenv("PATH"), "HOME": callState, "DEVICE_SLOT_STATE_DIR": callState}[k]
			},
			Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callState} },
			Home:    callState,
			Cwd:     callState,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &callOut, Err: errW},
		})
		borrowDone <- code
	}()

	linkLine, err := bufio.NewReader(errR).ReadString('\n')
	if err != nil {
		t.Fatalf("read lend_link: %v", err)
	}
	go func() { _, _ = io.Copy(io.Discard, errR) }()
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
		t.Fatalf("parse lend_link: %v", err)
	}

	var seenAdvisory string
	provEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": provState,
		"DEVICE_SLOT_ADB_PORT":  adbPort,
	}
	provCode := Execute(BuildFor("device-slot"), Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "accept"},
		Getenv:  func(k string) string { return provEnv[k] },
		Environ: func() []string { return nil },
		Home:    provState,
		Cwd:     provState,
		ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
			"USB-ML-1": {Serial: "USB-ML-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "17"}},
		}},
		LendPresenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
			seenAdvisory = p.AdvisoryCommand
			return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-ML-1", Rights: lend.RightsDebug, TTL: 2 * time.Minute}, nil
		}),
		Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
	})
	borrowCode := <-borrowDone
	if borrowCode != 0 {
		t.Fatalf("borrow live multiline exited %d, want 0 (out=%q)", borrowCode, callOut.String())
	}
	if provCode != 0 {
		t.Fatalf("provider exited %d, want 0", provCode)
	}
	if !strings.Contains(callOut.String(), "line1\nline2-🚀-"+strings.Repeat("界", 200)+"\n") {
		t.Fatalf("multiline UTF-8 child output corrupted: %q", callOut.String())
	}
	if strings.Contains(seenAdvisory, secretArg) || strings.Contains(seenAdvisory, "printf") {
		t.Fatalf("private/multiline args leaked into AdvisoryCommand: %q", seenAdvisory)
	}
	if seenAdvisory != "sh (4 args)" {
		t.Fatalf("AdvisoryCommand = %q, want %q", seenAdvisory, "sh (4 args)")
	}
}

// S3-3 proof: while Caller is actively waiting on /v1/lend with no peer, either
// a forward wall-clock jump OR a backward wall jump + monotonic expiry cancels
// the in-flight wait promptly and returns typed device_code_expired (exit 4).
func TestBorrowOfferWaitEnforcesSplitWallMonotonicDeadlines(t *testing.T) {
	cases := []struct {
		name      string
		stepClock func(wallMu *sync.Mutex, wallNow *time.Time, monoNs *atomic.Int64)
	}{
		{
			name: "forward_wall_jump_cancels_offer_wait",
			stepClock: func(wallMu *sync.Mutex, wallNow *time.Time, _ *atomic.Int64) {
				wallMu.Lock()
				*wallNow = wallNow.Add(30 * time.Second)
				wallMu.Unlock()
			},
		},
		{
			name: "backward_wall_jump_still_expires_on_monotonic",
			stepClock: func(wallMu *sync.Mutex, wallNow *time.Time, monoNs *atomic.Int64) {
				wallMu.Lock()
				*wallNow = wallNow.Add(-2 * time.Hour)
				wallMu.Unlock()
				monoNs.Add(int64(15 * time.Second))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, brokerURL := startBorrowE2EBroker(t)
			callState := shortCLIStateDir(t, "ds-owait-")

			var (
				wallMu  sync.Mutex
				wallNow = time.Now().UTC()
				monoNs  atomic.Int64
			)
			readWall := func() time.Time {
				wallMu.Lock()
				defer wallMu.Unlock()
				return wallNow
			}
			readMono := func() time.Duration {
				return time.Duration(monoNs.Load())
			}

			linkR, linkW := io.Pipe()
			var outBuf bytes.Buffer
			done := make(chan int, 1)
			go func() {
				code := Execute(BuildFor("device-slot"), Process{
					Argv0:   "device-slot",
					Args:    []string{"--json", "borrow", "--broker", brokerURL, "--offer-ttl", "10s", "--hold"},
					Getenv:  func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": callState}[k] },
					Environ: func() []string { return nil },
					Home:    callState,
					Cwd:     callState,
					Now:     readWall,
					NowMono: readMono,
					Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: linkW},
				})
				_ = linkW.Close()
				done <- code
			}()

			// Wait until /v1/lend wait is open and lend_link has been emitted.
			if _, err := bufio.NewReader(linkR).ReadString('\n'); err != nil {
				t.Fatalf("read lend_link: %v", err)
			}
			go func() { _, _ = io.Copy(io.Discard, linkR) }()

			start := time.Now()
			tc.stepClock(&wallMu, &wallNow, &monoNs)

			var code int
			select {
			case code = <-done:
			case <-time.After(1 * time.Second):
				t.Fatalf("borrow offer wait did not cancel within 1s after split-clock expiry")
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("borrow offer wait took %v after clock trip, want < 500ms", elapsed)
			}
			const wantExit = 3 // exit 3 (auth/approval) for device_code_expired
			if code != wantExit {
				t.Fatalf("borrow exit = %d, want %d (device_code_expired)\nout=%s", code, wantExit, outBuf.String())
			}
			if !strings.Contains(outBuf.String(), `"code":"device_code_expired"`) {
				t.Fatalf("expected device_code_expired JSON envelope, got: %s", outBuf.String())
			}
		})
	}
}

// S3-4 + S3-1 proof for command mode: when the tunnel drops before child exit
// without an authenticated notice, command mode propagates child exit status
// AND emits borrow_ended with cause=disconnected, release_confirmed=false.
// When the owner stops via `lend stop` before child exit, command mode emits
// borrow_ended with cause=owner_revoked (distinct from disconnected, no
// release_confirmed field) while still propagating child exit status.
func TestBorrowCommandModeReportsDisconnectedAndOwnerRevokedDistinctly(t *testing.T) {
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	shortLinkGrace(t)
	runCase := func(t *testing.T, triggerOwnerStop bool) (int, borrowEndedEvent) {
		t.Helper()
		brokerSrv, brokerURL := startBorrowE2EBroker(t)
		adbPort := startBorrowE2EUpstreamADB(t, "USB-CMD-END", "", nil)
		provState := shortCLIStateDir(t, "ds-cmde-p-")
		callState := shortCLIStateDir(t, "ds-cmde-c-")
		if _, err := lend.SaveConfig(provState, lend.Config{
			Version:   lend.ConfigVersion,
			Brokers:   []string{brokerURL},
			MaxTTLSec: 1800,
			Transport: lend.TransportRelay,
		}); err != nil {
			t.Fatal(err)
		}

		readyFile := filepath.Join(callState, "child-ready")
		goFile := filepath.Join(callState, "child-go")
		childScript := filepath.Join(callState, "wait-child.sh")
		body := fmt.Sprintf(`#!/bin/sh
touch "%s"
i=0
while [ ! -f "%s" ] && [ $i -lt 200 ]; do
  sleep 0.02
  i=$((i + 1))
done
exit 9
`, readyFile, goFile)
		if err := os.WriteFile(childScript, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}

		errR, errW := io.Pipe()
		borrowDone := make(chan int, 1)
		go func() {
			defer errW.Close()
			code := Execute(BuildFor("device-slot"), Process{
				Argv0: "device-slot",
				Args:  []string{"borrow", "--broker", brokerURL, "--transport", "relay", "--ttl", "2m", "--", childScript},
				Getenv: func(k string) string {
					return map[string]string{"PATH": os.Getenv("PATH"), "HOME": callState, "DEVICE_SLOT_STATE_DIR": callState}[k]
				},
				Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callState} },
				Home:    callState,
				Cwd:     callState,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: errW},
			})
			borrowDone <- code
		}()

		errReader := bufio.NewReader(errR)
		linkLine, err := errReader.ReadString('\n')
		if err != nil {
			t.Fatalf("read lend_link: %v", err)
		}
		var linkEv lendLinkEvent
		if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil {
			t.Fatalf("parse lend_link: %v", err)
		}

		provEnv := map[string]string{
			"DEVICE_SLOT_STATE_DIR": provState,
			"DEVICE_SLOT_ADB_PORT":  adbPort,
		}
		provDone := make(chan int, 1)
		go func() {
			code := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "accept"},
				Getenv:  func(k string) string { return provEnv[k] },
				Environ: func() []string { return nil },
				Home:    provState,
				Cwd:     provState,
				ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
					"USB-CMD-END": {Serial: "USB-CMD-END", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "17"}},
				}},
				LendPresenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-CMD-END", Rights: lend.RightsDebug, TTL: 2 * time.Minute}, nil
				}),
				Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
			})
			provDone <- code
		}()

		connLine, err := errReader.ReadString('\n')
		if err != nil {
			t.Fatalf("read borrow_connected: %v", err)
		}
		var connEv borrowConnectedEvent
		if err := json.Unmarshal([]byte(connLine), &connEv); err != nil || connEv.Event != "borrow_connected" || connEv.Path != string(tunnel.PathRelay) {
			t.Fatalf("invalid borrow_connected: %v raw=%q", err, connLine)
		}

		// Wait until child has actually started running.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, serr := os.Stat(readyFile); serr == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, serr := os.Stat(readyFile); serr != nil {
			t.Fatalf("child never started: %v", serr)
		}

		if triggerOwnerStop {
			var stopOut bytes.Buffer
			sc := Execute(BuildFor("device-slot"), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "lend", "stop", "USB-CMD-END"},
				Getenv:  func(k string) string { return provEnv[k] },
				Environ: func() []string { return nil },
				Home:    provState,
				Cwd:     provState,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &stopOut, Err: &bytes.Buffer{}},
			})
			if sc != 0 {
				t.Fatalf("lend stop failed (%d): %s", sc, stopOut.String())
			}
			<-provDone
		} else {
			// Abruptly shut down the broker without owner_revoked so the
			// carrier drops; the lease stays in its reconnect window (v0.9.0
			// spec §8), so the provider ends only after its grace.
			_ = brokerSrv.Close(context.Background())
			defer func() { <-provDone }()
		}

		// Give caller's transport watcher a beat to observe EOF before child exits.
		time.Sleep(80 * time.Millisecond)
		if err := os.WriteFile(goFile, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}

		endedLine, err := errReader.ReadString('\n')
		if err != nil {
			t.Fatalf("expected borrow_ended event on stderr, got err=%v", err)
		}
		go func() { _, _ = io.Copy(io.Discard, errR) }()
		var ev borrowEndedEvent
		if err := json.Unmarshal([]byte(endedLine), &ev); err != nil {
			t.Fatalf("parse borrow_ended %q: %v", endedLine, err)
		}
		code := <-borrowDone
		return code, ev
	}

	t.Run("transport_drop_before_child_exit", func(t *testing.T) {
		code, ev := runCase(t, false)
		if code != 9 {
			t.Fatalf("child exit = %d, want 9", code)
		}
		// The child exited while the lease was reconnecting: the Caller
		// released it, and no carrier could confirm the release.
		if ev.Event != "borrow_ended" || ev.Cause != lend.CauseCallerReleased || ev.ReleaseConfirmed == nil || *ev.ReleaseConfirmed {
			t.Fatalf("borrow_ended = %+v, want cause=caller_released release_confirmed=false", ev)
		}
		if ev.CloseReport == nil || ev.CloseReport.Path != tunnel.PathRelay {
			t.Fatalf("borrow_ended missing CloseReport: %+v", ev)
		}
	})

	t.Run("owner_stop_before_child_exit", func(t *testing.T) {
		code, ev := runCase(t, true)
		if code != 9 {
			t.Fatalf("child exit = %d, want 9", code)
		}
		if ev.Event != "borrow_ended" || ev.Cause != lend.CauseOwnerRevoked || ev.ReleaseConfirmed != nil {
			t.Fatalf("borrow_ended = %+v, want cause=owner_revoked release_confirmed=nil", ev)
		}
		if ev.CloseReport == nil || ev.CloseReport.Cause != tunnel.CauseOwnerRevoked || ev.CloseReport.Path != tunnel.PathRelay {
			t.Fatalf("borrow_ended missing owner_revoked CloseReport: %+v", ev)
		}
	})
}
