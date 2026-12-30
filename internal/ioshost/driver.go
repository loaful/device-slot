package ioshost

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/usbmux"
	"github.com/loaful/device-slot/internal/wda"
)

// WDAConfig supplies host-side WebDriverAgent preparation identifiers from
// <stateDir>/lend/config.json to ioshost.Driver (v1.0.0 spec §§2.4, 5, 7).
type WDAConfig struct {
	StateDir       string
	Version        string // default "v16.15.3"
	Generation     string // committed build generation ID from lend/config.json (optional fallback if empty)
	AppleTeamID    string // configured Apple Team ID for physical devices
	BundleID       string // configured PRODUCT_BUNDLE_IDENTIFIER for physical devices
	SimWDAPort     int    // default 8100
	SimMJPEGPort   int    // default 9100
	StartupTimeout time.Duration
}

// WDAStartRequest is passed to Driver.StartWDA in hermetic tests to override
// real WDA runner startup while exercising the exact post-Commit verification
// and session.Gate lifecycle.
type WDAStartRequest struct {
	Target     ios.Target
	Ticket     *tunnel.Ticket
	StateDir   string
	StagingDir string
	Gate       *session.Gate
	Config     WDAConfig
}

// WDAHandle is the verified post-Commit WDA runner/client bundle returned by
// Driver.StartWDA (or the default production startDefaultWDA).
type WDAHandle struct {
	// Source serves MJPEG frames and typed input commands (typically *wda.Client).
	Source screen.WDA
	// Video makes H.264 of the device's screen, nil: there is no encoder for it.
	Video screen.VideoSource
	// SessionID is the host-created WDA session ID.
	SessionID string
	// Window is the cached WDA window size in iOS points.
	Window wda.WindowSize
	// DisplayWidth and DisplayHeight are the simulator's physical display pixel
	// dimensions when available (0 when unknown).
	DisplayWidth  uint32
	DisplayHeight uint32
	// DeleteSession runs DELETE /session/{sid} ONLY on a normal release before
	// the Owner Stop barrier begins (never called under Owner Stop or after the barrier).
	DeleteSession func(ctx context.Context) error
	// PublishReady guards publishing "screen ready" strictly under a Gate permit.
	// When nil, publication runs directly under Gate.Acquire().
	PublishReady func(onReady func()) error
	// Abort seals and terminates the WDA runner/client immediately inside the barrier.
	Abort func(reason envelope.Code) error
	// WaitCleanup runs post-barrier inert housekeeping (in-device runner app
	// termination and journal removal) strictly after the barrier and returns
	// any unconfirmed cleanup error so the driver parks the slot (S3-6).
	WaitCleanup func() error
}

// Driver is the iOS (simulator and physical) hostcap.Driver (v1.0.0 spec §2.1, §4, §5, §7).
type Driver struct {
	Ops            ios.Ops
	Getenv         func(string) string
	XcrunPath      string // optional explicit xcrun path override for tests
	XcodebuildPath string // optional explicit xcodebuild path override for tests
	LsofPath       string // optional explicit lsof path override for tests
	UsbmuxSockPath string // optional explicit usbmuxd path override for tests
	PIDAlive       func(int) bool
	WDA            WDAConfig
	// StartWDA optionally overrides WDA runner launch + verification in Go tests.
	StartWDA func(ctx context.Context, req WDAStartRequest) (WDAHandle, error)
}

var (
	_ hostcap.Driver       = Driver{}
	_ hostcap.OrphanReaper = Driver{}
)

// ReapOrphans scans <stateDir>/ios/wda-runners for dead-host WDA runner
// journals, terminates any surviving host process or in-device WDA app, and
// returns confirmed reaps and unconfirmed failures so the worker can park or
// retire matching WDA cleanup_pending markers under pool.lock (S3-6).
func (d Driver) ReapOrphans(ctx context.Context, stateDir string) hostcap.OrphanReapResult {
	var out hostcap.OrphanReapResult
	if stateDir == "" {
		stateDir = d.WDA.StateDir
	}
	if stateDir == "" {
		return out
	}
	if _, err := os.Stat(ios.WDARunnerJournalDir(stateDir)); err != nil {
		return out
	}
	ops := d.Ops
	if ops == nil {
		ops = ios.Runner{}
	}
	xcrunPath := d.XcrunPath
	if xcrunPath == "" {
		xcrunPath, _ = ops.FindXcrun(d.Getenv)
	}
	pidAlive := d.PIDAlive
	if pidAlive == nil {
		pidAlive = defaultPIDAlive
	}
	reaped, failures, _ := (ios.Runner{}).ReapOrphanWDARunnersDetailed(ctx, stateDir, xcrunPath, pidAlive)
	for _, r := range reaped {
		kind := tunnel.DeviceKindPhysical
		if r.IsSimulator {
			kind = tunnel.DeviceKindSimulator
		}
		out.Reaped = append(out.Reaped, hostcap.OrphanReapEntry{
			Serial:     r.UDID,
			Platform:   tunnel.PlatformIOS,
			DeviceKind: kind,
			LeaseID:    r.LeaseID,
			Fence:      r.Fence,
		})
	}
	for _, f := range failures {
		kind := tunnel.DeviceKindPhysical
		if f.IsSimulator {
			kind = tunnel.DeviceKindSimulator
		}
		detail := "orphan WDA runner cleanup unconfirmed"
		if f.Err != nil {
			detail += ": " + f.Err.Error()
		}
		out.Failed = append(out.Failed, hostcap.OrphanReapEntry{
			Serial:     f.UDID,
			Platform:   tunnel.PlatformIOS,
			DeviceKind: kind,
			LeaseID:    f.LeaseID,
			Fence:      f.Fence,
			Detail:     detail,
		})
	}
	return out
}

