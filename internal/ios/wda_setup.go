package ios

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	wdaBuildTimeout          = 10 * time.Minute
	staleIncompleteWDAGenAge = 30 * time.Minute
)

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

// NewWDAGenerationID returns a unique safe filename token for a staged WDA
// build generation (S3-4).
func NewWDAGenerationID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("gen-%d-%s", time.Now().UTC().UnixNano(), hex.EncodeToString(b[:]))
}

// WDAGenerationManifest records the non-secret build inputs verified inside a
// completed staged generation directory (<base>/gens/<gen>/manifest.json).
// lend/config.json is the single commit point for which (version, team, bundle)
// is active; readers select the newest complete verified generation matching
// the on-disk lend/config.json so a crash at any point before or after
// SaveConfig can never leave config and build artifacts skewed (S3-4).
type WDAGenerationManifest struct {
	Generation        string `json:"generation"`
	WDAVersion        string `json:"wda_version"`
	SimBuilt          bool   `json:"sim_built"`
	PhysicalBuilt     bool   `json:"physical_built"`
	AppleTeamID       string `json:"apple_team_id,omitempty"`
	WDABundleID       string `json:"wda_bundle_id,omitempty"`
	RunnerBundleID    string `json:"runner_bundle_id,omitempty"`
	CompletedUnixNano int64  `json:"completed_unix_nano"`
	// RequireConfigPin marks manifests produced by generation-pinned
	// `lend setup --ios` builds. Unpinned lookups (no config yet or legacy
	// configs predating ios_wda.generation) ignore RequireConfigPin manifests
	// so a manifest written before SaveConfig is never visible to lock-free
	// readers or chosen as a legacy predecessor (S3-9, S3-10).
	RequireConfigPin bool `json:"require_config_pin,omitempty"`
}

// WriteWDAGenerationManifest atomically writes manifest.json (0600) inside an
// existing staged genDir. Callers must hold config.lock so concurrent writers
// waiting for config.lock remain manifest-less in-progress staging dirs
// protected from PruneOldWDAGenerations (S3-4).
func WriteWDAGenerationManifest(genDir string, m WDAGenerationManifest) error {
	fi, err := os.Lstat(genDir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return envelope.New(envelope.CodeInternal, "staged WDA generation dir %s is missing before manifest write", genDir)
	}
	if m.CompletedUnixNano == 0 {
		m.CompletedUnixNano = time.Now().UTC().UnixNano()
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "marshal WDA generation manifest: %v", err)
	}
	return writeFileAtomic0600(filepath.Join(genDir, "manifest.json"), raw)
}

// NextWDAGenerationTimestamp returns a strictly monotonic CompletedUnixNano
// timestamp greater than every completed generation manifest currently under
// <stateDir>/ios/wda/<version>/gens/. Callers must hold config.lock. Fails
// closed if an existing manifest already saturated math.MaxInt64 (S3-4, S3-12).
func NextWDAGenerationTimestamp(stateDir, version string, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now()
	}
	ts := now.UTC().UnixNano()
	if ts < 1 {
		ts = 1
	}
	gensDir := WDAGenerationsDir(stateDir, version)
	entries, err := os.ReadDir(gensDir)
	if err != nil {
		return ts, nil
	}
	for _, e := range entries {
		if !e.IsDir() || !validGenerationID(e.Name()) {
			continue
		}
		dir := filepath.Join(gensDir, e.Name())
		if m, ok := readWDAGenerationManifest(dir, e.Name(), version); ok && m.CompletedUnixNano >= ts {
			if m.CompletedUnixNano == math.MaxInt64 {
				return 0, envelope.New(envelope.CodeInternal, "WDA generation timestamp exhausted under %s", gensDir)
			}
			ts = m.CompletedUnixNano + 1
		}
	}
	return ts, nil
}

