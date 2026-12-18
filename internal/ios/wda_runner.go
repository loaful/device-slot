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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/session"
)

const (
	// DefaultWDARunnerBundleID is upstream WebDriverAgent's default simulator runner bundle ID.
	DefaultWDARunnerBundleID = "com.facebook.WebDriverAgentRunner.xctrunner"

	// DefaultWDAStartupTimeout bounds simulator/physical WDA launch, loopback
	// verification, and /status identity binding when StartupTimeout is unset.
	DefaultWDAStartupTimeout = 60 * time.Second
	defaultWDAStartupTimeout = DefaultWDAStartupTimeout
	wdaPollInterval          = 150 * time.Millisecond
	pidKillWaitBudget        = 300 * time.Millisecond
)

// WDAFailureCode names the closed post-Commit WDA runner verification failures (spec §7).
type WDAFailureCode string

const (
	WDAFailureRunnerFailed WDAFailureCode = "runner_failed"
	WDAFailureNotLoopback  WDAFailureCode = "not_loopback"
	WDAFailureUDIDMismatch WDAFailureCode = "udid_mismatch"
	WDAFailurePortInUse    WDAFailureCode = "port_in_use"
)

// WDAFailureError carries a closed spec §7 verification failure reason.
type WDAFailureError struct {
	Reason WDAFailureCode
	Detail string
}

func (e *WDAFailureError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail == "" {
		return "wda_unavailable(" + string(e.Reason) + ")"
	}
	return "wda_unavailable(" + string(e.Reason) + "): " + e.Detail
}

// WDACleanupPendingError wraps a WDA startup/verification error when
// terminating the launched runner or confirming in-device cleanup also failed,
// signalling the host driver to park the slot as cleanup_pending (S3-6).
type WDACleanupPendingError struct {
	Cause      error
	CleanupErr error
}

func (e *WDACleanupPendingError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil && e.CleanupErr != nil {
		return fmt.Sprintf("%v (cleanup unconfirmed: %v)", e.Cause, e.CleanupErr)
	}
	if e.CleanupErr != nil {
		return fmt.Sprintf("WDA cleanup unconfirmed: %v", e.CleanupErr)
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "WDA cleanup unconfirmed"
}

func (e *WDACleanupPendingError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{e.Cause, e.CleanupErr}
}

// WDAReapRecord identifies one orphan WDA runner journal whose cleanup was
// confirmed and removed by ReapOrphanWDARunnersDetailed (S3-6).
type WDAReapRecord struct {
	UDID        string
	IsSimulator bool
	LeaseID     string
	Fence       uint64
}

// WDAReapFailure describes one orphan WDA runner journal whose cleanup could
// not be confirmed during crash-restart reap (matrix row W4, S3-6).
type WDAReapFailure struct {
	UDID        string
	IsSimulator bool
	LeaseID     string
	Fence       uint64
	JournalPath string
	Err         error
}
type WDARunnerConfig struct {
	Target Target
	// StateDir stores the non-secret crash-recovery runner journal under
	// <StateDir>/ios/wda-runners/. Optional in minimal unit tests.
	StateDir   string
	StagingDir string // 0700 per-lease staging dir for per-lease .xctestrun
	LeaseID    string
	Fence      uint64

	// RunnerAppPath is the built WebDriverAgentRunner-Runner.app directory for simulators.
	RunnerAppPath string
	// XCTestRunPath is the built .xctestrun file for physical devices (xcodebuild).
	XCTestRunPath string
	// ProductsDir is the Debug-iphonesimulator directory containing WebDriverAgentLib.framework.
	ProductsDir string
	// PlatformDevDir overrides `$(xcode-select -p)/Platforms/iPhoneSimulator.platform/Developer`.
	PlatformDevDir string
	// BundleID is the runner app bundle ID (e.g. com.facebook.WebDriverAgentRunner.xctrunner
	// or <wda_bundle_id>.xctrunner).
	BundleID string

	// Fixed per-host ports (simulators default 8100 / 9100; physical 8100 / 9100).
	WDAPort   int
	MJPEGPort int

	// LeaseToken is a per-lease non-secret identity token passed via
	// UPGRADE_TIMESTAMP and matched against GET /status value.build.upgradedAt.
	// Auto-generated if empty.
	LeaseToken string

	// Binary paths (overridable in hermetic tests).
	XcrunPath      string
	XcodebuildPath string
	LsofPath       string
	// StartupTimeout bounds launch + loopback gate + /status verification.
	StartupTimeout time.Duration
	// Gate is the lease's Layer 2 delivery gate; the runner registers ONE sink
	// before spawning any child process.
	Gate *session.Gate
}

// WDAStatusProbe is called by WDARunner.StartAndVerify after the loopback gate
// succeeds (on simulator) or after launch (on physical) to verify GET /status
// readiness and LeaseToken identity binding without importing internal/wda.
// Return (ready=true, nil) when verified; return (*WDAFailureError) for a
// classified failure (e.g. udid_mismatch); return (false, err) to keep polling
// while the runner is still initializing.
type WDAStatusProbe func(ctx context.Context, leaseToken string) (ready bool, err error)

// WDARunnerJournal records one live host/simulator WDA runner on disk
// (<stateDir>/ios/wda-runners/<lease>-<fence>.json) so crash-restart reap can
// kill any orphaned runner process and terminate the in-device app if the
// Provider process crashes with SIGKILL (matrix row W4). Contains zero secrets.
type WDARunnerJournal struct {
	LeaseID      string `json:"lease_id"`
	Fence        uint64 `json:"fence"`
	Pending      bool   `json:"pending,omitempty"`
	LeaseToken   string `json:"lease_token,omitempty"`
	IsSimulator  bool   `json:"is_simulator"`
	UDID         string `json:"udid"`
	DeviceSet    string `json:"device_set,omitempty"`
	CoreDeviceID string `json:"core_device_id,omitempty"`
	BundleID     string `json:"bundle_id"`
	HostPID      int    `json:"host_pid"`
	RunnerPID    int    `json:"runner_pid,omitempty"`
	RunnerPGID   int    `json:"runner_pgid,omitempty"`
	ExpectedCmd  string `json:"expected_cmd,omitempty"`
	CreatedAt    string `json:"created_at"`
}

// WDARunner owns a single lease's WDA runner process lifecycle from start
// through verification through serving under ONE session.Gate sink (spec §§4.2, 5).
type WDARunner struct {
	runner  Runner
	cfg     WDARunnerConfig
	tracker *ProcessTracker

	ctx    context.Context
	cancel context.CancelFunc

	mu               sync.Mutex
	stopped          bool
	revokeReason     envelope.Code
	simLaunchStarted bool
	runnerPID        int    // simulator WebDriverAgentRunner-Runner PID (or xcodebuild PID on physical)
	runnerPGID       int    // process group killed inside barrier
	xctestCfgPath    string // per-lease .xctestconfiguration inside simulator container
	xctestRunCopy    string // per-lease .xctestrun inside stagingDir
	journalPath      string
	verified         bool
	screenReady      bool
	abortOnce        sync.Once
	abortErr         error
	cleanupOnce      sync.Once
	cleanupErr       error
	physicalBgDone   chan struct{}
	physicalBgErr    error
}

// StartWDARunner registers ONE session.Gate sink for the runner BEFORE spawning
// any subprocess, persists a write-ahead crash-recovery journal before launch,
// starts the WDA runner (simulator via simctl + XCTestConfiguration; physical
// via xcodebuild test-without-building in its own process group), runs the hard
// lsof loopback-only gate (simulator), verifies GET /status identity binding
// via mandatory probe, and returns the verified WDARunner handle.
//
// On any failure or concurrent Stop, StartWDARunner kills and joins the runner
// before returning so no runner or listener survives.
func (r Runner) StartWDARunner(ctx context.Context, cfg WDARunnerConfig, probe WDAStatusProbe) (*WDARunner, error) {
	if err := ValidateTarget(cfg.Target); err != nil {
		return nil, err
	}
	if probe == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA runner requires a non-nil /status identity probe")
	}
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA runner requires StateDir for crash-recovery journal")
	}
	if cfg.WDAPort == 0 {
		cfg.WDAPort = 8100
	}
	if cfg.MJPEGPort == 0 {
		cfg.MJPEGPort = 9100
	}
	if cfg.WDAPort < 1 || cfg.WDAPort > 65535 || cfg.MJPEGPort < 1 || cfg.MJPEGPort > 65535 || cfg.WDAPort == cfg.MJPEGPort {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA runner requires two distinct valid ports")
	}
	if cfg.BundleID == "" {
		cfg.BundleID = DefaultWDARunnerBundleID
	}
	if cfg.LsofPath == "" {
		cfg.LsofPath = DefaultLsofPath
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultWDAStartupTimeout
	}
	if cfg.LeaseToken == "" {
		cfg.LeaseToken = newWDALeaseToken()
	}

	runCtx, cancel := context.WithCancel(context.Background())
	h := &WDARunner{
		runner:  r,
		cfg:     cfg,
		tracker: NewProcessTracker(),
		ctx:     runCtx,
		cancel:  cancel,
	}

	// Register ONE gate sink BEFORE starting any subprocess so Owner Stop during
	// startup or verification kills and joins the runner inside the barrier.
	if cfg.Gate != nil {
		if err := cfg.Gate.RegisterSink(session.Sink{
			Name:  "wda-runner",
			Abort: h.Abort,
		}); err != nil {
			cancel()
			return nil, err
		}
	}

	failAndClean := func(err error) (*WDARunner, error) {
		abortErr := h.Abort(envelope.CodeCapabilityUnsupported)
		cleanErr := h.WaitCleanup()
		if unconfirmed := errors.Join(abortErr, cleanErr); unconfirmed != nil {
			return nil, &WDACleanupPendingError{Cause: err, CleanupErr: unconfirmed}
		}
		return nil, err
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer verifyCancel()
	stopWatch := context.AfterFunc(runCtx, verifyCancel)
	defer stopWatch()

	if cfg.Target.IsSimulator {
		if err := h.startSimulatorRunner(verifyCtx); err != nil {
			return failAndClean(err)
		}
		if err := h.verifySimulatorRunner(verifyCtx, probe); err != nil {
			return failAndClean(err)
		}
	} else {
		if err := h.startPhysicalRunner(verifyCtx); err != nil {
			return failAndClean(err)
		}
		if err := h.verifyPhysicalRunner(verifyCtx, probe); err != nil {
			return failAndClean(err)
		}
	}

	h.mu.Lock()
	if h.stopped || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
		h.mu.Unlock()
		return failAndClean(envelope.New(envelope.CodePreempted, "WDA runner stopped during verification"))
	}
	h.verified = true
	h.mu.Unlock()
	return h, nil
}