type device struct {
	ops            ios.Ops
	xcrunPath      string
	xcodebuildPath string
	lsofPath       string
	usbmuxSock     string
	getenv         func(string) string
	wdaCfg         WDAConfig
	startWDA       func(ctx context.Context, req WDAStartRequest) (WDAHandle, error)
	ticket         *tunnel.Ticket
	target         ios.Target
	wdaElig        hostcap.WDAEligibility
	stateDir       string
	deviceModel    string
	checkDL        func() error

	stagingDir string
	tracker    *ios.ProcessTracker

	ctx    context.Context
	cancel context.CancelFunc

	mu             sync.Mutex
	revoked        bool
	revokeReason   envelope.Code
	done           chan struct{}
	gate           *session.Gate
	registeredGate map[*session.Gate]bool

	// Post-Commit WDA screen state (strictly nil before Commit).
	wdaStartOnce sync.Once
	wdaReadyCh   chan struct{}
	wdaInitDone  chan struct{}
	wdaMu        sync.Mutex
	wdaHandle    *WDAHandle
	wdaScreen    *screen.HostScreen
	wdaErr       *ios.WDAFailureError
	wdaStatus    string
	wdaDeleteRun atomic.Bool

	cleanupOnce        sync.Once
	cleanupPending     atomic.Bool
	wdaCleanupPending  atomic.Bool
	simShutdownPending atomic.Bool
	cleanupErrMu       sync.Mutex
	cleanupErr         error

	bootedByLease bool
	bootAttempted atomic.Bool
	bootDone      chan struct{}
	bootMu        sync.Mutex
	bootPhase     string
	bootErr       error
}

var (
	_ hostcap.Device = (*device)(nil)
	_ ioscap.Backend = (*device)(nil)
)

// OpenDevice opens revocable access to one leased iOS simulator or physical
// device, registers its process-group tracker sink on spec.Gate when provided,
// and boots a shutdown simulator on Grant with streamed phase updates
// (v1.0.0 spec §§2.2, 4.2). Zero WDA runner or network contact occurs here.
func (d Driver) OpenDevice(spec hostcap.DeviceSpec) (hostcap.Device, error) {
	if spec.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "ios host driver requires a ticket")
	}
	tk := spec.Ticket
	if tk.Platform != tunnel.PlatformIOS {
		return nil, envelope.New(envelope.CodeInvalidInput, "ios host driver cannot serve platform %q", tk.Platform)
	}
	ops := d.Ops
	if ops == nil {
		ops = ios.Runner{}
	}
	xcrunPath := d.XcrunPath
	if xcrunPath == "" {
		var err error
		xcrunPath, err = ops.FindXcrun(d.Getenv)
		if err != nil {
			return nil, envelope.New(envelope.CodeCapabilityUnsupported, "xcrun is unavailable on this host: %v", err)
		}
	}

	target := ios.Target{
		IsSimulator:  tk.DeviceKind == tunnel.DeviceKindSimulator,
		UDID:         tk.Serial,
		DeviceSet:    spec.DeviceSet,
		CoreDeviceID: spec.CoreDeviceID,
	}
	if err := ios.ValidateTarget(target); err != nil {
		return nil, err
	}

	stateDir := spec.StateDir
	if stateDir == "" {
		stateDir = d.WDA.StateDir
	}
	// Crash-restart orphan reap: clean up any dead Provider's WDA runner before
	// opening a new lease (row W4), skipping live providers. If reaping fails
	// to confirm cleanup for this target device, fail closed with
	// cleanup_pending so the worker parks and blocks slot reuse (S3-6).
	if stateDir != "" {
		if _, serr := os.Stat(filepath.Join(stateDir, "ios", "wda-runners")); serr == nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			pidAlive := d.PIDAlive
			if pidAlive == nil {
				pidAlive = defaultPIDAlive
			}
			_, failures, _ := (ios.Runner{}).ReapOrphanWDARunnersDetailed(rctx, stateDir, xcrunPath, pidAlive)
			rcancel()
			for _, f := range failures {
				if f.UDID == target.UDID {
					return nil, envelope.New(
						envelope.CodeCleanupPending,
						"slot %s has unconfirmed orphan WDA runner cleanup from lease %s: %v",
						target.UDID, f.LeaseID, f.Err,
					)
				}
			}
		}
	}

	stagingDir, err := os.MkdirTemp("", "ds-ios-stage-*")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create iOS per-lease staging dir: %v", err)
	}
	if err := os.Chmod(stagingDir, 0o700); err != nil {
		_ = os.RemoveAll(stagingDir)
		return nil, envelope.New(envelope.CodeInternal, "chmod iOS staging dir: %v", err)
	}

	willBoot := target.IsSimulator && spec.RequiresBoot
	var permit session.Permit
	if willBoot && spec.Gate != nil {
		p, perr := spec.Gate.Acquire()
		if perr != nil {
			_ = os.RemoveAll(stagingDir)
			return nil, perr
		}
		permit = p
	}

	var bootDone chan struct{}
	initPhase := "ready"
	if willBoot {
		bootDone = make(chan struct{})
		initPhase = "starting"
	}

	elig := spec.WDAEligibility
	if elig == "" {
		elig = hostcap.WDANotBuilt
	}
	model := ""
	if spec.DeviceProps != nil {
		model = spec.DeviceProps["model"]
	}

	ctx, cancel := context.WithCancel(context.Background())
	dev := &device{
		ops:            ops,
		xcrunPath:      xcrunPath,
		xcodebuildPath: d.XcodebuildPath,
		lsofPath:       d.LsofPath,
		usbmuxSock:     d.UsbmuxSockPath,
		getenv:         d.Getenv,
		wdaCfg:         d.WDA,
		startWDA:       d.StartWDA,
		ticket:         tk,
		target:         target,
		wdaElig:        elig,
		stateDir:       stateDir,
		deviceModel:    model,
		checkDL:        spec.CheckDeadline,
		stagingDir:     stagingDir,
		tracker:        ios.NewProcessTracker(),
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		gate:           spec.Gate,
		registeredGate: map[*session.Gate]bool{},
		bootedByLease:  willBoot,
		bootDone:       bootDone,
		bootPhase:      initPhase,
	}

	if spec.Gate != nil {
		if err := dev.registerGateSink(spec.Gate); err != nil {
			permit.Release()
			if dev.bootDone != nil {
				close(dev.bootDone)
			}
			cancel()
			_ = os.RemoveAll(stagingDir)
			return nil, err
		}
	}

	// Shutdown iOS simulators boot on Grant under the lease gate (spec §2.2, §4.2).
	// bootedByLease and bootDone are immutable before registerGateSink so a
	// concurrent Stop never races initialization.
	if willBoot {
		go func() {
			defer permit.Release()
			defer close(dev.bootDone)
			if dev.tracker.Stopped() || dev.ctx.Err() != nil {
				dev.bootMu.Lock()
				dev.bootErr = dev.CheckActive()
				dev.bootPhase = "failed"
				dev.bootMu.Unlock()
				return
			}
			dev.bootAttempted.Store(true)
			onPhase := func(phase string) {
				dev.bootMu.Lock()
				dev.bootPhase = phase
				dev.bootMu.Unlock()
				if spec.OnBootPhase != nil {
					spec.OnBootPhase(phase)
				}
			}
			berr := dev.ops.BootSimulator(dev.ctx, dev.tracker, dev.xcrunPath, target.DeviceSet, target.UDID, onPhase)
			dev.bootMu.Lock()
			dev.bootErr = berr
			finalPhase := "ready"
			if berr != nil {
				finalPhase = "failed"
			}
			needEmit := dev.bootPhase != finalPhase
			dev.bootPhase = finalPhase
			dev.bootMu.Unlock()
			if needEmit && spec.OnBootPhase != nil {
				spec.OnBootPhase(finalPhase)
			}
		}()
	}

	return dev, nil
}

func defaultPIDAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (d *device) registerGateSink(gate *session.Gate) error {
	if gate == nil {
		return nil
	}
	d.mu.Lock()
	if d.registeredGate[gate] {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()

	if err := gate.RegisterSink(session.Sink{
		Name:  "ios-process-groups",
		Abort: d.Revoke,
	}); err != nil {
		return err
	}
	d.mu.Lock()
	d.registeredGate[gate] = true
	if d.gate == nil {
		d.gate = gate
	}
	d.mu.Unlock()
	return nil
}

// Serve starts the cap/info + cap/ios + cap/screen HostSession on the committed
// transport. When AllowScreen is granted (and no custom ScreenHandler test hook
// is provided), post-Commit WDA runner startup and verification begin here
// (never before Commit, spec §§5, 7).
func (Driver) Serve(dev hostcap.Device, transport tunnel.LeaseLink, spec hostcap.ServeSpec) (hostcap.Session, error) {
	d, ok := dev.(*device)
	if !ok {
		return nil, envelope.New(envelope.CodeInternal, "ios host driver can only serve a device it opened")
	}
	if spec.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "ios host driver requires the signed ticket")
	}
	if spec.Gate != nil {
		if err := d.registerGateSink(spec.Gate); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	if d.stateDir == "" && spec.StateDir != "" {
		d.stateDir = spec.StateDir
	}
	d.mu.Unlock()

	tk := spec.Ticket
	screenHandler := spec.ScreenHandler
	if tk.Capabilities.AllowScreen && screenHandler == nil {
		d.startPostCommitWDA(spec)
		screenHandler = d.handleScreenLane
	}

	onCallerReleased := spec.OnCallerReleased
	if tk.Capabilities.AllowScreen && spec.ScreenHandler == nil {
		orig := onCallerReleased
		onCallerReleased = func(notice tunnel.TerminalNotice) {
			// Spec §5: DELETE /session/{sid} runs ONLY on a normal caller release
			// BEFORE the barrier begins, guarded by a Gate writer permit so Owner
			// Stop never sends any WDA request.
			d.deleteWDASessionBeforeBarrier()
			if orig != nil {
				orig(notice)
			}
		}
	}

	return ioscap.ServeHostSession(d, transport, ioscap.HostSessionOptions{
		Gate:             spec.Gate,
		Granted:          tk.Grants,
		OnCallerReleased: onCallerReleased,
		AllowScreen:      tk.Capabilities.AllowScreen,
		ScreenRights:     tk.Rights,
		ScreenHandler:    screenHandler,
	}), nil
}