// PruneOldWDAGenerations keeps every pinned generation in keepGens (typically
// the newly committed generation plus the immediately preceding committed
// generation) plus up to max(0, maxRetain-len(presentPinned)) newest other
// completed generations so in-flight readers on the previous committed
// generation finish undisturbed and uncommitted interrupted manifests cannot
// displace it (S3-4, S3-10). Incomplete in-progress generations (without
// manifest.json) younger than staleIncompleteWDAGenAge (30 minutes, strictly
// > 2*wdaBuildTimeout) are never removed so concurrent writers waiting for
// config.lock are never disturbed.
func PruneOldWDAGenerations(stateDir, version string, keepGens []string, maxRetain int) {
	if maxRetain < 2 {
		maxRetain = 2
	}
	keepSet := make(map[string]struct{}, len(keepGens))
	for _, id := range keepGens {
		id = strings.TrimSpace(id)
		if id != "" && validGenerationID(id) {
			keepSet[id] = struct{}{}
		}
	}
	gensDir := WDAGenerationsDir(stateDir, version)
	entries, err := os.ReadDir(gensDir)
	if err != nil {
		return
	}
	type completedGen struct {
		id  string
		dir string
		ts  int64
	}
	var completed []completedGen
	now := time.Now()
	for _, e := range entries {
		if !e.IsDir() || !validGenerationID(e.Name()) {
			continue
		}
		dir := filepath.Join(gensDir, e.Name())
		m, ok := readWDAGenerationManifest(dir, e.Name(), version)
		if !ok {
			// Incomplete staging dir: prune only if stale (> 30m old) and not
			// pinned in keepSet so a concurrent setup build is never disrupted.
			if _, pinned := keepSet[e.Name()]; !pinned {
				if fi, serr := e.Info(); serr == nil && now.Sub(fi.ModTime()) > staleIncompleteWDAGenAge {
					_ = os.RemoveAll(dir)
				}
			}
			continue
		}
		completed = append(completed, completedGen{id: e.Name(), dir: dir, ts: m.CompletedUnixNano})
	}
	sort.Slice(completed, func(i, j int) bool {
		if completed[i].ts != completed[j].ts {
			return completed[i].ts > completed[j].ts
		}
		return completed[i].id > completed[j].id
	})
	pinnedPresent := 0
	for _, g := range completed {
		if _, pinned := keepSet[g.id]; pinned {
			pinnedPresent++
		}
	}
	otherQuota := maxRetain - pinnedPresent
	if otherQuota < 0 {
		otherQuota = 0
	}
	keptOthers := 0
	for _, g := range completed {
		if _, pinned := keepSet[g.id]; pinned {
			continue
		}
		if keptOthers < otherQuota {
			keptOthers++
			continue
		}
		_ = os.RemoveAll(g.dir)
	}
}

func validGenerationID(id string) bool {
	if id == "" || len(id) > 80 || strings.ContainsAny(id, `/\..`) {
		return false
	}
	return sanitize.Check(sanitize.ID, id) == ""
}