// LeaseToken returns the per-lease identity token injected into WDA's
// UPGRADE_TIMESTAMP environment variable and verified on GET /status.
func (h *WDARunner) LeaseToken() string { return h.cfg.LeaseToken }

// RunnerPID returns the launched runner PID (simulator WebDriverAgentRunner-Runner
// PID or physical xcodebuild PID).
func (h *WDARunner) RunnerPID() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runnerPID
}

// Stopped reports whether Abort has sealed this runner.
func (h *WDARunner) Stopped() bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

// PublishScreenReady publishes "screen ready" strictly while holding a
// session.Gate writer permit (spec §4.2, Goal 02 BOUNDARIES). A verification
// that finishes concurrently with or after Owner Stop can NEVER publish
// screen-ready.
func (h *WDARunner) PublishScreenReady(onReady func()) error {
	if h == nil {
		return envelope.New(envelope.CodePreempted, "WDA runner closed")
	}
	if h.cfg.Gate != nil {
		p, err := h.cfg.Gate.Acquire()
		if err != nil {
			return err
		}
		defer p.Release()
	}
	h.mu.Lock()
	if !h.verified || h.stopped || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
		h.mu.Unlock()
		return envelope.New(envelope.CodePreempted, "WDA runner not verified or stopped before screen-ready publication")
	}
	h.screenReady = true
	h.mu.Unlock()
	if onReady != nil {
		onReady()
	}
	return nil
}

// ScreenReady reports whether PublishScreenReady succeeded before Stop.
func (h *WDARunner) ScreenReady() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.screenReady
}

