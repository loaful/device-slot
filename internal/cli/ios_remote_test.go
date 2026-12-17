package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestBorrowAndIOSVerbsEndToEnd exercises the full Caller + Provider CLI path
// for a borrowed iOS simulator:
//   - `borrow --platform ios --kind simulator --rights debug --hold` + `lend accept`
//   - exports DEVICE_SLOT_LEASE, DEVICE_SLOT_PLATFORM=ios, DEVICE_SLOT_DEVICE_KIND=simulator,
//     DEVICE_SLOT_IOS_SOCKET (zero raw UDID, zero ANDROID_SERIAL)
//   - runs `device-slot ios info|apps|install|launch|logs|screenshot|push|pull|terminate|uninstall`
//     strictly over ios.sock
//   - `borrow -- <cmd>` injects iOS lease env and strips cross-platform lease vars.
func TestBorrowAndIOSVerbsEndToEnd(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)

	hostHome, err := os.MkdirTemp("/tmp", "ds-ciosh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-ciosc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	const rawSimUDID = "F1F2F3F4-1111-2222-3333-444455556666"
	simSet := filepath.Join(hostHome, "simset")
	simContainer := filepath.Join(hostHome, "simdata")
	binDir := filepath.Join(hostHome, "bin")
	for _, d := range []string{simSet, filepath.Join(simContainer, "Documents"), binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(simContainer, "Documents", "hello.txt"), []byte("hello-ios"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeXcrun := filepath.Join(binDir, "xcrun")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  shift; shift # --set <dir>
  sub="$1"; shift
  case "$sub" in
    list)
      cat <<'EOF'
{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"%s","name":"iPhone 17 Pro","state":"Booted","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}
EOF
      exit 0
      ;;
    listapps)
      echo '{"com.example.cli":{"CFBundleIdentifier":"com.example.cli","CFBundleDisplayName":"CLIApp","CFBundleVersion":"2.0","ApplicationType":"User"}}'
      exit 0
      ;;
    install|uninstall|terminate)
      exit 0
      ;;
    launch)
      echo "com.example.cli: 8123"
      exit 0
      ;;
    spawn)
      printf '{"eventMessage":"cli-log-ok"}\n'
      exit 0
      ;;
    io)
      printf '\211PNG\r\n\032\nCLISHOT' > "$3"
      exit 0
      ;;
    get_app_container)
      printf '%%s\n' %q
      exit 0
      ;;
  esac
elif [ "$tool" = "devicectl" ]; then
  echo '{"info":{"outcome":"success"},"result":{"devices":[]}}'
  exit 0
