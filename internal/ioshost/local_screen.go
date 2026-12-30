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
// verified lease-scoped WDA runner, a screen.HostScreen, and 0600 AF_UNIX
// screen.sock under a single session.Gate without requiring a remote ticket.
type LocalScreenConfig struct {
	Target         ios.Target
	StateDir       string
	LeaseID        string
	Fence          uint64
	Rights         screen.Rights
	Asked          tunnel.ScreenOpenRequest // of the H.264 picture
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

// LocalScreen owns one live local iOS WDA + screen.sock session and its
// synchronous session.Gate revocation barrier and post-barrier housekeeping.
type LocalScreen struct {
	gate       *session.Gate
	handle     WDAHandle
	lanes      *screen.LocalLanes
	sockSrv    *screen.RemoteProxy
	stagingDir string
	expiryTmr  *time.Timer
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
// per-lease identity token binding), and serves the screen as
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
		getenv:         cfg.Getenv,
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

	scr, err := screen.NewIOSHostScreen(screen.IOSScreenConfig{
		WDA:          handle.Source,
		Video:        handle.Video,
		OnFallback:   auditFallback(cfg.StateDir, cfg.LeaseID, cfg.Fence, nowFn),
		SessionID:    handle.SessionID,
		Rights:       cfg.Rights,
		DeviceKind:   screenKind,
		DeviceName:   cfg.DeviceName,
		Window:       handle.Window,
		DeviceWidth:  handle.DisplayWidth,
		DeviceHeight: handle.DisplayHeight,
		CheckActive:  checkActive,
		Now:          nowFn,
	})
	if err != nil {
		return cleanupOnStartErr(err)
	}
	if err := gate.RegisterSink(screenSink(scr)); err != nil {
		scr.Close(envelope.As(err).Code)
		return cleanupOnStartErr(err)
	}

	if handle.PublishReady != nil {
		if err := handle.PublishReady(nil); err != nil {
			return cleanupOnStartErr(err)
		}
	}

	lanes := screen.NewLocalLanes(scr, cfg.Rights)
	sockSrv, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{Session: lanes, OpenRequest: cfg.Asked, StateDir: cfg.StateDir, LeaseID: cfg.LeaseID})
	if err == nil {
		if err = sockSrv.EnsureReady(ctx); err != nil {
			_ = sockSrv.Close()
		}
	}
	if err != nil {
		lanes.Close()
		return cleanupOnStartErr(err)
	}

	ls := &LocalScreen{
		gate:       gate,
		handle:     handle,
		lanes:      lanes,
		sockSrv:    sockSrv,
		stagingDir: stagingDir,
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
		case <-lanes.Done():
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

// Info returns the newest device-slot-screen/2 HelloMessage.
func (ls *LocalScreen) Info() screen.HelloMessage { return ls.sockSrv.Hello() }

// Done is closed when the local iOS screen session ends (revocation, TTL
// expiry, or an end of the picture that nothing brings back).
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
		abortErr := ls.gate.Revoke(reason)
		ls.lanes.Close()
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