// Abort implements the session.Gate sink barrier: seals the runner, cancels
// startup/verification, SIGKILLs and joins every tracked host child process
// group (simctl/xcodebuild/lsof), and SIGKILLs + waits for the simulator
// runner PID to exit (ESRCH) BEFORE returning. Zero WDA HTTP requests are sent.
func (h *WDARunner) Abort(reason envelope.Code) error {
	if h == nil {
		return nil
	}
	h.abortOnce.Do(func() {
		h.mu.Lock()
		if !h.stopped {
			h.stopped = true
			h.revokeReason = reason
		}
		rpid := h.runnerPID
		rpgid := h.runnerPGID
		bgDone := h.physicalBgDone
		h.mu.Unlock()

		h.cancel()
		// Kill any spawned simulator runner PID immediately alongside host child groups.
		if rpgid > 1 {
			killProcessGroup(rpgid)
		}
		if rpid > 1 {
			killProcessGroup(rpid)
		}
		err := h.tracker.Abort(reason)
		if bgDone != nil {
			<-bgDone
		}
		// Re-read runnerPID in case startSimulatorRunner parsed it right as Abort fired.
		h.mu.Lock()
		finalPID := h.runnerPID
		finalPGID := h.runnerPGID
		simLaunchStarted := h.simLaunchStarted
		h.mu.Unlock()
		if finalPGID > 1 {
			killProcessGroup(finalPGID)
		}
		if finalPID > 1 {
			killProcessGroup(finalPID)
			waitPIDGone(finalPID, pidKillWaitBudget)
			if pidAlive(finalPID) && !pidIsZombie(context.Background(), finalPID) {
				err = errors.Join(err, fmt.Errorf("WDA runner pid %d survived Owner Stop barrier", finalPID))
			}
		} else if simLaunchStarted && h.cfg.Target.IsSimulator {
			// Launch-handoff race (S1-1): Abort interrupted `simctl launch` after
			// CoreSimulator may have already spawned the independent simulator app
			// process but before `simctl` printed its PID. Run a tightly bounded
			// `simctl terminate` inside the barrier and fail the barrier if
			// termination cannot be confirmed.
			if h.cfg.XcrunPath == "" {
				err = errors.Join(err, envelope.New(envelope.CodeInternal, "cannot confirm simulator WDA termination during launch handoff without xcrun"))
			} else {
				tctx, tcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
				termErr := h.runner.TerminateWDARunnerApp(tctx, h.cfg.XcrunPath, h.cfg.Target, h.cfg.BundleID)
				tcancel()
				if termErr != nil {
					err = errors.Join(err, fmt.Errorf("confirm simulator WDA termination during launch handoff: %w", termErr))
				}
			}
			// Belt-and-suspenders: also kill any host process carrying our unique LeaseToken.
			if h.cfg.LeaseToken != "" {
				if kerr := killHostPIDsByToken(context.Background(), h.cfg.LeaseToken); kerr != nil {
					err = errors.Join(err, kerr)
				}
			}
		}
		h.abortErr = err
	})
	return h.abortErr
}

// WaitCleanup performs strictly post-barrier inert housekeeping (spec §§4.2, 5):
// waits for the Gate barrier if stopped, terminates the in-device WDA runner
// app via simctl/devicectl (zero WDA HTTP requests), removes per-lease config
// files, and removes the crash-recovery journal entry. Returns a non-nil error
// (and retains the journal for retry) whenever cleanup cannot be confirmed so
// the host driver can park the slot as cleanup_pending (S3-6).
func (h *WDARunner) WaitCleanup() error {
	if h == nil {
		return nil
	}
	h.cleanupOnce.Do(func() {
		if h.cfg.Gate != nil && h.cfg.Gate.Stopped() {
			<-h.cfg.Gate.Done()
		}
		h.mu.Lock()
		xcfg := h.xctestCfgPath
		xrun := h.xctestRunCopy
		jpath := h.journalPath
		started := h.simLaunchStarted || h.runnerPID > 0 || jpath != ""
		abortErr := h.abortErr
		h.mu.Unlock()

		// Belt-and-suspenders post-barrier in-device app termination (no WDA HTTP).
		var termErr error
		if started {
			if h.cfg.XcrunPath != "" {
				tctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				termErr = h.runner.TerminateWDARunnerApp(tctx, h.cfg.XcrunPath, h.cfg.Target, h.cfg.BundleID)
				cancel()
			} else if !h.cfg.Target.IsSimulator {
				termErr = envelope.New(envelope.CodeCleanupPending, "cannot confirm physical WDA runner termination without xcrun")
			}
		}
		if xcfg != "" {
			_ = os.Remove(xcfg)
		}
		if xrun != "" {
			_ = os.Remove(xrun)
		}
		var rmErr error
		// Only remove the crash-recovery journal once in-device termination and
		// host-process abort succeeded; otherwise retain it (marking HostPID=0
		// because this lease has ended) so ReapOrphanWDARunners can retry even
		// from a long-lived process and the slot stays parked as cleanup_pending.
		if jpath != "" {
			if termErr == nil && abortErr == nil {
				if err := os.Remove(jpath); err != nil && !errors.Is(err, os.ErrNotExist) {
					rmErr = err
				}
			} else if raw, rerr := os.ReadFile(jpath); rerr == nil {
				var rec WDARunnerJournal
				if json.Unmarshal(raw, &rec) == nil {
					rec.HostPID = 0
					_ = h.writeJournal(rec)
				}
			}
		}
		h.cleanupErr = errors.Join(abortErr, termErr, rmErr)
	})
	return h.cleanupErr
}

