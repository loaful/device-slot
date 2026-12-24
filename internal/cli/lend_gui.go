package cli

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	defaultLendUIEndGrace  = 3 * time.Second
	ridReopenRetryBudget   = 600 * time.Millisecond
	ridReopenRetryInterval = 25 * time.Millisecond
)

// guiLendSession coordinates one ephemeral loopback lendui.Server, its
// per-rid 0600 reopen socket, its LeaseControlSocket reopen handler, its Stop
// revocation hook, and at most one bounded /usr/bin/caffeinate keep-awake
// assertion through MacTools.
type guiLendSession struct {
	env              *registry.Env
	mac              MacTools
	stateDir         string
	cfg              lend.Config
	adbPort          string
	selfPID          int
	pidAlive         func(int) bool
	cancelWorker     context.CancelFunc
	endDeliveryGrace time.Duration
	unattendedPicker *lendui.UnattendedPickerPolicy
	longPollMaxWait  time.Duration

	cancelledConnecting atomic.Bool

	mu              sync.Mutex
	uiSrv           *lendui.Server
	platformFilter  lend.PlatformFilter
	kindFilter      lend.KindFilter
	openErr         error
	stopHook        func(context.Context) error
	keepAwakeChosen bool
	keepAwakeOnce   sync.Once
	keepAwakeCancel context.CancelFunc
	keepAwakeDone   chan struct{}
}

func newGUILendSession(
	env *registry.Env,
	mac MacTools,
	stateDir string,
	cfg lend.Config,
	adbPort string,
	selfPID int,
	pidAlive func(int) bool,
	cancelWorker context.CancelFunc,
	unattendedPicker *lendui.UnattendedPickerPolicy,
	longPollMaxWait time.Duration,
) *guiLendSession {
	return &guiLendSession{
		env:              env,
		mac:              mac,
		stateDir:         stateDir,
		cfg:              cfg,
		adbPort:          adbPort,
		selfPID:          selfPID,
		pidAlive:         pidAlive,
		cancelWorker:     cancelWorker,
		endDeliveryGrace: defaultLendUIEndGrace,
		unattendedPicker: unattendedPicker,
		longPollMaxWait:  longPollMaxWait,
	}
}

func (g *guiLendSession) refreshDevices(rctx context.Context) ([]lend.DeviceOption, error) {
	devs, derr := discoverLendDevices(rctx, g.env, g.cfg, g.adbPort, lend.PlatformFilterAll)
	if derr != nil {
		return nil, derr
	}
	g.mu.Lock()
	pf, kf := g.platformFilter, g.kindFilter
	g.mu.Unlock()
	return lend.FilterAndAnnotateDevicesForFilter(rctx, g.stateDir, devs, pf, kf, g.env.Now(), g.pidAlive)
}

func (g *guiLendSession) handleCancelConnecting() {
	g.cancelledConnecting.Store(true)
	if g.cancelWorker != nil {
		g.cancelWorker()
	}
}

func (g *guiLendSession) wasCancelledConnecting() bool {
	return g.cancelledConnecting.Load()
}

func (g *guiLendSession) startedUI() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.uiSrv != nil
}

