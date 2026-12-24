package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"github.com/loaful/device-slot/internal/androidhost"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

func execBorrowTestProc(p Process) int {
	return Execute(Build(), p)
}

func envProcess(argv0 string, args []string, home string, envMap map[string]string, streams envelope.Streams) Process {
	envSlice := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}
	return Process{
		Argv0:   argv0,
		Args:    args,
		Home:    home,
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return append([]string(nil), envSlice...) },
		Streams: streams,
	}
}

func TestBorrowRightsViewInteractAndRejectFullDryRun(t *testing.T) {
	home := t.TempDir()
	baseEnv := map[string]string{"HOME": home, "PATH": os.Getenv("PATH")}

	for _, right := range []string{"info", "view", "interact", "debug"} {
		t.Run("accept_"+right, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := execBorrowTestProc(envProcess("device-slot", []string{
				"borrow", "--rights", right, "--hold", "--dry-run",
				"--broker", "https://broker.example/slot", "--json",
			}, home, baseEnv, envelope.Streams{Out: &out, Err: &errOut}))
			if code != 0 {
				t.Fatalf("borrow --rights %s --dry-run exit=%d out=%s err=%s", right, code, out.String(), errOut.String())
			}
			var env map[string]any
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("invalid json: %v (%s)", err, out.String())
			}
			if env["ok"] != true {
				t.Fatalf("expected ok=true for %s, got %s", right, out.String())
			}
			data, _ := env["data"].(map[string]any)
			if data["rights"] != right {
				t.Fatalf("expected data.rights=%q, got %v", right, data["rights"])
			}
		})
	}

	for _, bad := range []string{"full", "admin", "control"} {
		t.Run("reject_"+bad, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := execBorrowTestProc(envProcess("device-slot", []string{
				"borrow", "--rights", bad, "--hold", "--dry-run",
				"--broker", "https://broker.example/slot", "--json",
			}, home, baseEnv, envelope.Streams{Out: &out, Err: &errOut}))
			if code != 2 {
				t.Fatalf("borrow --rights %s exit=%d want 2 (out=%s err=%s)", bad, code, out.String(), errOut.String())
			}
			var env struct {
				OK    bool `json:"ok"`
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("invalid json: %v (%s)", err, out.String())
			}
			if env.OK || env.Error.Code != string(envelope.CodeInvalidInput) {
				t.Fatalf("expected ok=false invalid_input for %s, got %s", bad, out.String())
			}
		})
	}
}