// startPostCommitWDA starts the lease-scoped WDA runner launch, loopback/identity
// verification, and the screen strictly after Commit (spec §§5, 7).
func (d *device) startPostCommitWDA(spec hostcap.ServeSpec) {
	d.wdaStartOnce.Do(func() {
		readyCh := make(chan struct{})
		initDone := make(chan struct{})
		d.wdaMu.Lock()
		d.wdaReadyCh = readyCh
		d.wdaInitDone = initDone
		d.wdaMu.Unlock()

		go func() {
			defer close(initDone)
			defer close(readyCh)

			fail := func(err error) {
				if d.ctx.Err() != nil || (spec.Gate != nil && spec.Gate.Stopped()) {
					return
				}
				fe := classifyWDAFailure(err)
				d.wdaMu.Lock()
				d.wdaErr = fe
				d.wdaStatus = string(fe.Reason)
				d.wdaMu.Unlock()
				if spec.OnWDAStatus != nil {
					spec.OnWDAStatus(string(fe.Reason))
				}
			}

			// 1. Wait for shutdown simulator boot-on-grant to complete first.
			if err := d.waitBootReady(d.ctx); err != nil {
				fail(&ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "simulator boot did not complete"})
				return
			}
			if err := d.CheckActive(); err != nil || (spec.Gate != nil && spec.Gate.Stopped()) {
				return
			}

			// 2. Launch and verify the WDA runner (with Gate sinks registered
			//    BEFORE any subprocess or network I/O).
			startFn := d.startWDA
			if startFn == nil {
				startFn = d.startDefaultWDA
			}
			handle, err := startFn(d.ctx, WDAStartRequest{
				Target:     d.target,
				Ticket:     d.ticket,
				StateDir:   d.stateDir,
				StagingDir: d.stagingDir,
				Gate:       spec.Gate,
				Config:     d.wdaCfg,
			})
			if err != nil {
				var cperr *ios.WDACleanupPendingError
				if errors.As(err, &cperr) && cperr != nil {
					d.recordWDACleanupPending(cperr.CleanupErr)
				}
				fail(err)
				return
			}
			// Retain handle immediately so WaitCleanup always runs post-barrier cleanup.
			d.wdaMu.Lock()
			d.wdaHandle = &handle
			d.wdaMu.Unlock()

			if err := d.CheckActive(); err != nil || (spec.Gate != nil && spec.Gate.Stopped()) {
				if handle.Abort != nil {
					_ = handle.Abort(envelope.CodePreempted)
				}
				return
			}

			// 3. The screen: its captures start with the lanes, its inputs go
			//    through WebDriverAgent.
			onCodec := spec.OnScreenCodec
			if onCodec == nil {
				onCodec = func(string) {}
			}
			onCodec(screen.CodecH264)
			audit := auditFallback(d.stateDir, d.ticket.LeaseID, d.ticket.Fence, spec.Now)
			onFallback := func(why *screen.VideoError) {
				onCodec(screen.CodecMJPEG)
				audit(why)
			}
			scr, err := screen.NewIOSHostScreen(screen.IOSScreenConfig{
				WDA:          handle.Source,
				Video:        handle.Video,
				OnFallback:   onFallback,
				SessionID:    handle.SessionID,
				Rights:       screen.Rights(d.ticket.Rights),
				DeviceKind:   d.ticket.DeviceKind,
				DeviceName:   d.deviceModel,
				Window:       handle.Window,
				DeviceWidth:  handle.DisplayWidth,
				DeviceHeight: handle.DisplayHeight,
				CheckActive:  d.CheckActive,
				Now:          spec.Now,
			})
			if err != nil {
				if handle.Abort != nil {
					_ = handle.Abort(envelope.CodeCapabilityUnsupported)
				}
				fail(&ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "start the screen"})
				return
			}
			if spec.Gate != nil {
				if rerr := spec.Gate.RegisterSink(screenSink(scr)); rerr != nil {
					scr.Close(envelope.As(rerr).Code)
					if handle.Abort != nil {
						_ = handle.Abort(envelope.As(rerr).Code)
					}
					return
				}
			}

			// 4. Publish "screen ready" strictly under a Gate writer permit so
			//    Stop can never race and observe a late "ready" status (spec §§4.2, 7).
			publish := func() {
				d.wdaMu.Lock()
				d.wdaScreen = scr
				d.wdaStatus = hostcap.WDAStatusReady
				d.wdaMu.Unlock()
				if spec.OnWDAStatus != nil {
					spec.OnWDAStatus(hostcap.WDAStatusReady)
				}
			}
			var pubErr error
			if handle.PublishReady != nil {
				pubErr = handle.PublishReady(publish)
			} else if spec.Gate != nil {
				p, perr := spec.Gate.Acquire()
				if perr != nil {
					pubErr = perr
				} else {
					publish()
					p.Release()
				}
			} else {
				publish()
			}
			if pubErr != nil {
				scr.Close(envelope.CodePreempted)
				if handle.Abort != nil {
					_ = handle.Abort(envelope.CodePreempted)
				}
			}
		}()
	})
}

// auditFallback records why a lease's screen gave up H.264: the Caller only gets
// the closed reason, what the encoder said stays with the Host.
func auditFallback(stateDir, leaseID string, fence uint64, now func() time.Time) func(*screen.VideoError) {
	return func(why *screen.VideoError) {
		if stateDir == "" {
			return
		}
		_ = store.AppendAudit(stateDir, store.AuditEntry{
			Event: "screen_video_fallback", HostID: "local", Platform: tunnel.PlatformIOS,
			LeaseID: leaseID, Fence: fence, Codec: screen.CodecMJPEG, Detail: sanitize.Strip(why.Error()),
		}, now)
	}
}

