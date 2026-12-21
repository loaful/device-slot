package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/loaful/device-slot/internal/adb"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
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
		p.ADB = fakeLendADBClient{}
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
	// S3-2 Round 2: pulling into an existing 0600 destination MUST preserve 0600.
	privPull := filepath.Join(callerHome, "private-pull.txt")
	if err := os.WriteFile(privPull, []byte("old-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := runIOSCLI(t, "pull", "com.example.cli", "Documents/hello.txt", privPull, "--json"); code != 0 {
		t.Fatalf("ios pull over 0600 = (%d, %s)", code, out)
	}
	if st, err := os.Stat(privPull); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("ios pull over 0600 widened mode: (%#o, %v)", st.Mode().Perm(), err)
	}
	// Verify new pull file respects kernel umask (matches 0666 O_CREATE).
	refFile := filepath.Join(callerHome, "umask-ref.txt")
	rf, err := os.OpenFile(refFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	refSt, _ := rf.Stat()
	_ = rf.Close()
	_ = os.Remove(refFile)
	if pullSt, err := os.Stat(pullFile); err != nil || pullSt.Mode().Perm() != refSt.Mode().Perm() {
		t.Fatalf("new ios pull mode = %#o, want umask-applied %#o (err=%v)", pullSt.Mode().Perm(), refSt.Mode().Perm(), err)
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
			p.ADB = fakeLendADBClient{}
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

// TestS32IOSPullAndLogsOutPreserveExistingFileOnFailure verifies S3-2: a failed
// `device-slot ios pull` or `ios logs -o` never truncates or deletes a
// pre-existing local destination file and leaves no temporary sibling behind.
func TestS32IOSPullAndLogsOutPreserveExistingFileOnFailure(t *testing.T) {
	home := t.TempDir()
	missingSock := filepath.Join(home, "nonexistent-ios.sock")
	pullDest := filepath.Join(home, "existing_pull.txt")
	logsDest := filepath.Join(home, "existing_logs.ndjson")
	if err := os.WriteFile(pullDest, []byte("keep-pull"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logsDest, []byte("keep-logs"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errB bytes.Buffer
	p1 := envProcess("device-slot", []string{"ios", "pull", "com.example.cli", "Documents/a.txt", pullDest, "--json"}, home, map[string]string{
		"HOME":                   home,
		"DEVICE_SLOT_IOS_SOCKET": missingSock,
	}, envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &errB})
	p1.Cwd = home
	if code := execBorrowTestProc(p1); code == 0 {
		t.Fatalf("ios pull against missing sock unexpectedly succeeded: %s", out.String())
	}
	if got, err := os.ReadFile(pullDest); err != nil || string(got) != "keep-pull" {
		t.Fatalf("ios pull clobbered pre-existing file: (%q, %v)", got, err)
	}

	out.Reset()
	errB.Reset()
	p2 := envProcess("device-slot", []string{"ios", "logs", "com.example.cli", "-o", logsDest, "--json"}, home, map[string]string{
		"HOME":                   home,
		"DEVICE_SLOT_IOS_SOCKET": missingSock,
	}, envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &errB})
	p2.Cwd = home
	if code := execBorrowTestProc(p2); code == 0 {
		t.Fatalf("ios logs -o against missing sock unexpectedly succeeded: %s", out.String())
	}
	if got, err := os.ReadFile(logsDest); err != nil || string(got) != "keep-logs" {
		t.Fatalf("ios logs -o clobbered pre-existing file: (%q, %v)", got, err)
	}

	ents, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".device-slot-") {
			t.Fatalf("leftover temp file in %s: %s", home, e.Name())
		}
	}
}

// TestS34AndS35RemoteIOSErrorRedactionAndBootPhaseStreaming verifies:
//   - S3-4: raw xcrun stderr (including raw simulator UDIDs and host paths)
//     never crosses the remote RPC boundary into Caller JSON errors;
//   - S3-5: production lend.RunWorker -> encrypted ctl -> borrow streams
//     closed-enum borrow_boot_phase events from Host to Caller for a shutdown
//     simulator (without leaking raw UDIDs).
func TestS34AndS35RemoteIOSErrorRedactionAndBootPhaseStreaming(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)

	hostHome, err := os.MkdirTemp("/tmp", "ds-s34h-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostHome) })
	callerHome, err := os.MkdirTemp("/tmp", "ds-s34c-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(callerHome) })

	const rawSimUDID = "D0D1D2D3-4444-5555-6666-777788889999"
	simSet := filepath.Join(hostHome, "simset")
	binDir := filepath.Join(hostHome, "bin")
	bootLatch := filepath.Join(hostHome, "boot.go")
	for _, d := range []string{simSet, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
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
{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"%s","name":"iPhone 17 Pro","state":"Shutdown","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}
EOF
      exit 0
      ;;
    bootstatus)
      echo "Monitoring boot status"
      echo "Waiting on data migration"
      echo "Booting simulator"
      echo "Waiting on data migration"
      echo "Booting simulator"
      echo "Waiting on data migration"
      echo "Booting simulator"
      echo "Waiting on data migration"
      echo "Booting simulator"
      while [ ! -f %q ]; do
        sleep 0.02
      done
      echo "Finished"
      exit 0
      ;;
    shutdown)
      exit 0
      ;;
    io)
      echo "FATAL device %s HOST-DIAG-SECRET /Users/provider/private/path" >&2
      exit 1
      ;;
  esac
elif [ "$tool" = "devicectl" ]; then
  echo '{"info":{"outcome":"success"},"result":{"devices":[]}}'
  exit 0
fi
exit 99
`, rawSimUDID, bootLatch, rawSimUDID)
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
		t.Fatal("borrow did not emit lend_link")
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal(errScan.Bytes(), &linkEv); err != nil {
		t.Fatalf("decode lend_link: %v", err)
	}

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
		p.ADB = fakeLendADBClient{}
		p.AllowSyntheticTTY = true
		p.LendPresenter = lend.PresenterFunc(func(_ context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
			d := prompt.Devices[0]
			if !d.RequiresBoot {
				return lend.ConsentSelection{Action: lend.ActionCancel}, fmt.Errorf("expected shutdown simulator with RequiresBoot=true: %+v", d)
			}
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

	// First event after lend_link MUST be borrow_connected.
	if !errScan.Scan() {
		t.Fatal("borrow did not emit borrow_connected")
	}
	if !strings.Contains(errScan.Text(), `"event":"borrow_connected"`) {
		t.Fatalf("expected borrow_connected first, got: %s", errScan.Text())
	}

	// Read borrow --hold JSON envelope from stdout.
	outScan := bufio.NewScanner(borrowOutR)
	if !outScan.Scan() {
		t.Fatal("borrow --hold did not emit hold envelope")
	}
	var holdEnv struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal(outScan.Bytes(), &holdEnv); err != nil {
		t.Fatalf("decode hold JSON: %v", err)
	}

	// S3-5: Stream stderr events and assert migration arrives BEFORE latch
	// release and ready arrives AFTER latch release (production ctl path).
	phaseCh := make(chan string, 16)
	go func() {
		for errScan.Scan() {
			line := errScan.Text()
			if strings.Contains(line, rawSimUDID) {
				phaseCh <- "LEAK:" + line
				return
			}
			var ev struct {
				Event string `json:"event"`
				Phase string `json:"phase"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "borrow_boot_phase" {
				phaseCh <- ev.Phase
			}
		}
		close(phaseCh)
	}()

	var seenPhases []string
	waitForPhase := func(want string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case p, ok := <-phaseCh:
				if !ok {
					t.Fatalf("stderr closed waiting for phase %q (seen %v)", want, seenPhases)
				}
				if strings.HasPrefix(p, "LEAK:") {
					t.Fatalf("stderr event leaked raw iOS UDID: %s", p)
				}
				seenPhases = append(seenPhases, p)
				if p == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for borrow_boot_phase %q (seen %v)", want, seenPhases)
			}
		}
	}
	waitForPhase("migration")
	if err := os.WriteFile(bootLatch, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForPhase("ready")

	// S3-4: Failing `ios screenshot` MUST NOT leak rawSimUDID, HOST-DIAG-SECRET,
	// or provider host paths into Caller JSON error output.
	var shotOut, shotErr bytes.Buffer
	pShot := envProcess("device-slot", []string{"ios", "screenshot", "--json"}, callerHome, map[string]string{
		"HOME":                   callerHome,
		"DEVICE_SLOT_IOS_SOCKET": holdEnv.Data.DeviceSlotIOSSocket,
	}, envelope.Streams{In: strings.NewReader(""), Out: &shotOut, Err: &shotErr})
	pShot.Cwd = callerHome
	if code := execBorrowTestProc(pShot); code == 0 {
		t.Fatalf("expected ios screenshot failure, got 0 (%s)", shotOut.String())
	}
	combined := shotOut.String() + shotErr.String()
	for _, secret := range []string{rawSimUDID, "HOST-DIAG-SECRET", "/Users/provider/private/path"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("Caller ios error leaked %q: %s", secret, combined)
		}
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
}