// TerminateWDARunnerApp is the host-only post-barrier housekeeping helper that
// terminates the in-device WDA runner app via simctl or devicectl (never WDA HTTP).
// Only permits validated WDA bundle IDs.
func (r Runner) TerminateWDARunnerApp(ctx context.Context, xcrunPath string, target Target, bundleID string) error {
	if err := ValidateTarget(target); err != nil {
		return err
	}
	if !IsWDABundleID(bundleID) {
		return envelope.New(envelope.CodeGuardRefused, "TerminateWDARunnerApp only terminates WDA runner bundles")
	}
	if target.IsSimulator {
		var stderr bytes.Buffer
		err := runTracked(ctx, nil, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "terminate", target.UDID, bundleID,
		}, r.baseEnv(), nil, nil, &stderr)
		if err != nil {
			if simctlTerminateAlreadyStopped(err, stderr.String()) {
				return nil
			}
			if detail := strings.TrimSpace(sanitize.Strip(stderr.String())); detail != "" {
				return fmt.Errorf("simctl terminate: %w: %s", err, detail)
			}
			return err
		}
		return nil
	}
	// Physical device: resolve running WDA process PID via devicectl and
	// strictly require explicit success outcome + explicit runningProcesses
	// array (S1-3) before confirming cleanup.
	var procOut, procErr bytes.Buffer
	if err := runTracked(ctx, nil, xcrunPath, []string{
		"devicectl", "device", "info", "processes",
		"--device", target.CoreDeviceID,
		"--json-output", "-",
	}, r.baseEnv(), nil, &procOut, &procErr); err != nil {
		return err
	}
	pids, err := parseStrictDevicectlWDAPIDs(procOut.Bytes(), bundleID)
	if err != nil {
		return err
	}
	for _, pid := range pids {
		if pid <= 1 {
			continue
		}
		var tOut, tErr bytes.Buffer
		if err := runTracked(ctx, nil, xcrunPath, []string{
			"devicectl", "device", "process", "terminate",
			"--device", target.CoreDeviceID,
			"--pid", strconv.Itoa(pid),
			"--json-output", "-",
		}, r.baseEnv(), nil, &tOut, &tErr); err != nil {
			return err
		}
		if err := checkStrictDevicectlSuccess(tOut.Bytes(), "devicectl device process terminate"); err != nil {
			return err
		}
	}
	return nil
}

// checkStrictDevicectlSuccess requires a valid JSON object with an explicit
// info.outcome == "success" (never accepting empty output or missing outcome).
func checkStrictDevicectlSuccess(raw []byte, op string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return envelope.New(envelope.CodeInternal, "%s returned empty output", op)
	}
	var doc struct {
		Info *struct {
			Outcome string `json:"outcome"`
			Error   *struct {
				LocalizedDescription string `json:"localizedDescription"`
			} `json:"error"`
		} `json:"info"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return envelope.New(envelope.CodeInternal, "%s returned invalid JSON: %v", op, err)
	}
	if doc.Info == nil || strings.ToLower(strings.TrimSpace(doc.Info.Outcome)) != "success" {
		if doc.Info != nil && doc.Info.Error != nil && doc.Info.Error.LocalizedDescription != "" {
			return envelope.New(envelope.CodeInternal, "%s failed: %s", op, doc.Info.Error.LocalizedDescription)
		}
		return envelope.New(envelope.CodeInternal, "%s did not confirm success outcome", op)
	}
	return nil
}

// parseStrictDevicectlWDAPIDs strictly parses `devicectl device info processes`
// output, requiring both info.outcome == "success" and an explicitly present
// result.runningProcesses array (empty [] confirms zero running processes;
// missing result or missing runningProcesses fails closed, S1-3).
func parseStrictDevicectlWDAPIDs(raw []byte, bundleID string) ([]int, error) {
	if err := checkStrictDevicectlSuccess(raw, "devicectl device info processes"); err != nil {
		return nil, err
	}
	var doc struct {
		Result *struct {
			RunningProcesses []struct {
				ProcessIdentifier int    `json:"processIdentifier"`
				Executable        string `json:"executable"`
				BundleIdentifier  string `json:"bundleIdentifier"`
			} `json:"runningProcesses"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &doc); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse devicectl processes: %v", err)
	}
	if doc.Result == nil || doc.Result.RunningProcesses == nil {
		return nil, envelope.New(envelope.CodeInternal, "devicectl device info processes missing runningProcesses array")
	}
	var pids []int
	for _, p := range doc.Result.RunningProcesses {
		execPath := strings.TrimPrefix(strings.TrimSpace(p.Executable), "file://")
		if p.ProcessIdentifier <= 1 || isProtectedIOSProcessPath(execPath) {
			continue
		}
		if p.BundleIdentifier == bundleID || IsWDABundleID(p.BundleIdentifier) || strings.Contains(execPath, "WebDriverAgentRunner") {
			pids = append(pids, p.ProcessIdentifier)
		}
	}
	return pids, nil
}