// screenSink ends the screen inside the access barrier: afterwards nothing of it
// reaches the device or WebDriverAgent.
func screenSink(scr *screen.HostScreen) session.Sink {
	return session.Sink{
		Name: "ios-screen",
		Abort: func(reason envelope.Code) error {
			scr.Close(reason)
			return nil
		},
	}
}

type wdaLaunchParams struct {
	target           ios.Target
	stateDir         string
	stagingDir       string
	leaseID          string
	fence            uint64
	gate             *session.Gate
	cfg              WDAConfig
	getenv           func(string) string
	environ          []string
	xcrunPath        string
	xcodebuildPath   string
	lsofPath         string
	usbmuxSock       string
	onCleanupPending func(err error)
	displayW         int
	displayH         int
}

func startVerifiedWDA(ctx context.Context, p wdaLaunchParams) (WDAHandle, error) {
	version := strings.TrimSpace(p.cfg.Version)
	if version == "" {
		version = "v16.15.3"
	}
	arts := ios.FindWDABuildArtifactsForConfig(p.stateDir, version, ios.WDALookupConfig{
		AppleTeamID: p.cfg.AppleTeamID,
		WDABundleID: p.cfg.BundleID,
		Generation:  p.cfg.Generation,
	})
	if p.target.IsSimulator {
		if !arts.SimBuilt {
			return WDAHandle{}, &ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "simulator WDA runner not built"}
		}
	} else {
		if !arts.PhysicalBuilt {
			return WDAHandle{}, &ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "physical WDA runner not built or signing mismatch"}
		}
	}

	wdaPort := p.cfg.SimWDAPort
	mjpegPort := p.cfg.SimMJPEGPort
	if !p.target.IsSimulator {
		wdaPort = wda.PhysicalDeviceWDAPort
		mjpegPort = wda.PhysicalDeviceMJPEGPort
	}
	if wdaPort == 0 {
		wdaPort = wda.DefaultSimWDAPort
	}
	if mjpegPort == 0 {
		mjpegPort = wda.DefaultSimMJPEGPort
	}

	ep := wda.Endpoint{
		IsSimulator:  p.target.IsSimulator,
		LoopbackHost: "127.0.0.1",
		UDID:         p.target.UDID,
		WDAPort:      wdaPort,
		MJPEGPort:    mjpegPort,
		Gate:         p.gate,
	}
	if !p.target.IsSimulator {
		ep.USBMux = &usbmux.Client{SocketPath: p.usbmuxSock}
	}
	client, err := wda.NewClient(ep)
	if err != nil {
		return WDAHandle{}, &ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "create WDA client"}
	}

	statusProbe := func(pctx context.Context, leaseToken string) (bool, error) {
		st, serr := client.Status(pctx)
		if serr != nil {
			return false, serr
		}
		if !st.Ready {
			return false, nil
		}
		if st.UpgradedAt != leaseToken {
			if st.UpgradedAt != "" {
				return false, &ios.WDAFailureError{
					Reason: ios.WDAFailureUDIDMismatch,
					Detail: "WDA /status identity token does not match this lease",
				}
			}
			return false, &ios.WDAFailureError{
				Reason: ios.WDAFailurePortInUse,
				Detail: "fixed WDA port occupied by an unverified server",
			}
		}
		return true, nil
	}

	bundleID := ios.RunnerBundleID(p.cfg.BundleID, p.target.IsSimulator)
	runner, err := (ios.Runner{Environ: p.environ}).StartWDARunner(ctx, ios.WDARunnerConfig{
		Target:         p.target,
		StateDir:       p.stateDir,
		StagingDir:     p.stagingDir,
		LeaseID:        p.leaseID,
		Fence:          p.fence,
		RunnerAppPath:  arts.SimRunnerApp,
		XCTestRunPath:  arts.PhysicalXCTestRun,
		ProductsDir:    arts.SimProductsDir,
		BundleID:       bundleID,
		WDAPort:        wdaPort,
		MJPEGPort:      mjpegPort,
		XcrunPath:      p.xcrunPath,
		XcodebuildPath: p.xcodebuildPath,
		LsofPath:       p.lsofPath,
		StartupTimeout: p.cfg.StartupTimeout,
		Gate:           p.gate,
	}, statusProbe)
	if err != nil {
		_ = client.Abort(envelope.CodeCapabilityUnsupported)
		return WDAHandle{}, err
	}

	videoProcs := ios.NewProcessTracker()
	var (
		dispCancel context.CancelFunc
		dispCh     chan [2]uint32
		dispDone   chan struct{}
	)
	if p.target.IsSimulator && p.xcrunPath != "" {
		dispCtx, cancel := context.WithTimeout(ctx, time.Second)
		dispCancel = cancel
		dispCh = make(chan [2]uint32, 1)
		dispDone = make(chan struct{})
		go func() {
			defer close(dispDone)
			defer cancel()
			if dw, dh, derr := (ios.Runner{Environ: p.environ}).SimulatorDisplay(dispCtx, videoProcs, p.xcrunPath, p.target); derr == nil && dw > 0 && dh > 0 {
				dispCh <- [2]uint32{uint32(dw), uint32(dh)}
			}
		}()
	}
	stopDisp := func() {
		if dispCancel != nil {
			dispCancel()
		}
		if dispDone != nil {
			<-dispDone
		}
	}

	sid, err := client.CreateSession(ctx)
	if err != nil {
		stopDisp()
		_ = videoProcs.Abort(envelope.CodeCapabilityUnsupported)
		_ = client.Abort(envelope.CodeCapabilityUnsupported)
		aerr := runner.Abort(envelope.CodeCapabilityUnsupported)
		cerr := runner.WaitCleanup()
		if unconfirmed := errors.Join(aerr, cerr); unconfirmed != nil && p.onCleanupPending != nil {
			p.onCleanupPending(unconfirmed)
		}
		return WDAHandle{}, &ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "create WDA session"}
	}
	win, err := client.WindowSize(ctx, sid)
	if err != nil {
		stopDisp()
		_ = videoProcs.Abort(envelope.CodeCapabilityUnsupported)
		_ = client.Abort(envelope.CodeCapabilityUnsupported)
		aerr := runner.Abort(envelope.CodeCapabilityUnsupported)
		cerr := runner.WaitCleanup()
		if unconfirmed := errors.Join(aerr, cerr); unconfirmed != nil && p.onCleanupPending != nil {
			p.onCleanupPending(unconfirmed)
		}
		return WDAHandle{}, &ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "query WDA window size"}
	}

	var displayW, displayH uint32
	if dispCh != nil {
		select {
		case dims := <-dispCh:
			displayW, displayH = dims[0], dims[1]
		default:
			t := time.NewTimer(200 * time.Millisecond)
			select {
			case dims := <-dispCh:
				displayW, displayH = dims[0], dims[1]
			case <-t.C:
			case <-ctx.Done():
			}
			t.Stop()
		}
		stopDisp()
		if displayW > 0 && displayH > 0 {
			p.displayW, p.displayH = int(displayW), int(displayH)
		}
	}
	return WDAHandle{
		Source:        client,
		Video:         videoSource(p, client, sid, runner.Alive, videoProcs),
		SessionID:     sid,
		Window:        win,
		DisplayWidth:  displayW,
		DisplayHeight: displayH,
		DeleteSession: func(dctx context.Context) error {
			return client.DeleteSession(dctx, sid)
		},
		PublishReady: runner.PublishScreenReady,
		Abort: func(reason envelope.Code) error {
			err1 := client.Abort(reason)
			err2 := runner.Abort(reason)
			return errors.Join(err1, err2, videoProcs.Abort(reason))
		},
		WaitCleanup: runner.WaitCleanup,
	}, nil
}

