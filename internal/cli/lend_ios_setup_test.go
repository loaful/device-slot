package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/upgrade"
)

func makeFakeWDATarGz(t *testing.T) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	entries := []struct {
		name string
		typ  byte
		body []byte
	}{
		{"WebDriverAgent-16.15.3/", tar.TypeDir, nil},
		{"WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/", tar.TypeDir, nil},
		{"WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", tar.TypeReg, []byte("// fake wda")},
	}
	for _, e := range entries {
		mode := int64(0o644)
		if e.typ == tar.TypeDir {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: e.typ, Size: int64(len(e.body)), Mode: mode}); err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func writeFakeXcodebuild(t *testing.T, binDir, logPath string) {
	t.Helper()
	script := `#!/bin/sh
echo "$@" >> "` + logPath + `"
derived=""
dest=""
while [ $# -gt 0 ]; do
  case "$1" in
    -derivedDataPath) derived="$2"; shift 2 ;;
    -destination) dest="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ "$dest" = "generic/platform=iOS Simulator" ]; then
  mkdir -p "$derived/Build/Products/Debug-iphonesimulator/WebDriverAgentRunner-Runner.app"
  touch "$derived/Build/Products/Debug-iphonesimulator/WebDriverAgentRunner-Runner.app/Info.plist"
  touch "$derived/Build/Products/WebDriverAgentRunner_iphonesimulator27.0-arm64.xctestrun"
else
  mkdir -p "$derived/Build/Products/Debug-iphoneos/WebDriverAgentRunner-Runner.app"
  touch "$derived/Build/Products/Debug-iphoneos/WebDriverAgentRunner-Runner.app/Info.plist"
  touch "$derived/Build/Products/WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "xcodebuild"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestMatrixC1LendSetupIOSDryRunFetchBuildAndEligibility verifies row C1 and
// spec §7:
//   - without --ios: zero fetch, zero build, and WDA sub-flags are refused;
//   - --ios --dry-run: validates and previews with ZERO fetch, ZERO build, ZERO write;
//   - --ios --wda-project <dir|tar.gz>: zero network fetch, runs simulator/physical build;
//   - --ios (default opt-in): verified HTTPS fetch by compiled SHA-256 (separate from
//     Process.Releases), builds simulator + signed physical runner, persists v1
//     ios_wda identifiers in 0600 lend/config.json;
//   - live pre-Grant WDA eligibility computes eligible|not_built|unsigned|device_locked|
//     developer_mode_off strictly from devicectl + config + build artifacts without
//     contacting WDA.
func TestMatrixC1LendSetupIOSDryRunFetchBuildAndEligibility(t *testing.T) {
	t.Parallel()

	archiveBytes, archiveSHA := makeFakeWDATarGz(t)
	var fetchHits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))
	defer tlsSrv.Close()

	runCLI := func(t *testing.T, stateDir, binDir string, fetchCfg *upgrade.WDAFetchConfig, args ...string) (int, struct {
		OK    bool            `json:"ok"`
		Data  lendSetupOutput `json:"data"`
		Error *envelope.Error `json:"error"`
	}) {
		t.Helper()
		var outBuf, errBuf bytes.Buffer
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
			"PATH":                  binDir + ":/usr/bin:/bin",
			"HOME":                  stateDir,
		}
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    append([]string{"--json", "lend", "setup"}, args...),
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &errBuf},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string {
				return []string{"DEVICE_SLOT_STATE_DIR=" + stateDir, "PATH=" + envMap["PATH"], "HOME=" + stateDir}
			},
			Home:     stateDir,
			Cwd:      stateDir,
			Now:      time.Now,
			WDAFetch: fetchCfg,
		})
		var doc struct {
			OK    bool            `json:"ok"`
			Data  lendSetupOutput `json:"data"`
			Error *envelope.Error `json:"error"`
		}
		if err := json.Unmarshal(outBuf.Bytes(), &doc); err != nil {
			t.Fatalf("parse lend setup JSON: %v stdout=%q stderr=%q", err, outBuf.String(), errBuf.String())
		}
		return code, doc
	}

	t.Run("subflags_require_ios_and_no_ios_does_zero_wda_work", func(t *testing.T) {
		stateDir := t.TempDir()
		binDir := t.TempDir()
		xbLog := filepath.Join(t.TempDir(), "xb.log")
		writeFakeXcodebuild(t, binDir, xbLog)
		beforeHits := fetchHits.Load()

		code, doc := runCLI(t, stateDir, binDir, &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}, "--apple-team-id", "ABCDE12345")
		if code == 0 || doc.Error == nil || doc.Error.Code != envelope.CodeUsageError {
			t.Fatalf("expected usage_error when --apple-team-id passed without --ios, got code=%d doc=%+v", code, doc)
		}

		// Plain `lend setup --broker ...` without --ios performs ZERO fetch and ZERO build.
		code, doc = runCLI(t, stateDir, binDir, &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}, "--broker", "https://relay.example.com/slot")
		if code != 0 || !doc.OK {
			t.Fatalf("plain lend setup failed: code=%d doc=%+v", code, doc)
		}
		if fetchHits.Load() != beforeHits {
			t.Fatalf("lend setup without --ios fetched WDA archive!")
		}
		if _, err := os.Stat(xbLog); !os.IsNotExist(err) {
			t.Fatalf("lend setup without --ios invoked xcodebuild!")
		}
	})

	t.Run("dry_run_ios_performs_zero_fetch_zero_build_zero_write", func(t *testing.T) {
		stateDir := t.TempDir()
		binDir := t.TempDir()
		xbLog := filepath.Join(t.TempDir(), "xb.log")
		writeFakeXcodebuild(t, binDir, xbLog)
		beforeHits := fetchHits.Load()

		code, doc := runCLI(t, stateDir, binDir, &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}, "--ios", "--apple-team-id", "ABCDE12345", "--dry-run")
		if code != 0 || !doc.OK || !doc.Data.DryRun || doc.Data.IOSWDA == nil {
			t.Fatalf("dry-run lend setup --ios failed: code=%d doc=%+v", code, doc)
		}
		if !doc.Data.IOSWDA.WouldFetch || !doc.Data.IOSWDA.WouldBuildSim || !doc.Data.IOSWDA.WouldBuildPhysical {
			t.Fatalf("unexpected dry-run preview: %+v", doc.Data.IOSWDA)
		}
		if doc.Data.Config.IOSWDA == nil || doc.Data.Config.IOSWDA.WDABundleID != "com.loaful.device-slot.wda.abcde12345" {
			t.Fatalf("unexpected dry-run config preview: %+v", doc.Data.Config.IOSWDA)
		}
		if fetchHits.Load() != beforeHits {
			t.Fatalf("--dry-run fetched WDA archive!")
		}
		if _, err := os.Stat(xbLog); !os.IsNotExist(err) {
			t.Fatalf("--dry-run invoked xcodebuild!")
		}
		if _, err := os.Stat(lend.ConfigPath(stateDir)); !os.IsNotExist(err) {
			t.Fatalf("--dry-run wrote lend/config.json!")
		}
	})

	t.Run("wda_project_tarball_zero_network_and_pinned_fetch_persists_v1_config", func(t *testing.T) {
		// 1. Local tarball via --wda-project -> zero network fetch, sim-only build.
		stateDir1 := t.TempDir()
		binDir1 := t.TempDir()
		xbLog1 := filepath.Join(t.TempDir(), "xb1.log")
		writeFakeXcodebuild(t, binDir1, xbLog1)
		tbPath := filepath.Join(t.TempDir(), "wda-local.tar.gz")
		if err := os.WriteFile(tbPath, archiveBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		beforeHits := fetchHits.Load()
		code, doc := runCLI(t, stateDir1, binDir1, &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}, "--ios", "--wda-project", tbPath)
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil || !doc.Data.IOSWDA.SimBuilt || doc.Data.IOSWDA.PhysicalBuilt {
			t.Fatalf("local tarball lend setup --ios failed: code=%d doc=%+v", code, doc)
		}
		if fetchHits.Load() != beforeHits {
			t.Fatalf("--wda-project unexpectedly hit the network")
		}

		// 2. Opt-in pinned HTTPS fetch with --apple-team-id builds both sim & physical.
		stateDir2 := t.TempDir()
		binDir2 := t.TempDir()
		xbLog2 := filepath.Join(t.TempDir(), "xb2.log")
		writeFakeXcodebuild(t, binDir2, xbLog2)
		code, doc = runCLI(t, stateDir2, binDir2, &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}, "--ios", "--apple-team-id", "TEAM123456", "--sim-wda-port", "8101", "--sim-mjpeg-port", "9101")
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil || !doc.Data.IOSWDA.Fetched || !doc.Data.IOSWDA.SimBuilt || !doc.Data.IOSWDA.PhysicalBuilt {
			t.Fatalf("pinned fetch lend setup --ios failed: code=%d doc=%+v", code, doc)
		}
		if fetchHits.Load() != beforeHits+1 {
			t.Fatalf("expected exactly 1 pinned WDA fetch, got %d", fetchHits.Load()-beforeHits)
		}
		loaded, ok, err := lend.LoadConfig(stateDir2)
		if err != nil || !ok || loaded.Version != 1 || loaded.IOSWDA == nil {
			t.Fatalf("LoadConfig after --ios failed: ok=%v cfg=%+v err=%v", ok, loaded, err)
		}
		if loaded.IOSWDA.AppleTeamID != "TEAM123456" ||
			loaded.IOSWDA.WDABundleID != "com.loaful.device-slot.wda.team123456" ||
			loaded.IOSWDA.SimWDAPort != 8101 || loaded.IOSWDA.SimMJPEGPort != 9101 {
			t.Fatalf("unexpected saved ios_wda: %+v", loaded.IOSWDA)
		}

		// 3. Live pre-Grant eligibility across all 5 states without contacting WDA.
		simDev := hostcap.DiscoveredDevice{Platform: "ios", DeviceKind: "simulator", Serial: "SIM-1"}
		physDev := hostcap.DiscoveredDevice{Platform: "ios", DeviceKind: "physical", Serial: "PHYS-1"}

		// Before any setup: sim -> not_built, physical -> unsigned.
		emptyState := t.TempDir()
		evalEmpty := ioshost.LiveWDAEligibility(emptyState, upgrade.PinnedWDAVersion, false)
		if got := evalEmpty(simDev); got != hostcap.WDANotBuilt {
			t.Fatalf("empty sim eligibility = %q, want not_built", got)
		}
		if got := evalEmpty(physDev); got != hostcap.WDAUnsigned {
			t.Fatalf("empty physical eligibility = %q, want unsigned", got)
		}

		// After sim-only setup (stateDir1): sim -> eligible, physical -> unsigned.
		evalSimOnly := ioshost.LiveWDAEligibility(stateDir1, upgrade.PinnedWDAVersion, false)
		if got := evalSimOnly(simDev); got != hostcap.WDAEligible {
			t.Fatalf("sim-only sim eligibility = %q, want eligible", got)
		}
		if got := evalSimOnly(physDev); got != hostcap.WDAUnsigned {
			t.Fatalf("sim-only physical eligibility = %q, want unsigned", got)
		}

		// Team configured but physical not built yet -> not_built.
		evalNotBuiltPhys := ioshost.LiveWDAEligibility(stateDir1, upgrade.PinnedWDAVersion, true)
		if got := evalNotBuiltPhys(physDev); got != hostcap.WDANotBuilt {
			t.Fatalf("unbuilt physical with team eligibility = %q, want not_built", got)
		}

		// After full setup (stateDir2): both sim and physical -> eligible.
		evalFull := ioshost.LiveWDAEligibility(stateDir2, upgrade.PinnedWDAVersion, true)
		if got := evalFull(simDev); got != hostcap.WDAEligible {
			t.Fatalf("full sim eligibility = %q, want eligible", got)
		}
		if got := evalFull(physDev); got != hostcap.WDAEligible {
			t.Fatalf("full physical eligibility = %q, want eligible", got)
		}

		// Discoverer surfaces developer_mode_off and device_locked from devicectl metadata directly.
		fakeIOS := fakeDiscoverIOSClient{
			phys: map[string]ios.PhysicalDeviceInfo{
				"DEV-LOCKED": {
					Identifier: "DEV-LOCKED", UDID: "UDID-LOCKED", Name: "Locked iPhone",
					PairingState: "paired", TunnelState: "connected", TransportType: "wired",
					DeveloperMode: "enabled", LockState: "locked", OSVersion: "27.0",
				},
				"DEV-NODEV": {
					Identifier: "DEV-NODEV", UDID: "UDID-NODEV", Name: "NoDev iPhone",
					PairingState: "paired", TunnelState: "connected", TransportType: "wired",
					DeveloperMode: "disabled", OSVersion: "27.0",
				},
				"DEV-OK": {
					Identifier: "DEV-OK", UDID: "UDID-OK", Name: "Ready iPhone",
					PairingState: "paired", TunnelState: "connected", TransportType: "wired",
					DeveloperMode: "enabled", LockState: "unlocked", OSVersion: "27.0",
				},
			},
		}
		found, err := (ioshost.Discoverer{
			Client:         fakeIOS,
			WDAEligibility: evalFull,
		}).Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		bySerial := map[string]hostcap.DiscoveredDevice{}
		for _, d := range found {
			bySerial[d.Serial] = d
		}
		if bySerial["UDID-LOCKED"].WDAEligibility != hostcap.WDADeviceLocked {
			t.Fatalf("locked device eligibility = %q, want device_locked", bySerial["UDID-LOCKED"].WDAEligibility)
		}
		if bySerial["UDID-NODEV"].WDAEligibility != hostcap.WDADeveloperModeOff {
			t.Fatalf("dev-mode-off device eligibility = %q, want developer_mode_off", bySerial["UDID-NODEV"].WDAEligibility)
		}
		if bySerial["UDID-OK"].WDAEligibility != hostcap.WDAEligible || bySerial["UDID-OK"].OSVersion != "27.0" {
			t.Fatalf("ready device = %+v, want eligible + OSVersion 27.0", bySerial["UDID-OK"])
		}
	})
}

type fakeDiscoverIOSClient struct {
	sims map[string]ios.SimulatorInfo
	phys map[string]ios.PhysicalDeviceInfo
}

func (f fakeDiscoverIOSClient) FindXcrun(func(string) string) (string, error) {
	return "/usr/bin/xcrun", nil
}
func (f fakeDiscoverIOSClient) ListSimulators(context.Context, string, string) (map[string]ios.SimulatorInfo, error) {
	return f.sims, nil
}
func (f fakeDiscoverIOSClient) ListPhysicalDevices(context.Context, string) (map[string]ios.PhysicalDeviceInfo, error) {
	return f.phys, nil
}
