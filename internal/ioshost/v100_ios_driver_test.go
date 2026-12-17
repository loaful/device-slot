package ioshost_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func startIOSTestBroker(t *testing.T) string {
	t.Helper()
	b, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(func() {
		srv.Close()
		_ = b.Close(context.Background())
	})
	return srv.URL + "/slot"
}

func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startIOSTestControl(stateDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
	return adbadapter.StartControlServer(stateDir, leaseID, fence, onRevoke)
}

type fakeDiscoveryIOSClient struct {
	sims map[string]ios.SimulatorInfo
	phys map[string]ios.PhysicalDeviceInfo
}

func (f fakeDiscoveryIOSClient) FindXcrun(func(string) string) (string, error) {
	return "/usr/bin/fake-xcrun", nil
}
func (f fakeDiscoveryIOSClient) ListSimulators(context.Context, string, string) (map[string]ios.SimulatorInfo, error) {
	return f.sims, nil
}
func (f fakeDiscoveryIOSClient) ListPhysicalDevices(context.Context, string) (map[string]ios.PhysicalDeviceInfo, error) {
	return f.phys, nil
}

// TestIOSHostDiscoverOrderAndEligibility verifies spec §2.2 discovery ordering:
// booted simulators first, shutdown simulators marked RequiresBoot=true next,
// physical devices after; WDA eligibility defaults to not_built (or
// developer_mode_off for unauthorized physical devices).
func TestIOSHostDiscoverOrderAndEligibility(t *testing.T) {
	d := ioshost.Discoverer{
		DeviceSet: "/tmp/sim-set",
		Client: fakeDiscoveryIOSClient{
			sims: map[string]ios.SimulatorInfo{
				"SIM-SHUTDOWN": {UDID: "SIM-SHUTDOWN", Name: "iPhone 17", State: "Shutdown", Available: true, Runtime: "com.apple.CoreSimulator.SimRuntime.iOS-27-0", DeviceSet: "/tmp/sim-set"},
				"SIM-BOOTED":   {UDID: "SIM-BOOTED", Name: "iPhone 17 Pro", State: "Booted", Available: true, Runtime: "com.apple.CoreSimulator.SimRuntime.iOS-27-0", DeviceSet: "/tmp/sim-set"},
				"SIM-UNAVAIL":  {UDID: "SIM-UNAVAIL", Name: "Old", State: "Shutdown", Available: false, Runtime: "com.apple.CoreSimulator.SimRuntime.iOS-26-0", DeviceSet: "/tmp/sim-set"},
			},
			phys: map[string]ios.PhysicalDeviceInfo{
				"CORE-1": {Identifier: "CORE-1", UDID: "00008140-0001", Name: "QA iPhone", PairingState: "paired", TunnelState: "connected", DeveloperMode: "enabled"},
				"CORE-2": {Identifier: "CORE-2", UDID: "00008140-0002", Name: "Locked Dev", PairingState: "paired", TunnelState: "connected", DeveloperMode: "disabled"},
			},
		},
	}

	got, err := d.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 devices, got %d: %+v", len(got), got)
	}
	if got[0].Serial != "SIM-BOOTED" || got[0].State != "booted" || got[0].RequiresBoot || got[0].OSVersion != "iOS 27.0" || got[0].WDAEligibility != hostcap.WDANotBuilt {
		t.Fatalf("got[0] = %+v, want booted simulator first", got[0])
	}
	if got[1].Serial != "SIM-SHUTDOWN" || got[1].State != "shutdown" || !got[1].RequiresBoot || got[1].WDAEligibility != hostcap.WDANotBuilt {
		t.Fatalf("got[1] = %+v, want shutdown simulator with RequiresBoot=true", got[1])
	}
	if got[2].Serial != "00008140-0002" || got[2].State != "unauthorized" || got[2].WDAEligibility != hostcap.WDADeveloperModeOff {
		t.Fatalf("got[2] = %+v, want unauthorized physical with developer_mode_off", got[2])
	}
	if got[3].Serial != "00008140-0001" || got[3].State != "device" || got[3].CoreDeviceID != "CORE-1" || got[3].WDAEligibility != hostcap.WDANotBuilt {
		t.Fatalf("got[3] = %+v, want ready physical device", got[3])
	}

	// Missing xcrun returns nil, nil gracefully (Linux hosts).
	empty, err := (ioshost.Discoverer{
		Getenv: func(string) string { return "" },
	}).Discover(context.Background())
	if err != nil || len(empty) != 0 {
		t.Fatalf("missing xcrun Discover = (%+v, %v), want nil, nil", empty, err)
	}
}

// TestIOSHostEndToEndCapIOSAndOwnerStop exercises the complete Layer 2 + Layer 3
// remote iOS stack (lend.RunWorker + ioshost.Driver + ioscap.HostSession +
// ioscap.RemoteSession + 0600 ios.sock inside 0500 dir) over a fake xcrun:
//   - shutdown simulator boot-on-grant + shutdown-only-if-booted on Close;
//   - all 10 cap/ios verbs through ios.sock (zero raw UDID in info);
//   - cap/info-only grant allows info and refuses cap/ios ops (guard_refused);
//   - Owner Stop during a blocked install kills & joins the child process group
//     inside <= 500 ms with zero post-barrier deliveries and monotonic fence.
func TestIOSHostEndToEndCapIOSAndOwnerStop(t *testing.T) {
	brokerURL := startIOSTestBroker(t)
	tmp := shortTempDir(t, "ds-ih-e2e-")
	simContainer := filepath.Join(tmp, "container")
	if err := os.MkdirAll(filepath.Join(simContainer, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(simContainer, "Documents", "seed.txt"), []byte("seed-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	const (
		simUDID = "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
		simSet  = "/tmp/ds-e2e-simset"
	)
	shutdownLog := filepath.Join(tmp, "shutdown.log")
	blockFlagFile := filepath.Join(tmp, "block_install")
	blockPIDFile := filepath.Join(tmp, "block.pid")
	blockReadyFile := filepath.Join(tmp, "block.ready")

	fakeXcrun := filepath.Join(tmp, "xcrun")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  shift; shift # --set <dir>
  sub="$1"; shift
  case "$sub" in
    bootstatus)
      echo "Booting simulator"
      echo "Finished"
      exit 0
      ;;
    shutdown)
      echo "shutdown:$*" >> %q
      exit 0
      ;;
    list)
      cat <<'EOF'
{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"%s","name":"iPhone 17 Pro","state":"Booted","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}
EOF
      exit 0
      ;;
    listapps)
      echo '{"com.example.probe":{"CFBundleIdentifier":"com.example.probe","CFBundleDisplayName":"Probe","CFBundleVersion":"1.0","ApplicationType":"User"}}'
      exit 0
      ;;
    install)
      if [ -f %q ]; then
        echo "$$" > %q
        sleep 60 &
        touch %q
        wait
      fi
      exit 0
      ;;
    uninstall|terminate)
      exit 0
      ;;
    launch)
      echo "com.example.probe: 5432"
      exit 0
      ;;
    spawn)
      printf '{"eventMessage":"e2e-log-line"}\n'
      exit 0
      ;;
    io)
      printf '\211PNG\r\n\032\nE2ESHOT' > "$3"
      exit 0
      ;;
    get_app_container)
      printf '%%s\n' %q
      exit 0
      ;;
  esac
