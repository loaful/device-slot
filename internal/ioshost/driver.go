package ioshost

import (
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Driver is the iOS (simulator and physical) hostcap.Driver (v1.0.0 spec §2.1, §4).
type Driver struct {
	Ops       ios.Ops
	Getenv    func(string) string
	XcrunPath string // optional explicit xcrun path override for tests
}

var _ hostcap.Driver = Driver{}

type device struct {
	ops       ios.Ops
	xcrunPath string
	ticket    *tunnel.Ticket
	target    ios.Target
	wdaElig   hostcap.WDAEligibility
	checkDL   func() error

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
	screenBudget   *tunnel.ScreenBudget

	cleanupOnce    sync.Once
	cleanupPending atomic.Bool
	cleanupErrMu   sync.Mutex
	cleanupErr     error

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
// (v1.0.0 spec §§2.2, 4.2).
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

	ctx, cancel := context.WithCancel(context.Background())
	dev := &device{
		ops:            ops,
		xcrunPath:      xcrunPath,
		ticket:         tk,
		target:         target,
		wdaElig:        hostcap.WDANotBuilt,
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
	d.mu.Unlock()
	return nil
}

// Serve starts the cap/info + cap/ios + cap/screen HostSession on the committed transport.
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
	if d.screenBudget == nil {
		d.screenBudget = ioscap.NewLeaseScreenBudget(spec.RelayScreenMaxFrames, spec.RelayScreenMaxBytes)
	}
	budget := d.screenBudget
	d.mu.Unlock()
	tk := spec.Ticket
	return ioscap.ServeHostSession(d, transport, ioscap.HostSessionOptions{
		Gate:                 spec.Gate,
		Granted:              tk.Grants,
		RequireCommit:        spec.RequireCommit,
		OnCallerReleased:     spec.OnCallerReleased,
		AllowScreen:          tk.Capabilities.AllowScreen,
		ScreenRights:         tk.Rights,
		RelayScreen:          spec.RelayScreen,
		RelayScreenMaxFrames: spec.RelayScreenMaxFrames,
		RelayScreenMaxBytes:  spec.RelayScreenMaxBytes,
		ScreenBudget:         budget,
		ScreenHandler:        spec.ScreenHandler,
		Now:                  spec.Now,
	}), nil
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
// housekeeping (staging dir removal and simulator shutdown if booted by this
// lease) is NEVER started inside Revoke so no housekeeping runs while Gate
// writer permits are still draining; WaitCleanup owns running and joining it
// strictly after the complete access barrier and before pool lease release.
func (d *device) Revoke(reason envelope.Code) error {
	d.mu.Lock()
	first := !d.revoked
	if first {
		d.revoked = true
		d.revokeReason = reason
	}
	d.mu.Unlock()

	d.cancel()
	err := d.tracker.Abort(reason)
	if first {
		close(d.done)
	}
	return err
}

// Done is closed when Revoke completes.
func (d *device) Done() <-chan struct{} { return d.done }

// WaitCleanup runs and joins post-barrier housekeeping (waiting for the full
// Gate barrier if stopped, draining the boot goroutine, removing the staging
// directory, and shutting down the simulator when this lease attempted boot)
// BEFORE the host worker releases or reuses the pool slot.
func (d *device) WaitCleanup() {
	d.cleanupOnce.Do(func() {
		if d.gate != nil && d.gate.Stopped() {
			<-d.gate.Done()
		}
		if d.bootDone != nil {
			<-d.bootDone
		}
		if d.stagingDir != "" {
			_ = os.RemoveAll(d.stagingDir)
		}
		if d.bootedByLease && d.bootAttempted.Load() && d.target.IsSimulator {
			shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := d.ops.ShutdownSimulator(shutCtx, d.xcrunPath, d.target.DeviceSet, d.target.UDID)
			cancel()
			if err != nil {
				d.cleanupPending.Store(true)
				d.cleanupErrMu.Lock()
				d.cleanupErr = err
				d.cleanupErrMu.Unlock()
			}
		}
	})
}

// CleanupPending reports whether post-barrier device cleanup (such as shutting
// down a lease-booted simulator) failed confirmation and requires the slot to
// be parked as cleanup_pending.
func (d *device) CleanupPending() bool { return d.cleanupPending.Load() }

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
	info := ioscap.DeviceInfo{
		Platform:       d.ticket.Platform,
		DeviceKind:     d.ticket.DeviceKind,
		WDAEligibility: string(d.wdaElig),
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