// onRIDLocked is invoked by lend.RunWorker strictly AFTER invitation clock,
// exact configured broker, and per-rid deduplication lock checks succeed, and
// BEFORE dialing the broker. It starts the loopback lendui.Server in strictly
// read-only PhaseConnecting, binds the 0600 per-rid reopen socket so duplicate
// clicks reopen this same single page, and opens the single-use #boot= URL via
// NSWorkspace on stdin (never argv).
func (g *guiLendSession) onRIDLocked(ctx context.Context, rid string) (func(), error) {
	srv, err := lendui.Start(lendui.Config{
		InitialPhase:     lendui.PhaseConnecting,
		KeepAwakeDefault: g.cfg.EffectiveKeepAwake(),
		RefreshDevices:   g.refreshDevices,
		OnCancel:         g.handleCancelConnecting,
		OnStop:           g.handleStopFromUI,
		Now:              g.env.Now,
		UnattendedPicker: g.unattendedPicker,
		LongPollMaxWait:  g.longPollMaxWait,
	})
	if err != nil {
		return nil, err
	}

	g.mu.Lock()
	g.uiSrv = srv
	g.mu.Unlock()

	ridSrv, err := adbadapter.StartRIDReopenServer(g.stateDir, rid, g.mintReopenURL)
	if err != nil {
		g.closeUI()
		return nil, err
	}

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		_ = ridSrv.Close()
		g.closeUI()
		return nil, err
	}

	openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
	openErr := openLendPageURL(openCtx, g.mac, launchURL)
	openCancel()
	if openErr != nil {
		if g.wasCancelledConnecting() {
			// Owner already authenticated to the visible connecting page and
			// clicked Cancel while the desktop opener was still returning.
			// Clean up the per-rid socket now (before releasing rid lock) and
			// keep uiSrv for finish()'s normal terminal-delivery shutdown with
			// zero error dialog.
			_ = ridSrv.Close()
			return nil, envelope.New(envelope.CodeLeaseNotApproved, "lend request cancelled before grant")
		}
		if ctx.Err() != nil {
			// Offer deadline or parent cancellation interrupted the desktop
			// opener while the loopback server may already have an active tab
			// (distinct from openCtx's own 15s launcher timeout where ctx.Err()
			// stays nil). Clean up ridSrv now and preserve uiSrv so finish()
			// delivers the terminal state inside the page with zero alert (S5).
			_ = ridSrv.Close()
			return nil, ctx.Err()
		}
		g.mu.Lock()
		g.openErr = openErr
		g.mu.Unlock()
		_ = ridSrv.Close()
		g.closeUI()
		return nil, openErr
	}

	return func() {
		_ = ridSrv.Close()
	}, nil
}

// Present implements lend.Presenter. When onRIDLocked already opened the single
// loopback lendui.Server in PhaseConnecting, Present transitions that same
// server to PhasePending strictly AFTER TLS 1.3 key pinning and Request
// verification without opening a second tab. Closing or reloading the tab sends
// nothing.
func (g *guiLendSession) Present(ctx context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
	g.mu.Lock()
	g.platformFilter = prompt.PlatformFilter
	g.kindFilter = prompt.KindFilter
	srv := g.uiSrv
	g.mu.Unlock()

	if srv != nil {
		if !srv.SetPending(prompt) {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}
	} else {
		var err error
		srv, err = lendui.Start(lendui.Config{
			Prompt:           prompt,
			KeepAwakeDefault: g.cfg.EffectiveKeepAwake(),
			RefreshDevices:   g.refreshDevices,
			OnStop:           g.handleStopFromUI,
			Now:              g.env.Now,
			UnattendedPicker: g.unattendedPicker,
			LongPollMaxWait:  g.longPollMaxWait,
		})
		if err != nil {
			return lend.ConsentSelection{}, err
		}

		g.mu.Lock()
		g.uiSrv = srv
		g.mu.Unlock()

		launchURL, err := srv.MintLaunchURL()
		if err != nil {
			g.closeUI()
			return lend.ConsentSelection{}, err
		}

		openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
		openErr := openLendPageURL(openCtx, g.mac, launchURL)
		openCancel()
		if openErr != nil {
			g.mu.Lock()
			g.openErr = openErr
			g.mu.Unlock()
			g.closeUI()
			return lend.ConsentSelection{}, openErr
		}
	}

	dec, err := srv.WaitDecision(ctx)
	if err != nil {
		return lend.ConsentSelection{Action: lend.ActionCancel}, err
	}

	g.mu.Lock()
	g.keepAwakeChosen = dec.KeepAwake
	g.mu.Unlock()
	return dec.Selection, nil
}

func (g *guiLendSession) handleStopFromUI(ctx context.Context) error {
	g.mu.Lock()
	hook := g.stopHook
	g.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	if g.cancelWorker != nil {
		g.cancelWorker()
	}
	return nil
}

