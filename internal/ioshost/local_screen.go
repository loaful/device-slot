package ioshost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// LocalScreenConfig configures a local iOS screen serve session backed by a
// verified lease-scoped WDA runner, screen.MJPEGSession, and 0600 AF_UNIX
// screen.sock under a single session.Gate without requiring a remote ticket.
type LocalScreenConfig struct {
	Target         ios.Target
	StateDir       string
	LeaseID        string
	Fence          uint64
	Rights         screen.Rights
	DeviceName     string
	ExpiresAt      time.Time
	WDA            WDAConfig
	Getenv         func(string) string
	Environ        []string
	PIDAlive       func(int) bool
	XcrunPath      string
	XcodebuildPath string
	LsofPath       string
	UsbmuxSockPath string
	Now            func() time.Time
}

// LocalScreen owns one live local iOS WDA + MJPEG screen.sock session and its
// synchronous session.Gate revocation barrier and post-barrier housekeeping.
type LocalScreen struct {
	gate       *session.Gate
	handle     WDAHandle
	mjpegSess  *screen.MJPEGSession
	sockSrv    *screen.MJPEGSocketServer
	stagingDir string
	expiryTmr  *time.Timer
	cancelSess context.CancelFunc
	done       chan struct{}
	closeDone  sync.Once

	deleteOnce     sync.Once
	teardownOnce   sync.Once
	cleanupPending atomic.Bool
	teardownErr    error
}