func (h *WDARunner) startSimulatorRunner(ctx context.Context) error {
	if h.cfg.XcrunPath == "" {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "xcrun path missing"}
	}
	if h.cfg.RunnerAppPath == "" {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "simulator WDA runner app not built"}
	}

	// 1. Install runner app into the explicit --set simulator.
	var stderr bytes.Buffer
	if err := runTracked(ctx, h.tracker, h.cfg.XcrunPath, []string{
		"simctl", "--set", h.cfg.Target.DeviceSet, "install", h.cfg.Target.UDID, h.cfg.RunnerAppPath,
	}, h.runner.baseEnv(), nil, nil, &stderr); err != nil {
		return h.classifyStartErr(err, "simctl install failed")
	}

	// 2. Locate installed app bundle & data containers.
	appDir, err := h.simGetContainer(ctx, "app")
	if err != nil {
		return h.classifyStartErr(err, "resolve WDA app container failed")
	}
	dataDir, err := h.simGetContainer(ctx, "data")
	if err != nil {
		return h.classifyStartErr(err, "resolve WDA data container failed")
	}

	// 3. Write pure-Go binary plist XCTestConfiguration inside <dataDir>/tmp via os.OpenRoot.
	testBundle := filepath.Join(appDir, "PlugIns", "WebDriverAgentRunner.xctest")
	cfgBytes, err := BuildXCTestConfigurationPlist(testBundle, "WebDriverAgentRunner")
	if err != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: err.Error()}
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "open simulator WDA data container"}
	}
	defer root.Close()
	_ = root.Mkdir("tmp", 0o700)
	relName := filepath.Join("tmp", "ds-wda-"+h.cfg.LeaseToken+".xctestconfiguration")
	f, err := root.OpenFile(relName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "write XCTestConfiguration"}
	}
	_, werr := f.Write(cfgBytes)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "flush XCTestConfiguration"}
	}
	cfgAbsPath := filepath.Join(dataDir, relName)
	h.mu.Lock()
	h.xctestCfgPath = cfgAbsPath
	h.mu.Unlock()

	// 4. Persist write-ahead pending crash-recovery journal BEFORE launching
	//    the simulator runner (S1-2). Fail closed if persistence fails.
	journalRec := WDARunnerJournal{
		LeaseID:     h.cfg.LeaseID,
		Fence:       h.cfg.Fence,
		Pending:     true,
		LeaseToken:  h.cfg.LeaseToken,
		IsSimulator: true,
		UDID:        h.cfg.Target.UDID,
		DeviceSet:   h.cfg.Target.DeviceSet,
		BundleID:    h.cfg.BundleID,
		HostPID:     os.Getpid(),
		ExpectedCmd: "WebDriverAgentRunner",
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	if err := h.writeJournal(journalRec); err != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "persist WDA runner journal"}
	}

	// 5. Launch WebDriverAgentRunner-Runner with USE_IP=127.0.0.1, fixed ports,
	//    and per-lease UPGRADE_TIMESTAMP identity token.
	productsDir := h.cfg.ProductsDir
	if productsDir == "" {
		productsDir = filepath.Dir(h.cfg.RunnerAppPath)
	}
	platDev := h.cfg.PlatformDevDir
	if platDev == "" {
		platDev = h.resolveSimulatorPlatformDevDir(ctx)
	}
	fwPaths := productsDir
	libPaths := productsDir
	if platDev != "" {
		fwPaths += ":" + filepath.Join(platDev, "Library", "Frameworks") + ":" + filepath.Join(platDev, "Library", "PrivateFrameworks")
		libPaths += ":" + filepath.Join(platDev, "usr", "lib")
	}
	extraEnv := []string{
		"SIMCTL_CHILD_XCTestConfigurationFilePath=" + cfgAbsPath,
		"SIMCTL_CHILD_DYLD_FRAMEWORK_PATH=" + fwPaths,
		"SIMCTL_CHILD_DYLD_LIBRARY_PATH=" + libPaths,
		"SIMCTL_CHILD_USE_IP=127.0.0.1",
		"SIMCTL_CHILD_USE_PORT=" + strconv.Itoa(h.cfg.WDAPort),
		"SIMCTL_CHILD_MJPEG_SERVER_PORT=" + strconv.Itoa(h.cfg.MJPEGPort),
		"SIMCTL_CHILD_UPGRADE_TIMESTAMP=" + h.cfg.LeaseToken,
		"SIMCTL_CHILD_WDA_PRODUCT_BUNDLE_IDENTIFIER=" + h.cfg.BundleID,
	}

	h.mu.Lock()
	if h.stopped || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
		h.mu.Unlock()
		return envelope.New(envelope.CodePreempted, "WDA runner stopped before launch")
	}
	h.simLaunchStarted = true
	h.mu.Unlock()

	var parsedPID int
	onLine := func(line string) {
		if p := parseSimctlLaunchPID(line); p > 1 {
			h.mu.Lock()
			parsedPID = p
			h.runnerPID = p
			h.runnerPGID = p
			stopped := h.stopped
			h.mu.Unlock()
			if stopped {
				killProcessGroup(p)
			}
		}
	}
	if _, err := runTrackedLinesWithExtraEnv(ctx, h.tracker, h.cfg.XcrunPath, []string{
		"simctl", "--set", h.cfg.Target.DeviceSet, "launch",
		"--terminate-running-process", h.cfg.Target.UDID, h.cfg.BundleID,
	}, h.runner.baseEnv(), extraEnv, onLine); err != nil {
		return h.classifyStartErr(err, "simctl launch WDA failed")
	}
	h.mu.Lock()
	pid := parsedPID
	if pid <= 1 {
		pid = h.runnerPID
	}
	stopped := h.stopped
	h.mu.Unlock()
	if pid <= 1 {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "simctl launch did not return runner PID"}
	}
	if stopped {
		killProcessGroup(pid)
		waitPIDGone(pid, pidKillWaitBudget)
		return envelope.New(envelope.CodePreempted, "WDA runner stopped during launch")
	}

	journalRec.Pending = false
	journalRec.RunnerPID = pid
	journalRec.RunnerPGID = pid
	if err := h.writeJournal(journalRec); err != nil {
		killProcessGroup(pid)
		waitPIDGone(pid, pidKillWaitBudget)
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "update WDA runner journal"}
	}
	return nil
}