func (d *device) startDefaultWDA(ctx context.Context, req WDAStartRequest) (WDAHandle, error) {
	return startVerifiedWDA(ctx, wdaLaunchParams{
		target:           req.Target,
		stateDir:         req.StateDir,
		stagingDir:       req.StagingDir,
		leaseID:          req.Ticket.LeaseID,
		fence:            req.Ticket.Fence,
		gate:             req.Gate,
		cfg:              req.Config,
		getenv:           d.getenv,
		xcrunPath:        d.xcrunPath,
		xcodebuildPath:   d.xcodebuildPath,
		lsofPath:         d.lsofPath,
		usbmuxSock:       d.usbmuxSock,
		onCleanupPending: d.recordWDACleanupPending,
	})
}

func classifyWDAFailure(err error) *ios.WDAFailureError {
	var fe *ios.WDAFailureError
	if errors.As(err, &fe) && fe != nil {
		switch fe.Reason {
		case ios.WDAFailureRunnerFailed, ios.WDAFailureNotLoopback, ios.WDAFailureUDIDMismatch, ios.WDAFailurePortInUse:
			return fe
		}
	}
	return &ios.WDAFailureError{Reason: ios.WDAFailureRunnerFailed, Detail: "WDA runner verification failed"}
}

// deleteWDASessionBeforeBarrier sends DELETE /session/{sid} strictly on a
// normal caller release BEFORE the access barrier begins (spec §5). Admission
// has already been sealed for caller_released, so we check gate.Stopped()
// (never running on or after Owner Stop); any concurrent Stop aborts and joins
// the in-flight socket via wda.Client's registered Gate sink before the barrier
// completes.
func (d *device) deleteWDASessionBeforeBarrier() {
	if !d.wdaDeleteRun.CompareAndSwap(false, true) {
		return
	}
	d.mu.Lock()
	gate := d.gate
	d.mu.Unlock()
	if gate != nil && gate.Stopped() {
		return
	}
	if d.CheckActive() != nil {
		return
	}
	d.wdaMu.Lock()
	h := d.wdaHandle
	d.wdaMu.Unlock()
	if h == nil || h.DeleteSession == nil {
		return
	}
	dctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = h.DeleteSession(dctx)
}

func (d *device) handleScreenLane(laneCtx context.Context, lane *tunnel.ScreenLane) error {
	d.wdaMu.Lock()
	readyCh := d.wdaReadyCh
	d.wdaMu.Unlock()
	if readyCh != nil {
		select {
		case <-readyCh:
		case <-laneCtx.Done():
			return laneCtx.Err()
		case <-d.done:
			return d.CheckActive()
		}
	}
	if err := d.CheckActive(); err != nil {
		return err
	}
	d.wdaMu.Lock()
	scr := d.wdaScreen
	wdaErr := d.wdaErr
	d.wdaMu.Unlock()

	if wdaErr != nil || scr == nil {
		reason := ios.WDAFailureRunnerFailed
		if wdaErr != nil {
			reason = wdaErr.Reason
		}
		_ = screen.WriteJSONRecord(lane.Control, screen.RecordEnd, screen.EndMessage{
			Code:    envelope.CodeCapabilityUnsupported,
			Message: "wda_unavailable(" + string(reason) + ")",
		})
		return nil
	}
	return scr.Serve(laneCtx, lane)
}

