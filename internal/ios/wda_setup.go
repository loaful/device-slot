package ios

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const wdaBuildTimeout = 10 * time.Minute

// WDABaseDir returns <stateDir>/ios/wda/<version>.
func WDABaseDir(stateDir, version string) string {
	return filepath.Join(stateDir, "ios", "wda", version)
}

// WDASourceDir returns <stateDir>/ios/wda/<version>/src.
func WDASourceDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "src")
}

// WDASimBuildDir returns the Xcode derivedDataPath for simulator WDA builds:
// <stateDir>/ios/wda/<version>/build-sim.
func WDASimBuildDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "build-sim")
}

// WDAPhysicalBuildDir returns the Xcode derivedDataPath for signed physical
// device WDA builds: <stateDir>/ios/wda/<version>/build-ios.
func WDAPhysicalBuildDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "build-ios")
}

// RunnerBundleID returns the installed XCTest runner bundle identifier for WDA.
// Simulator builds keep upstream's default unsigned bundle identifier to avoid
// colliding WebDriverAgentLib and WebDriverAgentRunner; signed physical builds
// use `<wdaBundleID>.xctrunner`.
func RunnerBundleID(wdaBundleID string, isSimulator bool) string {
	if isSimulator {
		return DefaultWDARunnerBundleID
	}
	b := strings.TrimSpace(wdaBundleID)
	if b == "" {
		return DefaultWDARunnerBundleID
	}
	if strings.HasSuffix(strings.ToLower(b), ".xctrunner") {
		return b
	}
	return b + ".xctrunner"
}

// WDABuildArtifacts describes the locally built WebDriverAgent artifacts
// discovered live on disk without contacting WDA or persisting readiness flags.
type WDABuildArtifacts struct {
	SimBuilt          bool
	SimRunnerApp      string
	SimProductsDir    string
	SimXCTestRun      string
	PhysicalBuilt     bool
	PhysicalRunnerApp string
	PhysicalXCTestRun string
}

// FindWDABuildArtifacts inspects <stateDir>/ios/wda/<version>/build-{sim,ios}
// live on disk. Missing or incomplete directories simply report SimBuilt=false
// or PhysicalBuilt=false without creating anything or contacting WDA.
func FindWDABuildArtifacts(stateDir, version string) WDABuildArtifacts {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(version) == "" {
		return WDABuildArtifacts{}
	}
	var out WDABuildArtifacts

	simProd := filepath.Join(WDASimBuildDir(stateDir, version), "Build", "Products")
	simDebug := filepath.Join(simProd, "Debug-iphonesimulator")
	simApp := filepath.Join(simDebug, "WebDriverAgentRunner-Runner.app")
	if isBuiltRunnerApp(simApp) {
		out.SimBuilt = true
		out.SimRunnerApp = simApp
		out.SimProductsDir = simDebug
		out.SimXCTestRun = findXCTestRun(simProd, "iphonesimulator", "")
	}

	physProd := filepath.Join(WDAPhysicalBuildDir(stateDir, version), "Build", "Products")
	physApp := filepath.Join(physProd, "Debug-iphoneos", "WebDriverAgentRunner-Runner.app")
	physXCTestRun := findXCTestRun(physProd, "iphoneos", "iphonesimulator")
	if physXCTestRun != "" && isBuiltRunnerApp(physApp) {
		out.PhysicalBuilt = true
		out.PhysicalRunnerApp = physApp
		out.PhysicalXCTestRun = physXCTestRun
	}
	return out
}

func isBuiltRunnerApp(appDir string) bool {
	fi, err := os.Stat(appDir)
	if err != nil || !fi.IsDir() {
		return false
	}
	// Require Info.plist or the runner binary inside the .app bundle so an
	// empty directory cannot falsely report built.
	if _, err := os.Stat(filepath.Join(appDir, "Info.plist")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(appDir, "WebDriverAgentRunner-Runner")); err == nil {
		return true
	}
	return false
}

func findXCTestRun(productsDir, preferSubstr, excludeSubstr string) string {
	entries, err := os.ReadDir(productsDir)
	if err != nil {
		return ""
	}
	var matches []string
	var fallback []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".xctestrun") {
			continue
		}
		low := strings.ToLower(e.Name())
		if excludeSubstr != "" && strings.Contains(low, excludeSubstr) {
			continue
		}
		full := filepath.Join(productsDir, e.Name())
		if preferSubstr != "" && strings.Contains(low, preferSubstr) {
			matches = append(matches, full)
		} else {
			fallback = append(fallback, full)
		}
	}
	sort.Strings(matches)
	sort.Strings(fallback)
	if len(matches) > 0 {
		return matches[len(matches)-1]
	}
	if len(fallback) > 0 {
		return fallback[len(fallback)-1]
	}
	return ""
}