fi
exit 99
`, shutdownLog, simUDID, blockFlagFile, blockPIDFile, blockReadyFile, simContainer)
	if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	makeSampleAppTar := func() []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "Probe.app/", Typeflag: tar.TypeDir, Mode: 0o755})
		body := []byte("<plist/>")
		_ = tw.WriteHeader(&tar.Header{Name: "Probe.app/Info.plist", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write(body)
		_ = tw.Close()
		return buf.Bytes()
	}

	runSession := func(t *testing.T, stateDir string, rights lend.Rights, requiresBoot bool) (
		client *ioscap.LocalClient,
		sockPath string,
		leaseID string,
		fence uint64,
		remoteSess *ioscap.RemoteSession,
		workerDone chan error,
		cleanup func(),
	) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		now := time.Now().UTC()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(sec, rights, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:      lend.PlatformFilterIOS,
			Kind:          lend.KindFilterSimulator,
			RequireScreen: false,
			Transport:     lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		type callerBoot struct {
			res *lend.BootstrapResult
			err error
		}
		bootCh := make(chan callerBoot, 1)
		go func() {
			r, berr := offer.WaitForGrantWithSignaling(ctx, nil)
			bootCh <- callerBoot{res: r, err: berr}
		}()
		<-waiting

		state := "booted"
		if requiresBoot {
			state = "shutdown"
		}
		wDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{Environ: []string{"PATH=/usr/bin:/bin"}},
					XcrunPath: fakeXcrun,
				},
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
					return []lend.DeviceOption{{
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						Serial:         simUDID,
						State:          state,
						Model:          "iPhone 17 Pro",
						OSVersion:      "iOS 27.0",
						DeviceSet:      simSet,
						RequiresBoot:   requiresBoot,
						WDAEligibility: hostcap.WDANotBuilt,
					}}, nil
				},
				StartControl: startIOSTestControl,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      simSet,
						WDAEligibility: hostcap.WDANotBuilt,
						Rights:         rights,
						TTL:            time.Minute,
					}, nil
				}),
			})
			wDone <- werr
		}()

		cb := <-bootCh
		if cb.err != nil {
			cancel()
			t.Fatalf("WaitForGrantWithSignaling: %v", cb.err)
		}
		defer cb.res.Signaling.Close()
		tk := cb.res.Grant.Ticket
		dl := tunnel.NewDualDeadline(tk.LeaseID, time.Unix(tk.ExpiresAtUnix, 0).UTC(), 2*time.Minute, nil, nil)
		dataDialer, err := lend.NewLendDataDialer(brokerURL, cb.res.Grant.DataRouteID, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:       cb.res,
			Secret:     sec,
			DataDialer: dataDialer,
			LeaseDL:    dl,
			CtlDL:      dl.WithGrace(tunnel.DefaultCtlTerminalGrace),
		})
		if err != nil {
			cancel()
			t.Fatalf("NegotiateCallerSession: %v", err)
		}
		rs := ioscap.NewRemoteSessionWithOptions(tk, callerSess, ioscap.RemoteSessionOptions{})
		sockRoot := shortTempDir(t, "ds-ios-sock-")
		localSrv, err := ioscap.StartLocalServer(ioscap.LocalServerConfig{
			Session:  rs,
			StateDir: sockRoot,
			LeaseID:  tk.LeaseID,
		})
		if err != nil {
			_ = rs.Close()
			cancel()
			t.Fatalf("StartLocalServer: %v", err)
		}
		// Verify 0600 socket inside 0500 lease dir!
		sockInfo, err := os.Stat(localSrv.SocketPath())
		if err != nil || sockInfo.Mode().Perm() != 0o600 {
			t.Fatalf("ios.sock mode = %v (%v), want 0600", sockInfo.Mode().Perm(), err)
		}
		dirInfo, err := os.Stat(filepath.Dir(localSrv.SocketPath()))
		if err != nil || dirInfo.Mode().Perm() != 0o500 {
			t.Fatalf("ios lease dir mode = %v (%v), want 0500", dirInfo.Mode().Perm(), err)
		}
		return ioscap.NewLocalClient(localSrv.SocketPath()), localSrv.SocketPath(), tk.LeaseID, tk.Fence, rs, wDone, func() {
			_ = localSrv.Close()
			_ = rs.Close()
			cancel()
		}
	}

	// 1. Full cap/ios debug session with boot-on-grant -> exercises all 10 ops + shutdown on Close.
	t.Run("debug_all_10_ops_boot_and_shutdown", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-ih-s1-")
		_ = os.Remove(shutdownLog)
		cli, _, _, fence, rs, wDone, clean := runSession(t, stateDir, lend.RightsDebug, true)
		defer clean()
		if fence != 1 {
			t.Fatalf("fence = %d, want 1", fence)
		}
		ctx := context.Background()
		info, err := cli.Info(ctx)
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		infoJSON, _ := json.Marshal(info)
		if strings.Contains(string(infoJSON), simUDID) {
			t.Fatalf("ios info leaked raw UDID: %s", infoJSON)
		}
		if apps, err := cli.Apps(ctx); err != nil || len(apps) != 1 || apps[0].BundleID != "com.example.probe" {
			t.Fatalf("Apps = (%+v, %v)", apps, err)
		}
		if err := cli.Install(ctx, ioscap.ArchiveFormatTar, bytes.NewReader(makeSampleAppTar())); err != nil {
			t.Fatalf("Install: %v", err)
		}
		if pid, err := cli.Launch(ctx, ioscap.Request{BundleID: "com.example.probe"}, nil); err != nil || pid != 5432 {
			t.Fatalf("Launch = (%d, %v)", pid, err)
		}
		var logBuf bytes.Buffer
		if err := cli.Logs(ctx, ioscap.Request{BundleID: "com.example.probe", DurationMS: 2000, MaxBytes: 4096}, &logBuf); err != nil || !strings.Contains(logBuf.String(), "e2e-log-line") {
			t.Fatalf("Logs = (%q, %v)", logBuf.String(), err)
		}
		if png, err := cli.Screenshot(ctx); err != nil || !bytes.Contains(png, []byte("E2ESHOT")) {
			t.Fatalf("Screenshot = (%d, %v)", len(png), err)
		}
		var pulled bytes.Buffer
		if n, err := cli.Pull(ctx, "com.example.probe", "Documents/seed.txt", &pulled); err != nil || n != 9 || pulled.String() != "seed-data" {
			t.Fatalf("Pull = (%d, %q, %v)", n, pulled.String(), err)
		}
		if n, err := cli.Push(ctx, "com.example.probe", "Documents/new.txt", strings.NewReader("pushed-val")); err != nil || n != 10 {
			t.Fatalf("Push = (%d, %v)", n, err)
		}
		if err := cli.Terminate(ctx, "com.example.probe"); err != nil {
			t.Fatalf("Terminate: %v", err)
		}
		if err := cli.Uninstall(ctx, "com.example.probe"); err != nil {
			t.Fatalf("Uninstall: %v", err)
		}
		_ = rs.NotifyCallerReleased(ctx, "done")
		clean()
		if werr := <-wDone; werr != nil {
			t.Fatalf("worker err: %v", werr)
		}
		// Because RequiresBoot=true, shutdown MUST have run!
		if raw, err := os.ReadFile(shutdownLog); err != nil || !strings.Contains(string(raw), simUDID) {
			t.Fatalf("expected simulator shutdown after boot-on-grant, log=(%q, %v)", raw, err)
		}
		// Verify audit + history redacted raw UDID!
		hist, _ := os.ReadFile(lend.HistoryPath(stateDir))
		aud, _ := os.ReadFile(store.AuditLogPath(stateDir))
		if strings.Contains(string(hist), simUDID) || strings.Contains(string(aud), simUDID) {
			t.Fatalf("history or audit leaked raw iOS UDID")
		}
	})

	// 2. cap/info-only grant: allows Info, refuses Apps/Install; already-booted simulator NOT shut down.
	t.Run("info_only_refuses_cap_ios_and_preserves_prebooted_sim", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-ih-s2-")
		_ = os.Remove(shutdownLog)
		cli, _, _, _, rs, wDone, clean := runSession(t, stateDir, lend.RightsInfo, false)
		defer clean()
		ctx := context.Background()
		if _, err := cli.Info(ctx); err != nil {
			t.Fatalf("info under cap/info failed: %v", err)
		}
		if _, err := cli.Apps(ctx); envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Fatalf("apps under cap/info = %v, want guard_refused", err)
		}
		if err := cli.Uninstall(ctx, "com.example.probe"); envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Fatalf("uninstall under cap/info = %v, want guard_refused", err)
		}
		_ = rs.NotifyCallerReleased(ctx, "done")
		clean()
		if werr := <-wDone; werr != nil {
			t.Fatalf("worker err: %v", werr)
		}
		if _, err := os.Stat(shutdownLog); !os.IsNotExist(err) {
			t.Fatalf("pre-booted simulator was unexpectedly shut down")
		}
	})

	// 3. Owner Stop during blocked device-writing child: <= 500 ms, child dead, monotonic fence!
	t.Run("owner_stop_kills_blocked_child_within_500ms", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-ih-s3-")
		if err := os.WriteFile(blockFlagFile, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(blockFlagFile)
		_ = os.Remove(blockPIDFile)
		_ = os.Remove(blockReadyFile)

		cli, _, leaseID, fence, _, wDone, clean := runSession(t, stateDir, lend.RightsDebug, false)
		defer clean()

		installErrCh := make(chan error, 1)
		go func() {
			installErrCh <- cli.Install(context.Background(), ioscap.ArchiveFormatTar, bytes.NewReader(makeSampleAppTar()))
		}()

		waitDead := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(blockReadyFile); err == nil {
				break
			}
			if time.Now().After(waitDead) {
				t.Fatal("blocked install xcrun did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
		rawPID, err := os.ReadFile(blockPIDFile)
		if err != nil {
			t.Fatal(err)
		}
		blockedPID, _ := strconv.Atoi(strings.TrimSpace(string(rawPID)))

		stopStart := time.Now()
		if err := adbadapter.RequestControlRevoke(context.Background(), stateDir, leaseID, fence, envelope.CodePreempted); err != nil {
			t.Fatalf("RequestControlRevoke: %v", err)
		}
		stopElapsed := time.Since(stopStart)
		if stopElapsed > 500*time.Millisecond {
			t.Fatalf("Owner Stop took %s, want <= 500ms", stopElapsed)
		}
		if err := unix.Kill(blockedPID, 0); err != unix.ESRCH {
			t.Fatalf("blocked install pid %d still alive after Owner Stop returned: %v", blockedPID, err)
		}
		if err := <-installErrCh; err == nil {
			t.Fatalf("blocked install unexpectedly succeeded after Owner Stop")
		}
		if werr := <-wDone; werr != nil {
			t.Fatalf("worker err after Owner Stop: %v", werr)
		}
		if f, _ := store.ReadFence(stateDir, simUDID); f != fence {
			t.Fatalf("persisted fence = %d, want %d", f, fence)
		}
	})
}

// TestV100MatrixI1RealSimulator executes Matrix Row I1 against a REAL installed
// CoreSimulator runtime inside a throwaway /tmp/ds-sim-i1-* device set (never
// touching the user's default CoreSimulator set). Gated by DEVICE_SLOT_RUN_SIMULATOR=1.
func TestV100MatrixI1RealSimulator(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_SIMULATOR") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_SIMULATOR=1 to run real CoreSimulator Matrix Row I1")
	}
	xcrunPath, err := exec.LookPath("xcrun")
	if err != nil {
		t.Skip("xcrun not found on PATH")
	}

	// Pick an installed available iOS runtime and supported iPhone device type.
	rtOut, err := exec.Command(xcrunPath, "simctl", "list", "runtimes", "-j").Output()
	if err != nil {
		t.Fatalf("simctl list runtimes: %v", err)
	}
	var rtDoc struct {
		Runtimes []struct {
			Identifier           string `json:"identifier"`
			Name                 string `json:"name"`
			Version              string `json:"version"`
			IsAvailable          bool   `json:"isAvailable"`
			SupportedDeviceTypes []struct {
				Identifier string `json:"identifier"`
				Name       string `json:"name"`
			} `json:"supportedDeviceTypes"`
		} `json:"runtimes"`
	}
	if err := json.Unmarshal(rtOut, &rtDoc); err != nil {
		t.Fatalf("parse runtimes: %v", err)
	}
	var runtimeID, runtimeName, devTypeID string
	for _, rt := range rtDoc.Runtimes {
		if !rt.IsAvailable || !strings.Contains(rt.Identifier, "SimRuntime.iOS") {
			continue
		}
		for _, dt := range rt.SupportedDeviceTypes {
			if strings.Contains(dt.Identifier, "iPhone") {
				runtimeID = rt.Identifier
				runtimeName = rt.Name
				devTypeID = dt.Identifier
				break
			}
		}
		if runtimeID != "" {
			break
		}
	}
	if runtimeID == "" {
		t.Skip("no available iOS CoreSimulator runtime installed")
	}
	t.Logf("I1 using runtime %s (%s) deviceType %s", runtimeName, runtimeID, devTypeID)

	// Create throwaway CoreSimulator device set under /tmp (NEVER default set).
	tmpSet := shortTempDir(t, "ds-sim-i1-")
	createOut, err := exec.Command(xcrunPath, "simctl", "--set", tmpSet, "create", "device-slot-i1-probe", devTypeID, runtimeID).CombinedOutput()
	if err != nil {
		t.Fatalf("simctl create throwaway simulator: %v\n%s", err, createOut)
	}
	simUDID := strings.TrimSpace(string(createOut))
	if simUDID == "" {
		t.Fatalf("simctl create returned empty UDID")
	}
	t.Cleanup(func() {
		_ = exec.Command(xcrunPath, "simctl", "--set", tmpSet, "shutdown", simUDID).Run()
		_ = exec.Command(xcrunPath, "simctl", "--set", tmpSet, "delete", simUDID).Run()
	})

	// Build a tiny real iOS simulator .app bundle using xcrun --sdk iphonesimulator clang.
	const probeBundleID = "com.loaful.deviceslot.i1probe"
	appBuildRoot := t.TempDir()
	appDir := filepath.Join(appBuildRoot, "I1Probe.app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(appBuildRoot, "main.c")
	cSrc := `#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>