func readWDAGenerationManifest(genDir, genID, version string) (WDAGenerationManifest, bool) {
	mPath := filepath.Join(genDir, "manifest.json")
	fi, err := os.Lstat(mPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 16*1024 {
		return WDAGenerationManifest{}, false
	}
	raw, err := os.ReadFile(mPath)
	if err != nil {
		return WDAGenerationManifest{}, false
	}
	var m WDAGenerationManifest
	if json.Unmarshal(raw, &m) != nil || m.Generation != genID || m.WDAVersion != version {
		return WDAGenerationManifest{}, false
	}
	return m, true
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

// WDALookupConfig supplies the configured signing and committed generation
// identifiers against which WDA build products must verify (S3-4, S3-5, S3-9).
// When Generation is non-empty, lookup resolves strictly that committed
// generation directory (never selecting an uncommitted newer manifest); when
// Generation is empty (configs predating ios_wda.generation or direct layout
// tests), lookup falls back to the newest matching completed generation and
// then the legacy direct build-sim / build-ios directories.
type WDALookupConfig struct {
	AppleTeamID string
	WDABundleID string
	Generation  string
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

// FindWDABuildArtifactsForConfig resolves the newest completed verified WDA
// build generation under <stateDir>/ios/wda/<version>/gens/ matching
// lend/config.json's (version, AppleTeamID, WDABundleID), falling back to
// direct build-sim / build-ios directories only when no staged generation
// matches. Because lend/config.json is the sole commit point, an interrupted
// rebuild before SaveConfig never breaks resolution of the previous committed
// generation (S3-4, S3-5).
func FindWDABuildArtifactsForConfig(stateDir, version string, cfg WDALookupConfig) WDABuildArtifacts {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(version) == "" {
		return WDABuildArtifacts{}
	}
	now := cfg.Now
	if now.IsZero() {
		now = time.Now()
	}
	lookupCfg := WDALookupConfig{
		AppleTeamID: strings.TrimSpace(cfg.AppleTeamID),
		WDABundleID: strings.TrimSpace(cfg.WDABundleID),
		Generation:  strings.TrimSpace(cfg.Generation),
		Now:         now,
	}

	// 0. Exact committed generation from lend/config.json (S3-9): never fall
	// back to an uncommitted sibling manifest or legacy directory when a
	// committed generation ID is explicitly pinned.
	if lookupCfg.Generation != "" {
		if !validGenerationID(lookupCfg.Generation) {
			return WDABuildArtifacts{}
		}
		dir := WDAGenerationDir(stateDir, version, lookupCfg.Generation)
		m, ok := readWDAGenerationManifest(dir, lookupCfg.Generation, version)
		if !ok {
			return WDABuildArtifacts{}
		}
		return inspectWDABuildDirs(lookupCfg.Generation, filepath.Join(dir, "build-sim"), filepath.Join(dir, "build-ios"), lookupCfg, &m)
	}

	// 1. Explicit fallback for configs predating ios_wda.generation: scan
	// completed staged generations sorted newest-first.
	gensDir := WDAGenerationsDir(stateDir, version)
	if entries, err := os.ReadDir(gensDir); err == nil {
		type candidate struct {
			id  string
			dir string
			m   WDAGenerationManifest
		}
		var list []candidate
		for _, e := range entries {
			if !e.IsDir() || !validGenerationID(e.Name()) {
				continue
			}
			dir := filepath.Join(gensDir, e.Name())
			if m, ok := readWDAGenerationManifest(dir, e.Name(), version); ok && !m.RequireConfigPin {
				list = append(list, candidate{id: e.Name(), dir: dir, m: m})
			}
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].m.CompletedUnixNano != list[j].m.CompletedUnixNano {
				return list[i].m.CompletedUnixNano > list[j].m.CompletedUnixNano
			}
			return list[i].id > list[j].id
		})

		var (
			bestPhys *WDABuildArtifacts
			bestSim  *WDABuildArtifacts
		)
		for _, c := range list {
			arts := inspectWDABuildDirs(c.id, filepath.Join(c.dir, "build-sim"), filepath.Join(c.dir, "build-ios"), lookupCfg, &c.m)
			if bestPhys == nil && arts.PhysicalBuilt {
				cp := arts
				bestPhys = &cp
			}
			if bestSim == nil && arts.SimBuilt {
				cp := arts
				bestSim = &cp
			}
			if bestPhys != nil && bestPhys.SimBuilt {
				return *bestPhys
			}
		}
		if bestPhys != nil {
			out := *bestPhys
			if !out.SimBuilt && bestSim != nil {
				out.SimBuilt = bestSim.SimBuilt
				out.SimBuildDir = bestSim.SimBuildDir
				out.SimRunnerApp = bestSim.SimRunnerApp
				out.SimProductsDir = bestSim.SimProductsDir
				out.SimXCTestRun = bestSim.SimXCTestRun
			}
			return out
		}
		if bestSim != nil {
			return *bestSim
		}
	}

	// 2. Direct/legacy layout (e.g. direct BuildWDASimulator/BuildWDAPhysical tests).
	simDir := WDASimBuildDir(stateDir, version)
	physDir := WDAPhysicalBuildDir(stateDir, version)
	return inspectWDABuildDirs("", simDir, physDir, lookupCfg, nil)
}

// InspectStagedWDABuildDir validates a staged generation directory's build
// products (`<genDir>/{build-sim,build-ios}`) before manifest.json is written
// under config.lock (S3-4).
func InspectStagedWDABuildDir(genDir, genID string, cfg WDALookupConfig) WDABuildArtifacts {
	return inspectWDABuildDirs(genID, filepath.Join(genDir, "build-sim"), filepath.Join(genDir, "build-ios"), cfg, nil)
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
// into opts.DerivedDataDir, then verifies the signed bundle and launchable
// .xctestrun products against opts.AppleTeamID and opts.WDABundleID before
// returning nil.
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