// StartLocalScreen validates verified WDA build artifacts, reaps any dead-host
// orphan WDA runners for Target, launches and verifies the WDA runner (with
// the mandatory /usr/sbin/lsof loopback-only gate on simulators and /status
// per-lease identity token binding), starts screen.MJPEGSession, and serves
// device-slot-screen/2 over <StateDir>/leases/<LeaseID>/screen.sock.
func StartLocalScreen(ctx context.Context, cfg LocalScreenConfig) (*LocalScreen, error) {
	if err := ios.ValidateTarget(cfg.Target); err != nil {
		return nil, err
	}
	if !screen.ValidRights(cfg.Rights) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid screen rights %q", cfg.Rights)
	}
	if cfg.StateDir == "" || cfg.LeaseID == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "local iOS screen session requires StateDir and LeaseID")
	}

	runner := ios.Runner{Environ: cfg.Environ}
	xcrunPath := cfg.XcrunPath
	if xcrunPath == "" {
		var err error
		xcrunPath, err = runner.FindXcrun(cfg.Getenv)
		if err != nil {
			return nil, envelope.New(envelope.CodeCapabilityUnsupported, "xcrun is unavailable on this host: %v", err)
		}
	}

	deviceKind := tunnel.DeviceKindPhysical
	screenKind := screen.DeviceKindPhysical
	if cfg.Target.IsSimulator {
		deviceKind = tunnel.DeviceKindSimulator
		screenKind = screen.DeviceKindSimulator
	}

	wdaCfg := cfg.WDA
	if wdaCfg.StateDir == "" {
		wdaCfg.StateDir = cfg.StateDir
	}
	elig := LiveWDAEligibility(wdaCfg)(hostcap.DiscoveredDevice{
		Platform:   tunnel.PlatformIOS,
		DeviceKind: deviceKind,
	})
	if elig != hostcap.WDAEligible {
		if cfg.Target.IsSimulator {
			return nil, envelope.New(
				envelope.CodeCapabilityUnsupported,
				"iOS simulator WebDriverAgent runner is not built (status: %s)",
				elig,
			).WithHint("run `device-slot lend setup --ios` to prepare WebDriverAgent")
		}
		return nil, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"physical iOS WebDriverAgent runner is not ready (status: %s)",
			elig,
		).WithHint("run `device-slot lend setup --ios --apple-team-id <TEAM_ID>` to build and sign WebDriverAgent")
	}

	// Reap dead-host orphan WDA runners before launching a new one. If cleanup
	// for this target cannot be confirmed, fail closed with cleanup_pending so
	// the caller parks the slot for `device-slot unpark`.
	if _, serr := os.Stat(filepath.Join(cfg.StateDir, "ios", "wda-runners")); serr == nil {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		pidAlive := cfg.PIDAlive
		if pidAlive == nil {
			pidAlive = defaultPIDAlive
		}
		_, failures, _ := runner.ReapOrphanWDARunnersDetailed(rctx, cfg.StateDir, xcrunPath, pidAlive)
		rcancel()
		for _, f := range failures {
			if f.UDID == cfg.Target.UDID {
				return nil, envelope.New(
					envelope.CodeCleanupPending,
					store.WDACleanupDetailPrefix+"orphan WDA runner cleanup unconfirmed for lease %s: %v",
					f.LeaseID, f.Err,
				)
			}
		}
	}

	stagingDir, err := os.MkdirTemp("", "ds-ios-local-*")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create iOS per-lease staging dir: %v", err)
	}
	if err := os.Chmod(stagingDir, 0o700); err != nil {
		_ = os.RemoveAll(stagingDir)
		return nil, envelope.New(envelope.CodeInternal, "chmod iOS staging dir: %v", err)
	}

	gate := session.NewGate(nil)
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	checkActive := func() error {
		if gate.Stopped() {
			return envelope.New(envelope.CodePreempted, "access revoked")
		}
		if !cfg.ExpiresAt.IsZero() && nowFn().After(cfg.ExpiresAt) {
			return envelope.New(envelope.CodeLeaseExpired, "lease expired")
		}
		return nil
	}

	var startCleanupErr error
	handle, err := startVerifiedWDA(ctx, wdaLaunchParams{
		target:         cfg.Target,
		stateDir:       cfg.StateDir,
		stagingDir:     stagingDir,
		leaseID:        cfg.LeaseID,
		fence:          cfg.Fence,
		gate:           gate,
		cfg:            wdaCfg,
		environ:        cfg.Environ,
		xcrunPath:      xcrunPath,
		xcodebuildPath: cfg.XcodebuildPath,
		lsofPath:       cfg.LsofPath,
		usbmuxSock:     cfg.UsbmuxSockPath,
		onCleanupPending: func(cerr error) {
			startCleanupErr = errors.Join(startCleanupErr, cerr)
		},
	})
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		var cperr *ios.WDACleanupPendingError
		if errors.As(err, &cperr) && cperr != nil && cperr.CleanupErr != nil {
			startCleanupErr = errors.Join(startCleanupErr, cperr.CleanupErr)
		}
		if startCleanupErr != nil {
			return nil, envelope.New(
				envelope.CodeCleanupPending,
				store.WDACleanupDetailPrefix+"%v",
				startCleanupErr,
			)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fe := classifyWDAFailure(err)
		return nil, envelope.New(envelope.CodeCapabilityUnsupported, "%s", fe.Error())
	}

	cleanupOnStartErr := func(cause error) (*LocalScreen, error) {
		aerr := gate.Revoke(envelope.CodeCapabilityUnsupported)
		var werr error
		if handle.WaitCleanup != nil {
			werr = handle.WaitCleanup()
		}
		_ = os.RemoveAll(stagingDir)
		if unconfirmed := errors.Join(aerr, werr); unconfirmed != nil {
			return nil, envelope.New(envelope.CodeCleanupPending, store.WDACleanupDetailPrefix+"%v", unconfirmed)
		}
		return nil, cause
	}

	if err := checkActive(); err != nil {
		return cleanupOnStartErr(err)
	}

	sessCtx, cancelSess := context.WithCancel(context.Background())
	mjpegSess, err := screen.StartMJPEGSession(sessCtx, screen.MJPEGSessionConfig{
		Source:      handle.Source,
		SessionID:   handle.SessionID,
		Rights:      cfg.Rights,
		DeviceKind:  screenKind,
		DeviceName:  cfg.DeviceName,
		Window:      handle.Window,
		CheckActive: checkActive,
		Now:         nowFn,
	})
	if err != nil {
		cancelSess()
		return cleanupOnStartErr(err)
	}
	if err := gate.RegisterSink(session.Sink{
		Name: "ios-mjpeg-session",
		Abort: func(reason envelope.Code) error {
			return mjpegSess.CloseWithReason(reason, "access revoked")
		},
	}); err != nil {
		_ = mjpegSess.CloseWithReason(envelope.As(err).Code, "access revoked")
		cancelSess()
		return cleanupOnStartErr(err)
	}

	if handle.PublishReady != nil {
		if err := handle.PublishReady(nil); err != nil {
			cancelSess()
			return cleanupOnStartErr(err)
		}
	}

	sockSrv, err := screen.StartMJPEGSocketServer(cfg.StateDir, cfg.LeaseID, "", mjpegSess)
	if err != nil {
		cancelSess()
		return cleanupOnStartErr(err)
	}

	ls := &LocalScreen{
		gate:       gate,
		handle:     handle,
		mjpegSess:  mjpegSess,
		sockSrv:    sockSrv,
		stagingDir: stagingDir,
		cancelSess: cancelSess,
		done:       make(chan struct{}),
	}

	if !cfg.ExpiresAt.IsZero() {
		rem := cfg.ExpiresAt.Sub(nowFn())
		if rem <= 0 {
			rem = time.Millisecond
		}
		ls.expiryTmr = time.AfterFunc(rem, func() {
			_ = ls.Revoke(envelope.CodeLeaseExpired)
		})
	}

	go func() {
		select {
		case <-mjpegSess.Done():
			ls.signalDone()
		case <-gate.Done():
			ls.signalDone()
		case <-ls.done:
		}
	}()

	return ls, nil
}