#include <os/log.h>
int main(void) {
    const char *tok = getenv("I1_TOKEN");
    os_log_t l = os_log_create("com.loaful.deviceslot.i1probe", "probe");
    os_log(l, "i1probe started token=%{public}s", tok ? tok : "none");
    printf("i1probe-ok token=%s\n", tok ? tok : "none");
    fflush(stdout);
    sleep(30);
    return 0;
}
`
	if err := os.WriteFile(srcFile, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	binOut := filepath.Join(appDir, "I1Probe")
	clangOut, err := exec.Command(xcrunPath, "--sdk", "iphonesimulator", "clang",
		"-arch", "arm64", "-mios-simulator-version-min=16.0",
		"-o", binOut, srcFile,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("compile iphonesimulator probe app: %v\n%s", err, clangOut)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>I1Probe</string>
<key>CFBundleIdentifier</key><string>com.loaful.deviceslot.i1probe</string>
<key>CFBundleName</key><string>I1Probe</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>1.0</string>
<key>CFBundleVersion</key><string>1</string>
</dict></plist>`
	if err := os.WriteFile(filepath.Join(appDir, "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wire real ioshost.Driver + ioscap.HostSession + ioscap.RemoteSession + 0600 ios.sock.
	brokerURL := startIOSTestBroker(t)
	runRealLease := func(t *testing.T, requiresBoot bool) (
		cli *ioscap.LocalClient,
		phases *[]string,
		phaseMu *sync.Mutex,
		closeAll func(),
	) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		now := time.Now().UTC()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 5*time.Minute, "", lend.CallerOfferOptions{
			Platform:      lend.PlatformFilterIOS,
			Kind:          lend.KindFilterSimulator,
			RequireScreen: false,
			Transport:     lend.TransportRelay,
		})
		if err != nil {
			t.Fatal(err)
		}
		ownerSTUN := false
		grant, hostPriv, hostEph, err := lend.BuildSignedGrant(offer.Request, lend.GrantSpec{
			Platform:       tunnel.PlatformIOS,
			DeviceKind:     tunnel.DeviceKindSimulator,
			WDAEligibility: hostcap.WDANotBuilt,
			Slot:           simUDID,
			Serial:         simUDID,
			Executor:       "lend",
			LeaseID:        fmt.Sprintf("sl-i1-%d", time.Now().UnixNano()),
			Fence:          1,
			Rights:         lend.RightsDebug,
			TTL:            5 * time.Minute,
			IssuedAt:       now,
			OwnerTransport: lend.TransportRelay,
			OwnerSTUN:      &ownerSTUN,
		})
		if err != nil {
			t.Fatalf("BuildSignedGrant: %v", err)
		}
		tk := grant.Ticket
		routeID := grant.DataRouteID
		dialer, err := lend.NewLendDataDialer(brokerURL, routeID, nil)
		if err != nil {
			t.Fatal(err)
		}
		gate := session.NewGate(nil)
		var pMu sync.Mutex
		var ph []string
		drv := ioshost.Driver{Ops: ios.Runner{}, XcrunPath: xcrunPath}
		dev, err := drv.OpenDevice(hostcap.DeviceSpec{
			Ticket:       tk,
			ExpiresAt:    now.Add(5 * time.Minute),
			DeviceSet:    tmpSet,
			RequiresBoot: requiresBoot,
			Gate:         gate,
			OnBootPhase: func(p string) {
				pMu.Lock()
				ph = append(ph, p)
				pMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("OpenDevice: %v", err)
		}

		dl := tunnel.NewDualDeadline(tk.LeaseID, now.Add(5*time.Minute), 5*time.Minute, nil, nil)
		hCh := make(chan *tunnel.Session, 1)
		hErrCh := make(chan error, 1)
		go func() {
			s, serr := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
				Ticket:        tk,
				HostPriv:      hostPriv,
				HostEphPriv:   hostEph,
				CheckDeadline: dl.Check,
				Route:         routeID,
			}, tunnel.MuxConfig{DialData: dialer, Now: time.Now})
			if serr != nil {
				hErrCh <- serr
				return
			}
			hCh <- s
		}()
		cSess, err := tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
			ExpectedHostPub:    grant.HostPubKey,
			DisklessX25519Priv: sec.CallerDataPriv,
			CheckDeadline:      dl.Check,
			Route:              routeID,
		}, tunnel.MuxConfig{DialData: dialer, Now: time.Now})
		if err != nil {
			_ = dev.Close()
			cancel()
			t.Fatalf("DialCallerTransport: %v", err)
		}
		var hSess *tunnel.Session
		select {
		case hSess = <-hCh:
		case serr := <-hErrCh:
			_ = cSess.Close()
			_ = dev.Close()
			cancel()
			t.Fatalf("AcceptHostSession: %v", serr)
		}
		if err := cSess.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatalf("SendCommit: %v", err)
		}
		hostSess, err := drv.Serve(dev, hSess, hostcap.ServeSpec{
			Gate:          gate,
			RequireCommit: false,
			Ticket:        tk,
		})
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
		rs := ioscap.NewRemoteSessionWithOptions(tk, cSess, ioscap.RemoteSessionOptions{})
		sockRoot := shortTempDir(t, "ds-i1-sock-")
		localSrv, err := ioscap.StartLocalServer(ioscap.LocalServerConfig{
			Session:  rs,
			StateDir: sockRoot,
			LeaseID:  tk.LeaseID,
		})
		if err != nil {
			t.Fatalf("StartLocalServer: %v", err)
		}
		return ioscap.NewLocalClient(localSrv.SocketPath()), &ph, &pMu, func() {
			_ = localSrv.Close()
			_ = rs.Close()
			_ = hostSess.Close()
			_ = dev.Close()
			cancel()
		}
	}

	querySimState := func() string {
		sims, err := (ios.Runner{}).ListSimulators(context.Background(), xcrunPath, tmpSet)
		if err != nil {
			t.Fatalf("ListSimulators: %v", err)
		}
		return sims[simUDID].State
	}

	// Phase 1: Start from Shutdown -> boot with phase -> install -> apps -> launch -> logs -> screenshot -> push/pull -> terminate -> uninstall -> Close shuts down!
	cli, phases, phaseMu, closeAll := runRealLease(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Install waits for boot readiness, then installs the real arm64 simulator .app!
	var tarBuf bytes.Buffer
	if err := ioscap.PackAppDirToTar(appDir, &tarBuf); err != nil {
		closeAll()
		t.Fatalf("PackAppDirToTar: %v", err)
	}
	if err := cli.Install(ctx, ioscap.ArchiveFormatTar, bytes.NewReader(tarBuf.Bytes())); err != nil {
		closeAll()
		t.Fatalf("I1 Install: %v", err)
	}

	phaseMu.Lock()
	gotPhases := append([]string(nil), (*phases)...)
	phaseMu.Unlock()
	t.Logf("I1 streamed boot phases: %v", gotPhases)
	if len(gotPhases) < 2 || gotPhases[0] != "starting" || gotPhases[len(gotPhases)-1] != "ready" {
		closeAll()
		t.Fatalf("I1 boot phases = %v, want starting..ready", gotPhases)
	}

	info, err := cli.Info(ctx)
	if err != nil {
		closeAll()
		t.Fatalf("I1 Info: %v", err)
	}
	t.Logf("I1 Info: %+v", info)
	if info.Platform != tunnel.PlatformIOS || info.DeviceKind != tunnel.DeviceKindSimulator || info.State != "booted" {
		closeAll()
		t.Fatalf("I1 unexpected Info: %+v", info)
	}

	apps, err := cli.Apps(ctx)
	if err != nil {
		closeAll()
		t.Fatalf("I1 Apps: %v", err)
	}
	foundApp := false
	for _, a := range apps {
		if a.BundleID == probeBundleID {
			foundApp = true
			break
		}
	}
	if !foundApp {
		closeAll()
		t.Fatalf("I1 installed app %s not found in listapps (%d apps)", probeBundleID, len(apps))
	}

	pid, err := cli.Launch(ctx, ioscap.Request{
		BundleID:          probeBundleID,
		Env:               map[string]string{"I1_TOKEN": "sim-verified"},
		TerminateExisting: true,
	}, nil)
	if err != nil || pid <= 0 {
		closeAll()
		t.Fatalf("I1 Launch = (%d, %v)", pid, err)
	}
	t.Logf("I1 launched %s pid=%d", probeBundleID, pid)

	var logBuf bytes.Buffer
	if err := cli.Logs(ctx, ioscap.Request{
		BundleID:   probeBundleID,
		DurationMS: 2500,
		MaxBytes:   65536,
	}, &logBuf); err != nil {
		closeAll()
		t.Fatalf("I1 Logs: %v", err)
	}
	t.Logf("I1 Logs captured %d bytes", logBuf.Len())

	pngBytes, err := cli.Screenshot(ctx)
	if err != nil {
		closeAll()
		t.Fatalf("I1 Screenshot: %v", err)
	}
	if len(pngBytes) < 1024 || !bytes.HasPrefix(pngBytes, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		closeAll()
		t.Fatalf("I1 Screenshot invalid PNG (%d bytes)", len(pngBytes))
	}
	t.Logf("I1 Screenshot captured %d bytes PNG", len(pngBytes))

	// Push & Pull round-trip inside real app data container.
	if n, err := cli.Push(ctx, probeBundleID, "Documents/i1.txt", strings.NewReader("real-sim-payload")); err != nil || n != 16 {
		closeAll()
		t.Fatalf("I1 Push = (%d, %v)", n, err)
	}
	var pulled bytes.Buffer
	if n, err := cli.Pull(ctx, probeBundleID, "Documents/i1.txt", &pulled); err != nil || n != 16 || pulled.String() != "real-sim-payload" {
		closeAll()
		t.Fatalf("I1 Pull = (%d, %q, %v)", n, pulled.String(), err)
	}

	if err := cli.Terminate(ctx, probeBundleID); err != nil {
		closeAll()
		t.Fatalf("I1 Terminate: %v", err)
	}
	if err := cli.Uninstall(ctx, probeBundleID); err != nil {
		closeAll()
		t.Fatalf("I1 Uninstall: %v", err)
	}

	// Close MUST shut down the simulator because this lease booted it!
	closeAll()
	if st := querySimState(); !strings.EqualFold(st, "Shutdown") {
		t.Fatalf("I1 simulator state after lease Close = %q, want Shutdown", st)
	}
	t.Logf("I1 confirmed simulator shut down after lease that booted it")

	// Phase 2: Boot simulator BEFORE lease (RequiresBoot=false) -> Close MUST leave it Booted!
	if out, err := exec.Command(xcrunPath, "simctl", "--set", tmpSet, "bootstatus", simUDID, "-b").CombinedOutput(); err != nil {
		t.Fatalf("pre-boot simulator: %v\n%s", err, out)
	}
	cli2, _, _, closeAll2 := runRealLease(t, false)
	if info2, err := cli2.Info(ctx); err != nil || info2.State != "booted" {
		closeAll2()
		t.Fatalf("I1 pre-booted Info = (%+v, %v)", info2, err)
	}
	closeAll2()
	if st := querySimState(); !strings.EqualFold(st, "Booted") {
		t.Fatalf("I1 pre-booted simulator state after Close = %q, want Booted (must not shut down)", st)
	}
	t.Logf("I1 confirmed pre-booted simulator stayed Booted after Close")
	_ = io.Discard
}

