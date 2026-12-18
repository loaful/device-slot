package ios

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// WDASourceDir returns <stateDir>/ios/wda/<version>/src (the verified pinned
// source cache; local --wda-project tarballs never write here).
func WDASourceDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "src")
}

// WDASimBuildDir returns the direct/legacy simulator Xcode derivedDataPath:
// <stateDir>/ios/wda/<version>/build-sim.
func WDASimBuildDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "build-sim")
}

// WDAPhysicalBuildDir returns the direct/legacy signed physical Xcode
// derivedDataPath: <stateDir>/ios/wda/<version>/build-ios.
func WDAPhysicalBuildDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "build-ios")
}

// WDAGenerationsDir returns <stateDir>/ios/wda/<version>/gens.
func WDAGenerationsDir(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "gens")
}

// WDAGenerationDir returns <stateDir>/ios/wda/<version>/gens/<genID>.
func WDAGenerationDir(stateDir, version, genID string) string {
	return filepath.Join(WDAGenerationsDir(stateDir, version), genID)
}

// WDAActivePath returns <stateDir>/ios/wda/<version>/active.json.
func WDAActivePath(stateDir, version string) string {
	return filepath.Join(WDABaseDir(stateDir, version), "active.json")
}

// NewWDAGenerationID returns a unique safe filename token for a staged WDA
// build generation (S3-4).
func NewWDAGenerationID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("gen-%d-%s", time.Now().UTC().UnixNano(), hex.EncodeToString(b[:]))
}

// WDAGenerationManifest records the non-secret build inputs verified inside a
// completed staged generation directory (<base>/gens/<gen>/manifest.json).
type WDAGenerationManifest struct {
	Generation     string `json:"generation"`
	WDAVersion     string `json:"wda_version"`
	SimBuilt       bool   `json:"sim_built"`
	PhysicalBuilt  bool   `json:"physical_built"`
	AppleTeamID    string `json:"apple_team_id,omitempty"`
	WDABundleID    string `json:"wda_bundle_id,omitempty"`
	RunnerBundleID string `json:"runner_bundle_id,omitempty"`
}

// WDAActiveGeneration points atomically to the published completed WDA build
// generation (<base>/active.json), written under config.lock alongside
// lend/config.json so config and live build products never skew (S3-4).
type WDAActiveGeneration struct {
	Generation  string `json:"generation"`
	WDAVersion  string `json:"wda_version"`
	AppleTeamID string `json:"apple_team_id,omitempty"`
	WDABundleID string `json:"wda_bundle_id,omitempty"`
}

// WriteWDAGenerationManifest atomically writes manifest.json (0600) inside genDir.
func WriteWDAGenerationManifest(genDir string, m WDAGenerationManifest) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "marshal WDA generation manifest: %v", err)
	}
	return writeFileAtomic0600(filepath.Join(genDir, "manifest.json"), raw)
}