func (g *guiLendSession) startControl(sDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
	g.mu.Lock()
	g.stopHook = func(context.Context) error {
		return onRevoke(envelope.CodePreempted)
	}
	g.mu.Unlock()
	return adbadapter.StartControlServerWithOptions(sDir, leaseID, fence, adbadapter.ControlOptions{
		OnRevoke: onRevoke,
		OnReopen: g.mintReopenURL,
	})
}

func (g *guiLendSession) mintReopenURL() (string, error) {
	g.mu.Lock()
	srv := g.uiSrv
	g.mu.Unlock()
	if srv == nil {
		return "", envelope.New(envelope.CodeCapabilityUnsupported, "no lend page is attached to this lease")
	}
	return srv.MintLaunchURL()
}

func (g *guiLendSession) onGrantActivated(info lend.ActiveLendInfo) {
	g.mu.Lock()
	wantKA := g.keepAwakeChosen
	srv := g.uiSrv
	g.mu.Unlock()

	canStartKA := wantKA && g.mac != nil && g.selfPID > 0
	var secs int
	if canStartKA {
		secs = int(math.Ceil(info.ExpiresAt.Sub(g.env.Now()).Seconds()))
		maxSecs := int(lend.MaxLeaseTTL / time.Second)
		if secs < 1 {
			secs = 1
		}
		if secs > maxSecs {
			secs = maxSecs
		}
	}
	// Publish active state BEFORE launching the caffeinate goroutine, with
	// KeepAwakeStarting (keep_awake_active=false) until caffeinate actually
	// starts via MacStartTools.RunWithStart; an immediate exit or startup
	// failure updates truthfully without ever flashing Active first (S5).
	if srv != nil {
		initKAStatus := lendui.KeepAwakeOff
		if canStartKA {
			initKAStatus = lendui.KeepAwakeStarting
		}
		srv.SetActive(info, initKAStatus)
		if info.Link != nil {
			go refreshLendLink(srv)
		}
	}
	if canStartKA {
		g.startKeepAwakeOnce(secs)
	}
}

func (g *guiLendSession) onWDAStatus(status string) {
	g.mu.Lock()
	srv := g.uiSrv
	g.mu.Unlock()
	if srv != nil {
		srv.SetWDAStatus(status)
	}
}

// lendLinkRefresh is how often the lend page's link telemetry is re-read.
const lendLinkRefresh = time.Second

// refreshLendLink keeps the lend page's link telemetry current until the
// page leaves the active state.
func refreshLendLink(srv *lendui.Server) {
	t := time.NewTicker(lendLinkRefresh)
	defer t.Stop()
	for range t.C {
		if !srv.RefreshLink() {
			return
		}
	}
}

// startKeepAwakeOnce launches /usr/bin/caffeinate -i -t <secs> -w <pid> at
// most once for this worker through MacTools and never re-arms it (spec §8).
// It flips the page to KeepAwakeActive strictly from the child-start
// acknowledgement and publishes truthful ended or unavailable state when the
// child returns or fails to start (S5).
func (g *guiLendSession) startKeepAwakeOnce(secs int) {
	if g.mac == nil || g.selfPID <= 0 || secs <= 0 {
		return
	}
	g.keepAwakeOnce.Do(func() {
		kaCtx, kaCancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		g.mu.Lock()
		g.keepAwakeCancel = kaCancel
		g.keepAwakeDone = done
		g.mu.Unlock()
		go func() {
			defer close(done)
			onStart := func() {
				g.mu.Lock()
				srv := g.uiSrv
				g.mu.Unlock()
				if srv != nil {
					srv.SetKeepAwakeState(true, lendui.KeepAwakeActive)
				}
			}
			var (
				res MacToolResult
				err error
			)
			if sm, ok := g.mac.(MacStartTools); ok {
				res, err = sm.RunWithStart(kaCtx, onStart, toolCaffeinate, "-i", "-t", strconv.Itoa(secs), "-w", strconv.Itoa(g.selfPID))
			} else {
				res, err = g.mac.Run(kaCtx, toolCaffeinate, "-i", "-t", strconv.Itoa(secs), "-w", strconv.Itoa(g.selfPID))
			}
			nextStatus := lendui.KeepAwakeEnded
			if err != nil || (kaCtx.Err() == nil && res.Exit != 0) {
				nextStatus = lendui.KeepAwakeUnavailable
			}
			g.mu.Lock()
			srv := g.uiSrv
			g.mu.Unlock()
			if srv != nil {
				srv.SetKeepAwakeState(false, nextStatus)
			}
		}()
	})
}