// TestS36TTYLendPresenterIOSDebugCopyHonest verifies S3-6: TTY consent copy for
// iOS debug grants without WDA describes CLI-only iOS debugging (never ADB
// shell or screen view/input) and shows the macOS host-exec notice only for
// simulators.
func TestS36TTYLendPresenterIOSDebugCopyHonest(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name          string
		dev           lend.DeviceOption
		wantSimNotice bool
	}{
		{
			name: "ios_simulator_debug_cli_only",
			dev: lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindSimulator,
				Serial:         "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
				State:          "shutdown",
				Model:          "iPhone 17 Pro",
				DeviceSet:      "/tmp/sim-set",
				RequiresBoot:   true,
				WDAEligibility: hostcap.WDANotBuilt,
			},
			wantSimNotice: true,
		},
		{
			name: "ios_physical_debug_cli_only",
			dev: lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindPhysical,
				Serial:         "00008140-001122334455",
				State:          "device",
				Model:          "QA iPhone",
				CoreDeviceID:   "CORE-1",
				WDAEligibility: hostcap.WDANotBuilt,
			},
			wantSimNotice: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			lr := newLineReader(strings.NewReader("grant\n"))
			p := newTTYLendPresenter(lr, &errBuf, func() time.Time { return now })
			sel, err := p.Present(context.Background(), lend.ConsentPrompt{
				RID:               "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Broker:            "https://relay.example.com/slot",
				CallerFingerprint: "0123456789abcdef",
				CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
				RequestedRights:   lend.RightsDebug,
				PlatformFilter:    lend.PlatformFilterIOS,
				KindFilter:        lend.KindFilterAny,
				RequestedTTL:      10 * time.Minute,
				MaxGrantTTL:       30 * time.Minute,
				Devices:           []lend.DeviceOption{tc.dev},
			})
			if err != nil || sel.Action != lend.ActionGrant {
				t.Fatalf("Present = (%+v, %v), want grant", sel, err)
			}
			got := errBuf.String()
			if strings.Contains(got, "ADB") {
				t.Fatalf("iOS TTY debug consent mentions ADB:\n%s", got)
			}
			if strings.Contains(got, "screen view/input") {
				t.Fatalf("iOS CLI-only TTY debug consent promises screen view/input:\n%s", got)
			}
			if !strings.Contains(got, "Grant remote iOS CLI debugging on") || !strings.Contains(got, "CLI-only; no live screen stream") {
				t.Fatalf("iOS TTY debug consent missing honest CLI-only wording:\n%s", got)
			}
			hasNotice := strings.Contains(got, "Debug rights let the borrower run programs on this Mac as you")
			if hasNotice != tc.wantSimNotice {
				t.Fatalf("simulator host-exec notice present=%v, want %v:\n%s", hasNotice, tc.wantSimNotice, got)
			}
		})
	}
}

// fakeLendADBClient lists a fixed set of adb devices for lend discovery.
type fakeLendADBClient struct {
	devices map[string]adb.DeviceInfo
}

func (f fakeLendADBClient) FindBinary(func(string) string, string) (string, error) {
	return "/usr/bin/fake-adb", nil
}

func (f fakeLendADBClient) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	out := make(map[string]adb.DeviceInfo, len(f.devices))
	for k, v := range f.devices {
		out[k] = v
	}
	return out, nil
}

func (f fakeLendADBClient) QueryEmulatorAVD(context.Context, string, string, string) string {
	return ""
}