func (h *WDARunner) verifySimulatorRunner(ctx context.Context, probe WDAStatusProbe) error {
	pid := h.RunnerPID()
	if pid <= 1 {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "missing simulator runner PID"}
	}

	ticker := time.NewTicker(wdaPollInterval)
	defer ticker.Stop()

	var (
		sawEmptyLsof bool
		lastErr      error
	)
	for {
		if h.Stopped() || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
			return envelope.New(envelope.CodePreempted, "WDA runner verification cancelled by Stop")
		}
		if ctx.Err() != nil {
			if sawEmptyLsof && pidAlive(pid) {
				// Hard loopback-only gate: an empty lsof result for a live
				// runner fails closed without ever contacting /status.
				return &WDAFailureError{Reason: WDAFailureNotLoopback, Detail: "lsof observed no loopback listeners on configured WDA ports"}
			}
			// If runner died or failed to bind, probe whether a stale runner
			// occupies the fixed port so we classify udid_mismatch / port_in_use.
			if !pidAlive(pid) && probe != nil {
				pctx, pcancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				_, perr := probe(pctx, h.cfg.LeaseToken)
				pcancel()
				var fe *WDAFailureError
				if errors.As(perr, &fe) && (fe.Reason == WDAFailureUDIDMismatch || fe.Reason == WDAFailurePortInUse) {
					return fe
				}
			}
			if lastErr != nil {
				var fe *WDAFailureError
				if errors.As(lastErr, &fe) {
					return fe
				}
			}
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "WDA runner verification timed out"}
		}

		// 1. Check if runner process died early (e.g. EADDRINUSE on fixed port!).
		if !pidAlive(pid) {
			if probe != nil {
				pctx, pcancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				_, perr := probe(pctx, h.cfg.LeaseToken)
				pcancel()
				var fe *WDAFailureError
				if errors.As(perr, &fe) && (fe.Reason == WDAFailureUDIDMismatch || fe.Reason == WDAFailurePortInUse) {
					return fe
				}
				if perr == nil {
					// Something else is serving /status on our fixed port after our runner died.
					return &WDAFailureError{Reason: WDAFailurePortInUse, Detail: "fixed simulator WDA port already occupied"}
				}
			}
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "simulator WDA runner exited before listening"}
		}

		// 2. Run the hard lsof loopback-only gate.
		res, lerr := h.runner.CheckLoopbackListeners(ctx, h.tracker, h.cfg.LsofPath, pid, h.cfg.WDAPort, h.cfg.MJPEGPort)
		if h.Stopped() || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
			return envelope.New(envelope.CodePreempted, "WDA runner verification cancelled by Stop")
		}
		if len(res.NonLoopback) > 0 {
			return &WDAFailureError{Reason: WDAFailureNotLoopback, Detail: "WDA runner bound non-loopback address"}
		}
		if lerr == nil && res.HasWDAPort && res.HasMJPEG {
			// Both configured ports are positively verified as loopback-only on our exact PID!
			// 3. Verify GET /status readiness and per-lease identity token (mandatory, S1-5).
			ready, perr := probe(ctx, h.cfg.LeaseToken)
			if perr != nil {
				var fe *WDAFailureError
				if errors.As(perr, &fe) {
					return fe
				}
				lastErr = perr
			} else if ready {
				return nil
			}
		} else {
			if len(res.Listeners) == 0 {
				sawEmptyLsof = true
			}
			lastErr = lerr
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (h *WDARunner) startPhysicalRunner(ctx context.Context) error {
	if h.cfg.XCTestRunPath == "" {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "physical WDA xctestrun not built"}
	}
	xcodebuild := h.cfg.XcodebuildPath
	if xcodebuild == "" {
		xcodebuild = h.cfg.XcrunPath
	}
	if xcodebuild == "" {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "xcodebuild path missing"}
	}
	stageDir := h.cfg.StagingDir
	if stageDir == "" {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "staging directory required for physical WDA xctestrun"}
	}
	perLeaseRun := filepath.Join(stageDir, "ds-wda-"+h.cfg.LeaseToken+".xctestrun")
	// Inject USE_IP=127.0.0.1 for physical runners too (S1-6) so on-device WDA
	// HTTP and MJPEG bind strictly to loopback, reachable only via usbmux.
	if err := WritePerLeaseXCTestRun(h.cfg.XCTestRunPath, perLeaseRun, map[string]string{
		"USE_IP":                        "127.0.0.1",
		"USE_PORT":                      strconv.Itoa(h.cfg.WDAPort),
		"MJPEG_SERVER_PORT":             strconv.Itoa(h.cfg.MJPEGPort),
		"UPGRADE_TIMESTAMP":             h.cfg.LeaseToken,
		"WDA_PRODUCT_BUNDLE_IDENTIFIER": h.cfg.BundleID,
	}); err != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: err.Error()}
	}
	h.mu.Lock()
	h.xctestRunCopy = perLeaseRun
	h.mu.Unlock()

	// Write-ahead pending crash-recovery journal BEFORE spawning xcodebuild (S1-2).
	journalRec := WDARunnerJournal{
		LeaseID:      h.cfg.LeaseID,
		Fence:        h.cfg.Fence,
		Pending:      true,
		LeaseToken:   h.cfg.LeaseToken,
		IsSimulator:  false,
		UDID:         h.cfg.Target.UDID,
		CoreDeviceID: h.cfg.Target.CoreDeviceID,
		BundleID:     h.cfg.BundleID,
		HostPID:      os.Getpid(),
		ExpectedCmd:  "xcodebuild",
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	if err := h.writeJournal(journalRec); err != nil {
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "persist WDA runner journal"}
	}

	args := []string{
		"test-without-building",
		"-xctestrun", perLeaseRun,
		"-destination", "id=" + h.cfg.Target.UDID,
	}
	bin := xcodebuild
	if filepath.Base(bin) == "xcrun" {
		args = append([]string{"xcodebuild"}, args...)
	}

	bgDone := make(chan struct{})
	h.mu.Lock()
	if h.stopped || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
		h.mu.Unlock()
		return envelope.New(envelope.CodePreempted, "WDA runner stopped before physical launch")
	}
	h.physicalBgDone = bgDone
	h.mu.Unlock()

	startedPID := make(chan int, 1)
	go func() {
		defer close(bgDone)
		err := h.runTrackedWithPIDNotify(h.ctx, bin, args, startedPID)
		h.mu.Lock()
		h.physicalBgErr = err
		h.mu.Unlock()
	}()

	select {
	case pid := <-startedPID:
		if pid <= 1 {
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "failed to start xcodebuild WDA runner"}
		}
		h.mu.Lock()
		h.runnerPID = pid
		h.runnerPGID = pid
		h.mu.Unlock()
		journalRec.Pending = false
		journalRec.RunnerPID = pid
		journalRec.RunnerPGID = pid
		if err := h.writeJournal(journalRec); err != nil {
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "update WDA runner journal"}
		}
		return nil
	case <-ctx.Done():
		return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "cancelled starting physical WDA runner"}
	}
}

func (h *WDARunner) runTrackedWithPIDNotify(ctx context.Context, name string, args []string, pidCh chan<- int) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mergeChildEnv(cmd, h.runner.baseEnv(), nil)

	h.tracker.mu.Lock()
	if h.tracker.stopped {
		err := h.tracker.stoppedErrLocked()
		h.tracker.mu.Unlock()
		pidCh <- 0
		return err
	}
	if err := cmd.Start(); err != nil {
		h.tracker.mu.Unlock()
		pidCh <- 0
		return err
	}
	tp := &trackedProc{
		pgid: cmd.Process.Pid,
		done: make(chan struct{}),
	}
	h.tracker.active[tp] = struct{}{}
	h.tracker.mu.Unlock()
	pidCh <- cmd.Process.Pid

	stopWatch := context.AfterFunc(ctx, func() {
		killProcessGroup(tp.pgid)
	})
	waitErr := cmd.Wait()
	stopWatch()
	killProcessGroup(tp.pgid)

	h.tracker.mu.Lock()
	delete(h.tracker.active, tp)
	stopped := h.tracker.stopped
	var stopErr error
	if stopped {
		stopErr = h.tracker.stoppedErrLocked()
	}
	h.tracker.mu.Unlock()
	close(tp.done)
	if stopped {
		return stopErr
	}
	return waitErr
}

func (h *WDARunner) verifyPhysicalRunner(ctx context.Context, probe WDAStatusProbe) error {
	ticker := time.NewTicker(wdaPollInterval)
	defer ticker.Stop()
	for {
		if h.Stopped() || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
			return envelope.New(envelope.CodePreempted, "WDA runner verification cancelled by Stop")
		}
		select {
		case <-h.physicalBgDone:
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "physical WDA runner exited before ready"}
		default:
		}
		if ctx.Err() != nil {
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "physical WDA verification timed out"}
		}
		ready, err := probe(ctx, h.cfg.LeaseToken)
		if err != nil {
			var fe *WDAFailureError
			if errors.As(err, &fe) {
				return fe
			}
		} else if ready {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-h.physicalBgDone:
			return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: "physical WDA runner exited before ready"}
		case <-ticker.C:
		}
	}
}