func TestBorrowHoldInteractScreenSockEndToEnd(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	serial := "USB-BRW-SCR1"
	up := startCLIFakeScreenUpstream(t, serial)

	hostHome, err := os.MkdirTemp("/tmp", "ds-hs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-cs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	hostStateDir := filepath.Join(hostHome, "s")
	callerStateDir := filepath.Join(callerHome, "s")

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	outPR, outPW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outPR.Close()

	borrowDone := make(chan int, 1)
	go func() {
		defer pw.Close()
		defer outPW.Close()
		borrowDone <- execBorrowTestProc(envProcess("device-slot", []string{
			"borrow",
			"--broker", brokerURL,
			"--rights", "interact",
			"--transport", "relay",
			"--ttl", "2m",
			"--hold",
			"--json",
		}, callerHome, map[string]string{
			"HOME":                  callerHome,
			"DEVICE_SLOT_STATE_DIR": callerStateDir,
			"PATH":                  os.Getenv("PATH"),
		}, envelope.Streams{Out: outPW, Err: pw}))
	}()

	errScanner := bufio.NewScanner(pr)
	if !errScanner.Scan() {
		t.Fatalf("expected lend_link event on stderr")
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal(errScanner.Bytes(), &linkEv); err != nil {
		t.Fatalf("decode lend_link: %v", err)
	}
	inv, err := lend.ParseInvitationURL(linkEv.DirectURL)
	if err != nil {
		t.Fatalf("ParseInvitationURL: %v", err)
	}

	workerDone := make(chan error, 1)
	go func() {
		_, werr := lend.RunWorker(context.Background(), inv, lend.WorkerConfig{
			OpenLease:         openLease,
			HostDriver:        androidhost.Driver{},
			StateDir:          hostStateDir,
			ConfiguredBrokers: []string{brokerURL},
			MaxTTL:            30 * time.Minute,
			Transport:         lend.TransportRelay,
			DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{
					Serial:      serial,
					State:       "device",
					Model:       "Pixel_Test",
					TransportID: 1,
				}}, nil
			},
			DialUpstream: up.dialer(),
			StartControl: func(stateDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
				return adbadapter.StartControlServer(stateDir, leaseID, fence, onRevoke)
			},
			Presenter: lend.PresenterFunc(func(_ context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
				if prompt.RequestedRights != lend.RightsInteract {
					return lend.ConsentSelection{Action: lend.ActionDeny}, nil
				}
				return lend.ConsentSelection{
					Action: lend.ActionGrant,
					Serial: serial,
					Rights: lend.RightsInteract,
					TTL:    90 * time.Second,
				}, nil
			}),
		})
		workerDone <- werr
	}()

	// Read borrow --hold JSON envelope from stdout.
	outScanner := bufio.NewScanner(outPR)
	if !outScanner.Scan() {
		t.Fatalf("expected borrow --hold envelope on stdout")
	}
	var holdResp struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal(outScanner.Bytes(), &holdResp); err != nil {
		t.Fatalf("decode borrow --hold envelope: %v (%s)", err, outScanner.Text())
	}
	if !holdResp.OK {
		t.Fatalf("borrow --hold not ok: %s", outScanner.Text())
	}
	if holdResp.Data.DeviceSlotScreenSocket == "" {
		t.Fatalf("borrow --rights interact --hold missing device_slot_screen_socket: %+v", holdResp.Data)
	}
	if holdResp.Data.ADBServerSocket != "" {
		t.Fatalf("borrow --rights interact --hold unexpectedly exposed ADBServerSocket %q", holdResp.Data.ADBServerSocket)
	}

	// Verify 0600 screen.sock inside 0500 lease dir.
	fi, err := os.Stat(holdResp.Data.DeviceSlotScreenSocket)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("screen.sock stat = (%v, %v), want 0600", fi, err)
	}
	dfi, err := os.Stat(filepath.Dir(holdResp.Data.DeviceSlotScreenSocket))
	if err != nil || dfi.Mode().Perm() != 0o500 {
		t.Fatalf("lease dir stat = (%v, %v), want 0500", dfi, err)
	}

	// Run `device-slot screen shot --format h264` and `screen tap` via DEVICE_SLOT_SCREEN_SOCKET!
	shotPath := filepath.Join(t.TempDir(), "remote.h264")
	var shotOut, shotErr bytes.Buffer
	shotCode := execBorrowTestProc(envProcess("device-slot", []string{
		"screen", "shot", "-o", shotPath, "--format", "h264", "--json",
	}, callerHome, map[string]string{
		"HOME":                      callerHome,
		"DEVICE_SLOT_SCREEN_SOCKET": holdResp.Data.DeviceSlotScreenSocket,
		"PATH":                      os.Getenv("PATH"),
	}, envelope.Streams{Out: &shotOut, Err: &shotErr}))
	if shotCode != 0 {
		t.Fatalf("remote screen shot failed: code=%d out=%s err=%s", shotCode, shotOut.String(), shotErr.String())
	}
	if rawShot, rerr := os.ReadFile(shotPath); rerr != nil || len(rawShot) == 0 {
		t.Fatalf("remote screen shot file empty or unreadable: len=%d err=%v", len(rawShot), rerr)
	}

	var tapOut, tapErr bytes.Buffer
	tapCode := execBorrowTestProc(envProcess("device-slot", []string{
		"screen", "tap", "540", "1200", "--json",
	}, callerHome, map[string]string{
		"HOME":                      callerHome,
		"DEVICE_SLOT_SCREEN_SOCKET": holdResp.Data.DeviceSlotScreenSocket,
		"PATH":                      os.Getenv("PATH"),
	}, envelope.Streams{Out: &tapOut, Err: &tapErr}))
	if tapCode != 0 {
		t.Fatalf("remote screen tap failed: code=%d out=%s err=%s", tapCode, tapOut.String(), tapErr.String())
	}

	// Release borrow --hold cleanly.
	var relOut, relErr bytes.Buffer
	relCode := execBorrowTestProc(envProcess("device-slot", []string{
		"borrow", "release", "--lease", holdResp.Data.LeaseID, "--json",
	}, callerHome, map[string]string{
		"HOME":                  callerHome,
		"DEVICE_SLOT_STATE_DIR": callerStateDir,
		"PATH":                  os.Getenv("PATH"),
	}, envelope.Streams{Out: &relOut, Err: &relErr}))
	if relCode != 0 {
		t.Fatalf("borrow release failed: code=%d out=%s err=%s", relCode, relOut.String(), relErr.String())
	}

	for errScanner.Scan() {
	}
	if bCode := <-borrowDone; bCode != 0 {
		t.Fatalf("borrow --hold exited %d, want 0", bCode)
	}
	if wErr := <-workerDone; wErr != nil {
		t.Fatalf("lend worker exited with error: %v", wErr)
	}
}

