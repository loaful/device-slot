package leaseconn

import (
	"context"
	"io"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// report is what a CloseReport is made of, besides counters.
type report struct {
	cause       tunnel.CloseCause
	phase       tunnel.ClosePhase
	fallback    tunnel.FallbackReason
	setup       time.Duration
	attribution *tunnel.PathAttribution
	screenStats func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool)

	final    bool
	duration time.Duration
	unheard  time.Duration
}

// RecordCause sets why the lease ended. What a side said on purpose wins over
// what the transport noticed, and lost liveness over other faults.
func (c *Conn) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	if !cause.Valid() {
		return
	}
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	r := &c.report
	weak := r.cause == tunnel.CauseTransportError || r.cause == tunnel.CauseBrokerClosed
	if r.cause == "" || cause.IsExplicitTerminal() && !r.cause.IsExplicitTerminal() || cause == tunnel.CauseLivenessLost && weak {
		r.cause = cause
		if phase.Valid() {
			r.phase = phase
		}
	}
}

// SetSetup records how the first route was found: how long it took, and why
// it was not direct.
func (c *Conn) SetSetup(took time.Duration, why tunnel.FallbackReason) {
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	c.report.setup, c.report.fallback = took, why
}

// SetScreenStats installs the source of the report's screen counters.
func (c *Conn) SetScreenStats(fn func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool)) {
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	c.report.screenStats = fn
}

func (c *Conn) finalizeReport() {
	unheard := c.sel.Unheard()
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	c.report.final = true
	c.report.duration, c.report.unheard = time.Since(c.start), unheard
}

// CloseReport is the lease's report so far, without any address or secret.
func (c *Conn) CloseReport() tunnel.CloseReport {
	path, unheard := c.Path(), c.sel.Unheard()
	c.reportMu.Lock()
	r, peer := c.report, c.peerAttribution
	c.reportMu.Unlock()
	if !r.final {
		r.duration, r.unheard = time.Since(c.start), unheard
	}
	if r.cause == "" {
		r.cause = tunnel.CauseTransportError
	}
	out := tunnel.CloseReport{
		Cause: r.cause, Phase: r.phase, Path: path, FallbackReason: r.fallback,
		TxBytes: c.bytes.tx.Load(), RxBytes: c.bytes.rx.Load(), StreamsOpened: c.streamsOpened.Load(),
		SetupMS: tunnel.DurationMS(r.setup), DurationMS: r.duration.Milliseconds(), LastAuthRXAgeMS: r.unheard.Milliseconds(),
		Attribution: r.attribution, PeerAttribution: peer,
	}
	if r.attribution != nil {
		out.NegotiateMS, out.DirectAttemptMS = r.attribution.NegotiateMS, r.attribution.DirectAttemptMS
	}
	if r.screenStats != nil {
		out.ScreenSessions, out.ScreenTxBytes, out.ScreenRxBytes, out.ScreenTxFrames, out.ScreenRxFrames, out.ScreenBudgetHit = r.screenStats()
	}
	return out.Sanitized()
}

// SetLocalAttribution records how this side found the first route.
func (c *Conn) SetLocalAttribution(a tunnel.PathAttribution) {
	a = a.Sanitized()
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	c.report.attribution = &a
}

// LocalAttribution is what SetLocalAttribution recorded, or nil.
func (c *Conn) LocalAttribution() *tunnel.PathAttribution {
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	return c.report.attribution
}

// SendAttribution records this side's attribution and tells the peer.
func (c *Conn) SendAttribution(ctx context.Context, a tunnel.PathAttribution) error {
	c.SetLocalAttribution(a)
	return c.say(ctx, message{Type: msgAttribution, Attribution: c.LocalAttribution()})
}

// SendBootPhase tells the Caller how far a simulator's boot is.
func (c *Conn) SendBootPhase(ctx context.Context, phase string) error {
	return c.say(ctx, message{Type: msgBootPhase, BootPhase: phase})
}

// say sends m, giving up waiting when ctx ends.
func (c *Conn) say(ctx context.Context, m message) error {
	sent := make(chan error, 1)
	go func() { sent <- c.sendCtl(m) }()
	select {
	case err := <-sent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return io.EOF
	}
}

// OnPeerAttribution installs fn for the peer's attribution, and calls it at
// once when that arrived before.
func (c *Conn) OnPeerAttribution(fn func(tunnel.PathAttribution)) {
	c.reportMu.Lock()
	c.onPeerAttribution = fn
	a := c.peerAttribution
	c.reportMu.Unlock()
	if fn != nil && a != nil {
		fn(*a)
	}
}

// OnTerminal installs the handler of the peer's terminal message, and calls
// it when that arrived before.
func (c *Conn) OnTerminal(fn func(tunnel.TerminalNotice)) {
	c.handlerMu.Lock()
	c.onTerminal = fn
	n := c.notice
	c.handlerMu.Unlock()
	if fn != nil && n != nil {
		go fn(*n)
	}
}

// SetTerminalSyncHook installs fn to run before the peer's terminal message is
// confirmed. It must not block.
func (c *Conn) SetTerminalSyncHook(fn func(tunnel.TerminalNotice)) {
	c.handlerMu.Lock()
	c.terminalSync = fn
	n := c.notice
	c.handlerMu.Unlock()
	if fn != nil && n != nil {
		fn(*n)
	}
}

// TerminalNotice is the peer's terminal message, if one arrived.
func (c *Conn) TerminalNotice() (tunnel.TerminalNotice, bool) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	if c.notice == nil {
		return tunnel.TerminalNotice{}, false
	}
	return *c.notice, true
}