func (h *WDARunner) simGetContainer(ctx context.Context, kind string) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := runTracked(ctx, h.tracker, h.cfg.XcrunPath, []string{
		"simctl", "--set", h.cfg.Target.DeviceSet, "get_app_container", h.cfg.Target.UDID, h.cfg.BundleID, kind,
	}, h.runner.baseEnv(), nil, &stdout, &stderr); err != nil {
		return "", err
	}
	p := strings.TrimSpace(stdout.String())
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("empty simulator %s container path", kind)
	}
	return p, nil
}

func (h *WDARunner) resolveSimulatorPlatformDevDir(ctx context.Context) string {
	var stdout bytes.Buffer
	if err := runTracked(ctx, h.tracker, h.cfg.XcrunPath, []string{"--sdk", "iphonesimulator", "--show-sdk-platform-path"}, h.runner.baseEnv(), nil, &stdout, nil); err != nil {
		return ""
	}
	p := strings.TrimSpace(stdout.String())
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	return filepath.Join(p, "Developer")
}

func (h *WDARunner) classifyStartErr(err error, msg string) error {
	if h.Stopped() || (h.cfg.Gate != nil && h.cfg.Gate.Stopped()) {
		return envelope.New(envelope.CodePreempted, "WDA runner cancelled by Stop")
	}
	return &WDAFailureError{Reason: WDAFailureRunnerFailed, Detail: msg}
}

func parseSimctlLaunchPID(stdout string) int {
	for _, line := range strings.Split(stdout, "\n") {
		m := simctlLaunchPIDRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) == 2 {
			if pid, err := strconv.Atoi(m[1]); err == nil && pid > 1 {
				return pid
			}
		}
	}
	return 0
}

func newWDALeaseToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "ds-wda-" + hex.EncodeToString(b[:])
}

func pidAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

func waitPIDGone(pid int, budget time.Duration) {
	if pid <= 1 {
		return
	}
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- Crash-restart WDA runner journal and orphan reaping (matrix row W4) ---

// WDARunnerJournalDir returns <stateDir>/ios/wda-runners.
func WDARunnerJournalDir(stateDir string) string {
	return filepath.Join(stateDir, "ios", "wda-runners")
}

func (h *WDARunner) writeJournal(rec WDARunnerJournal) error {
	if strings.TrimSpace(h.cfg.StateDir) == "" {
		return envelope.New(envelope.CodeInvalidInput, "WDA runner journal requires StateDir")
	}
	dir := WDARunnerJournalDir(h.cfg.StateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	name := fmt.Sprintf("wda-%s-%d.json", sanitizeJournalToken(rec.LeaseID), rec.Fence)
	dst := filepath.Join(dir, name)
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".wda-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	df, derr := os.Open(dir)
	if derr != nil {
		return derr
	}
	serr := df.Sync()
	cerr := df.Close()
	if serr != nil {
		return serr
	}
	if cerr != nil {
		return cerr
	}
	h.mu.Lock()
	h.journalPath = dst
	h.mu.Unlock()
	return nil
}

func sanitizeJournalToken(s string) string {
	if s == "" || sanitize.Check(sanitize.ID, s) != "" {
		return "lease"
	}
	return s
}

func simctlTerminateAlreadyStopped(err error, stderr string) bool {
	if err == nil {
		return true
	}
	low := strings.ToLower(stderr)
	// A shutdown simulator cannot host a running WDA app process.
	if strings.Contains(low, "current state: shutdown") {
		return true
	}
	// CoreSimulator `simctl terminate` exits with status 3 (ESRCH) and
	// "NSPOSIXErrorDomain, code=3" / "No such process" / "found nothing to terminate"
	// when the runner process was already SIGKILLed inside the Owner Stop barrier.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 {
		if strings.Contains(low, "no such process") ||
			strings.Contains(low, "found nothing to terminate") ||
			strings.Contains(low, "nsposixerrordomain, code=3") {
			return true
		}
	}
	return false
}

// ReapOrphanWDARunners scans <stateDir>/ios/wda-runners/*.json for runners
// left behind by a crashed Provider process (dead host_pid), verifies runner
// command identity before signalling (never killing an unrelated recycled PID),
// SIGKILLs the orphaned runner process group and waits for it to exit, runs
// checked in-device bundle termination for both simulator and physical targets
// (S1-3), and deletes/counts the journal ONLY after cleanup is confirmed.
func (r Runner) ReapOrphanWDARunners(ctx context.Context, stateDir, xcrunPath string, hostAlive func(pid int) bool) (reaped int, err error) {
	recs, _, err := r.ReapOrphanWDARunnersDetailed(ctx, stateDir, xcrunPath, hostAlive)
	return len(recs), err
}

// ReapOrphanWDARunnersDetailed performs orphan WDA runner reaping and returns
// both confirmed reaped records (so matching WDA cleanup_pending markers can be
// retired under pool.lock) and per-journal failure records (so affected slots
// are parked as cleanup_pending) (S3-6).
func (r Runner) ReapOrphanWDARunnersDetailed(ctx context.Context, stateDir, xcrunPath string, hostAlive func(pid int) bool) (reaped []WDAReapRecord, failures []WDAReapFailure, err error) {
	if stateDir == "" {
		return nil, nil, nil
	}
	if hostAlive == nil {
		hostAlive = pidAlive
	}
	dir := WDARunnerJournalDir(stateDir)
	entries, rerr := os.ReadDir(dir)
	if errors.Is(rerr, os.ErrNotExist) {
		return nil, nil, nil
	}
	if rerr != nil {
		return nil, nil, rerr
	}
	var errs []error
	recordFail := func(rec WDARunnerJournal, jpath string, ferr error) {
		errs = append(errs, ferr)
		failures = append(failures, WDAReapFailure{
			UDID:        rec.UDID,
			IsSimulator: rec.IsSimulator,
			LeaseID:     rec.LeaseID,
			Fence:       rec.Fence,
			JournalPath: jpath,
			Err:         ferr,
		})
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, ent.Name())
		fi, serr := os.Lstat(p)
		if serr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 16*1024 {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rec WDARunnerJournal
		if json.Unmarshal(raw, &rec) != nil {
			_ = os.Remove(p)
			continue
		}
		if rec.HostPID > 1 && hostAlive(rec.HostPID) {
			continue
		}
		// 1. Kill surviving host/simulator runner process if it matches expected command,
		//    or—for pending journals captured before RunnerPID was persisted—recover
		//    and kill any live host process carrying this lease's unique LeaseToken (S1-2).
		if rec.RunnerPID > 1 && pidAlive(rec.RunnerPID) {
			if pidMatchesExpectedCmd(ctx, rec.RunnerPID, rec.ExpectedCmd) {
				if rec.RunnerPGID > 1 {
					killProcessGroup(rec.RunnerPGID)
				}
				killProcessGroup(rec.RunnerPID)
				waitPIDGone(rec.RunnerPID, pidKillWaitBudget)
				if pidAlive(rec.RunnerPID) && !pidIsZombie(ctx, rec.RunnerPID) {
					recordFail(rec, p, fmt.Errorf("orphan WDA runner pid %d survived SIGKILL", rec.RunnerPID))
					continue
				}
			}
		} else if rec.Pending || rec.RunnerPID <= 1 {
			if !rec.IsSimulator && rec.LeaseToken == "" {
				recordFail(rec, p, fmt.Errorf("pending physical WDA journal %s missing lease_token to confirm host process cleanup", ent.Name()))
				continue
			}
			if rec.LeaseToken != "" {
				if kerr := killHostPIDsByToken(ctx, rec.LeaseToken); kerr != nil {
					recordFail(rec, p, fmt.Errorf("reap pending host WDA process %s: %w", ent.Name(), kerr))
					continue
				}
			}
		}

		// 2. Confirm in-device WDA app termination before removing the journal (S1-3).
		if rec.IsSimulator {
			if rec.Pending && xcrunPath == "" {
				recordFail(rec, p, fmt.Errorf("pending simulator WDA journal %s requires xcrun for cleanup", ent.Name()))
				continue
			}
			if xcrunPath != "" && rec.DeviceSet != "" && rec.UDID != "" && IsWDABundleID(rec.BundleID) {
				tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				terr := r.TerminateWDARunnerApp(tctx, xcrunPath, Target{
					IsSimulator: true,
					UDID:        rec.UDID,
					DeviceSet:   rec.DeviceSet,
				}, rec.BundleID)
				cancel()
				if terr != nil {
					recordFail(rec, p, fmt.Errorf("terminate orphan simulator WDA %s: %w", ent.Name(), terr))
					continue
				}
			}
		} else {
			if xcrunPath == "" || rec.CoreDeviceID == "" || !IsWDABundleID(rec.BundleID) {
				recordFail(rec, p, fmt.Errorf("physical WDA journal %s cannot confirm in-device cleanup without xcrun/CoreDeviceID", ent.Name()))
				continue
			}
			tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			terr := r.TerminateWDARunnerApp(tctx, xcrunPath, Target{
				IsSimulator:  false,
				UDID:         rec.UDID,
				CoreDeviceID: rec.CoreDeviceID,
			}, rec.BundleID)
			cancel()
			if terr != nil {
				recordFail(rec, p, fmt.Errorf("terminate orphan physical WDA %s: %w", ent.Name(), terr))
				continue
			}
		}

		if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			recordFail(rec, p, rmErr)
			continue
		}
		reaped = append(reaped, WDAReapRecord{
			UDID:        rec.UDID,
			IsSimulator: rec.IsSimulator,
			LeaseID:     rec.LeaseID,
			Fence:       rec.Fence,
		})
	}
	return reaped, failures, errors.Join(errs...)
}