// PublishWDAActiveGeneration atomically writes <stateDir>/ios/wda/<version>/active.json
// (0600) and returns the previous raw file contents (and superseded generation
// ID, if any) so the caller can roll back if lend/config.json fails to save or
// prune only the superseded generation after commit.
func PublishWDAActiveGeneration(stateDir, version string, active WDAActiveGeneration) (prevRaw []byte, hadPrev bool, prevGen string, err error) {
	if !validGenerationID(active.Generation) {
		return nil, false, "", envelope.New(envelope.CodeInvalidInput, "invalid WDA generation ID %q", active.Generation)
	}
	activePath := WDAActivePath(stateDir, version)
	if old, rerr := os.ReadFile(activePath); rerr == nil {
		prevRaw = old
		hadPrev = true
		var prev WDAActiveGeneration
		if json.Unmarshal(old, &prev) == nil && validGenerationID(prev.Generation) {
			prevGen = prev.Generation
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return nil, false, "", envelope.New(envelope.CodeInternal, "read previous WDA active pointer: %v", rerr)
	}
	raw, err := json.Marshal(active)
	if err != nil {
		return nil, false, "", envelope.New(envelope.CodeInternal, "marshal WDA active pointer: %v", err)
	}
	if err := writeFileAtomic0600(activePath, raw); err != nil {
		return nil, false, "", err
	}
	return prevRaw, hadPrev, prevGen, nil
}

// RestoreWDAActiveGeneration rolls back active.json to its pre-publish state.
func RestoreWDAActiveGeneration(stateDir, version string, prevRaw []byte, hadPrev bool) error {
	activePath := WDAActivePath(stateDir, version)
	if !hadPrev {
		if err := os.Remove(activePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeFileAtomic0600(activePath, prevRaw)
}

// PruneSupersededWDAGeneration removes only a specific previously-active
// generation directory (never touching any other concurrent in-progress build).
func PruneSupersededWDAGeneration(stateDir, version, oldGen, activeGen string) {
	if oldGen == "" || oldGen == activeGen || !validGenerationID(oldGen) {
		return
	}
	_ = os.RemoveAll(WDAGenerationDir(stateDir, version, oldGen))
}

func validGenerationID(id string) bool {
	if id == "" || len(id) > 80 || strings.ContainsAny(id, `/\..`) {
		return false
	}
	return sanitize.Check(sanitize.ID, id) == ""
}

func writeFileAtomic0600(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create dir %s: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".wda-meta-*.tmp")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "create temp file: %v", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return envelope.New(envelope.CodeInternal, "chmod temp file: %v", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return envelope.New(envelope.CodeInternal, "write temp file: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return envelope.New(envelope.CodeInternal, "sync temp file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return envelope.New(envelope.CodeInternal, "close temp file: %v", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return envelope.New(envelope.CodeInternal, "rename temp file: %v", err)
	}
	if df, derr := os.Open(dir); derr == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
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

// WDALookupConfig supplies the configured signing identifiers against which
// physical WDA build products must verify (S3-4, S3-5).
type WDALookupConfig struct {
	AppleTeamID string
	WDABundleID string
	Now         time.Time
}

// WDABuildArtifacts describes the locally built WebDriverAgent artifacts
// discovered live on disk without contacting WDA or persisting readiness flags.
type WDABuildArtifacts struct {
	Generation        string
	SimBuildDir       string
	PhysicalBuildDir  string
	SimBuilt          bool
	SimRunnerApp      string
	SimProductsDir    string
	SimXCTestRun      string
	PhysicalBuilt     bool
	PhysicalRunnerApp string
	PhysicalXCTestRun string
}

// FindWDABuildArtifacts inspects locally built WDA artifacts for simulator use
// (physical eligibility requires signing identifiers via
// FindWDABuildArtifactsForConfig).
func FindWDABuildArtifacts(stateDir, version string) WDABuildArtifacts {
	return FindWDABuildArtifactsForConfig(stateDir, version, WDALookupConfig{})
}

// FindWDABuildArtifactsForConfig inspects the published active WDA build
// generation under <stateDir>/ios/wda/<version>/active.json (falling back to
// direct build-sim / build-ios directories only when no active.json exists).
//
// PhysicalBuilt is true ONLY when:
//   - cfg.AppleTeamID and cfg.WDABundleID are non-empty,
//   - when active.json is present, both active.json and gens/<gen>/manifest.json
//     match version, cfg.AppleTeamID, and cfg.WDABundleID,
//   - .xctestrun is a valid non-empty plist referencing Runner.app & .xctest, and
//   - Debug-iphoneos/WebDriverAgentRunner-Runner.app passes complete structural,
//     CFBundleIdentifier, _CodeSignature/CodeResources, and non-expired
//     embedded.mobileprovision team/bundle verification (S3-4, S3-5).
func FindWDABuildArtifactsForConfig(stateDir, version string, cfg WDALookupConfig) WDABuildArtifacts {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(version) == "" {
		return WDABuildArtifacts{}
	}
	now := cfg.Now
	if now.IsZero() {
		now = time.Now()
	}
	activePath := WDAActivePath(stateDir, version)
	if fi, err := os.Lstat(activePath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 16*1024 {
			return WDABuildArtifacts{}
		}
		raw, rerr := os.ReadFile(activePath)
		if rerr != nil {
			return WDABuildArtifacts{}
		}
		var active WDAActiveGeneration
		if json.Unmarshal(raw, &active) != nil || !validGenerationID(active.Generation) || active.WDAVersion != version {
			return WDABuildArtifacts{}
		}
		genDir := WDAGenerationDir(stateDir, version, active.Generation)
		return InspectWDAGenerationDir(genDir, active.Generation, version, active, WDALookupConfig{
			AppleTeamID: cfg.AppleTeamID,
			WDABundleID: cfg.WDABundleID,
			Now:         now,
		})
	}

	// Legacy/direct layout (e.g. direct BuildWDASimulator in hermetic/M5 tests).
	simDir := WDASimBuildDir(stateDir, version)
	physDir := WDAPhysicalBuildDir(stateDir, version)
	return inspectWDABuildDirs("", simDir, physDir, WDALookupConfig{
		AppleTeamID: cfg.AppleTeamID,
		WDABundleID: cfg.WDABundleID,
		Now:         now,
	}, nil)
}

// InspectWDAGenerationDir validates a staged or published generation directory
// (`<genDir>/{build-sim,build-ios,manifest.json}`).
func InspectWDAGenerationDir(genDir, genID, version string, active WDAActiveGeneration, cfg WDALookupConfig) WDABuildArtifacts {
	mPath := filepath.Join(genDir, "manifest.json")
	fi, err := os.Lstat(mPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 16*1024 {
		return WDABuildArtifacts{}
	}
	raw, err := os.ReadFile(mPath)
	if err != nil {
		return WDABuildArtifacts{}
	}
	var m WDAGenerationManifest
	if json.Unmarshal(raw, &m) != nil || m.Generation != genID || m.WDAVersion != version {
		return WDABuildArtifacts{}
	}
	if active.Generation != "" && (active.Generation != m.Generation || active.AppleTeamID != m.AppleTeamID || active.WDABundleID != m.WDABundleID) {
		return WDABuildArtifacts{}
	}
	return inspectWDABuildDirs(genID, filepath.Join(genDir, "build-sim"), filepath.Join(genDir, "build-ios"), cfg, &m)
}

func inspectWDABuildDirs(genID, simBuildDir, physBuildDir string, cfg WDALookupConfig, manifest *WDAGenerationManifest) WDABuildArtifacts {
	now := cfg.Now
	if now.IsZero() {
		now = time.Now()
	}
	out := WDABuildArtifacts{
		Generation:       genID,
		SimBuildDir:      simBuildDir,
		PhysicalBuildDir: physBuildDir,
	}

	simProd := filepath.Join(simBuildDir, "Build", "Products")
	simDebug := filepath.Join(simProd, "Debug-iphonesimulator")
	simApp := filepath.Join(simDebug, "WebDriverAgentRunner-Runner.app")
	if (manifest == nil || manifest.SimBuilt) && validateRunnerAppStructure(simApp) == nil {
		out.SimBuilt = true
		out.SimRunnerApp = simApp
		out.SimProductsDir = simDebug
		out.SimXCTestRun = findXCTestRun(simProd, "iphonesimulator", "")
	}

	team := strings.TrimSpace(cfg.AppleTeamID)
	bundle := strings.TrimSpace(cfg.WDABundleID)
	if team != "" && bundle != "" {
		manifestOK := true
		if manifest != nil {
			manifestOK = manifest.PhysicalBuilt &&
				manifest.AppleTeamID == team &&
				manifest.WDABundleID == bundle &&
				manifest.RunnerBundleID == RunnerBundleID(bundle, false)
		}
		if manifestOK {
			physProd := filepath.Join(physBuildDir, "Build", "Products")
			physApp := filepath.Join(physProd, "Debug-iphoneos", "WebDriverAgentRunner-Runner.app")
			physXCTestRun := findXCTestRun(physProd, "iphoneos", "iphonesimulator")
			if physXCTestRun != "" &&
				ValidateXCTestRun(physXCTestRun) == nil &&
				ValidatePhysicalWDABundle(physApp, team, bundle, now) == nil {
				out.PhysicalBuilt = true
				out.PhysicalRunnerApp = physApp
				out.PhysicalXCTestRun = physXCTestRun
			}
		}
	}
	return out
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
// into opts.DerivedDataDir, then verifies the signed bundle and .xctestrun
// products against opts.AppleTeamID and opts.WDABundleID before returning nil.
func (r Runner) BuildWDAPhysical(ctx context.Context, getenv func(string) string, opts WDABuildOptions) error {
	if strings.TrimSpace(opts.AppleTeamID) == "" {
		return envelope.New(envelope.CodeInvalidInput, "physical WDA build requires apple_team_id")
	}
	if strings.TrimSpace(opts.WDABundleID) == "" {
		return envelope.New(envelope.CodeInvalidInput, "physical WDA build requires wda_bundle_id")
	}
	if err := r.buildWDA(ctx, getenv, opts, false); err != nil {
		return err
	}
	physProd := filepath.Join(filepath.Clean(opts.DerivedDataDir), "Build", "Products")
	physApp := filepath.Join(physProd, "Debug-iphoneos", "WebDriverAgentRunner-Runner.app")
	physXCTestRun := findXCTestRun(physProd, "iphoneos", "iphonesimulator")
	if physXCTestRun == "" {
		return envelope.New(envelope.CodeInternal, "physical WDA build completed without producing an iphoneos .xctestrun")
	}
	if err := ValidateXCTestRun(physXCTestRun); err != nil {
		return envelope.New(envelope.CodeInternal, "physical WDA .xctestrun invalid: %v", err)
	}
	return r.VerifyPhysicalWDASignature(ctx, getenv, physApp, opts.AppleTeamID, opts.WDABundleID, time.Now())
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