func TestBorrowCommandModeViewAndDebugScreenEnv(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	serial := "USB-BRW-VIEW"
	up := startCLIFakeScreenUpstream(t, serial)

	hostHome, err := os.MkdirTemp("/tmp", "ds-hv-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-cv-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	for _, tc := range []struct {
		rights     lend.Rights
		wantADBEnv bool
	}{
		{rights: lend.RightsView, wantADBEnv: false},
		{rights: lend.RightsDebug, wantADBEnv: true},
	} {
		t.Run(string(tc.rights), func(t *testing.T) {
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pr.Close()

			envOutFile := filepath.Join(t.TempDir(), "env.txt")
			borrowDone := make(chan int, 1)
			var childOut bytes.Buffer
			go func() {
				defer pw.Close()
				borrowDone <- execBorrowTestProc(envProcess("device-slot", []string{
					"borrow",
					"--broker", brokerURL,
					"--rights", string(tc.rights),
					"--transport", "relay",
					"--ttl", "2m",
					"--", "/bin/sh", "-c",
					`printf "ADB=%s\nSCR=%s\nSER=%s\nLEASE=%s\n" "$ADB_SERVER_SOCKET" "$DEVICE_SLOT_SCREEN_SOCKET" "$ANDROID_SERIAL" "$DEVICE_SLOT_LEASE" > "` + envOutFile + `"`,
				}, callerHome, map[string]string{
					"HOME":              callerHome,
					"PATH":              os.Getenv("PATH"),
					"ADB_SERVER_SOCKET": "localfilesystem:/should/be/stripped",
				}, envelope.Streams{Out: &childOut, Err: pw}))
			}()

			errScanner := bufio.NewScanner(pr)
			if !errScanner.Scan() {
				t.Fatalf("expected lend_link event")
			}
			var linkEv lendLinkEvent
			if err := json.Unmarshal(errScanner.Bytes(), &linkEv); err != nil {
				t.Fatal(err)
			}
			inv, err := lend.ParseInvitationURL(linkEv.DirectURL)
			if err != nil {
				t.Fatal(err)
			}

			workerDone := make(chan error, 1)
			go func() {
				_, werr := lend.RunWorker(context.Background(), inv, lend.WorkerConfig{
					OpenLease:         openLease,
					HostDriver:        androidhost.Driver{},
					StateDir:          filepath.Join(hostHome, "s-"+string(tc.rights)),
					ConfiguredBrokers: []string{brokerURL},
					MaxTTL:            30 * time.Minute,
					Transport:         lend.TransportRelay,
					DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
						return []lend.DeviceOption{{Serial: serial, State: "device", TransportID: 1}}, nil
					},
					DialUpstream: up.dialer(),
					StartControl: func(stateDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
						return adbadapter.StartControlServer(stateDir, leaseID, fence, onRevoke)
					},
					Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
						return lend.ConsentSelection{Action: lend.ActionGrant, Serial: serial, Rights: tc.rights, TTL: 60 * time.Second}, nil
					}),
				})
				workerDone <- werr
			}()

			for errScanner.Scan() {
			}
			if bCode := <-borrowDone; bCode != 0 {
				t.Fatalf("borrow --rights %s child exited %d", tc.rights, bCode)
			}
			if wErr := <-workerDone; wErr != nil {
				t.Fatalf("worker err: %v", wErr)
			}

			raw, err := os.ReadFile(envOutFile)
			if err != nil {
				t.Fatal(err)
			}
			got := string(raw)
			var adbLine, scrLine string
			for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
				if v, ok := strings.CutPrefix(line, "ADB="); ok {
					adbLine = v
				}
				if v, ok := strings.CutPrefix(line, "SCR="); ok {
					scrLine = v
				}
			}
			if scrLine == "" || !strings.HasSuffix(scrLine, "/screen.sock") {
				t.Fatalf("%s missing DEVICE_SLOT_SCREEN_SOCKET: %q", tc.rights, got)
			}
			if tc.wantADBEnv {
				if adbLine == "" || !strings.Contains(adbLine, "/adb.sock") {
					t.Fatalf("debug missing ADB_SERVER_SOCKET: %q", got)
				}
				// Both sockets must live in the exact same 0500 lease directory!
				adbDir := filepath.Dir(strings.TrimPrefix(adbLine, "localfilesystem:"))
				scrDir := filepath.Dir(scrLine)
				if adbDir != scrDir {
					t.Fatalf("debug adb.sock dir %q != screen.sock dir %q", adbDir, scrDir)
				}
			} else if adbLine != "" {
				t.Fatalf("%s unexpectedly injected ADB_SERVER_SOCKET=%q", tc.rights, adbLine)
			}
		})
	}
}