type procMatch struct {
	pid  int
	pgid int
}

// killHostPIDsByToken scans the host process table for any live process whose
// command line carries the lease-unique WDA LeaseToken (e.g. physical
// xcodebuild `-xctestrun .../ds-wda-<token>.xctestrun`), SIGKILLs each process
// group, and verifies every matched PID has exited before returning nil (S1-2).
func killHostPIDsByToken(ctx context.Context, token string) error {
	if strings.TrimSpace(token) == "" {
		return envelope.New(envelope.CodeInvalidInput, "empty WDA lease token")
	}
	psCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(psCtx, "/bin/ps", "-axww", "-o", "pid=,pgid=,command=").Output()
	if err != nil {
		return fmt.Errorf("scan host processes for WDA token: %w", err)
	}
	selfPID := os.Getpid()
	var matches []procMatch
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.Contains(trimmed, token) {
			continue
		}
		f1End := strings.IndexAny(trimmed, " \t")
		if f1End <= 0 {
			continue
		}
		pid, perr := strconv.Atoi(trimmed[:f1End])
		if perr != nil || pid <= 1 || pid == selfPID {
			continue
		}
		rest := strings.TrimSpace(trimmed[f1End:])
		f2End := strings.IndexAny(rest, " \t")
		if f2End <= 0 {
			continue
		}
		pgid, gerr := strconv.Atoi(rest[:f2End])
		if gerr != nil || pgid <= 1 {
			pgid = pid
		}
		cmdline := strings.TrimSpace(rest[f2End:])
		if !strings.Contains(cmdline, token) {
			continue
		}
		matches = append(matches, procMatch{pid: pid, pgid: pgid})
	}
	var errs []error
	for _, m := range matches {
		killProcessGroup(m.pgid)
		killProcessGroup(m.pid)
	}
	for _, m := range matches {
		waitPIDGone(m.pid, pidKillWaitBudget)
		if pidAlive(m.pid) && !pidIsZombie(ctx, m.pid) {
			errs = append(errs, fmt.Errorf("orphan WDA host pid %d survived SIGKILL", m.pid))
		}
	}
	return errors.Join(errs...)
}

func pidIsZombie(ctx context.Context, pid int) bool {
	if pid <= 1 {
		return false
	}
	psCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(psCtx, "/bin/ps", "-o", "state=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	st := strings.TrimSpace(string(out))
	return strings.HasPrefix(st, "Z")
}

func pidMatchesExpectedCmd(ctx context.Context, pid int, expectedSubstr string) bool {
	if pid <= 1 || expectedSubstr == "" {
		return false
	}
	psCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(psCtx, "/bin/ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	cmdline := strings.TrimSpace(string(out))
	return cmdline != "" && strings.Contains(cmdline, expectedSubstr)
}