// FindXcodebuild locates xcodebuild on PATH or /usr/bin/xcodebuild.
func (r Runner) FindXcodebuild(getenv func(string) string) (string, error) {
	if getenv != nil {
		if p := getenv("PATH"); p != "" {
			for _, dir := range filepath.SplitList(p) {
				if dir == "" {
					continue
				}
				cand := filepath.Join(dir, "xcodebuild")
				if isExecutableFile(cand) {
					return cand, nil
				}
			}
		}
	}
	if isExecutableFile("/usr/bin/xcodebuild") {
		return "/usr/bin/xcodebuild", nil
	}
	if p, err := exec.LookPath("xcodebuild"); err == nil && isExecutableFile(p) {
		return p, nil
	}
	return "", envelope.New(envelope.CodeCapabilityUnsupported, "xcodebuild not found; install Xcode and command line tools")
}

// WDABuildOptions configures one `xcodebuild build-for-testing` invocation for
// WebDriverAgent (v1.0.0 spec §§5, 7).
type WDABuildOptions struct {
	ProjectDir     string // directory containing WebDriverAgent.xcodeproj
	DerivedDataDir string // target derivedDataPath
	XcodebuildPath string // optional explicit xcodebuild path (falls back to FindXcodebuild)
	AppleTeamID    string // non-empty for signed iphoneos build; empty for unsigned iphonesimulator build
	WDABundleID    string // PRODUCT_BUNDLE_IDENTIFIER for signed iphoneos build
}

// BuildWDASimulator runs `xcodebuild build-for-testing` for generic iOS
// Simulator with CODE_SIGNING_ALLOWED=NO into opts.DerivedDataDir.
func (r Runner) BuildWDASimulator(ctx context.Context, getenv func(string) string, opts WDABuildOptions) error {
	return r.buildWDA(ctx, getenv, opts, true)
}

// BuildWDAPhysical runs `xcodebuild build-for-testing` for generic iOS with
// DEVELOPMENT_TEAM, CODE_SIGN_STYLE=Automatic, and PRODUCT_BUNDLE_IDENTIFIER
// into opts.DerivedDataDir.
func (r Runner) BuildWDAPhysical(ctx context.Context, getenv func(string) string, opts WDABuildOptions) error {
	if strings.TrimSpace(opts.AppleTeamID) == "" {
		return envelope.New(envelope.CodeInvalidInput, "physical WDA build requires apple_team_id")
	}
	if strings.TrimSpace(opts.WDABundleID) == "" {
		return envelope.New(envelope.CodeInvalidInput, "physical WDA build requires wda_bundle_id")
	}
	return r.buildWDA(ctx, getenv, opts, false)
}

func (r Runner) buildWDA(ctx context.Context, getenv func(string) string, opts WDABuildOptions, simulator bool) error {
	projDir := filepath.Clean(strings.TrimSpace(opts.ProjectDir))
	xcodeproj := filepath.Join(projDir, "WebDriverAgent.xcodeproj")
	if fi, err := os.Stat(xcodeproj); err != nil || !fi.IsDir() {
		return envelope.New(envelope.CodeInvalidInput, "WebDriverAgent.xcodeproj not found in %s", projDir)
	}
	derived := filepath.Clean(strings.TrimSpace(opts.DerivedDataDir))
	if derived == "" || !filepath.IsAbs(derived) {
		return envelope.New(envelope.CodeInvalidInput, "WDA derivedDataPath must be an absolute path")
	}
	if err := os.MkdirAll(derived, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create WDA build dir %s: %v", derived, err)
	}

	xb := strings.TrimSpace(opts.XcodebuildPath)
	if xb == "" {
		var err error
		xb, err = r.FindXcodebuild(getenv)
		if err != nil {
			return err
		}
	}

	args := []string{
		"build-for-testing",
		"-project", xcodeproj,
		"-scheme", "WebDriverAgentRunner",
		"-derivedDataPath", derived,
	}
	if simulator {
		args = append(args,
			"-destination", "generic/platform=iOS Simulator",
			"CODE_SIGNING_ALLOWED=NO",
		)
	} else {
		args = append(args,
			"-destination", "generic/platform=iOS",
			"DEVELOPMENT_TEAM="+strings.TrimSpace(opts.AppleTeamID),
			"CODE_SIGN_STYLE=Automatic",
			"PRODUCT_BUNDLE_IDENTIFIER="+strings.TrimSpace(opts.WDABundleID),
			"-allowProvisioningUpdates",
		)
	}

	bctx, cancel := context.WithTimeout(ctx, wdaBuildTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runTracked(bctx, nil, xb, args, r.baseEnv(), nil, &stdout, &stderr)
	if bctx.Err() == context.DeadlineExceeded {
		return envelope.New(envelope.CodeInternal, "xcodebuild build-for-testing timed out after %s", wdaBuildTimeout)
	}
	if err != nil {
		detail := strings.TrimSpace(sanitize.Strip(stderr.String()))
		if detail == "" {
			detail = strings.TrimSpace(sanitize.Strip(stdout.String()))
		}
		if len(detail) > 600 {
			detail = detail[len(detail)-600:]
		}
		target := "iphoneos"
		if simulator {
			target = "iphonesimulator"
		}
		if detail == "" {
			return envelope.New(envelope.CodeInternal, "xcodebuild %s build-for-testing failed: %v", target, err)
		}
		return envelope.New(envelope.CodeInternal, "xcodebuild %s build-for-testing failed: %s", target, detail)
	}
	return nil
}