func (g *guiLendSession) stopKeepAwake() {
	g.mu.Lock()
	cancel := g.keepAwakeCancel
	done := g.keepAwakeDone
	g.keepAwakeCancel = nil
	g.keepAwakeDone = nil
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (g *guiLendSession) closeUI() {
	g.mu.Lock()
	srv := g.uiSrv
	g.uiSrv = nil
	g.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

func (g *guiLendSession) browserOpenErr() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.openErr
}

func (g *guiLendSession) finish(res lend.WorkerResult, err error) {
	g.stopKeepAwake()

	g.mu.Lock()
	srv := g.uiSrv
	g.mu.Unlock()
	if srv != nil {
		cause := res.TerminalCause
		detail := res.Detail
		if cause == "" {
			if err != nil {
				ae := envelope.As(err)
				switch ae.Code {
				case envelope.CodeDeviceCodeExpired:
					cause = "offer_expired"
					detail = "lend invitation expired"
				case envelope.CodeNotFound:
					cause = "caller_gone"
					detail = ae.Message
				case envelope.CodeLendRouteOccupied:
					cause = "lend_route_occupied"
					detail = ae.Message
				case envelope.CodeBrokerRateLimited:
					cause = "broker_rate_limited"
					detail = ae.Message
				case envelope.CodeLendOwnInvitation:
					cause = "own_invitation"
					detail = ae.Message
				case envelope.CodeBrokerUnreachable:
					cause = "broker_unreachable"
					detail = ae.Message
				case envelope.CodeApprovalBindingFailed:
					cause = "tls_pin_failed"
					detail = ae.Message
				case envelope.CodeSuperseded:
					cause = "superseded"
					detail = ae.Message
				case envelope.CodeResourceLocked:
					if lend.IsRIDLocked(err) {
						cause = "local_duplicate"
					} else {
						cause = "resource_locked"
					}
					detail = ae.Message
				case envelope.CodeLeaseNotApproved:
					cause = "cancelled"
					detail = ae.Message
				default:
					cause = "failed"
					detail = ae.Message
				}
			} else {
				cause = "ended"
			}
		}
		srv.SetEndedWithReport(cause, detail, g.env.Now().UTC(), res.CloseReport)
		srv.WaitEndedDelivered(context.Background(), g.endDeliveryGrace)
		g.closeUI()
		return
	}
	if err != nil {
		g.showPrePickerFailure(err)
	}
}

func (g *guiLendSession) showPrePickerFailure(err error) {
	ae := envelope.As(err)
	if ae.Code == envelope.CodeLeaseNotApproved {
		return
	}
	var body string
	switch ae.Code {
	case envelope.CodeDeviceCodeExpired:
		body = "This click-to-lend link has expired. Ask the caller to send a new link."
	case envelope.CodeNotFound:
		body = "No caller is waiting on the relay for this invitation, or the link was already used. Ask the caller to send a new link."
	case envelope.CodeLendRouteOccupied:
		body = "此邀请已有连接正在处理。若误开，请在误开的授权窗口取消，再用同一条未过期的邀请重试。\n\nAnother connection is already handling this invitation. If you opened it by mistake, cancel that approval window and retry with the same unexpired invitation."
	case envelope.CodeBrokerRateLimited:
		body = "中继服务当前请求过多或容量已满，请稍等片刻后用同一条未过期的邀请重试。\n\nThe relay broker is temporarily at capacity or rate-limiting connections. Wait a moment and retry with the same unexpired invitation."
	case envelope.CodeLendOwnInvitation:
		body = "这是你创建的邀请，请发给手机持有人。\n\nThis invitation was created by a running borrow in this state root. Send the link to the phone owner instead of opening it yourself."
	case envelope.CodeResourceLocked:
		if lend.IsRIDLocked(err) {
			body = "此邀请已在本地打开。本机已有另一个 device-slot 授权窗口正在处理这条邀请。\n\nThis click-to-lend link is already open in another local device-slot window."
		} else {
			body = "本地设备锁暂时被其他进程持有，请稍后重试。\n\nAnother local device-slot process holds the device lock. Retry in a moment."
		}
	case envelope.CodeBrokerUnreachable:
		body = "Could not reach the relay broker. Check your network and retry."
	default:
		body = fmt.Sprintf("Could not open click-to-lend request (%s): %s", ae.Code, sanitize.Strip(ae.Message))
		if ae.NextAction != "" {
			body += "\n\nNext: " + sanitize.Strip(ae.NextAction)
		}
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = showInfoDialog(dctx, g.mac, "device-slot", body)
	dcancel()
}

func showLendPrecheckFailureDialog(mac MacTools, program string, untrustedBroker bool, err error) {
	if mac == nil || err == nil {
		return
	}
	ae := envelope.As(err)
	var body string
	switch {
	case untrustedBroker && ae.Code == envelope.CodeGuardRefused:
		// Never copy attacker-controlled broker URLs from a refused invitation
		// into a copyable shell command; direct the owner to their team's
		// separate setup instructions with an inert placeholder (S4).
		body = fmt.Sprintf("This link points to a broker that is not configured on this Mac, so nothing was contacted.\n\nObtain the exact broker URL from your team's setup instructions (never from an unexpected link), then run in Terminal:\n%s lend setup --broker <team-broker-url>", program)
	case ae.Code == envelope.CodeDeviceCodeExpired:
		body = "This click-to-lend link has expired. Ask the caller to send a new link."
	case ae.Code == envelope.CodeLendOwnInvitation:
		body = "这是你创建的邀请，请发给手机持有人。\n\nThis invitation was created by a running borrow in this state root. Send the link to the phone owner instead of opening it yourself."
	default:
		body = "This click-to-lend link is invalid or cannot be opened. Ask the caller to send a new link."
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = showInfoDialog(dctx, mac, "device-slot", body)
	dcancel()
}

// reopenExistingRIDOnce performs a single non-retrying owner-private lookup on
// rid's reopen socket (used when an already-expired invitation link is clicked
// again to re-enter a still-active lend whose lease outlives the offer window).
func reopenExistingRIDOnce(ctx context.Context, stateDir, rid string, mac MacTools) error {
	launchURL, err := adbadapter.RequestRIDReopen(ctx, stateDir, rid)
	if err != nil {
		return err
	}
	openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
	oerr := openLendPageURL(openCtx, mac, launchURL)
	openCancel()
	return oerr
}

// reopenExistingRID asks the live worker holding rid's deduplication lock over
// its 0600 AF_UNIX per-rid reopen socket to mint a fresh #boot= URL and opens
// that single loopback page without showing a duplicate-worker error dialog.
func reopenExistingRID(ctx context.Context, stateDir, rid string, mac MacTools) error {
	deadline := time.Now().Add(ridReopenRetryBudget)
	var lastErr error
	for {
		launchURL, err := adbadapter.RequestRIDReopen(ctx, stateDir, rid)
		if err == nil {
			openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
			oerr := openLendPageURL(openCtx, mac, launchURL)
			openCancel()
			return oerr
		}
		lastErr = err
		if envelope.As(err).Code != envelope.CodeResourceLocked {
			return err
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return lastErr
		}
		timer := time.NewTimer(ridReopenRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastErr
		case <-timer.C:
		}
	}
}
