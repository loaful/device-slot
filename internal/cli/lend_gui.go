package cli

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
)

const defaultLendUIEndGrace = 2 * time.Second

// guiLendSession coordinates one ephemeral loopback lendui.Server, its
// LeaseControlSocket reopen handler, its Stop revocation hook, and at most one
// bounded /usr/bin/caffeinate keep-awake assertion through MacTools.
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

	mu              sync.Mutex
	uiSrv           *lendui.Server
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
	}
}

// Present implements lend.Presenter. It starts the loopback lendui.Server
// strictly AFTER TLS 1.3 key pinning and Request verification (spec §3), opens
// the single-use #boot= URL via NSWorkspace on stdin (never argv), and waits
// for an explicit owner decision. Closing or reloading the tab sends nothing.
func (g *guiLendSession) Present(ctx context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
	srv, err := lendui.Start(lendui.Config{
		Prompt:           prompt,
		KeepAwakeDefault: g.cfg.EffectiveKeepAwake(),
		RefreshDevices: func(rctx context.Context) ([]lend.DeviceOption, error) {
			devs, derr := discoverLendPhysicalAndroidDevices(rctx, g.env, g.cfg, g.adbPort)
			if derr != nil {
				return nil, derr
			}
			return lend.FilterAndAnnotateDevices(rctx, g.stateDir, devs, g.env.Now(), g.pidAlive), nil
		},
		OnStop: g.handleStopFromUI,
		Now:    g.env.Now,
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
	}
	if canStartKA {
		g.startKeepAwakeOnce(secs)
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
		srv.SetEnded(cause, detail, g.env.Now().UTC())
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
	case envelope.CodeResourceLocked:
		body = "This click-to-lend link is already open in another device-slot worker."
	case envelope.CodeBrokerUnreachable:
		body = "Could not reach the relay broker, or the caller is no longer waiting. Ask the caller to send a new link."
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
	default:
		body = "This click-to-lend link is invalid or cannot be opened. Ask the caller to send a new link."
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = showInfoDialog(dctx, mac, "device-slot", body)
	dcancel()
}