// TestS31ShutdownBarrierBeforePoolReleaseAndCleanupPending verifies S3-1:
//   - Owner Stop returns <= 500 ms while ShutdownSimulator is latched, and the
//     pool lease (leases/<udid>.json) stays held until WaitCleanup joins
//     ShutdownSimulator;
//   - When ShutdownSimulator fails, WaitCleanup marks CleanupPending=true so
//     lend.RunWorker parks the simulator as cleanup_pending (keeping M1 active)
//     and surfaces a non-nil cleanup error (without leaking raw stderr).
func TestS31ShutdownBarrierBeforePoolReleaseAndCleanupPending(t *testing.T) {
	const (
		simUDID = "CCCCCCCC-1111-2222-3333-444455556666"
		simSet  = "/tmp/ds-s31-simset"
	)

	startWorkerSession := func(t *testing.T, stateDir, fakeXcrun string) (
		brokerURL string,
		leaseID string,
		fence uint64,
		ctlSock string,
		remoteSess *ioscap.RemoteSession,
		workerResCh chan struct {
			res lend.WorkerResult
			err error
		},
		cancel context.CancelFunc,
	) {
		t.Helper()
		brokerURL = startIOSTestBroker(t)
		ctx, cancelFn := context.WithTimeout(context.Background(), 20*time.Second)
		now := time.Now().UTC()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterSimulator,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		type bootPair struct {
			res *lend.BootstrapResult
			err error
		}
		bootCh := make(chan bootPair, 1)
		go func() {
			r, berr := offer.WaitForGrantWithSignaling(ctx, nil)
			bootCh <- bootPair{res: r, err: berr}
		}()
		<-waiting

		activated := make(chan lend.ActiveLendInfo, 1)
		wCh := make(chan struct {
			res lend.WorkerResult
			err error
		}, 1)
		go func() {
			wres, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{Environ: []string{"PATH=/usr/bin:/bin"}},
					XcrunPath: fakeXcrun,
				},
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
					return []lend.DeviceOption{{
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						Serial:         simUDID,
						State:          "shutdown",
						Model:          "iPhone 17 Pro",
						OSVersion:      "iOS 27.0",
						DeviceSet:      simSet,
						RequiresBoot:   true,
						WDAEligibility: hostcap.WDANotBuilt,
					}}, nil
				},
				StartControl: startIOSTestControl,
				Presenter: lend.PresenterFunc(func(_ context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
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
				}),
				OnGrantActivated: func(info lend.ActiveLendInfo) {
					activated <- info
				},
			})
			wCh <- struct {
				res lend.WorkerResult
				err error
			}{res: wres, err: werr}
		}()

		bp := <-bootCh
		if bp.err != nil {
			t.Fatalf("WaitForGrantWithSignaling: %v", bp.err)
		}
		t.Cleanup(func() { _ = bp.res.Signaling.Close() })
		tk := bp.res.Grant.Ticket
		dataDialer, err := lend.NewLendDataDialer(brokerURL, bp.res.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		leaseDL := tunnel.NewDualDeadline(tk.LeaseID, time.Unix(tk.ExpiresAtUnix, 0).UTC(), time.Minute, nil, nil)
		carrier, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:             bp.res,
			Secret:           sec,
			DataDialer:       dataDialer,
			RelayDialTimeout: 5 * time.Second,
			LeaseDL:          leaseDL,
			CtlDL:            leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace),
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession: %v", err)
		}
		link := session.NewLink(carrier, session.LinkConfig{Caller: true})
		rs := ioscap.NewRemoteSessionWithOptions(tk, link, ioscap.RemoteSessionOptions{})
		t.Cleanup(func() {
			_ = rs.Close()
			_ = link.Close()
		})
		act := <-activated
		return brokerURL, tk.LeaseID, tk.Fence, act.ControlSocket, rs, wCh, cancelFn
	}

	t.Run("pool_lease_retained_until_shutdown_completes_and_stop_under_500ms", func(t *testing.T) {
		tmp := shortTempDir(t, "ds-s31a-")
		stateDir := filepath.Join(tmp, "state")
		shutEntered := filepath.Join(tmp, "shut.entered")
		shutRelease := filepath.Join(tmp, "shut.release")
		fakeXcrun := filepath.Join(tmp, "xcrun")
		script := fmt.Sprintf(`#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  shift; shift
  sub="$1"; shift
  case "$sub" in
    bootstatus)
      echo "Finished"
      exit 0
      ;;
    shutdown)
      touch %q
      while [ ! -f %q ]; do
        sleep 0.02
      done
      exit 0
      ;;
  esac
fi
exit 0
`, shutEntered, shutRelease)
		if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		_, leaseID, fence, _, _, wCh, cancel := startWorkerSession(t, stateDir, fakeXcrun)
		defer cancel()

		// Trigger Owner Stop via RequestControlRevokeAccess:
		//   1. onAccess MUST fire <= 500 ms even while ShutdownSimulator is latched;
		//   2. RequestControlRevokeAccess and pool lease release MUST wait until
		//      WaitCleanup joins ShutdownSimulator.
		stopStart := time.Now()
		accessCh := make(chan time.Duration, 1)
		revokeDone := make(chan error, 1)
		go func() {
			rctx, rcancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer rcancel()
			revokeDone <- adbadapter.RequestControlRevokeAccess(rctx, stateDir, leaseID, fence, envelope.CodePreempted, func() {
				accessCh <- time.Since(stopStart)
			})
		}()

		select {
		case elapsed := <-accessCh:
			if elapsed > 500*time.Millisecond {
				t.Fatalf("Owner Stop access barrier took %s while shutdown latched, want <= 500ms", elapsed)
			}
		case err := <-revokeDone:
			t.Fatalf("RequestControlRevokeAccess returned before onAccess: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Owner Stop access barrier")
		}

		// Wait until ShutdownSimulator has actually started.
		waitDeadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(shutEntered); err == nil {
				break
			}
			if time.Now().After(waitDeadline) {
				t.Fatal("ShutdownSimulator never started")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// While ShutdownSimulator is blocked, leases/<udid>.json MUST still exist,
		// RequestControlRevokeAccess MUST still wait on reuse settlement, and
		// RunWorker MUST still be waiting in WaitCleanup().
		time.Sleep(100 * time.Millisecond)
		leasePath := store.LeaseFile(stateDir, simUDID)
		if _, err := os.Stat(leasePath); err != nil {
			t.Fatalf("lease file removed BEFORE ShutdownSimulator finished: %v", err)
		}
		select {
		case err := <-revokeDone:
			t.Fatalf("RequestControlRevokeAccess settled reuse BEFORE ShutdownSimulator finished: %v", err)
		default:
		}
		select {
		case out := <-wCh:
			t.Fatalf("RunWorker returned BEFORE ShutdownSimulator finished: %+v", out)
		default:
		}

		// Release ShutdownSimulator latch -> reuse settles, RunWorker completes, lease deleted.
		if err := os.WriteFile(shutRelease, []byte("go"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := <-revokeDone; err != nil {
			t.Fatalf("RequestControlRevokeAccess after clean shutdown: %v", err)
		}
		out := <-wCh
		if out.err != nil {
			t.Fatalf("RunWorker returned error after clean shutdown: %v", out.err)
		}
		if _, err := os.Stat(leasePath); !os.IsNotExist(err) {
			t.Fatalf("lease file still exists after clean shutdown: %v", err)
		}
	})

	t.Run("shutdown_failure_parks_cleanup_pending_and_returns_error", func(t *testing.T) {
		tmp := shortTempDir(t, "ds-s31b-")
		stateDir := filepath.Join(tmp, "state")
		fakeXcrun := filepath.Join(tmp, "xcrun")
		script := fmt.Sprintf(`#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  shift; shift
  sub="$1"; shift
  case "$sub" in
    bootstatus)
      echo "Finished"
      exit 0
      ;;
    shutdown)
      echo "SHUTDOWN-SECRET-STDERR %s" >&2
      exit 1
      ;;
  esac
fi
exit 0
`, simUDID)
		if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		_, _, _, _, rs, wCh, cancel := startWorkerSession(t, stateDir, fakeXcrun)
		defer cancel()

		rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = rs.NotifyCallerReleased(rctx, "done")
		rcancel()

		out := <-wCh
		if out.err == nil || out.res.CleanupError == "" {
			t.Fatalf("expected non-nil cleanup error when shutdown fails, got res=%+v err=%v", out.res, out.err)
		}
		if strings.Contains(out.err.Error(), "SHUTDOWN-SECRET-STDERR") {
			t.Fatalf("shutdown error leaked raw stderr: %v", out.err)
		}
		cps, err := store.ReadCleanupPending(stateDir)
		if err != nil {
			t.Fatalf("ReadCleanupPending: %v", err)
		}
		cp, ok := cps[simUDID]
		if !ok {
			t.Fatalf("expected cleanup_pending record for failed shutdown, got %+v", cps)
		}
		if cp.Platform != tunnel.PlatformIOS || cp.Kind != tunnel.DeviceKindSimulator || !cp.Remote {
			t.Fatalf("cleanup_pending metadata = %+v, want ios/simulator remote=true", cp)
		}
		// Lease must remain parked (not deleted) so M1 keeps blocking reuse.
		if _, err := os.Stat(store.LeaseFile(stateDir, simUDID)); err != nil {
			t.Fatalf("lease file unexpectedly removed on failed shutdown: %v", err)
		}
	})
}

// TestS31StartupStopRaceAndPermitsBeforeShutdown verifies S3-1 Round 2:
//   - Concurrent Gate.Revoke overlapping Driver.OpenDevice (RequiresBoot=true)
//     is race-free under -race because bootDone/bootedByLease are immutable
//     before sink registration;
//   - Post-barrier ShutdownSimulator NEVER runs while an admitted Gate writer
//     permit is still held inside Gate.Revoke, running only in WaitCleanup
//     strictly after the complete access barrier.
func TestS31StartupStopRaceAndPermitsBeforeShutdown(t *testing.T) {
	const (
		simUDID = "DDDDDDDD-1111-2222-3333-444455556666"
		simSet  = "/tmp/ds-s31r2-simset"
	)

	t.Run("concurrent_gate_revoke_during_open_device_race_free", func(t *testing.T) {
		tmp := shortTempDir(t, "ds-s31r2a-")
		fakeXcrun := filepath.Join(tmp, "xcrun")
		script := `#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  shift; shift
  sub="$1"; shift
  case "$sub" in
    bootstatus)
      echo "Booting"
      sleep 0.05
      echo "Finished"
      exit 0
      ;;
    shutdown)
      exit 0
      ;;
  esac
fi
exit 0
`
		if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		drv := ioshost.Driver{
			Ops:       ios.Runner{Environ: []string{"PATH=/usr/bin:/bin"}},
			XcrunPath: fakeXcrun,
		}
		tk := &tunnel.Ticket{
			LeaseID:    "sl-race-open",
			Serial:     simUDID,
			Platform:   tunnel.PlatformIOS,
			DeviceKind: tunnel.DeviceKindSimulator,
			Fence:      1,
		}
		for i := 0; i < 20; i++ {
			g := session.NewGate(nil)
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = g.Revoke(envelope.CodePreempted)
			}()
			dev, err := drv.OpenDevice(hostcap.DeviceSpec{
				Ticket:       tk,
				DeviceSet:    simSet,
				RequiresBoot: true,
				Gate:         g,
			})
			wg.Wait()
			if err == nil && dev != nil {
				dev.WaitCleanup()
				_ = dev.Close()
			}
		}
	})

	t.Run("shutdown_waits_until_all_gate_writer_permits_released", func(t *testing.T) {
		tmp := shortTempDir(t, "ds-s31r2b-")
		shutMarker := filepath.Join(tmp, "shutdown.ran")
		fakeXcrun := filepath.Join(tmp, "xcrun")
		script := fmt.Sprintf(`#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  shift; shift
  sub="$1"; shift
  case "$sub" in
    bootstatus)
      echo "Finished"
      exit 0
      ;;
    shutdown)
      touch %q
      exit 0
      ;;
  esac
fi
exit 0
`, shutMarker)
		if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		g := session.NewGate(nil)
		bootReady := make(chan struct{}, 1)
		drv := ioshost.Driver{
			Ops:       ios.Runner{Environ: []string{"PATH=/usr/bin:/bin"}},
			XcrunPath: fakeXcrun,
		}
		dev, err := drv.OpenDevice(hostcap.DeviceSpec{
			Ticket: &tunnel.Ticket{
				LeaseID:    "sl-permit-order",
				Serial:     simUDID,
				Platform:   tunnel.PlatformIOS,
				DeviceKind: tunnel.DeviceKindSimulator,
				Fence:      1,
			},
			DeviceSet:    simSet,
			RequiresBoot: true,
			Gate:         g,
			OnBootPhase: func(p string) {
				if p == "ready" {
					select {
					case bootReady <- struct{}{}:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("OpenDevice: %v", err)
		}
		select {
		case <-bootReady:
		case <-time.After(5 * time.Second):
			t.Fatal("boot did not reach ready")
		}

		// Hold an admitted writer permit while Gate.Revoke runs!
		permit, err := g.Acquire()
		if err != nil {
			t.Fatalf("g.Acquire: %v", err)
		}
		revokeDone := make(chan error, 1)
		go func() {
			revokeDone <- g.Revoke(envelope.CodePreempted)
		}()

		// Wait for device.Revoke to finish inside Gate.Revoke, while Gate.Revoke
		// is still blocked waiting on `permit`.
		select {
		case <-dev.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("device.Revoke did not fire")
		}
		time.Sleep(100 * time.Millisecond)

		// ShutdownSimulator MUST NOT have started while permit is still held!
		if _, err := os.Stat(shutMarker); err == nil {
			permit.Release()
			t.Fatal("ShutdownSimulator ran BEFORE Gate writer permit was released")
		}
		select {
		case err := <-revokeDone:
			t.Fatalf("Gate.Revoke returned while writer permit was still held: %v", err)
		default:
		}

		// Release writer permit -> Gate.Revoke finishes -> WaitCleanup runs ShutdownSimulator.
		permit.Release()
		if err := <-revokeDone; err != nil {
			t.Fatalf("Gate.Revoke: %v", err)
		}
		dev.WaitCleanup()
		if _, err := os.Stat(shutMarker); err != nil {
			t.Fatalf("ShutdownSimulator did not run in WaitCleanup: %v", err)
		}
		if err := dev.Close(); err != nil {
			t.Fatalf("dev.Close: %v", err)
		}
	})
}