func (ls *LocalScreen) signalDone() {
	ls.closeDone.Do(func() {
		close(ls.done)
	})
}

// SocketPath returns the bound AF_UNIX screen.sock path.
func (ls *LocalScreen) SocketPath() string { return ls.sockSrv.SocketPath() }

// Info returns the initial device-slot-screen/2 HelloMessage (codec=mjpeg).
func (ls *LocalScreen) Info() screen.HelloMessage { return ls.mjpegSess.Info() }

// Done is closed when the local iOS screen session ends (revocation, TTL
// expiry, or fatal MJPEG stream termination).
func (ls *LocalScreen) Done() <-chan struct{} { return ls.done }

// CleanupPending reports whether post-barrier WDA runner teardown failed
// confirmation and requires parking the slot with store.CleanupReasonWDA.
func (ls *LocalScreen) CleanupPending() bool { return ls.cleanupPending.Load() }

// Revoke executes the synchronous session.Gate revocation barrier (killing
// -pgid with zero WDA HTTP requests), closes screen.sock, and runs post-barrier
// WDA runner teardown. Returns CodeCleanupPending when teardown cannot be
// confirmed so control-socket callers (release / takeover / TTL) park the slot.
func (ls *LocalScreen) Revoke(reason envelope.Code) error {
	return ls.teardown(reason)
}

// Close tears down the local iOS screen session on normal local exit (such as
// Ctrl-C). When reason is CodeLeaseExpired and the gate has not been revoked,
// it issues a bounded DELETE /session/{sid} before starting the access barrier.
func (ls *LocalScreen) Close(reason envelope.Code) error {
	if reason == envelope.CodeLeaseExpired && !ls.gate.Stopped() {
		ls.deleteOnce.Do(func() {
			if ls.handle.DeleteSession != nil {
				dctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				_ = ls.handle.DeleteSession(dctx)
			}
		})
	}
	return ls.teardown(reason)
}

func (ls *LocalScreen) teardown(reason envelope.Code) error {
	ls.teardownOnce.Do(func() {
		if ls.expiryTmr != nil {
			ls.expiryTmr.Stop()
		}
		ls.cancelSess()
		abortErr := ls.gate.Revoke(reason)
		_ = ls.mjpegSess.CloseWithReason(reason, "session closed")
		_ = ls.sockSrv.Close()

		var cleanErr error
		if ls.handle.WaitCleanup != nil {
			cleanErr = ls.handle.WaitCleanup()
		}
		if ls.stagingDir != "" {
			_ = os.RemoveAll(ls.stagingDir)
		}
		if unconfirmed := errors.Join(abortErr, cleanErr); unconfirmed != nil {
			ls.cleanupPending.Store(true)
			ls.teardownErr = envelope.New(
				envelope.CodeCleanupPending,
				store.WDACleanupDetailPrefix+"%v",
				unconfirmed,
			)
		}
		ls.signalDone()
	})
	return ls.teardownErr
}