fi
exit 99
`, rawSimUDID, simContainer)
	if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	hostStateDir := filepath.Join(hostHome, "s")
	callerStateDir := filepath.Join(callerHome, "s")
	if _, err := lend.SaveConfig(hostStateDir, lend.Config{
		Version:   1,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}

	// Start Caller: borrow --platform ios --kind simulator --rights debug --transport relay --hold --json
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
			"borrow", "--broker", brokerURL,
			"--platform", "ios", "--kind", "simulator",
			"--rights", "debug", "--transport", "relay",
			"--ttl", "2m", "--hold", "--json",
		}, callerHome, map[string]string{
			"HOME":                  callerHome,
			"DEVICE_SLOT_STATE_DIR": callerStateDir,
		}, envelope.Streams{In: strings.NewReader(""), Out: borrowOutW, Err: borrowErrW}))
	}()

	errScan := bufio.NewScanner(borrowErrR)
	if !errScan.Scan() {
		t.Fatalf("borrow did not emit lend_link")
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal(errScan.Bytes(), &linkEv); err != nil {
		t.Fatalf("decode lend_link: %v (%s)", err, errScan.Text())
	}

	// Start Provider: lend accept with fake xcrun + fake empty ADB.
	lendDone := make(chan int, 1)
	var lendOut, lendErr bytes.Buffer
	go func() {
		p := envProcess("device-slot", []string{"lend", "accept", "--json"}, hostHome, map[string]string{
			"HOME":                      hostHome,
			"PATH":                      binDir + ":/usr/bin:/bin",
			"DEVICE_SLOT_STATE_DIR":     hostStateDir,
			"DEVICE_SLOT_SIMULATOR_SET": simSet,
		}, envelope.Streams{
			In:  strings.NewReader(linkEv.DirectURL + "\n"),
			Out: &lendOut,
			Err: &lendErr,
		})
		p.ADB = fakeShareADBClient{}
		p.AllowSyntheticTTY = true
		p.LendPresenter = lend.PresenterFunc(func(_ context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
			if len(prompt.Devices) != 1 || prompt.Devices[0].Serial != rawSimUDID {
				return lend.ConsentSelection{Action: lend.ActionCancel}, fmt.Errorf("unexpected picker devices: %+v", prompt.Devices)
			}
			d := prompt.Devices[0]
			return lend.ConsentSelection{
				Action:         lend.ActionGrant,
				Serial:         d.Serial,
				Platform:       d.Platform,
				DeviceKind:     d.DeviceKind,
				DeviceSet:      d.DeviceSet,
				WDAEligibility: d.WDAEligibility,
				Rights:         lend.RightsDebug,
				TTL:            time.Minute,
			}, nil
		})
		lendDone <- execBorrowTestProc(p)
	}()

	// Wait for borrow_connected event and verify raw UDID is NEVER emitted!
	if !errScan.Scan() {
		t.Fatalf("borrow did not emit borrow_connected")
	}
	connLine := errScan.Text()
	if strings.Contains(connLine, rawSimUDID) {
		t.Fatalf("borrow_connected leaked raw iOS UDID: %s", connLine)
	}

	// Read borrow --hold JSON envelope from stdout.
	outScan := bufio.NewScanner(borrowOutR)
	if !outScan.Scan() {
		t.Fatalf("borrow --hold did not emit hold envelope")
	}
	holdRaw := outScan.Text()
	if strings.Contains(holdRaw, rawSimUDID) {
		t.Fatalf("borrow --hold stdout leaked raw iOS UDID: %s", holdRaw)
	}
	var holdEnv struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal([]byte(holdRaw), &holdEnv); err != nil {
		t.Fatalf("decode hold JSON: %v (%s)", err, holdRaw)
	}
	if !holdEnv.OK || holdEnv.Data.Platform != tunnel.PlatformIOS || holdEnv.Data.DeviceKind != tunnel.DeviceKindSimulator {
		t.Fatalf("unexpected hold info: %+v", holdEnv.Data)
	}
	if holdEnv.Data.DeviceSlotIOSSocket == "" || holdEnv.Data.AndroidSerial != "" {
		t.Fatalf("expected ios socket and empty android_serial: %+v", holdEnv.Data)
	}

	runIOSCLI := func(t *testing.T, args ...string) (int, string) {
		t.Helper()
		var out, errB bytes.Buffer
		p := envProcess("device-slot", append([]string{"ios"}, args...), callerHome, map[string]string{
			"HOME":                   callerHome,
			"DEVICE_SLOT_IOS_SOCKET": holdEnv.Data.DeviceSlotIOSSocket,
		}, envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &errB})
		p.Cwd = callerHome
		code := execBorrowTestProc(p)
		return code, out.String()
	}

	// Run all 10 `device-slot ios` CLI verbs against ios.sock!
	if code, out := runIOSCLI(t, "info", "--json"); code != 0 || !strings.Contains(out, `"platform":"ios"`) || strings.Contains(out, rawSimUDID) {
		t.Fatalf("ios info = (%d, %s)", code, out)
	}
	if code, out := runIOSCLI(t, "apps", "--json"); code != 0 || !strings.Contains(out, `"com.example.cli"`) {
		t.Fatalf("ios apps = (%d, %s)", code, out)
	}
	// Create a local .app directory to test `ios install <dir.app>` auto-tar packing!
	sampleAppDir := filepath.Join(callerHome, "Demo.app")
	if err := os.MkdirAll(sampleAppDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sampleAppDir, "Info.plist"), []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runIOSCLI(t, "install", sampleAppDir, "--json"); code != 0 || !strings.Contains(out, `"installed":true`) {
		t.Fatalf("ios install = (%d, %s)", code, out)
	}
	if code, out := runIOSCLI(t, "launch", "com.example.cli", "--json"); code != 0 || !strings.Contains(out, `"pid":8123`) {
		t.Fatalf("ios launch = (%d, %s)", code, out)
	}
	logOutFile := filepath.Join(callerHome, "app.ndjson")
	if code, out := runIOSCLI(t, "logs", "com.example.cli", "--duration", "2s", "-o", logOutFile, "--json"); code != 0 {
		t.Fatalf("ios logs = (%d, %s)", code, out)
	}
	if logBytes, err := os.ReadFile(logOutFile); err != nil || !strings.Contains(string(logBytes), "cli-log-ok") {
		t.Fatalf("ios logs file = (%q, %v)", logBytes, err)
	}
	shotFile := filepath.Join(callerHome, "shot.png")
	if code, out := runIOSCLI(t, "screenshot", "-o", shotFile, "--json"); code != 0 || !strings.Contains(out, `"media_type":"image/png"`) {
		t.Fatalf("ios screenshot = (%d, %s)", code, out)
	}
	if shotBytes, err := os.ReadFile(shotFile); err != nil || !bytes.Contains(shotBytes, []byte("CLISHOT")) {
		t.Fatalf("ios screenshot file = (%q, %v)", shotBytes, err)
	}
	pullFile := filepath.Join(callerHome, "pulled.txt")
	if code, out := runIOSCLI(t, "pull", "com.example.cli", "Documents/hello.txt", pullFile, "--json"); code != 0 {
		t.Fatalf("ios pull = (%d, %s)", code, out)
	}
	if got, err := os.ReadFile(pullFile); err != nil || string(got) != "hello-ios" {
		t.Fatalf("pulled file = (%q, %v)", got, err)
	}
	pushSrc := filepath.Join(callerHome, "upload.txt")
	if err := os.WriteFile(pushSrc, []byte("uploaded-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runIOSCLI(t, "push", "com.example.cli", pushSrc, "Documents/upload.txt", "--json"); code != 0 {
		t.Fatalf("ios push = (%d, %s)", code, out)
	}
	if got, err := os.ReadFile(filepath.Join(simContainer, "Documents", "upload.txt")); err != nil || string(got) != "uploaded-ok" {
		t.Fatalf("pushed container file = (%q, %v)", got, err)
	}
	if code, out := runIOSCLI(t, "terminate", "com.example.cli", "--json"); code != 0 || !strings.Contains(out, `"terminated":true`) {
		t.Fatalf("ios terminate = (%d, %s)", code, out)
	}
	if code, out := runIOSCLI(t, "uninstall", "com.example.cli", "--json"); code != 0 || !strings.Contains(out, `"uninstalled":true`) {
		t.Fatalf("ios uninstall = (%d, %s)", code, out)
	}

	// Release borrow --hold cleanly.
	var relOut, relErr bytes.Buffer
	relCode := execBorrowTestProc(envProcess("device-slot", []string{
		"borrow", "release", "--lease", holdEnv.Data.LeaseID, "--json",
	}, callerHome, map[string]string{
		"HOME":                  callerHome,
		"DEVICE_SLOT_STATE_DIR": callerStateDir,
	}, envelope.Streams{In: strings.NewReader(""), Out: &relOut, Err: &relErr}))
	if relCode != 0 {
		t.Fatalf("borrow release = %d out=%s err=%s", relCode, relOut.String(), relErr.String())
	}

	if bc := <-borrowDone; bc != 0 {
		t.Fatalf("borrow exit = %d", bc)
	}
	if lc := <-lendDone; lc != 0 {
		t.Fatalf("lend accept exit = %d out=%s err=%s", lc, lendOut.String(), lendErr.String())
	}

	// Verify command mode (`borrow -- <cmd>`) injects DEVICE_SLOT_PLATFORM=ios,
	// DEVICE_SLOT_DEVICE_KIND=simulator, DEVICE_SLOT_IOS_SOCKET, DEVICE_SLOT_LEASE
	// and scrubs ANDROID_SERIAL/SIMULATOR_UDID/IOS_DEVICE_ID/IOS_DEVICE_UDID.
	t.Run("command_mode_injects_ios_env_and_scrubs_cross_platform", func(t *testing.T) {
		var cmdOut, cmdErr bytes.Buffer
		errR2, errW2, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer errR2.Close()

		cmdDone := make(chan int, 1)
		go func() {
			defer errW2.Close()
			cmdDone <- execBorrowTestProc(envProcess("device-slot", []string{
				"borrow", "--broker", brokerURL,
				"--platform", "ios", "--kind", "simulator",
				"--rights", "info", "--transport", "relay",
				"--ttl", "1m", "--", "/bin/sh", "-c",
				`printf 'PLAT=%s KIND=%s SOCK=%s LEASE=%s ADB=%s SIM=%s ID=%s UDID=%s\n' "$DEVICE_SLOT_PLATFORM" "$DEVICE_SLOT_DEVICE_KIND" "$DEVICE_SLOT_IOS_SOCKET" "$DEVICE_SLOT_LEASE" "${ANDROID_SERIAL:-}" "${SIMULATOR_UDID:-}" "${IOS_DEVICE_ID:-}" "${IOS_DEVICE_UDID:-}"`,
			}, callerHome, map[string]string{
				"HOME":                  callerHome,
				"PATH":                  "/usr/bin:/bin",
				"DEVICE_SLOT_STATE_DIR": callerStateDir,
				"ANDROID_SERIAL":        "stale-android",
				"SIMULATOR_UDID":        "stale-sim",
				"IOS_DEVICE_ID":         "stale-id",
				"IOS_DEVICE_UDID":       "stale-udid",
			}, envelope.Streams{In: strings.NewReader(""), Out: &cmdOut, Err: errW2}))
		}()

		sc2 := bufio.NewScanner(errR2)
		if !sc2.Scan() {
			t.Fatal("borrow cmd mode did not emit lend_link")
		}
		var ev2 lendLinkEvent
		if err := json.Unmarshal(sc2.Bytes(), &ev2); err != nil {
			t.Fatal(err)
		}

		lendDone2 := make(chan int, 1)
		go func() {
			p := envProcess("device-slot", []string{"lend", "accept", "--json"}, hostHome, map[string]string{
				"HOME":                      hostHome,
				"PATH":                      binDir + ":/usr/bin:/bin",
				"DEVICE_SLOT_STATE_DIR":     hostStateDir,
				"DEVICE_SLOT_SIMULATOR_SET": simSet,
			}, envelope.Streams{In: strings.NewReader(ev2.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &cmdErr})
			p.ADB = fakeShareADBClient{}
			p.AllowSyntheticTTY = true
			p.LendPresenter = lend.PresenterFunc(func(_ context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
				d := prompt.Devices[0]
				return lend.ConsentSelection{
					Action:         lend.ActionGrant,
					Serial:         d.Serial,
					Platform:       d.Platform,
					DeviceKind:     d.DeviceKind,
					DeviceSet:      d.DeviceSet,
					WDAEligibility: d.WDAEligibility,
					Rights:         lend.RightsInfo,
					TTL:            time.Minute,
				}, nil
			})
			lendDone2 <- execBorrowTestProc(p)
		}()

		if code := <-cmdDone; code != 0 {
			t.Fatalf("borrow -- <cmd> exit = %d out=%q err=%q", code, cmdOut.String(), cmdErr.String())
		}
		if lc := <-lendDone2; lc != 0 {
			t.Fatalf("lend accept exit = %d err=%q", lc, cmdErr.String())
		}
		got := cmdOut.String()
		if strings.Contains(got, rawSimUDID) {
			t.Fatalf("child env leaked raw iOS UDID: %q", got)
		}
		if !strings.Contains(got, "PLAT=ios KIND=simulator SOCK=/tmp/") || !strings.Contains(got, "ADB= SIM= ID= UDID=") {
			t.Fatalf("unexpected child env output: %q", got)
		}
	})
}
