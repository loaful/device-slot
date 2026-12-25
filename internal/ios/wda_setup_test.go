package ios

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFakeWDABuildTools(t *testing.T, binDir, argvLog string, opts struct {
	failPhysical bool
	codesignExit int
	codesignTeam string
	omitSign     bool
}) (fakeXB string) {
	t.Helper()
	fakeXB = filepath.Join(binDir, "xcodebuild")
	failPhys := "0"
	if opts.failPhysical {
		failPhys = "1"
	}
	omitSign := "0"
	if opts.omitSign {
		omitSign = "1"
	}
	xbScript := `#!/bin/sh
echo "$@" >> "` + argvLog + `"
derived=""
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
	if err := os.WriteFile(fakeXB, []byte(xbScript), 0o755); err != nil {
		t.Fatal(err)
	}

	csScript := fmt.Sprintf(`#!/bin/sh
if [ "%d" != "0" ]; then
  echo "code object is not signed at all" >&2
  exit %d
fi
if [ "$1" = "--verify" ]; then
  exit 0
fi
app=""
for arg in "$@"; do app="$arg"; done
ident=$(sed -n 's/.*<key>CFBundleIdentifier<\/key><string>\([^<]*\)<\/string>.*/\1/p' "$app/Info.plist" | head -n 1)
team="%s"
if [ -z "$team" ]; then
  team=$(sed -n 's/.*<key>TeamIdentifier<\/key><array><string>\([^<]*\)<\/string>.*/\1/p' "$app/embedded.mobileprovision" | head -n 1)
fi
echo "Identifier=$ident" >&2
echo "TeamIdentifier=$team" >&2
exit 0
`, opts.codesignExit, opts.codesignExit, opts.codesignTeam)
	if err := os.WriteFile(filepath.Join(binDir, "codesign"), []byte(csScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeXB
}

// writeWDAGeneration finishes generation m.Generation of stateDir with its
// manifest, whatever build is in it, and returns its directory.
func writeWDAGeneration(t *testing.T, stateDir string, m WDAGenerationManifest) string {
	t.Helper()
	dir := WDAGenerationDir(stateDir, m.WDAVersion, m.Generation)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteWDAGenerationManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWDABuildAndFindArtifacts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	projDir := filepath.Join(dir, "wda-src")
	if err := os.MkdirAll(filepath.Join(projDir, "WebDriverAgent.xcodeproj"), 0o700); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	argvLog := filepath.Join(dir, "xcodebuild.args")
	fakeXB := writeFakeWDABuildTools(t, binDir, argvLog, struct {
		failPhysical bool
		codesignExit int
		codesignTeam string
		omitSign     bool
	}{})
	getenv := func(k string) string {
		if k == "PATH" {
			return binDir + ":/usr/bin:/bin"
		}
		return ""
	}

	stateDir := filepath.Join(dir, "state")
	ver := "v16.15.3"
	lookup := WDALookupConfig{
		AppleTeamID: "ABCDE12345",
		WDABundleID: "com.loaful.device-slot.wda.abcde12345",
		Generation:  "gen-built",
	}
	genDir := WDAGenerationDir(stateDir, ver, lookup.Generation)
	if arts := FindWDABuildArtifactsForConfig(stateDir, ver, lookup); arts.SimBuilt || arts.PhysicalBuilt {
		t.Fatalf("expected no built artifacts initially, got %+v", arts)
	}

	r := Runner{}
	ctx := context.Background()
	if err := r.BuildWDASimulator(ctx, getenv, WDABuildOptions{
		ProjectDir:     projDir,
		DerivedDataDir: filepath.Join(genDir, "build-sim"),
		XcodebuildPath: fakeXB,
	}); err != nil {
		t.Fatalf("BuildWDASimulator: %v", err)
	}
	if err := r.BuildWDAPhysical(ctx, getenv, WDABuildOptions{
		ProjectDir:     projDir,
		DerivedDataDir: filepath.Join(genDir, "build-ios"),
		XcodebuildPath: fakeXB,
		AppleTeamID:    lookup.AppleTeamID,
		WDABundleID:    lookup.WDABundleID,
	}); err != nil {
		t.Fatalf("BuildWDAPhysical: %v", err)
	}

	writeWDAGeneration(t, stateDir, WDAGenerationManifest{
		Generation:     lookup.Generation,
		WDAVersion:     ver,
		SimBuilt:       true,
		PhysicalBuilt:  true,
		AppleTeamID:    lookup.AppleTeamID,
		WDABundleID:    lookup.WDABundleID,
		RunnerBundleID: RunnerBundleID(lookup.WDABundleID, false),
	})
	arts := FindWDABuildArtifactsForConfig(stateDir, ver, lookup)
	if !arts.SimBuilt || !arts.PhysicalBuilt {
		t.Fatalf("expected both sim and physical artifacts built, got %+v", arts)
	}
	if !strings.HasSuffix(arts.SimRunnerApp, "Debug-iphonesimulator/WebDriverAgentRunner-Runner.app") {
		t.Fatalf("unexpected SimRunnerApp: %q", arts.SimRunnerApp)
	}
	if !strings.HasSuffix(arts.PhysicalXCTestRun, "iphoneos27.0-arm64.xctestrun") {
		t.Fatalf("unexpected PhysicalXCTestRun: %q", arts.PhysicalXCTestRun)
	}
	// S3-5: Positive physical artifact MUST be directly consumable by WritePerLeaseXCTestRun.
	patchedXCTestRun := filepath.Join(t.TempDir(), "per-lease.xctestrun")
	if err := WritePerLeaseXCTestRun(arts.PhysicalXCTestRun, patchedXCTestRun, map[string]string{
		"USE_IP":                        "127.0.0.1",
		"USE_PORT":                      "8100",
		"MJPEG_SERVER_PORT":             "9100",
		"UPGRADE_TIMESTAMP":             "ds-wda-probe-token",
		"WDA_PRODUCT_BUNDLE_IDENTIFIER": "com.loaful.device-slot.wda.abcde12345.xctrunner",
	}); err != nil {
		t.Fatalf("WritePerLeaseXCTestRun failed on PhysicalBuilt artifact: %v", err)
	}
	patchedRaw, err := os.ReadFile(patchedXCTestRun)
	if err != nil || !strings.Contains(string(patchedRaw), "ds-wda-probe-token") || !strings.Contains(string(patchedRaw), "127.0.0.1") {
		t.Fatalf("patched xctestrun missing injected env vars: err=%v raw=%s", err, string(patchedRaw))
	}

	rawArgs, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 xcodebuild invocations, got %d:\n%s", len(lines), string(rawArgs))
	}
	if !strings.Contains(lines[0], "CODE_SIGNING_ALLOWED=NO") || !strings.Contains(lines[0], "generic/platform=iOS Simulator") {
		t.Fatalf("unexpected sim xcodebuild argv: %s", lines[0])
	}
	for _, want := range []string{"generic/platform=iOS", "DEVELOPMENT_TEAM=ABCDE12345", "CODE_SIGN_STYLE=Automatic", "PRODUCT_BUNDLE_IDENTIFIER=com.loaful.device-slot.wda.abcde12345"} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("physical xcodebuild argv missing %q: %s", want, lines[1])
		}
	}

	if got := RunnerBundleID("com.loaful.device-slot.wda.abcde12345", true); got != DefaultWDARunnerBundleID {
		t.Fatalf("sim RunnerBundleID = %q, want %q", got, DefaultWDARunnerBundleID)
	}
	if got := RunnerBundleID("com.loaful.device-slot.wda.abcde12345", false); got != "com.loaful.device-slot.wda.abcde12345.xctrunner" {
		t.Fatalf("physical RunnerBundleID = %q", got)
	}
}

// TestRegressionS3_5PhysicalArtifactsRejectEmptyUnsignedWrongTeamWrongBundleExpired
// verifies S3-5: empty stub files, unsigned bundles, wrong-team or wrong-bundle
// products, expired provisioning profiles, and codesign failures NEVER qualify
// as PhysicalBuilt / eligible, while binary Info.plist (bplist00) parses cleanly.
func TestRegressionS3_5PhysicalArtifactsRejectEmptyUnsignedWrongTeamWrongBundleExpired(t *testing.T) {
	t.Parallel()

	ver := "v16.15.3"
	team := "TEAM123456"
	bundle := "com.loaful.device-slot.wda.team123456"
	runnerBundle := RunnerBundleID(bundle, false)
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

	const gen = "gen-signed"
	physProducts := func(st string) string {
		return filepath.Join(WDAGenerationDir(st, ver, gen), "build-ios", "Build", "Products")
	}
	// The manifest vouches for the build every time: only what is on disk can
	// make it ineligible.
	physicalBuild := func(t *testing.T, st string) WDABuildArtifacts {
		t.Helper()
		writeWDAGeneration(t, st, WDAGenerationManifest{
			Generation: gen, WDAVersion: ver, PhysicalBuilt: true,
			AppleTeamID: team, WDABundleID: bundle, RunnerBundleID: runnerBundle,
		})
		return FindWDABuildArtifactsForConfig(st, ver, WDALookupConfig{AppleTeamID: team, WDABundleID: bundle, Generation: gen, Now: now})
	}

	// 1. Empty 0-byte stub files (the old permissive fixture) MUST NOT qualify.
	t.Run("empty_stub_files_ineligible", func(t *testing.T) {
		st := t.TempDir()
		prod := physProducts(st)
		app := filepath.Join(prod, "Debug-iphoneos", "WebDriverAgentRunner-Runner.app")
		_ = os.MkdirAll(app, 0o700)
		_ = os.WriteFile(filepath.Join(app, "Info.plist"), nil, 0o600)
		_ = os.WriteFile(filepath.Join(prod, "WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun"), nil, 0o600)
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("0-byte stub files must not report PhysicalBuilt=true")
		}
	})

	// Helper to create a valid complete signed physical artifact tree.
	makeCompleteSigned := func(t *testing.T, st, provTeam, provAppID, infoBundle, expDate string, binaryInfo bool) string {
		t.Helper()
		prod := physProducts(st)
		app := filepath.Join(prod, "Debug-iphoneos", "WebDriverAgentRunner-Runner.app")
		_ = os.MkdirAll(filepath.Join(app, "PlugIns", "WebDriverAgentRunner.xctest"), 0o700)
		_ = os.MkdirAll(filepath.Join(app, "_CodeSignature"), 0o700)
		if binaryInfo {
			w := &bplistWriter{}
			raw, err := w.encode(bpDict{{"CFBundleIdentifier", infoBundle}})
			if err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(app, "Info.plist"), raw, 0o600)
		} else {
			_ = os.WriteFile(filepath.Join(app, "Info.plist"), []byte(
				`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>`+infoBundle+`</string></dict></plist>`,
			), 0o600)
		}
		_ = os.WriteFile(filepath.Join(app, "WebDriverAgentRunner-Runner"), []byte("macho-stub"), 0o755)
		_ = os.WriteFile(filepath.Join(app, "PlugIns", "WebDriverAgentRunner.xctest", "Info.plist"), []byte(`<plist version="1.0"><dict/></plist>`), 0o600)
		_ = os.WriteFile(filepath.Join(app, "_CodeSignature", "CodeResources"), []byte(`<plist version="1.0"><dict/></plist>`), 0o600)
		_ = os.WriteFile(filepath.Join(app, "embedded.mobileprovision"), []byte(
			`CMS<?xml version="1.0"?><plist version="1.0"><dict>`+
				`<key>TeamIdentifier</key><array><string>`+provTeam+`</string></array>`+
				`<key>ExpirationDate</key><date>`+expDate+`</date>`+
				`<key>Entitlements</key><dict><key>application-identifier</key><string>`+provAppID+`</string></dict>`+
				`</dict></plist>END`,
		), 0o600)
		_ = os.WriteFile(filepath.Join(prod, "WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun"), []byte(
			`<?xml version="1.0"?><plist version="1.0"><dict><key>T</key><dict><key>TestHostPath</key><string>__TESTROOT__/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string><key>TestBundlePath</key><string>__TESTHOST__/PlugIns/WebDriverAgentRunner.xctest</string><key>EnvironmentVariables</key><dict></dict></dict></dict></plist>`,
		), 0o600)
		return app
	}

	t.Run("binary_bplist00_info_plist_and_wildcard_profile_eligible", func(t *testing.T) {
		st := t.TempDir()
		makeCompleteSigned(t, st, team, team+".*", runnerBundle, "2099-01-01T00:00:00Z", true)
		arts := physicalBuild(t, st)
		if !arts.PhysicalBuilt {
			t.Fatalf("expected valid signed bplist00 bundle with wildcard profile to report PhysicalBuilt=true")
		}
		if err := WritePerLeaseXCTestRun(arts.PhysicalXCTestRun, filepath.Join(t.TempDir(), "out.xctestrun"), map[string]string{"USE_IP": "127.0.0.1"}); err != nil {
			t.Fatalf("WritePerLeaseXCTestRun failed on eligible artifact: %v", err)
		}
	})

	t.Run("xctestrun_missing_environment_variables_ineligible", func(t *testing.T) {
		st := t.TempDir()
		makeCompleteSigned(t, st, team, team+"."+runnerBundle, runnerBundle, "2099-01-01T00:00:00Z", false)
		xr := filepath.Join(physProducts(st), "WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun")
		_ = os.WriteFile(xr, []byte(
			`<?xml version="1.0"?><plist version="1.0"><dict><key>T</key><dict><key>TestHostPath</key><string>__TESTROOT__/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string><key>TestBundlePath</key><string>__TESTHOST__/PlugIns/WebDriverAgentRunner.xctest</string></dict></dict></plist>`,
		), 0o600)
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("xctestrun without EnvironmentVariables cannot launch and must not report PhysicalBuilt=true")
		}
	})

	t.Run("binary_bplist00_xctestrun_ineligible", func(t *testing.T) {
		st := t.TempDir()
		makeCompleteSigned(t, st, team, team+"."+runnerBundle, runnerBundle, "2099-01-01T00:00:00Z", false)
		xr := filepath.Join(physProducts(st), "WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun")
		w := &bplistWriter{}
		raw, err := w.encode(bpDict{
			{"TestHostPath", "WebDriverAgentRunner-Runner.app"},
			{"TestBundlePath", "WebDriverAgentRunner.xctest"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(xr, raw, 0o600)
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("binary bplist00 xctestrun cannot be patched by WritePerLeaseXCTestRun and must not report PhysicalBuilt=true")
		}
	})

	t.Run("unsigned_missing_code_signature_ineligible", func(t *testing.T) {
		st := t.TempDir()
		app := makeCompleteSigned(t, st, team, team+"."+runnerBundle, runnerBundle, "2099-01-01T00:00:00Z", false)
		_ = os.RemoveAll(filepath.Join(app, "_CodeSignature"))
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("unsigned bundle without _CodeSignature must not report PhysicalBuilt=true")
		}
	})

	t.Run("wrong_team_ineligible", func(t *testing.T) {
		st := t.TempDir()
		makeCompleteSigned(t, st, "OTHERTEAM9", "OTHERTEAM9."+runnerBundle, runnerBundle, "2099-01-01T00:00:00Z", false)
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("wrong-team bundle must not report PhysicalBuilt=true")
		}
	})

	t.Run("wrong_bundle_id_ineligible", func(t *testing.T) {
		st := t.TempDir()
		makeCompleteSigned(t, st, team, team+".com.other.wda.xctrunner", "com.other.wda.xctrunner", "2099-01-01T00:00:00Z", false)
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("wrong-bundle product must not report PhysicalBuilt=true")
		}
	})

	t.Run("expired_mobileprovision_ineligible", func(t *testing.T) {
		st := t.TempDir()
		makeCompleteSigned(t, st, team, team+"."+runnerBundle, runnerBundle, "2020-01-01T00:00:00Z", false)
		arts := physicalBuild(t, st)
		if arts.PhysicalBuilt {
			t.Fatalf("expired provisioning profile must not report PhysicalBuilt=true")
		}
	})

	t.Run("codesign_failure_rejects_BuildWDAPhysical", func(t *testing.T) {
		dir := t.TempDir()
		projDir := filepath.Join(dir, "src")
		_ = os.MkdirAll(filepath.Join(projDir, "WebDriverAgent.xcodeproj"), 0o700)
		binDir := filepath.Join(dir, "bin")
		_ = os.MkdirAll(binDir, 0o700)
		fakeXB := writeFakeWDABuildTools(t, binDir, filepath.Join(dir, "xb.log"), struct {
			failPhysical bool
			codesignExit int
			codesignTeam string
			omitSign     bool
		}{codesignTeam: "WRONGTEAM1"})
		getenv := func(k string) string {
			if k == "PATH" {
				return binDir + ":/usr/bin:/bin"
			}
			return ""
		}
		err := (Runner{}).BuildWDAPhysical(context.Background(), getenv, WDABuildOptions{
			ProjectDir:     projDir,
			DerivedDataDir: filepath.Join(dir, "build-ios"),
			XcodebuildPath: fakeXB,
			AppleTeamID:    team,
			WDABundleID:    bundle,
		})
		if err == nil || !strings.Contains(err.Error(), "TeamIdentifier") {
			t.Fatalf("expected codesign TeamIdentifier mismatch error, got %v", err)
		}
	})
}

// TestRegressionS3_4PruneOldWDAGenerationsAndMonotonicTimestamp deterministically
// proves that PruneOldWDAGenerations always reserves a slot for keepGen (even
// when keepGen sorts after >= maxRetain newer completed generations), protects
// fresh incomplete staging directories from concurrent writers, and prunes
// stale incomplete directories.
func TestRegressionS3_4PruneOldWDAGenerationsAndMonotonicTimestamp(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	ver := "v16.15.3"
	writeCompleted := func(id string, ts int64) string {
		return writeWDAGeneration(t, stateDir, WDAGenerationManifest{Generation: id, WDAVersion: ver, SimBuilt: true, CompletedUnixNano: ts})
	}

	// KeepGen has an older timestamp than two other completed generations (index >= maxRetain).
	keepDir := writeCompleted("gen-keep", 1000)
	midDir := writeCompleted("gen-mid", 2000)
	newestDir := writeCompleted("gen-newest", 3000)

	// Fresh incomplete staging dir (no manifest.json) represents a concurrent
	// writer waiting for config.lock and MUST NOT be pruned.
	inProgressDir := WDAGenerationDir(stateDir, ver, "gen-inprogress")
	if err := os.MkdirAll(inProgressDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Stale incomplete staging dir (> 30m old, no manifest.json) MUST be pruned.
	staleDir := WDAGenerationDir(stateDir, ver, "gen-stale")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-45 * time.Minute)
	if err := os.Chtimes(staleDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	PruneOldWDAGenerations(stateDir, ver, []string{"gen-keep"}, 2)

	if _, err := os.Stat(keepDir); err != nil {
		t.Fatalf("keepGen was unexpectedly removed: %v", err)
	}
	if _, err := os.Stat(newestDir); err != nil {
		t.Fatalf("newest other generation was unexpectedly removed: %v", err)
	}
	if _, err := os.Stat(midDir); !os.IsNotExist(err) {
		t.Fatalf("expected gen-mid to be pruned so total completed == maxRetain (2), stat err=%v", err)
	}
	if _, err := os.Stat(inProgressDir); err != nil {
		t.Fatalf("in-progress staging dir without manifest.json was unexpectedly pruned: %v", err)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale incomplete staging dir to be pruned, stat err=%v", err)
	}

	// S3-10: Pinning two exact committed IDs (new + prev) MUST prune an
	// uncommitted future-timestamped generation so it cannot displace prev.
	committedNewDir := writeCompleted("gen-committed-new", 4000)
	uncommittedFutureDir := writeCompleted("gen-interrupted-future", 9000)
	PruneOldWDAGenerations(stateDir, ver, []string{"gen-committed-new", "gen-keep"}, 2)
	if _, err := os.Stat(committedNewDir); err != nil {
		t.Fatalf("committed new generation removed: %v", err)
	}
	if _, err := os.Stat(keepDir); err != nil {
		t.Fatalf("pinned predecessor gen-keep removed by uncommitted future manifest: %v", err)
	}
	if _, err := os.Stat(uncommittedFutureDir); !os.IsNotExist(err) {
		t.Fatalf("expected interrupted future generation to be pruned, stat err=%v", err)
	}
	if _, err := os.Stat(newestDir); !os.IsNotExist(err) {
		t.Fatalf("expected older unpinned gen-newest to be pruned, stat err=%v", err)
	}

	// NextWDAGenerationTimestamp MUST stay strictly greater than every existing
	// completed manifest even when the caller clock lags behind (e.g. NTP step
	// or a synthetic future timestamp).
	past := time.Unix(0, 500).UTC()
	gotTS, err := NextWDAGenerationTimestamp(stateDir, ver, past)
	if err != nil || gotTS != 4001 {
		t.Fatalf("NextWDAGenerationTimestamp(past) = (%d, %v), want (4001, nil)", gotTS, err)
	}

	// S3-12: Exhausted MaxInt64 timestamp MUST fail closed rather than saturate
	// to a tie.
	writeCompleted("gen-max-ts", math.MaxInt64)
	if ts, err := NextWDAGenerationTimestamp(stateDir, ver, time.Now()); err == nil {
		t.Fatalf("expected NextWDAGenerationTimestamp to fail closed on MaxInt64, got ts=%d", ts)
	}

	// WriteWDAGenerationManifest MUST NOT recreate a missing/pruned genDir.
	missingDir := WDAGenerationDir(stateDir, ver, "gen-missing")
	if err := WriteWDAGenerationManifest(missingDir, WDAGenerationManifest{
		Generation: "gen-missing",
		WDAVersion: ver,
		SimBuilt:   true,
	}); err == nil {
		t.Fatalf("expected WriteWDAGenerationManifest on missing genDir to fail")
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("WriteWDAGenerationManifest recreated missing genDir: stat err=%v", err)
	}
}

// TestWDABuildIsFoundByItsCommittedGenerationOnly: complete builds nobody
// committed are on disk, one in a generation and one beside gens/. Only a
// config that names a generation finds one, and it finds that one.
func TestWDABuildIsFoundByItsCommittedGenerationOnly(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	ver := "v16.15.3"
	writeSimRunner := func(dir string) {
		app := filepath.Join(dir, "build-sim", "Build", "Products", "Debug-iphonesimulator", "WebDriverAgentRunner-Runner.app")
		if err := os.MkdirAll(filepath.Join(app, "PlugIns", "WebDriverAgentRunner.xctest"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"Info.plist", "WebDriverAgentRunner-Runner", "PlugIns/WebDriverAgentRunner.xctest/Info.plist"} {
			if err := os.WriteFile(filepath.Join(app, f), []byte("stub"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeSimRunner(WDABaseDir(stateDir, ver))
	for i, id := range []string{"gen-committed", "gen-newer"} {
		dir := writeWDAGeneration(t, stateDir, WDAGenerationManifest{
			Generation: id, WDAVersion: ver, SimBuilt: true, CompletedUnixNano: int64(i + 1),
		})
		writeSimRunner(dir)
	}
	// Built, but without its manifest.
	writeSimRunner(WDAGenerationDir(stateDir, ver, "gen-staged"))

	arts := FindWDABuildArtifactsForConfig(stateDir, ver, WDALookupConfig{Generation: "gen-committed"})
	if want := filepath.Join(WDAGenerationDir(stateDir, ver, "gen-committed"), "build-sim"); !arts.SimBuilt || arts.SimBuildDir != want {
		t.Errorf("committed generation: %+v, want a simulator build in %s", arts, want)
	}
	for _, gen := range []string{"", " ", "gen-deleted", "gen-staged", "../gens/gen-newer"} {
		if arts := FindWDABuildArtifactsForConfig(stateDir, ver, WDALookupConfig{Generation: gen}); arts != (WDABuildArtifacts{}) {
			t.Errorf("generation %q found %+v, want nothing", gen, arts)
		}
	}
}
