package ios

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWDABuildAndFindArtifacts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	projDir := filepath.Join(dir, "wda-src")
	if err := os.MkdirAll(filepath.Join(projDir, "WebDriverAgent.xcodeproj"), 0o700); err != nil {
		t.Fatal(err)
	}
	argvLog := filepath.Join(dir, "xcodebuild.args")
	fakeXB := filepath.Join(dir, "xcodebuild")
	script := `#!/bin/sh
echo "$@" >> "` + argvLog + `"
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
	if err := os.WriteFile(fakeXB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(dir, "state")
	ver := "v16.15.3"
	if arts := FindWDABuildArtifacts(stateDir, ver); arts.SimBuilt || arts.PhysicalBuilt {
		t.Fatalf("expected no built artifacts initially, got %+v", arts)
	}

	r := Runner{}
	ctx := context.Background()
	if err := r.BuildWDASimulator(ctx, nil, WDABuildOptions{
		ProjectDir:     projDir,
		DerivedDataDir: WDASimBuildDir(stateDir, ver),
		XcodebuildPath: fakeXB,
	}); err != nil {
		t.Fatalf("BuildWDASimulator: %v", err)
	}
	if err := r.BuildWDAPhysical(ctx, nil, WDABuildOptions{
		ProjectDir:     projDir,
		DerivedDataDir: WDAPhysicalBuildDir(stateDir, ver),
		XcodebuildPath: fakeXB,
		AppleTeamID:    "ABCDE12345",
		WDABundleID:    "com.loaful.device-slot.wda.abcde12345",
	}); err != nil {
		t.Fatalf("BuildWDAPhysical: %v", err)
	}

	arts := FindWDABuildArtifacts(stateDir, ver)
	if !arts.SimBuilt || !arts.PhysicalBuilt {
		t.Fatalf("expected both sim and physical artifacts built, got %+v", arts)
	}
	if !strings.HasSuffix(arts.SimRunnerApp, "Debug-iphonesimulator/WebDriverAgentRunner-Runner.app") {
		t.Fatalf("unexpected SimRunnerApp: %q", arts.SimRunnerApp)
	}
	if !strings.HasSuffix(arts.PhysicalXCTestRun, "iphoneos27.0-arm64.xctestrun") {
		t.Fatalf("unexpected PhysicalXCTestRun: %q", arts.PhysicalXCTestRun)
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
