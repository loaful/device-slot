package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/upgrade"
)

func makeFakeWDATarGz(t *testing.T, marker string) ([]byte, string) {
	t.Helper()
	if marker == "" {
		marker = "// fake wda"
	}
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
		{"WebDriverAgent-16.15.3/WebDriverAgent.xcodeproj/project.pbxproj", tar.TypeReg, []byte(marker)},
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

type fakeXcodeOpts struct {
	failPhysical bool
	sleepSec     string
	omitSign     bool
}

func writeFakeXcodebuild(t *testing.T, binDir, logPath string) {
	writeFakeXcodebuildWithOpts(t, binDir, logPath, fakeXcodeOpts{})
}

func writeFakeXcodebuildWithOpts(t *testing.T, binDir, logPath string, opts fakeXcodeOpts) {
	t.Helper()
	failPhys := "0"
	if opts.failPhysical {
		failPhys = "1"
	}
	omitSign := "0"
	if opts.omitSign {
		omitSign = "1"
	}
	sleepLine := ""
	if opts.sleepSec != "" {
		sleepLine = "sleep " + opts.sleepSec + "\n"
	}
	script := `#!/bin/sh
echo "$@" >> "` + logPath + `"
` + sleepLine + `derived=""
dest=""
team=""
bundle=""
while [ $# -gt 0 ]; do
  case "$1" in
    -derivedDataPath) derived="$2"; shift 2 ;;
    -destination) dest="$2"; shift 2 ;;
    DEVELOPMENT_TEAM=*) team="${1#DEVELOPMENT_TEAM=}"; shift ;;
    PRODUCT_BUNDLE_IDENTIFIER=*) bundle="${1#PRODUCT_BUNDLE_IDENTIFIER=}"; shift ;;
    *) shift ;;
  esac
done
if [ "$dest" = "generic/platform=iOS Simulator" ]; then
  app="$derived/Build/Products/Debug-iphonesimulator/WebDriverAgentRunner-Runner.app"
  mkdir -p "$app/PlugIns/WebDriverAgentRunner.xctest"
  cat > "$app/Info.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.facebook.WebDriverAgentRunner.xctrunner</string></dict></plist>
EOF
  printf '#!/bin/sh\n' > "$app/WebDriverAgentRunner-Runner"
  chmod 0755 "$app/WebDriverAgentRunner-Runner"
  printf '<plist version="1.0"><dict/></plist>\n' > "$app/PlugIns/WebDriverAgentRunner.xctest/Info.plist"
  cat > "$derived/Build/Products/WebDriverAgentRunner_iphonesimulator27.0-arm64.xctestrun" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>WebDriverAgentRunner</key><dict><key>TestHostPath</key><string>__TESTROOT__/Debug-iphonesimulator/WebDriverAgentRunner-Runner.app</string><key>TestBundlePath</key><string>__TESTHOST__/PlugIns/WebDriverAgentRunner.xctest</string><key>EnvironmentVariables</key><dict></dict></dict></dict></plist>
EOF
  exit 0
fi
if [ "` + failPhys + `" = "1" ]; then
  echo "simulated iphoneos signing failure" >&2
  exit 65
fi
runner_bundle="${bundle}.xctrunner"
app="$derived/Build/Products/Debug-iphoneos/WebDriverAgentRunner-Runner.app"
mkdir -p "$app/PlugIns/WebDriverAgentRunner.xctest"
cat > "$app/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>${runner_bundle}</string></dict></plist>
EOF
printf '#!/bin/sh\n' > "$app/WebDriverAgentRunner-Runner"
chmod 0755 "$app/WebDriverAgentRunner-Runner"
printf '<plist version="1.0"><dict/></plist>\n' > "$app/PlugIns/WebDriverAgentRunner.xctest/Info.plist"
if [ "` + omitSign + `" != "1" ]; then
  mkdir -p "$app/_CodeSignature"
  printf '<plist version="1.0"><dict/></plist>\n' > "$app/_CodeSignature/CodeResources"
  cat > "$app/embedded.mobileprovision" <<EOF
CMS-PREFIX<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>TeamIdentifier</key><array><string>${team}</string></array>
<key>ExpirationDate</key><date>2099-01-01T00:00:00Z</date>
<key>Entitlements</key><dict><key>application-identifier</key><string>${team}.${runner_bundle}</string></dict>
</dict></plist>CMS-SUFFIX
EOF
fi
cat > "$derived/Build/Products/WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>WebDriverAgentRunner</key><dict><key>TestHostPath</key><string>__TESTROOT__/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string><key>TestBundlePath</key><string>__TESTHOST__/PlugIns/WebDriverAgentRunner.xctest</string><key>EnvironmentVariables</key><dict></dict></dict></dict></plist>
EOF
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "xcodebuild"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	csScript := `#!/bin/sh
if [ "$1" = "--verify" ]; then
  exit 0
fi
app=""
for arg in "$@"; do app="$arg"; done
ident=$(sed -n 's/.*<key>CFBundleIdentifier<\/key><string>\([^<]*\)<\/string>.*/\1/p' "$app/Info.plist" | head -n 1)
team=$(sed -n 's/.*<key>TeamIdentifier<\/key><array><string>\([^<]*\)<\/string>.*/\1/p' "$app/embedded.mobileprovision" | head -n 1)
echo "Identifier=$ident" >&2
echo "TeamIdentifier=$team" >&2
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "codesign"), []byte(csScript), 0o755); err != nil {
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
//     developer_mode_off strictly from devicectl + config + verified build artifacts
//     without contacting WDA.
func TestMatrixC1LendSetupIOSDryRunFetchBuildAndEligibility(t *testing.T) {
	t.Parallel()

	archiveBytes, archiveSHA := makeFakeWDATarGz(t, "// pinned v16.15.3")
	var fetchHits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))
	defer tlsSrv.Close()

	runCLIWithOpts := func(t *testing.T, stateDir, binDir string, fetchCfg *upgrade.WDAFetchConfig, acquireLockFn func(context.Context, string, string, time.Duration) (*lock.Handle, error), args ...string) (int, struct {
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
			Home:              stateDir,
			Cwd:               stateDir,
			Now:               time.Now,
			WDAFetch:          fetchCfg,
			acquireConfigLock: acquireLockFn,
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
	runCLI := func(t *testing.T, stateDir, binDir string, fetchCfg *upgrade.WDAFetchConfig, args ...string) (int, struct {
		OK    bool            `json:"ok"`
		Data  lendSetupOutput `json:"data"`
		Error *envelope.Error `json:"error"`
	}) {
		t.Helper()
		return runCLIWithOpts(t, stateDir, binDir, fetchCfg, nil, args...)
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
		evalEmpty := ioshost.LiveWDAEligibility(ioshost.WDAConfig{StateDir: emptyState, Version: upgrade.PinnedWDAVersion})
		if got := evalEmpty(simDev); got != hostcap.WDANotBuilt {
			t.Fatalf("empty sim eligibility = %q, want not_built", got)
		}
		if got := evalEmpty(physDev); got != hostcap.WDAUnsigned {
			t.Fatalf("empty physical eligibility = %q, want unsigned", got)
		}

		// After sim-only setup (stateDir1): sim -> eligible, physical -> unsigned.
		cfg1, ok1, err1 := lend.LoadConfig(stateDir1)
		if err1 != nil || !ok1 || cfg1.IOSWDA == nil || cfg1.IOSWDA.Generation == "" {
			t.Fatalf("expected committed generation in stateDir1 config: ok=%v cfg=%+v err=%v", ok1, cfg1, err1)
		}
		evalSimOnly := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir1, cfg1))
		if got := evalSimOnly(simDev); got != hostcap.WDAEligible {
			t.Fatalf("sim-only sim eligibility = %q, want eligible", got)
		}
		if got := evalSimOnly(physDev); got != hostcap.WDAUnsigned {
			t.Fatalf("sim-only physical eligibility = %q, want unsigned", got)
		}

		// Team configured but physical not built yet -> not_built.
		evalNotBuiltPhys := ioshost.LiveWDAEligibility(ioshost.WDAConfig{
			StateDir: stateDir1, Version: upgrade.PinnedWDAVersion, Generation: cfg1.IOSWDA.Generation,
			AppleTeamID: "TEAM123456", BundleID: "com.loaful.device-slot.wda.team123456",
		})
		if got := evalNotBuiltPhys(physDev); got != hostcap.WDANotBuilt {
			t.Fatalf("unbuilt physical with team eligibility = %q, want not_built", got)
		}

		// After full setup (stateDir2): both sim and physical -> eligible for matching team+bundle,
		// and a different team/bundle stays not_built (S3-5).
		if loaded.IOSWDA.Generation == "" {
			t.Fatalf("expected committed generation in stateDir2 config: %+v", loaded.IOSWDA)
		}
		evalFull := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir2, loaded))
		if got := evalFull(simDev); got != hostcap.WDAEligible {
			t.Fatalf("full sim eligibility = %q, want eligible", got)
		}
		if got := evalFull(physDev); got != hostcap.WDAEligible {
			t.Fatalf("full physical eligibility = %q, want eligible", got)
		}
		evalWrongTeam := ioshost.LiveWDAEligibility(ioshost.WDAConfig{
			StateDir: stateDir2, Version: upgrade.PinnedWDAVersion, Generation: loaded.IOSWDA.Generation,
			AppleTeamID: "OTHERTEAM9", BundleID: "com.loaful.device-slot.wda.otherteam9",
		})
		if got := evalWrongTeam(physDev); got != hostcap.WDANotBuilt {
			t.Fatalf("wrong-team physical eligibility = %q, want not_built", got)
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

	// S3-2: Local tarball setup MUST NOT populate or poison the verified pinned
	// source cache for a subsequent `lend setup --ios` in the SAME state dir.
	t.Run("regression_S3_2_local_tarball_isolated_from_pinned_fetch_cache", func(t *testing.T) {
		stateDir := t.TempDir()
		binDir := t.TempDir()
		xbLog := filepath.Join(t.TempDir(), "xb-s32.log")
		writeFakeXcodebuild(t, binDir, xbLog)

		localBytes, _ := makeFakeWDATarGz(t, "// UNTRUSTED LOCAL TARBALL")
		localPath := filepath.Join(t.TempDir(), "local-custom.tar.gz")
		if err := os.WriteFile(localPath, localBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		fetchCfg := &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}
		hits0 := fetchHits.Load()

		// 1. Run local-tarball setup first.
		code, doc := runCLI(t, stateDir, binDir, fetchCfg, "--ios", "--wda-project", localPath)
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil || doc.Data.IOSWDA.SourceMode != "local_tarball" || doc.Data.IOSWDA.Fetched {
			t.Fatalf("local_tarball setup failed: code=%d doc=%+v", code, doc)
		}
		if fetchHits.Load() != hits0 {
			t.Fatalf("local_tarball unexpectedly hit pinned server")
		}
		if _, err := os.Stat(ios.WDASourceDir(stateDir, upgrade.PinnedWDAVersion)); !os.IsNotExist(err) {
			t.Fatalf("local_tarball wrote into verified pinned source cache %s", ios.WDASourceDir(stateDir, upgrade.PinnedWDAVersion))
		}

		// 2. Now run plain `lend setup --ios` in the SAME stateDir: MUST fetch pinned archive!
		code, doc = runCLI(t, stateDir, binDir, fetchCfg, "--ios")
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil {
			t.Fatalf("pinned setup after local_tarball failed: code=%d doc=%+v", code, doc)
		}
		if doc.Data.IOSWDA.SourceMode != "pinned_fetch" || !doc.Data.IOSWDA.Fetched {
			t.Fatalf("expected pinned_fetch with Fetched=true after local_tarball, got %+v", doc.Data.IOSWDA)
		}
		if fetchHits.Load() != hits0+1 {
			t.Fatalf("expected 1 pinned download after local_tarball, got %d", fetchHits.Load()-hits0)
		}

		// 3. A third pinned setup hits the verified cache cleanly (Fetched=false).
		code, doc = runCLI(t, stateDir, binDir, fetchCfg, "--ios")
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil || doc.Data.IOSWDA.Fetched {
			t.Fatalf("expected verified cache hit on repeat pinned_fetch, got code=%d doc=%+v", code, doc)
		}
		if fetchHits.Load() != hits0+1 {
			t.Fatalf("repeat pinned_fetch unexpectedly re-downloaded")
		}

		// 4. Tampering with a file inside the verified pinned cache invalidates provenance and forces re-fetch!
		pbx := filepath.Join(ios.WDASourceDir(stateDir, upgrade.PinnedWDAVersion), "WebDriverAgent.xcodeproj", "project.pbxproj")
		if err := os.WriteFile(pbx, []byte("// TAMPERED"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, doc = runCLI(t, stateDir, binDir, fetchCfg, "--ios")
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil || !doc.Data.IOSWDA.Fetched {
			t.Fatalf("expected tampered pinned cache to force re-fetch, got code=%d doc=%+v", code, doc)
		}
		if fetchHits.Load() != hits0+2 {
			t.Fatalf("expected re-download after cache tamper, got %d", fetchHits.Load()-hits0)
		}
	})

	// S3-4: Failed rebuild preserves previous active generation & config, and
	// concurrent `lend setup --ios` invocations never leave config & active
	// build artifacts describing different teams/bundles.
	t.Run("regression_S3_4_staged_generation_preserves_active_on_fail_and_concurrent_setup", func(t *testing.T) {
		stateDir := t.TempDir()
		binOK := t.TempDir()
		writeFakeXcodebuild(t, binOK, filepath.Join(t.TempDir(), "xb-ok.log"))
		fetchCfg := &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}

		// 1. Establish initial valid generation for TEAMAAAAAA.
		code, doc := runCLI(t, stateDir, binOK, fetchCfg, "--ios", "--apple-team-id", "TEAMAAAAAA")
		if code != 0 || !doc.OK || doc.Data.IOSWDA == nil || !doc.Data.IOSWDA.PhysicalBuilt {
			t.Fatalf("initial TEAMAAAAAA setup failed: code=%d doc=%+v", code, doc)
		}
		physDev := hostcap.DiscoveredDevice{Platform: "ios", DeviceKind: "physical", Serial: "PHYS-S34"}

		// 2. Failed rebuild for TEAMBBBBBB MUST NOT corrupt active TEAMAAAAAA generation or config.
		binFail := t.TempDir()
		writeFakeXcodebuildWithOpts(t, binFail, filepath.Join(t.TempDir(), "xb-fail.log"), fakeXcodeOpts{failPhysical: true})
		codeFail, _ := runCLI(t, stateDir, binFail, fetchCfg, "--ios", "--apple-team-id", "TEAMBBBBBB")
		if codeFail == 0 {
			t.Fatalf("expected failing physical rebuild to return non-zero")
		}
		cfgAfterFail, ok, err := lend.LoadConfig(stateDir)
		if err != nil || !ok || cfgAfterFail.IOSWDA == nil || cfgAfterFail.IOSWDA.AppleTeamID != "TEAMAAAAAA" {
			t.Fatalf("failed rebuild corrupted lend/config.json: ok=%v cfg=%+v err=%v", ok, cfgAfterFail, err)
		}
		evalAfterFail := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir, cfgAfterFail))
		if got := evalAfterFail(physDev); got != hostcap.WDAEligible {
			t.Fatalf("failed rebuild corrupted active TEAMAAAAAA artifacts: eligibility=%q, want eligible", got)
		}

		// 2b. Interrupted publication before SaveConfig (S3-4): even if a
		// complete newer generation for TEAMBBBBBB (including its manifest.json)
		// is staged on disk and the process crashes BEFORE lend.SaveConfig,
		// lookup for the on-disk TEAMAAAAAA config MUST still resolve TEAMAAAAAA
		// as eligible (single commit point = lend/config.json)!
		uncommittedGen := ios.NewWDAGenerationID()
		uncommittedDir := ios.WDAGenerationDir(stateDir, upgrade.PinnedWDAVersion, uncommittedGen)
		wdaSrcDir := ios.WDASourceDir(stateDir, upgrade.PinnedWDAVersion)
		envOK := func(k string) string {
			if k == "PATH" {
				return binOK + ":/usr/bin:/bin"
			}
			return ""
		}
		if err := (ios.Runner{}).BuildWDASimulator(context.Background(), envOK, ios.WDABuildOptions{
			ProjectDir:     wdaSrcDir,
			DerivedDataDir: filepath.Join(uncommittedDir, "build-sim"),
		}); err != nil {
			t.Fatalf("stage uncommitted sim: %v", err)
		}
		if err := (ios.Runner{}).BuildWDAPhysical(context.Background(), envOK, ios.WDABuildOptions{
			ProjectDir:     wdaSrcDir,
			DerivedDataDir: filepath.Join(uncommittedDir, "build-ios"),
			AppleTeamID:    "TEAMBBBBBB",
			WDABundleID:    "com.loaful.device-slot.wda.teambbbbbb",
		}); err != nil {
			t.Fatalf("stage uncommitted phys: %v", err)
		}
		if err := ios.WriteWDAGenerationManifest(uncommittedDir, ios.WDAGenerationManifest{
			Generation:        uncommittedGen,
			WDAVersion:        upgrade.PinnedWDAVersion,
			SimBuilt:          true,
			PhysicalBuilt:     true,
			AppleTeamID:       "TEAMBBBBBB",
			WDABundleID:       "com.loaful.device-slot.wda.teambbbbbb",
			RunnerBundleID:    ios.RunnerBundleID("com.loaful.device-slot.wda.teambbbbbb", false),
			CompletedUnixNano: time.Now().UTC().Add(time.Second).UnixNano(),
		}); err != nil {
			t.Fatalf("write uncommitted manifest: %v", err)
		}
		// Simulate crash before SaveConfig: on-disk lend/config.json is still TEAMAAAAAA.
		evalCrash := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir, cfgAfterFail))
		if got := evalCrash(physDev); got != hostcap.WDAEligible {
			t.Fatalf("interrupted publication before SaveConfig broke on-disk TEAMAAAAAA lookup: eligibility=%q, want eligible", got)
		}

		// S3-10: After one real successful publish (TEAMCCCCCC), the interrupted
		// TEAMBBBBBB manifest MUST be pruned while the previous committed
		// TEAMAAAAAA generation stays intact for an in-flight `lend accept`
		// reader holding cfgAfterFail.
		codeSingle, docSingle := runCLI(t, stateDir, binOK, fetchCfg, "--ios", "--apple-team-id", "TEAMCCCCCC", "--wda-bundle-id", "com.example.wda.c")
		if codeSingle != 0 || !docSingle.OK {
			t.Fatalf("single publish after interrupted manifest failed: code=%d doc=%+v", codeSingle, docSingle)
		}
		if got := evalCrash(physDev); got != hostcap.WDAEligible {
			t.Fatalf("S3-10: reader of previous committed TEAMAAAAAA config after one publish: got=%q want=eligible", got)
		}
		if _, err := os.Stat(uncommittedDir); !os.IsNotExist(err) {
			t.Fatalf("S3-10: expected interrupted uncommitted generation to be pruned, stat err=%v", err)
		}

		// 3. Concurrent setup for TEAMCCCCCC/com.c.wda vs TEAMDDDDDD/com.d.wda
		// MUST always leave lend/config.json and active.json/artifacts agreeing!
		binSlow := t.TempDir()
		writeFakeXcodebuildWithOpts(t, binSlow, filepath.Join(t.TempDir(), "xb-slow.log"), fakeXcodeOpts{sleepSec: "0.15"})
		var wg sync.WaitGroup
		wg.Add(2)
		var codeC, codeD int
		go func() {
			defer wg.Done()
			codeC, _ = runCLI(t, stateDir, binSlow, fetchCfg, "--ios", "--apple-team-id", "TEAMCCCCCC", "--wda-bundle-id", "com.example.wda.c")
		}()
		go func() {
			defer wg.Done()
			time.Sleep(40 * time.Millisecond)
			codeD, _ = runCLI(t, stateDir, binSlow, fetchCfg, "--ios", "--apple-team-id", "TEAMDDDDDD", "--wda-bundle-id", "com.example.wda.d")
		}()
		wg.Wait()
		if codeC != 0 || codeD != 0 {
			t.Fatalf("concurrent explicit setups should both complete cleanly, got codeC=%d codeD=%d", codeC, codeD)
		}
		finalCfg, ok, err := lend.LoadConfig(stateDir)
		if err != nil || !ok || finalCfg.IOSWDA == nil {
			t.Fatalf("LoadConfig after concurrent setup: ok=%v err=%v", ok, err)
		}
		winTeam := finalCfg.IOSWDA.AppleTeamID
		winBundle := finalCfg.IOSWDA.EffectiveWDABundleID()
		if winTeam != "TEAMCCCCCC" && winTeam != "TEAMDDDDDD" {
			t.Fatalf("unexpected winning team %q", winTeam)
		}
		if (winTeam == "TEAMCCCCCC" && winBundle != "com.example.wda.c") || (winTeam == "TEAMDDDDDD" && winBundle != "com.example.wda.d") {
			t.Fatalf("config team/bundle skewed: team=%q bundle=%q", winTeam, winBundle)
		}
		evalWin := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir, finalCfg))
		if got := evalWin(physDev); got != hostcap.WDAEligible {
			t.Fatalf("active generation skewed from published lend/config.json (%s/%s): eligibility=%q", winTeam, winBundle, got)
		}
		// Ensure unused failed/superseded generation directories are not accumulating.
		gens, _ := os.ReadDir(ios.WDAGenerationsDir(stateDir, finalCfg.IOSWDA.EffectiveWDAVersion()))
		if len(gens) > 2 {
			t.Fatalf("expected old generations pruned, found %d entries", len(gens))
		}
	})

	// S3-9 + S3-10: Simulator-only rebuild interrupted after manifest write
	// under config.lock and before SaveConfig MUST NOT become visible to
	// lock-free discovery or launch readers in ANY state:
	//   (a) committed config with ios_wda.generation,
	//   (b) first-time setup with no lend/config.json yet,
	//   (c) legacy V1 config predating ios_wda.generation (and its first
	//       migration publish MUST preserve the real legacy predecessor and
	//       prune the interrupted pending manifest).
	t.Run("regression_S3_9_sim_rebuild_not_visible_before_config_commit", func(t *testing.T) {
		binOK := t.TempDir()
		writeFakeXcodebuild(t, binOK, filepath.Join(t.TempDir(), "xb-s39.log"))
		fetchCfg := &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}
		envOK := func(k string) string {
			if k == "PATH" {
				return binOK + ":/usr/bin:/bin"
			}
			return ""
		}
		simDev := hostcap.DiscoveredDevice{Platform: "ios", DeviceKind: "simulator", Serial: "SIM-S39"}

		// Helper: stage an interrupted generation manifest under config.lock
		// exactly as runLendSetup writes it (RequireConfigPin: true), without SaveConfig.
		stageInterruptedSim := func(t *testing.T, stateDir, srcDir string) (string, string) {
			t.Helper()
			gen := ios.NewWDAGenerationID()
			dir := ios.WDAGenerationDir(stateDir, upgrade.PinnedWDAVersion, gen)
			if err := (ios.Runner{}).BuildWDASimulator(context.Background(), envOK, ios.WDABuildOptions{
				ProjectDir:     srcDir,
				DerivedDataDir: filepath.Join(dir, "build-sim"),
			}); err != nil {
				t.Fatalf("build interrupted sim gen: %v", err)
			}
			cfgLock, err := lock.AcquireNamed(context.Background(), lend.LendDir(stateDir), lend.ConfigLockFilename, lock.DefaultTimeout)
			if err != nil {
				t.Fatalf("acquire config.lock: %v", err)
			}
			defer func() { _ = cfgLock.Release() }()
			ts, err := ios.NextWDAGenerationTimestamp(stateDir, upgrade.PinnedWDAVersion, time.Now())
			if err != nil {
				t.Fatalf("NextWDAGenerationTimestamp: %v", err)
			}
			if err := ios.WriteWDAGenerationManifest(dir, ios.WDAGenerationManifest{
				Generation:        gen,
				WDAVersion:        upgrade.PinnedWDAVersion,
				SimBuilt:          true,
				CompletedUnixNano: ts,
				RequireConfigPin:  true,
			}); err != nil {
				t.Fatalf("write interrupted manifest: %v", err)
			}
			return gen, dir
		}

		// (a) Committed config with ios_wda.generation.
		statePinned := t.TempDir()
		code, doc := runCLI(t, statePinned, binOK, fetchCfg, "--ios")
		if code != 0 || !doc.OK {
			t.Fatalf("initial sim-only setup failed: code=%d doc=%+v", code, doc)
		}
		committedCfg, ok, err := lend.LoadConfig(statePinned)
		if err != nil || !ok || committedCfg.IOSWDA == nil || committedCfg.IOSWDA.Generation == "" {
			t.Fatalf("expected committed generation in sim-only config: ok=%v cfg=%+v err=%v", ok, committedCfg, err)
		}
		committedGen := committedCfg.IOSWDA.Generation
		stageInterruptedSim(t, statePinned, ios.WDASourceDir(statePinned, upgrade.PinnedWDAVersion))

		cfgNow, ok, err := lend.LoadConfig(statePinned)
		if err != nil || !ok || cfgNow.IOSWDA == nil {
			t.Fatalf("LoadConfig: ok=%v err=%v", ok, err)
		}
		wdaCfg := iosWDAConfigFromLend(statePinned, cfgNow)
		arts := ios.FindWDABuildArtifactsForConfig(wdaCfg.StateDir, wdaCfg.Version, ios.WDALookupConfig{
			AppleTeamID: wdaCfg.AppleTeamID,
			WDABundleID: wdaCfg.BundleID,
			Generation:  wdaCfg.Generation,
		})
		if !arts.SimBuilt || arts.Generation != committedGen {
			t.Fatalf("pinned lookup before SaveConfig selected %q (SimBuilt=%v) instead of committed %q", arts.Generation, arts.SimBuilt, committedGen)
		}

		// (b) First-time setup interrupted before SaveConfig (no lend/config.json yet).
		stateFirst := t.TempDir()
		stageInterruptedSim(t, stateFirst, ios.WDASourceDir(statePinned, upgrade.PinnedWDAVersion))
		emptyCfg, existed, err := lend.LoadConfig(stateFirst)
		if err != nil || existed {
			t.Fatalf("expected no config yet in stateFirst: existed=%v err=%v", existed, err)
		}
		evalFirst := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateFirst, emptyCfg))
		if got := evalFirst(simDev); got != hostcap.WDANotBuilt {
			t.Fatalf("first setup interrupted before SaveConfig: discovery got %q want not_built", got)
		}

		// (c) Legacy V1 config without ios_wda.generation (historical manifest
		// without RequireConfigPin) + interrupted same-settings rebuild +
		// first migration publish (S3-9 + S3-10).
		stateLegacy := t.TempDir()
		codeL, docL := runCLI(t, stateLegacy, binOK, fetchCfg, "--ios")
		if codeL != 0 || !docL.OK {
			t.Fatalf("seed legacy state failed: code=%d doc=%+v", codeL, docL)
		}
		legacyCfg, ok, err := lend.LoadConfig(stateLegacy)
		if err != nil || !ok || legacyCfg.IOSWDA == nil || legacyCfg.IOSWDA.Generation == "" {
			t.Fatalf("load seeded legacy state: ok=%v cfg=%+v err=%v", ok, legacyCfg, err)
		}
		legacyGen := legacyCfg.IOSWDA.Generation
		legacyGenDir := ios.WDAGenerationDir(stateLegacy, upgrade.PinnedWDAVersion, legacyGen)
		// Rewrite genA's manifest and lend/config.json to match a historical
		// pre-generation installation (no RequireConfigPin, no ios_wda.generation).
		if err := ios.WriteWDAGenerationManifest(legacyGenDir, ios.WDAGenerationManifest{
			Generation:        legacyGen,
			WDAVersion:        upgrade.PinnedWDAVersion,
			SimBuilt:          true,
			CompletedUnixNano: time.Now().UTC().Add(-time.Second).UnixNano(),
		}); err != nil {
			t.Fatalf("write historical manifest: %v", err)
		}
		legacyCfg.IOSWDA.Generation = ""
		if _, err := lend.SaveConfig(stateLegacy, legacyCfg); err != nil {
			t.Fatalf("save legacy v1 config without generation: %v", err)
		}

		// Stage interrupted same-settings rebuild B (RequireConfigPin: true, no SaveConfig).
		_, interruptedBDir := stageInterruptedSim(t, stateLegacy, ios.WDASourceDir(stateLegacy, upgrade.PinnedWDAVersion))

		// Lock-free lookup with legacy config MUST still select legacyGen, NOT B.
		legacyReadCfg, _, err := lend.LoadConfig(stateLegacy)
		if err != nil {
			t.Fatalf("LoadConfig legacy: %v", err)
		}
		wdaLegacy := iosWDAConfigFromLend(stateLegacy, legacyReadCfg)
		artsLegacy := ios.FindWDABuildArtifactsForConfig(wdaLegacy.StateDir, wdaLegacy.Version, ios.WDALookupConfig{
			AppleTeamID: wdaLegacy.AppleTeamID,
			WDABundleID: wdaLegacy.BundleID,
			Generation:  wdaLegacy.Generation,
		})
		if !artsLegacy.SimBuilt || artsLegacy.Generation != legacyGen {
			t.Fatalf("legacy lookup before SaveConfig selected %q instead of committed %q", artsLegacy.Generation, legacyGen)
		}

		// S3-10: Now run ONE real `lend setup --ios` migration publish C.
		// C MUST preserve legacyGen on disk and prune interrupted B!
		codeMig, docMig := runCLI(t, stateLegacy, binOK, fetchCfg, "--ios")
		if codeMig != 0 || !docMig.OK {
			t.Fatalf("legacy migration publish failed: code=%d doc=%+v", codeMig, docMig)
		}
		if _, err := os.Stat(legacyGenDir); err != nil {
			t.Fatalf("S3-10: actual previous legacy generation %s lost after one publish: %v", legacyGen, err)
		}
		if _, err := os.Stat(interruptedBDir); !os.IsNotExist(err) {
			t.Fatalf("S3-10: interrupted pending generation B was not pruned: stat err=%v", err)
		}
		migratedCfg, ok, err := lend.LoadConfig(stateLegacy)
		if err != nil || !ok || migratedCfg.IOSWDA == nil || migratedCfg.IOSWDA.Generation == "" || migratedCfg.IOSWDA.Generation == legacyGen {
			t.Fatalf("expected migrated config to commit new generation, got ok=%v cfg=%+v err=%v", ok, migratedCfg, err)
		}
		gens, _ := os.ReadDir(ios.WDAGenerationsDir(stateLegacy, upgrade.PinnedWDAVersion))
		if len(gens) != 2 {
			t.Fatalf("expected exactly 2 generations (migrated + legacy predecessor), got %d", len(gens))
		}
	})

	// S3-4 + S3-11 deterministic concurrency race: while Writer D holds
	// config.lock and runs PruneOldWDAGenerations, a concurrent Writer C that
	// has entered the contended config.lock acquisition MUST NOT have written
	// manifest.json yet and MUST NOT be pruned before it acquires config.lock
	// and calls SaveConfig. Joins Writer C on every exit path with zero sleeps.
	t.Run("regression_S3_4_manifest_not_written_before_config_lock_survives_concurrent_prune", func(t *testing.T) {
		stateDir := t.TempDir()
		binOK := t.TempDir()
		writeFakeXcodebuild(t, binOK, filepath.Join(t.TempDir(), "xb-ok.log"))
		fetchCfg := &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}

		// Seed initial generation A and a synthetic future-timestamped uncommitted generation.
		code, doc := runCLI(t, stateDir, binOK, fetchCfg, "--ios", "--apple-team-id", "TEAMAAAAAA")
		if code != 0 || !doc.OK {
			t.Fatalf("seed TEAMAAAAAA failed: code=%d doc=%+v", code, doc)
		}
		futureGen := ios.NewWDAGenerationID()
		futureDir := ios.WDAGenerationDir(stateDir, upgrade.PinnedWDAVersion, futureGen)
		if err := os.MkdirAll(futureDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := ios.WriteWDAGenerationManifest(futureDir, ios.WDAGenerationManifest{
			Generation:        futureGen,
			WDAVersion:        upgrade.PinnedWDAVersion,
			SimBuilt:          true,
			CompletedUnixNano: time.Now().UTC().Add(5 * time.Second).UnixNano(),
		}); err != nil {
			t.Fatal(err)
		}

		// Record existing gen dir names before launching Writer C.
		beforeEntries, err := os.ReadDir(ios.WDAGenerationsDir(stateDir, upgrade.PinnedWDAVersion))
		if err != nil {
			t.Fatal(err)
		}
		known := make(map[string]bool, len(beforeEntries))
		for _, e := range beforeEntries {
			known[e.Name()] = true
		}

		// Acquire config.lock (simulating concurrent Writer D inside the publish critical section).
		cfgLock, err := lock.AcquireNamed(context.Background(), lend.LendDir(stateDir), lend.ConfigLockFilename, lock.DefaultTimeout)
		if err != nil {
			t.Fatalf("acquire config.lock: %v", err)
		}
		locked := true
		doneC := make(chan int, 1)
		writerStarted := false
		writerJoined := false
		defer func() {
			if locked {
				_ = cfgLock.Release()
				locked = false
			}
			if writerStarted && !writerJoined {
				select {
				case <-doneC:
				case <-time.After(10 * time.Second):
				}
			}
		}()

		// Acknowledge the exact contended config.lock acquisition attempt via
		// the package-private Process.acquireConfigLock seam (S3-11: zero sleep).
		enteredConfigLock := make(chan struct{}, 1)
		acquireLockC := func(ctx context.Context, dir, name string, timeout time.Duration) (*lock.Handle, error) {
			enteredConfigLock <- struct{}{}
			return lock.AcquireNamed(ctx, dir, name, timeout)
		}

		writerStarted = true
		go func() {
			c, _ := runCLIWithOpts(t, stateDir, binOK, fetchCfg, acquireLockC, "--ios", "--apple-team-id", "TEAMCCCCCC", "--wda-bundle-id", "com.example.wda.c")
			doneC <- c
		}()

		select {
		case <-enteredConfigLock:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for Writer C to reach config.lock")
		}

		// Find Writer C's staged directory and assert it has NO manifest.json
		// at the exact moment Writer C enters config.lock acquisition.
		entries, err := os.ReadDir(ios.WDAGenerationsDir(stateDir, upgrade.PinnedWDAVersion))
		if err != nil {
			t.Fatal(err)
		}
		var genC string
		for _, e := range entries {
			if e.IsDir() && !known[e.Name()] {
				genC = e.Name()
				break
			}
		}
		if genC == "" {
			t.Fatalf("Writer C did not create a staged generation dir")
		}
		genCDir := ios.WDAGenerationDir(stateDir, upgrade.PinnedWDAVersion, genC)
		if _, merr := os.Stat(filepath.Join(genCDir, "manifest.json")); !os.IsNotExist(merr) {
			t.Fatalf("Writer C wrote manifest.json BEFORE acquiring config.lock (err=%v)", merr)
		}

		// Simulate Writer D completing its own generation and pruning while holding config.lock.
		genD := ios.NewWDAGenerationID()
		genDDir := ios.WDAGenerationDir(stateDir, upgrade.PinnedWDAVersion, genD)
		if err := os.MkdirAll(genDDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := ios.WriteWDAGenerationManifest(genDDir, ios.WDAGenerationManifest{
			Generation:        genD,
			WDAVersion:        upgrade.PinnedWDAVersion,
			SimBuilt:          true,
			CompletedUnixNano: time.Now().UTC().UnixNano(),
			RequireConfigPin:  true,
		}); err != nil {
			t.Fatal(err)
		}
		ios.PruneOldWDAGenerations(stateDir, upgrade.PinnedWDAVersion, []string{genD}, 2)

		if _, serr := os.Stat(genCDir); serr != nil {
			t.Fatalf("concurrent PruneOldWDAGenerations deleted Writer C's staged dir before C acquired config.lock: %v", serr)
		}

		// Release config.lock and verify Writer C publishes TEAMCCCCCC cleanly with eligible artifacts.
		if err := cfgLock.Release(); err != nil {
			t.Fatalf("release config.lock: %v", err)
		}
		locked = false

		select {
		case codeC := <-doneC:
			writerJoined = true
			if codeC != 0 {
				t.Fatalf("Writer C failed after config.lock release: code=%d", codeC)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("Writer C timed out after config.lock release")
		}

		finalCfg, ok, err := lend.LoadConfig(stateDir)
		if err != nil || !ok || finalCfg.IOSWDA == nil || finalCfg.IOSWDA.AppleTeamID != "TEAMCCCCCC" || finalCfg.IOSWDA.Generation != genC {
			t.Fatalf("unexpected final config after Writer C publish: ok=%v cfg=%+v wantGen=%q err=%v", ok, finalCfg, genC, err)
		}
		physDev := hostcap.DiscoveredDevice{Platform: "ios", DeviceKind: "physical", Serial: "PHYS-LOCK"}
		evalC := ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir, finalCfg))
		if got := evalC(physDev); got != hostcap.WDAEligible {
			t.Fatalf("Writer C published config whose generation is not eligible: got=%q want=eligible", got)
		}
		gens, _ := os.ReadDir(ios.WDAGenerationsDir(stateDir, finalCfg.IOSWDA.EffectiveWDAVersion()))
		if len(gens) > 2 {
			t.Fatalf("expected <= 2 retained generations after Writer C prune, got %d", len(gens))
		}
	})

	// S3-5: Unsigned build output is rejected during setup and never published.
	t.Run("regression_S3_5_unsigned_physical_output_rejected_before_publish", func(t *testing.T) {
		stateDir := t.TempDir()
		binUnsigned := t.TempDir()
		writeFakeXcodebuildWithOpts(t, binUnsigned, filepath.Join(t.TempDir(), "xb-unsigned.log"), fakeXcodeOpts{omitSign: true})
		fetchCfg := &upgrade.WDAFetchConfig{
			URL: tlsSrv.URL + "/wda.tar.gz", ExpectedSHA256: archiveSHA, Client: tlsSrv.Client(),
		}
		code, doc := runCLI(t, stateDir, binUnsigned, fetchCfg, "--ios", "--apple-team-id", "TEAM999999")
		if code == 0 || doc.OK {
			t.Fatalf("expected unsigned physical WDA build to fail verification, got code=%d doc=%+v", code, doc)
		}
		if _, err := os.Stat(lend.ConfigPath(stateDir)); !os.IsNotExist(err) {
			t.Fatalf("failed unsigned setup must not persist lend/config.json")
		}
		eval := ioshost.LiveWDAEligibility(ioshost.WDAConfig{
			StateDir: stateDir, Version: upgrade.PinnedWDAVersion,
			AppleTeamID: "TEAM999999", BundleID: "com.loaful.device-slot.wda.team999999",
		})
		physDev := hostcap.DiscoveredDevice{Platform: "ios", DeviceKind: "physical", Serial: "PHYS-UNSIGNED"}
		if got := eval(physDev); got != hostcap.WDANotBuilt {
			t.Fatalf("unsigned physical artifacts must stay not_built, got %q", got)
		}
	})
}

var _ = fmt.Sprintf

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