// CheckActive fails once the device is revoked or its lease deadline passed.
func (d *device) CheckActive() error {
	d.mu.Lock()
	rev := d.revoked
	code := d.revokeReason
	d.mu.Unlock()
	if rev {
		if code == "" {
			code = envelope.CodePreempted
		}
		return envelope.New(code, "access revoked")
	}
	if d.checkDL != nil {
		return d.checkDL()
	}
	return nil
}

// Revoke seals access, cancels active contexts, SIGKILLs every tracked child
// process group (-pgid), and joins cmd.Wait() for every started child BEFORE
// returning (v1.0.0 spec §4.2, Owner Stop <= 500 ms). Post-barrier inert
// housekeeping (in-device WDA runner app termination, staging dir removal, and
// simulator shutdown if booted by this lease) is NEVER started inside Revoke;
// WaitCleanup owns running and joining it strictly after the complete access
// barrier and before pool lease release.
func (d *device) Revoke(reason envelope.Code) error {
	d.mu.Lock()
	first := !d.revoked
	if first {
		d.revoked = true
		d.revokeReason = reason
	}
	d.mu.Unlock()

	d.cancel()

	d.wdaMu.Lock()
	scr := d.wdaScreen
	h := d.wdaHandle
	d.wdaMu.Unlock()

	var err error
	scr.Close(reason)
	if h != nil && h.Abort != nil {
		err = errors.Join(err, h.Abort(reason))
	}
	err = errors.Join(err, d.tracker.Abort(reason))
	if first {
		close(d.done)
	}
	return err
}

// Done is closed when Revoke completes.
func (d *device) Done() <-chan struct{} { return d.done }

// WaitCleanup runs and joins post-barrier housekeeping (waiting for the full
// Gate barrier if stopped, draining boot and WDA init goroutines, terminating
// the in-device WDA runner app via simctl/devicectl with zero WDA HTTP
// requests, removing the staging directory, and shutting down the simulator
// when this lease attempted boot) BEFORE the host worker releases or reuses
// the pool slot.
func (d *device) WaitCleanup() {
	d.cleanupOnce.Do(func() {
		if d.gate != nil && d.gate.Stopped() {
			<-d.gate.Done()
		}
		if d.bootDone != nil {
			<-d.bootDone
		}
		d.wdaMu.Lock()
		initDone := d.wdaInitDone
		d.wdaMu.Unlock()
		if initDone != nil {
			<-initDone
		}
		d.wdaMu.Lock()
		h := d.wdaHandle
		scr := d.wdaScreen
		d.wdaMu.Unlock()
		scr.Close(envelope.CodeLeaseExpired)
		if h != nil {
			var wdaCleanErr error
			if h.Abort != nil {
				wdaCleanErr = errors.Join(wdaCleanErr, h.Abort(envelope.CodeLeaseExpired))
			}
			if h.WaitCleanup != nil {
				wdaCleanErr = errors.Join(wdaCleanErr, h.WaitCleanup())
			}
			if wdaCleanErr != nil {
				d.recordWDACleanupPending(wdaCleanErr)
			}
		}
		if d.stagingDir != "" {
			_ = os.RemoveAll(d.stagingDir)
		}
		if d.bootedByLease && d.bootAttempted.Load() && d.target.IsSimulator {
			shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := d.ops.ShutdownSimulator(shutCtx, d.xcrunPath, d.target.DeviceSet, d.target.UDID)
			cancel()
			if err != nil {
				d.simShutdownPending.Store(true)
				d.recordCleanupPending(err)
			}
		}
	})
}

func (d *device) recordWDACleanupPending(err error) {
	if err == nil {
		return
	}
	d.wdaCleanupPending.Store(true)
	d.recordCleanupPending(err)
}

func (d *device) recordCleanupPending(err error) {
	if err == nil {
		return
	}
	d.cleanupPending.Store(true)
	d.cleanupErrMu.Lock()
	d.cleanupErr = errors.Join(d.cleanupErr, err)
	d.cleanupErrMu.Unlock()
}

// CleanupPending reports whether post-barrier device cleanup (such as WDA
// termination or shutting down a lease-booted simulator) failed confirmation
// and requires the slot to be parked as cleanup_pending.
func (d *device) CleanupPending() bool { return d.cleanupPending.Load() }

// WDACleanupPendingOnly reports true when CleanupPending was triggered solely
// by unconfirmed WDA runner termination (and NOT by an unrelated failure such
// as simulator shutdown), allowing confirmed later WDA orphan reap to retire
// only the WDA parking state (S3-6).
func (d *device) WDACleanupPendingOnly() bool {
	return d.wdaCleanupPending.Load() && !d.simShutdownPending.Load()
}

// Close ensures Revoke and post-barrier housekeeping have completed and returns
// any unconfirmed cleanup error (v1.0.0 spec §§2.2, 4.2).
func (d *device) Close() error {
	_ = d.Revoke(envelope.CodeLeaseExpired)
	d.WaitCleanup()
	d.cleanupErrMu.Lock()
	defer d.cleanupErrMu.Unlock()
	return d.cleanupErr
}

// --- ioscap.Backend implementation ---

func (d *device) LeaseID() string    { return d.ticket.LeaseID }
func (d *device) Fence() uint64      { return d.ticket.Fence }
func (d *device) StagingDir() string { return d.stagingDir }

func (d *device) currentBootPhase() string {
	d.bootMu.Lock()
	defer d.bootMu.Unlock()
	return d.bootPhase
}

func (d *device) waitBootReady(ctx context.Context) error {
	if d.bootDone == nil {
		return nil
	}
	select {
	case <-d.bootDone:
		d.bootMu.Lock()
		berr := d.bootErr
		d.bootMu.Unlock()
		return berr
	case <-d.done:
		return d.CheckActive()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *device) Info(ctx context.Context) (ioscap.DeviceInfo, error) {
	if err := d.CheckActive(); err != nil {
		return ioscap.DeviceInfo{}, err
	}
	phase := d.currentBootPhase()
	wdaVal := string(d.wdaElig)
	d.wdaMu.Lock()
	if d.wdaStatus != "" {
		wdaVal = d.wdaStatus
	}
	d.wdaMu.Unlock()
	info := ioscap.DeviceInfo{
		Platform:       d.ticket.Platform,
		DeviceKind:     d.ticket.DeviceKind,
		WDAEligibility: wdaVal,
		BootPhase:      phase,
	}
	if d.bootDone != nil {
		select {
		case <-d.bootDone:
		default:
			// Simulator still booting on Grant: report current boot phase
			// immediately without blocking `ios info`.
			info.State = "booting"
			return info, nil
		}
	}
	det, err := d.ops.DeviceInfo(ctx, d.tracker, d.xcrunPath, d.target)
	if err != nil {
		return ioscap.DeviceInfo{}, err
	}
	info.Name = det.Name
	info.Model = det.Model
	info.OSVersion = det.OSVersion
	info.State = det.State
	return info, nil
}

func (d *device) Apps(ctx context.Context) ([]ioscap.AppInfo, error) {
	if err := d.CheckActive(); err != nil {
		return nil, err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return nil, err
	}
	raw, err := d.ops.ListApps(ctx, d.tracker, d.xcrunPath, d.target)
	if err != nil {
		return nil, err
	}
	out := make([]ioscap.AppInfo, 0, len(raw))
	for _, a := range raw {
		out = append(out, ioscap.AppInfo{
			BundleID: a.BundleID,
			Name:     a.Name,
			Version:  a.Version,
			AppType:  a.AppType,
		})
	}
	return out, nil
}

func (d *device) Install(ctx context.Context, stagedAppPath string) error {
	if err := d.CheckActive(); err != nil {
		return err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return err
	}
	return d.ops.InstallApp(ctx, d.tracker, d.xcrunPath, d.target, stagedAppPath)
}

func (d *device) Uninstall(ctx context.Context, bundleID string) error {
	if err := d.CheckActive(); err != nil {
		return err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return err
	}
	return d.ops.UninstallApp(ctx, d.tracker, d.xcrunPath, d.target, bundleID)
}

func (d *device) Launch(ctx context.Context, req ioscap.Request, consoleOut io.Writer) (int, error) {
	if err := d.CheckActive(); err != nil {
		return 0, err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return 0, err
	}
	res, err := d.ops.LaunchApp(ctx, d.tracker, d.xcrunPath, d.target, ios.LaunchOptions{
		BundleID:          req.BundleID,
		Args:              req.Args,
		Env:               req.Env,
		TerminateExisting: req.TerminateExisting,
		Console:           req.Console,
	}, consoleOut)
	return res.PID, err
}

func (d *device) Terminate(ctx context.Context, bundleID string) error {
	if err := d.CheckActive(); err != nil {
		return err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return err
	}
	return d.ops.TerminateApp(ctx, d.tracker, d.xcrunPath, d.target, bundleID)
}

func (d *device) Logs(ctx context.Context, req ioscap.Request, out io.Writer) error {
	if err := d.CheckActive(); err != nil {
		return err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return err
	}
	return d.ops.StreamLogs(ctx, d.tracker, d.xcrunPath, d.target, ios.LogsOptions{
		BundleID: req.BundleID,
		Duration: time.Duration(req.DurationMS) * time.Millisecond,
		MaxBytes: req.MaxBytes,
	}, out)
}

func (d *device) Screenshot(ctx context.Context) ([]byte, error) {
	if err := d.CheckActive(); err != nil {
		return nil, err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return nil, err
	}
	return d.ops.Screenshot(ctx, d.tracker, d.xcrunPath, d.target, d.stagingDir)
}

func (d *device) Pull(ctx context.Context, bundleID, relPath string, out io.Writer) (int64, error) {
	if err := d.CheckActive(); err != nil {
		return 0, err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return 0, err
	}
	return d.ops.PullFile(ctx, d.tracker, d.xcrunPath, d.target, bundleID, relPath, d.stagingDir, out)
}

func (d *device) Push(ctx context.Context, bundleID, relPath string, src io.Reader, maxBytes int64) (int64, error) {
	if err := d.CheckActive(); err != nil {
		return 0, err
	}
	if err := d.waitBootReady(ctx); err != nil {
		return 0, err
	}
	return d.ops.PushFile(ctx, d.tracker, d.xcrunPath, d.target, bundleID, relPath, d.stagingDir, src, maxBytes)
}
