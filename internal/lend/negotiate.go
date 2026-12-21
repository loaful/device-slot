package lend

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	choiceUndecided int32 = iota
	choiceDirect
	choiceRelay

	// defaultDirectCommitTimeout bounds waiting for CommitAck after direct
	// QUIC + 2-lane handshakes succeed.
	defaultDirectCommitTimeout = 5 * time.Second

	// defaultHostSignalingWaitCap is the Provider's absolute upper bound for
	// waiting on direct Commit or path_choose{relay} before aborting (never
	// triggers a Provider-initiated path switch, spec §4 rule 2). Matches
	// DefaultBrokerPairedGrace (35 s) so worst-case 5 s ICE + 3 s QUIC/lane
	// (or up to 30 s --direct-timeout + 3 s QUIC/lane) stays inside the broker
	// paired grace window.
	defaultHostSignalingWaitCap = DefaultBrokerPairedGrace

	// commitSignalingRaceGrace avoids a false path_negotiation_lost when
	// Caller receives CommitAck and closes /v1/lend in the same millisecond
	// that Provider's select loop wakes.
	commitSignalingRaceGrace = 50 * time.Millisecond
)

func mergePathAttribution(
	base *tunnel.PathAttribution,
	negotiateDur time.Duration,
	directDur time.Duration,
	wsSetupDur time.Duration,
	commitDur time.Duration,
	reason tunnel.FallbackReason,
) tunnel.PathAttribution {
	var attr tunnel.PathAttribution
	if base != nil {
		attr = *base
	} else {
		attr.SelectedPair = tunnel.UnknownSelectedPair()
	}
	attr.NegotiateMS = tunnel.DurationMS(negotiateDur)
	if directDur > 0 && attr.DirectAttemptMS == 0 {
		attr.DirectAttemptMS = tunnel.DurationMS(directDur)
	}
	if wsSetupDur > 0 && attr.Phases.WSSetupMS == 0 {
		attr.Phases.WSSetupMS = tunnel.DurationMS(wsSetupDur)
	}
	if commitDur > 0 && attr.Phases.CommitMS == 0 {
		attr.Phases.CommitMS = tunnel.DurationMS(commitDur)
	}
	if reason != "" {
		attr.FallbackReason = reason
	}
	return attr.Sanitized()
}

func enqueueCallerAttribution(sess *tunnel.Session, attr tunnel.PathAttribution) {
	if sess == nil {
		return
	}
	san := attr.Sanitized()
	sess.SetLocalAttribution(san)
	// Strictly non-blocking post-Commit enqueue: never blocks Caller session
	// startup or starves terminal RPCs if the peer stops reading ctl.
	_ = sess.EnqueueAttribution(san)
}

func sanitizeCommitError(msg string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s (timed out)", msg)
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "%s", msg)
}

func sanitizeSignalingError(msg string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s (timed out)", msg)
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "%s", msg)
}

func isNonReachabilityHostDirectErr(err error, canceledByHost bool) bool {
	if err == nil {
		return false
	}
	if _, ok := AsDirectFallbackError(err); ok {
		return false
	}
	if canceledByHost && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return false
	}
	return true
}

func tryAdoptCommittedDirect(sess *tunnel.Session, grace time.Duration) bool {
	if sess == nil {
		return false
	}
	if _, _, ok := sess.Committed(); ok {
		return true
	}
	if grace > 0 {
		gctx, gcancel := context.WithTimeout(context.Background(), grace)
		_, _, err := sess.WaitCommit(gctx)
		gcancel()
		if err == nil {
			return true
		}
	}
	// Atomically forbid any future Commit on sess if not already committed.
	return !sess.ForbidCommitIfUncommitted()
}

func extractDirectAttribution(res *DirectResult, err error) (*tunnel.PathAttribution, tunnel.FallbackReason) {
	var (
		attr   *tunnel.PathAttribution
		reason tunnel.FallbackReason
	)
	if fb, ok := AsDirectFallbackError(err); ok {
		reason = fb.Reason
		if fb.Attribution != nil {
			cp := fb.Attribution.Sanitized()
			attr = &cp
		}
	}
	if attr == nil && res != nil && res.Attribution != nil {
		cp := res.Attribution.Sanitized()
		attr = &cp
	}
	if reason == "" && attr != nil && attr.FallbackReason != "" {
		reason = attr.FallbackReason
	}
	return attr, reason
}

// CallerNegotiateParams configures Caller-side post-Accept path convergence
// (spec §4, v0.7.0 spec §1 D1.4 & D2). Caller is the sole decision maker with
// a single-write atomic choice (undecided -> direct | relay).
// DefaultHappyEyeballsDelay is when an unresolved auto-mode direct attempt
// gets a parallel relay dial (v0.9.0 spec §7).
const DefaultHappyEyeballsDelay = 700 * time.Millisecond

type CallerNegotiateParams struct {
	// HappyEyeballsDelay overrides DefaultHappyEyeballsDelay; negative
	// disables the parallel relay dial (tests).
	HappyEyeballsDelay     time.Duration
	Boot                   *BootstrapResult
	Secret                 *CallerSecret
	DataDialer             tunnel.DataChannelDialer
	Direct                 DirectProvider
	STUNURI                string
	STUNGatherTimeout      time.Duration
	DirectTimeout          time.Duration // ICE connect budget (default 5 s)
	DirectHandshakeTimeout time.Duration // post-selection QUIC + dual-lane budget (default 3 s)
	OwnerWaitCap           time.Duration // optional outer bound (default 35 s)
	BrokerPairedGrace      time.Duration // optional outer bound (default 35 s)
	PostAcceptCap          time.Duration // optional outer bound (default 35 s)
	RelayDialTimeout       time.Duration
	LeaseDL                *tunnel.DualDeadline
	CtlDL                  *tunnel.DualDeadline
	Watchdog               tunnel.WatchdogConfig
	Now                    func() time.Time
	NowMono                func() time.Duration

	// DisableSTUN forces local STUN gathering off even when Grant.EffectiveSTUN
	// is true (used by `borrow --grant-stdin --no-stun`).
	DisableSTUN bool

	// Test hooks (nil in production).
	OnBeforeCommit func(path tunnel.PathKind, sess *tunnel.Session) error
}

// NegotiateCallerSession runs the Caller-decided single-commit state machine
// after Accept (spec §4, v0.7.0 D1.4 & D2):
//   - effective_transport == relay: never constructs ICE; dials relay (20 s
//     absolute) -> Commit -> CommitAck -> post-Commit ctl attribution -> ACTIVE(relay).
//   - effective_transport == auto|direct: runs direct ICE under DirectTimeout
//     (default 5 s) plus post-selection QUIC + dual-lane handshakes under
//     DirectHandshakeTimeout (default 3 s), all clamped inside lease deadline,
//     owner wait cap, broker paired grace, and post-Accept total cap.
//   - On direct setup success: locks choice=direct, sends Commit on direct ctl,
//     awaits CommitAck -> sends Caller attribution on ctl -> closes /v1/lend ->
//     ACTIVE(direct). Lost CommitAck aborts the grant (never switches path).
//   - On pure reachability failure ONLY (DirectFallbackError) when auto:
//     direct ICE/QUIC is already closed -> locks choice=relay -> sends
//     path_choose{relay} on /v1/lend -> dials relay (20 s absolute) -> Commit ->
//     CommitAck -> sends Caller attribution on ctl -> closes /v1/lend ->
//     ACTIVE(relay).
//   - Pin, binding, fence, deadline, policy, or /v1/lend failures NEVER fall
//     back to relay.
func NegotiateCallerSession(ctx context.Context, p CallerNegotiateParams) (*tunnel.Session, error) {
	if p.Boot == nil || p.Boot.Grant == nil || p.Boot.Grant.Ticket == nil || p.Secret == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "caller path negotiation requires completed bootstrap and secret")
	}
	if p.Boot.Signaling != nil {
		defer p.Boot.Signaling.Close()
	}
	if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
		return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before path commit", p.Boot.Grant.Ticket.LeaseID)
	}

	negotiateStart := time.Now()
	grant := p.Boot.Grant
	tk := grant.Ticket
	effTransport := grant.EffectiveTransport
	if !effTransport.Valid() {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "grant missing valid effective_transport")
	}
	relayTimeout := p.RelayDialTimeout
	if relayTimeout <= 0 {
		relayTimeout = tunnel.DefaultRelayDialTimeout
	}
	var leaseRem time.Duration
	if p.LeaseDL != nil {
		leaseRem = p.LeaseDL.Remaining()
		if leaseRem <= 0 {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before path commit", tk.LeaseID)
		}
		if relayTimeout > leaseRem {
			relayTimeout = leaseRem
		}
	}
	ownerWaitCap := p.OwnerWaitCap
	if ownerWaitCap <= 0 {
		ownerWaitCap = defaultHostSignalingWaitCap
	}
	budgets := ComputeDirectBudgets(
		p.DirectTimeout,
		p.DirectHandshakeTimeout,
		leaseRem,
		ownerWaitCap,
		p.BrokerPairedGrace,
		p.PostAcceptCap,
	)
	postAcceptDeadline := time.Now().Add(budgets.PostAcceptCap)
	remainingPostAccept := func() time.Duration {
		rem := time.Until(postAcceptDeadline)
		if p.LeaseDL != nil {
			lrem := p.LeaseDL.Remaining()
			if lrem < rem {
				rem = lrem
			}
		}
		return rem
	}

	var checkDL, ctlCheckDL tunnel.DeadlineCheck
	if p.LeaseDL != nil {
		checkDL = p.LeaseDL.Check
	}
	if p.CtlDL != nil {
		ctlCheckDL = p.CtlDL.Check
	}

	// dialRelay dials and authenticates the relay carrier without committing.
	dialRelay := func(rctx context.Context, reason tunnel.FallbackReason) (*tunnel.Session, context.CancelFunc, error) {
		if p.DataDialer == nil {
			return nil, nil, envelope.New(envelope.CodeInternal, "relay data dialer not configured")
		}
		rem := remainingPostAccept()
		if rem <= 0 {
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				return nil, nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before relay dial", tk.LeaseID)
			}
			return nil, nil, envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before relay dial")
		}
		effRelayTimeout := min(relayTimeout, rem)
		dialCtx, cancelDial := context.WithTimeout(rctx, effRelayTimeout)

		callerAuth := tunnel.CallerAuth{
			ExpectedHostPub:    grant.HostPubKey,
			DisklessX25519Priv: p.Secret.CallerDataPriv,
			CheckDeadline:      checkDL,
			CtlCheckDeadline:   ctlCheckDL,
			Route:              grant.DataRouteID,
		}
		// Callers always sign CallerSig with C; a Direction 2 host ignores it,
		// a claim host requires it.
		callerAuth.Ed25519Priv = p.Secret.CallerPriv
		sess, err := tunnel.DialCallerTransport(dialCtx, tk, callerAuth, tunnel.MuxConfig{
			DialData:         p.DataDialer,
			Now:              p.Now,
			NowMono:          p.NowMono,
			Watchdog:         p.Watchdog,
			FallbackReason:   reason,
			CheckDeadline:    checkDL,
			CtlCheckDeadline: ctlCheckDL,
		})
		if err != nil {
			cancelDial()
			return nil, nil, err
		}
		return sess, cancelDial, nil
	}
	// commitRelay commits epoch 1 on a dialed relay carrier.
	commitRelay := func(sess *tunnel.Session, dialCtx context.Context, reason tunnel.FallbackReason, directAttr *tunnel.PathAttribution, directDur time.Duration) (*tunnel.Session, error) {
		if p.OnBeforeCommit != nil {
			if herr := p.OnBeforeCommit(tunnel.PathRelay, sess); herr != nil {
				_ = sess.Close()
				return nil, herr
			}
		}
		commitStart := time.Now()
		if err := sess.SendCommit(dialCtx, tunnel.PathRelay, 1); err != nil {
			_ = sess.Close()
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired during relay commit", tk.LeaseID)
			}
			return nil, sanitizeCommitError("commit relay session failed", err)
		}
		commitDur := time.Since(commitStart)
		callerAttr := mergePathAttribution(directAttr, time.Since(negotiateStart), directDur, sess.SetupDuration(), commitDur, reason)
		enqueueCallerAttribution(sess, callerAttr)
		if p.Boot.Signaling != nil {
			_ = p.Boot.Signaling.Close()
		}
		return sess, nil
	}
	dialAndCommitRelay := func(reason tunnel.FallbackReason, directAttr *tunnel.PathAttribution, directDur time.Duration) (*tunnel.Session, error) {
		sess, cancelDial, err := dialRelay(ctx, reason)
		if err != nil {
			return nil, err
		}
		defer cancelDial()
		dctx, dcancel := context.WithTimeout(ctx, relayTimeout)
		defer dcancel()
		return commitRelay(sess, dctx, reason, directAttr, directDur)
	}

	// Single-write atomic decision variable (spec §4 rule 1).
	var choice atomic.Int32

	// Forced relay: NEVER construct ICE on either side (spec §3, §4 rule 7).
	if effTransport == TransportRelay {
		choice.CompareAndSwap(choiceUndecided, choiceRelay)
		return dialAndCommitRelay(tunnel.FallbackForcedRelay, nil, 0)
	}

	// Direct attempt (for effective_transport == auto or direct).
	if p.Direct == nil {
		if effTransport == TransportDirect {
			return nil, envelope.New(envelope.CodeCapabilityUnsupported, "direct transport requested but direct provider is unavailable")
		}
		if !choice.CompareAndSwap(choiceUndecided, choiceRelay) {
			return nil, envelope.New(envelope.CodeInternal, "caller path choice already locked")
		}
		rem := remainingPostAccept()
		if rem <= 0 {
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before relay fallback", tk.LeaseID)
			}
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before relay fallback")
		}
		chooseTimeout := min(defaultHandshakeTimeout, rem)
		chooseCtx, cancelChoose := context.WithTimeout(ctx, chooseTimeout)
		err := p.Boot.Signaling.SendChoose(chooseCtx, PathChoose{
			Path:    tunnel.PathRelay,
			Attempt: 1,
			Reason:  tunnel.FallbackNoCandidates,
		})
		cancelChoose()
		if err != nil {
			return nil, sanitizeSignalingError("send relay fallback choice failed", err)
		}
		return dialAndCommitRelay(tunnel.FallbackNoCandidates, nil, 0)
	}

	stunURI := ""
	if grant.EffectiveSTUN && !p.DisableSTUN {
		stunURI = p.STUNURI
		if stunURI == "" {
			stunURI = DefaultSTUNURI
		}
	}

	directStart := time.Now()
	directDeadline := postAcceptDeadline
	if p.LeaseDL != nil {
		lrem := p.LeaseDL.Remaining()
		if lrem <= 0 {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before direct attempt", tk.LeaseID)
		}
		if leaseEnd := time.Now().Add(lrem); leaseEnd.Before(directDeadline) {
			directDeadline = leaseEnd
		}
	}
	if time.Until(directDeadline) <= 0 {
		if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before direct attempt", tk.LeaseID)
		}
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before direct attempt")
	}
	sigCtx, cancelSig := context.WithDeadline(ctx, directDeadline)
	defer cancelSig()
	// Bind directCtx strictly to min(postAcceptDeadline, leaseDeadline) rather
	// than budgets.DirectTotal: EstablishCaller enforces budgets.ICETimeout and
	// budgets.HandshakeTimeout separately, so directCtx expiry ALWAYS means an
	// outer deadline/cancellation (lease expiry, post-Accept cap, or caller
	// cancel) and must abort rather than fall back to relay (G2S3-F5).
	directCtx, cancelDirect := context.WithDeadline(ctx, directDeadline)
	type directOut struct {
		res *DirectResult
		err error
	}
	directCh := make(chan directOut, 1)
	go func() {
		r, e := p.Direct.EstablishCaller(directCtx, DirectAttemptParams{
			Token:                  p.Boot.Token,
			Signaling:              p.Boot.Signaling,
			SignalingCtx:           sigCtx,
			Ticket:                 tk,
			CallerPriv:             p.Secret.CallerPriv,
			CallerDataPriv:         p.Secret.CallerDataPriv,
			ExpectedHostPub:        grant.HostPubKey,
			CheckDeadline:          checkDL,
			CtlCheckDeadline:       ctlCheckDL,
			STUNURI:                stunURI,
			STUNGatherTimeout:      p.STUNGatherTimeout,
			DirectTimeout:          budgets.ICETimeout,
			DirectHandshakeTimeout: budgets.HandshakeTimeout,
			Epoch:                  1,
			Watchdog:               p.Watchdog,
			Now:                    p.Now,
			NowMono:                p.NowMono,
		})
		directCh <- directOut{r, e}
	}()

	// Happy Eyeballs (v0.9.0 spec §7): in auto mode, at 700 ms unresolved
	// the Caller sends path_choose{relay_dial} and dials relay while ICE
	// keeps running; the first carrier ready is committed as epoch 1.
	var (
		directRes *DirectResult
		directErr error
	)
	type relayOut struct {
		sess   *tunnel.Session
		cancel context.CancelFunc
		err    error
	}
	var relayCh chan relayOut
	relayCtx, cancelRelay := context.WithCancel(ctx)
	defer cancelRelay()
	var heC <-chan time.Time
	if effTransport == TransportAuto && p.Boot.Signaling != nil && p.DataDialer != nil {
		delay := p.HappyEyeballsDelay
		if delay == 0 {
			delay = DefaultHappyEyeballsDelay
		}
		if delay > 0 {
			heTimer := time.NewTimer(delay)
			defer heTimer.Stop()
			heC = heTimer.C
		}
	}
	startRelay := func() error {
		cctx, ccancel := context.WithTimeout(ctx, min(defaultHandshakeTimeout, max(remainingPostAccept(), time.Millisecond)))
		err := p.Boot.Signaling.SendChoose(cctx, PathChoose{Path: tunnel.PathRelay, Attempt: 1, Reason: tunnel.FallbackRelayDial})
		ccancel()
		if err != nil {
			return sanitizeSignalingError("send relay_dial failed", err)
		}
		relayCh = make(chan relayOut, 1)
		go func() {
			sess, c, err := dialRelay(relayCtx, tunnel.FallbackRelayDial)
			relayCh <- relayOut{sess, c, err}
		}()
		return nil
	}
	directPending := true
	var relayErr error
race:
	for {
		select {
		case d := <-directCh:
			directPending = false
			directRes, directErr = d.res, d.err
			if directErr == nil && directRes != nil && directRes.Session != nil {
				break race // direct first: the relay dial is cancelled below
			}
			if relayCh == nil {
				break race // the pre-race fallback rules apply
			}
			if _, reach := AsDirectFallbackError(directErr); !reach {
				break race // security/policy failure: abort, never relay
			}
			if relayErr != nil {
				break race
			}
		case <-heC:
			heC = nil
			if directPending && relayCh == nil {
				if err := startRelay(); err != nil {
					cancelDirect()
					<-directCh
					return nil, err
				}
			}
		case r := <-relayCh:
			relayCh = nil
			if r.err != nil {
				relayErr = r.err
				if !directPending {
					cancelDirect()
					return nil, r.err
				}
				continue
			}
			// Relay is ready first and carries epoch 1. This attempt's ICE
			// stops; keeping ICE as an upgrade candidate is the S3 governor's
			// job (spec §7). directCh is read only while the attempt is
			// still pending (a finished attempt was already received).
			// A direct result that is already in hand wins over relay when it
			// succeeded and aborts the lease when it failed on security or
			// policy; so does a security/policy failure the cancelled attempt
			// still reports (codex S2-3).
			if directPending {
				select {
				case d := <-directCh:
					directPending = false
					if d.err == nil && d.res != nil && d.res.Session != nil {
						directRes, directErr = d.res, nil
						_ = r.sess.Close()
						r.cancel()
						break race
					}
					if _, reach := AsDirectFallbackError(d.err); d.err != nil && !reach {
						directRes, directErr = d.res, d.err
						_ = r.sess.Close()
						r.cancel()
						break race
					}
				default:
				}
			}
			cancelDirect()
			if directPending {
				d := <-directCh
				if d.res != nil && d.res.Session != nil {
					_ = d.res.Session.Close()
				}
				if _, reach := AsDirectFallbackError(d.err); d.err != nil && !reach &&
					!errors.Is(d.err, context.Canceled) && !errors.Is(d.err, context.DeadlineExceeded) {
					_ = r.sess.Close()
					r.cancel()
					return nil, d.err
				}
			}
			if !choice.CompareAndSwap(choiceUndecided, choiceRelay) {
				_ = r.sess.Close()
				r.cancel()
				return nil, envelope.New(envelope.CodeInternal, "caller path choice already locked")
			}
			defer r.cancel()
			cctx, ccancel := context.WithTimeout(ctx, relayTimeout)
			defer ccancel()
			return commitRelay(r.sess, cctx, tunnel.FallbackRelayDial, nil, time.Since(directStart))
		}
	}
	cancelDirect()
	if relayCh != nil || relayErr != nil {
		// The race started and direct decided it: drop the relay attempt.
		cancelRelay()
		if relayCh != nil {
			if r := <-relayCh; r.sess != nil {
				_ = r.sess.Close()
				r.cancel()
			}
		}
		if directErr != nil {
			if _, reach := AsDirectFallbackError(directErr); reach {
				if relayErr != nil {
					return nil, relayErr
				}
			}
		}
	}
	directDur := time.Since(directStart)
	if directErr == nil && directRes != nil && directRes.Session != nil {
		// Lock choice=direct permanently; NEVER send path_choose after this.
		if !choice.CompareAndSwap(choiceUndecided, choiceDirect) {
			_ = directRes.Session.Close()
			return nil, envelope.New(envelope.CodeInternal, "caller path choice already locked")
		}
		directSess := directRes.Session
		rem := remainingPostAccept()
		if rem <= 0 {
			_ = directSess.Close()
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before direct commit", tk.LeaseID)
			}
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before direct commit")
		}
		commitBudget := min(defaultDirectCommitTimeout, rem)
		commitCtx, cancelCommit := context.WithTimeout(ctx, commitBudget)
		defer cancelCommit()

		if p.OnBeforeCommit != nil {
			if herr := p.OnBeforeCommit(directSess.Path(), directSess); herr != nil {
				_ = directSess.Close()
				return nil, herr
			}
		}
		// Lost CommitAck MUST abort the grant and NEVER fall back to relay (spec §4 rule 3).
		commitStart := time.Now()
		if err := directSess.SendCommit(commitCtx, directSess.Path(), 1); err != nil {
			_ = directSess.Close()
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired during direct commit", tk.LeaseID)
			}
			return nil, sanitizeCommitError("direct commit unacknowledged; grant aborted", err)
		}
		commitDur := time.Since(commitStart)
		callerAttr := mergePathAttribution(directRes.Attribution, time.Since(negotiateStart), directDur, 0, commitDur, "")
		enqueueCallerAttribution(directSess, callerAttr)
		if p.Boot.Signaling != nil {
			_ = p.Boot.Signaling.Close()
		}
		return directSess, nil
	}

	// Direct attempt failed. Inspect whether fallback is permitted (spec §4 rule 4).
	fbErr, isReachability := AsDirectFallbackError(directErr)
	if !isReachability {
		// Security, pin, binding, fence, deadline, policy, or signaling failure:
		// NEVER fall back to relay. Map outer deadline exhaustion cleanly to
		// CodeLeaseExpired or CodeBrokerUnreachable (never bare DeadlineExceeded).
		if p.LeaseDL != nil && p.LeaseDL.IsExpired() &&
			(errors.Is(directErr, context.DeadlineExceeded) || errors.Is(directErr, context.Canceled)) {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired during direct attempt", tk.LeaseID)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(directErr, context.DeadlineExceeded) && remainingPostAccept() <= 0 {
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded during direct attempt")
		}
		return nil, directErr
	}
	if effTransport == TransportDirect {
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "direct transport unreachable (%s)", fbErr.Reason)
	}
	if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
		return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before relay fallback", tk.LeaseID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rem := remainingPostAccept()
	if rem <= 0 {
		if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before relay fallback", tk.LeaseID)
		}
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before relay fallback")
	}

	// Lock choice=relay (EstablishCaller already closed all ICE/QUIC sockets).
	if !choice.CompareAndSwap(choiceUndecided, choiceRelay) {
		return nil, envelope.New(envelope.CodeInternal, "caller path choice already locked")
	}

	chooseTimeout := min(defaultHandshakeTimeout, rem)
	chooseCtx, cancelChoose := context.WithTimeout(ctx, chooseTimeout)
	err := p.Boot.Signaling.SendChoose(chooseCtx, PathChoose{
		Path:    tunnel.PathRelay,
		Attempt: 1,
		Reason:  fbErr.Reason,
	})
	cancelChoose()
	if err != nil {
		return nil, sanitizeSignalingError("send relay fallback choice on /v1/lend failed", err)
	}
	directAttr, _ := extractDirectAttribution(directRes, directErr)
	return dialAndCommitRelay(fbErr.Reason, directAttr, directDur)
}

// HostNegotiateParams configures Provider-side post-Accept path convergence
// (spec §4, v0.7.0 D1.4 & D2). Provider NEVER switches path on a local timer;
// it transitions ONLY on authenticated Commit on direct ctl or
// path_choose{relay} on /v1/lend.
type HostNegotiateParams struct {
	Boot                   *BootstrapResult
	HostPriv               ed25519.PrivateKey
	HostEphPriv            *ecdh.PrivateKey
	ExpectedCallerPub      ed25519.PublicKey
	DataDialer             tunnel.DataChannelDialer
	Direct                 DirectProvider
	STUNURI                string
	STUNGatherTimeout      time.Duration
	TURNURI                string                 // owner-only TURN/UDP URI (auto mode only)
	TURNCredential         TURNCredentialProvider // lazy owner-only credential provider (never called under forced relay/direct)
	DirectWaitCap          time.Duration          // owner wait cap (default 35 s)
	DirectHandshakeTimeout time.Duration          // post-selection QUIC + dual-lane budget (default 3 s)
	BrokerPairedGrace      time.Duration          // optional outer bound (default 35 s)
	PostAcceptCap          time.Duration          // optional outer bound (default 35 s)
	RelayDialTimeout       time.Duration
	LeaseDL                *tunnel.DualDeadline
	CtlDL                  *tunnel.DualDeadline
	CheckFence             tunnel.FenceCheck
	CtlCheckFence          tunnel.FenceCheck
	Watchdog               tunnel.WatchdogConfig
	Now                    func() time.Time
	NowMono                func() time.Duration
	// OnHostCommit is an optional test observer invoked inside ctlReadLoop when
	// Host accepts a generation-matching Commit on direct ctl, right before
	// CommitAck is enqueued (used to test lost CommitAck after Host commit).
	OnHostCommit func(path tunnel.PathKind, epoch uint64) error
}

// HostNegotiateResult captures the outcome of Provider path convergence.
type HostNegotiateResult struct {
	Session          *tunnel.Session
	Phase            tunnel.ClosePhase
	Cause            tunnel.CloseCause
	FallbackReason   tunnel.FallbackReason
	SetupDuration    time.Duration
	OwnerAttribution *tunnel.PathAttribution
}

// NegotiateHostSession runs the Provider-side post-Accept path convergence state
// machine (spec §4, v0.7.0 D1.4 & D2):
//   - effective_transport == relay: never constructs ICE; dials relay (20 s
//     absolute) -> awaits authenticated Commit on relay ctl -> ACTIVE(relay).
//   - effective_transport == auto|direct: starts ICE+QUIC while reading
//     /v1/lend signaling. Transitions ONLY on:
//     1. Authenticated Commit on direct ctl -> ACTIVE(direct).
//     2. path_choose{relay} on /v1/lend (auto only) -> closes ICE/QUIC ->
//     dials relay (20 s absolute) -> awaits Commit on relay ctl -> ACTIVE(relay).
//     3. Absolute deadline, lease expiry, revoke, or /v1/lend loss before
//     Commit -> ABORT (never switches path on a local timer!).
func NegotiateHostSession(ctx context.Context, p HostNegotiateParams) (HostNegotiateResult, error) {
	if p.Boot == nil || p.Boot.Grant == nil || p.Boot.Grant.Ticket == nil {
		return HostNegotiateResult{Phase: tunnel.PhaseSignaling, Cause: tunnel.CausePathNegotiationLost},
			envelope.New(envelope.CodeInvalidInput, "host path negotiation requires completed bootstrap")
	}
	if p.Boot.Signaling != nil {
		defer p.Boot.Signaling.Close()
	}

	negotiateStart := time.Now()
	grant := p.Boot.Grant
	tk := grant.Ticket
	effTransport := grant.EffectiveTransport
	if !effTransport.Valid() {
		return HostNegotiateResult{Phase: tunnel.PhaseSignaling, Cause: tunnel.CausePathNegotiationLost},
			envelope.New(envelope.CodeApprovalBindingFailed, "grant missing valid effective_transport")
	}
	relayTimeout := p.RelayDialTimeout
	if relayTimeout <= 0 {
		relayTimeout = tunnel.DefaultRelayDialTimeout
	}
	ownerWaitCap := p.DirectWaitCap
	if ownerWaitCap <= 0 {
		ownerWaitCap = defaultHostSignalingWaitCap
	}
	var leaseRem time.Duration
	if p.LeaseDL != nil {
		leaseRem = p.LeaseDL.Remaining()
		if leaseRem <= 0 {
			attr := mergePathAttribution(nil, time.Since(negotiateStart), 0, 0, 0, "")
			return HostNegotiateResult{Phase: tunnel.PhaseSignaling, Cause: tunnel.CauseExpired, OwnerAttribution: &attr},
				envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before path commit", tk.LeaseID)
		}
		if relayTimeout > leaseRem {
			relayTimeout = leaseRem
		}
	}
	budgets := ComputeDirectBudgets(
		ownerWaitCap,
		p.DirectHandshakeTimeout,
		leaseRem,
		ownerWaitCap,
		p.BrokerPairedGrace,
		p.PostAcceptCap,
	)
	waitCap := budgets.PostAcceptCap
	handshakeTimeout := budgets.HandshakeTimeout
	postAcceptDeadline := time.Now().Add(waitCap)
	remainingPostAccept := func() time.Duration {
		rem := time.Until(postAcceptDeadline)
		if p.LeaseDL != nil {
			lrem := p.LeaseDL.Remaining()
			if lrem < rem {
				rem = lrem
			}
		}
		return rem
	}

	var checkDL, ctlCheckDL tunnel.DeadlineCheck
	if p.LeaseDL != nil {
		checkDL = p.LeaseDL.Check
	}
	if p.CtlDL != nil {
		ctlCheckDL = p.CtlDL.Check
	}

	dialAndAwaitRelayCommitIn := func(rctx context.Context, sessionReason, ownerLocalReason tunnel.FallbackReason, directAttr *tunnel.PathAttribution, directDur time.Duration) (HostNegotiateResult, error) {
		ownerReason := ownerLocalReason
		if sessionReason == tunnel.FallbackForcedRelay {
			ownerReason = tunnel.FallbackForcedRelay
		} else if ownerReason == "" {
			ownerReason = sessionReason
		}
		if p.DataDialer == nil {
			attr := mergePathAttribution(directAttr, time.Since(negotiateStart), directDur, 0, 0, ownerReason)
			return HostNegotiateResult{Phase: tunnel.PhaseRelayDial, Cause: tunnel.CauseTransportError, FallbackReason: sessionReason, OwnerAttribution: &attr},
				envelope.New(envelope.CodeInternal, "relay data dialer not configured")
		}
		rem := remainingPostAccept()
		if rem <= 0 {
			cause := tunnel.CausePathNegotiationLost
			var err error
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				cause = tunnel.CauseExpired
				err = envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before relay dial", tk.LeaseID)
			} else {
				err = envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before relay dial")
			}
			attr := mergePathAttribution(directAttr, time.Since(negotiateStart), directDur, 0, 0, ownerReason)
			return HostNegotiateResult{Phase: tunnel.PhaseRelayDial, Cause: cause, FallbackReason: sessionReason, OwnerAttribution: &attr}, err
		}
		effRelayTimeout := min(relayTimeout, rem)
		dialCtx, cancelDial := context.WithTimeout(rctx, effRelayTimeout)
		defer cancelDial()

		hostAuth := tunnel.HostAuth{
			Ticket:           tk,
			HostPriv:         p.HostPriv,
			HostEphPriv:      p.HostEphPriv,
			CheckFence:       p.CheckFence,
			CtlCheckFence:    p.CtlCheckFence,
			CheckDeadline:    checkDL,
			CtlCheckDeadline: ctlCheckDL,
			Route:            grant.DataRouteID,
		}
		switch sig := HostCallerSigPub(p.Boot); {
		case sig != nil:
			hostAuth.ExpectedCallerEd25519 = sig
		case tk.Executor == "share":
			hostAuth.ExpectedCallerEd25519 = p.ExpectedCallerPub
		}
		sess, err := tunnel.DialHostTransport(dialCtx, hostAuth, tunnel.MuxConfig{
			DialData:         p.DataDialer,
			Now:              p.Now,
			NowMono:          p.NowMono,
			Watchdog:         p.Watchdog,
			FallbackReason:   sessionReason,
			CheckDeadline:    checkDL,
			CtlCheckDeadline: ctlCheckDL,
		})
		if err != nil {
			cause := tunnel.CauseTransportError
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				cause = tunnel.CauseExpired
			}
			attr := mergePathAttribution(directAttr, time.Since(negotiateStart), directDur, 0, 0, ownerReason)
			return HostNegotiateResult{Phase: tunnel.PhaseRelayDial, Cause: cause, FallbackReason: sessionReason, OwnerAttribution: &attr}, err
		}
		commitStart := time.Now()
		if _, _, err := sess.WaitCommit(dialCtx); err != nil {
			wsDur := sess.SetupDuration()
			_ = sess.Close()
			cause := tunnel.CausePathNegotiationLost
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				cause = tunnel.CauseExpired
			}
			attr := mergePathAttribution(directAttr, time.Since(negotiateStart), directDur, wsDur, 0, ownerReason)
			return HostNegotiateResult{Phase: tunnel.PhaseRelayDial, Cause: cause, FallbackReason: sessionReason, SetupDuration: wsDur, OwnerAttribution: &attr}, err
		}
		commitDur := time.Since(commitStart)
		ownerAttr := mergePathAttribution(directAttr, time.Since(negotiateStart), directDur, sess.SetupDuration(), commitDur, ownerReason)
		sess.SetLocalAttribution(ownerAttr)
		return HostNegotiateResult{
			Session:          sess,
			Phase:            tunnel.PhaseActive,
			FallbackReason:   sessionReason,
			SetupDuration:    sess.SetupDuration(),
			OwnerAttribution: &ownerAttr,
		}, nil
	}

	dialAndAwaitRelayCommit := func(sessionReason, ownerLocalReason tunnel.FallbackReason, directAttr *tunnel.PathAttribution, directDur time.Duration) (HostNegotiateResult, error) {
		return dialAndAwaitRelayCommitIn(ctx, sessionReason, ownerLocalReason, directAttr, directDur)
	}

	// Forced relay: NEVER construct ICE (spec §3, §4 rule 7).
	if effTransport == TransportRelay {
		return dialAndAwaitRelayCommit(tunnel.FallbackForcedRelay, tunnel.FallbackForcedRelay, nil, 0)
	}

	if p.Direct == nil {
		if effTransport == TransportDirect {
			attr := mergePathAttribution(nil, time.Since(negotiateStart), 0, 0, 0, "")
			return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, OwnerAttribution: &attr},
				envelope.New(envelope.CodeCapabilityUnsupported, "direct transport requested but direct provider is unavailable")
		}
	}

	waitDeadline := postAcceptDeadline
	if p.LeaseDL != nil {
		if lrem := p.LeaseDL.Remaining(); lrem <= 0 {
			attr := mergePathAttribution(nil, time.Since(negotiateStart), 0, 0, 0, "")
			return HostNegotiateResult{Phase: tunnel.PhaseSignaling, Cause: tunnel.CauseExpired, OwnerAttribution: &attr},
				envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before path commit", tk.LeaseID)
		} else if leaseEnd := time.Now().Add(lrem); leaseEnd.Before(waitDeadline) {
			waitDeadline = leaseEnd
		}
	}
	waitCtx, cancelWait := context.WithDeadline(ctx, waitDeadline)
	defer cancelWait()

	// Single reader goroutine on /v1/lend signaling demultiplexing
	// path_candidates waves and path_choose{relay}.
	sigCtx, cancelSig := context.WithCancel(waitCtx)
	defer cancelSig()

	remoteCandCh := make(chan PathCandidates, 4)
	chooseCh := make(chan PathChoose, 1)
	sigLostCh := make(chan error, 1)

	go func() {
		defer close(remoteCandCh)
		for {
			msg, err := p.Boot.Signaling.ReadMessage(sigCtx)
			if err != nil {
				sigLostCh <- err
				return
			}
			if msg.Candidates != nil {
				select {
				case remoteCandCh <- *msg.Candidates:
				case <-sigCtx.Done():
					return
				}
			}
			if msg.Choose != nil {
				chooseCh <- *msg.Choose
				if msg.Choose.Reason != tunnel.FallbackRelayDial {
					return
				}
				// Happy Eyeballs: ICE keeps running, so later candidate
				// waves are still read.
			}
		}
	}()

	directCtx, cancelDirect := context.WithCancel(waitCtx)
	defer cancelDirect()
	var directCanceledByHost atomic.Bool
	cancelHostDirect := func() {
		directCanceledByHost.Store(true)
		cancelDirect()
	}

	var (
		directResSess *tunnel.Session
		directResAttr *tunnel.PathAttribution
		directResFB   tunnel.FallbackReason
		directResDur  time.Duration
		directResErr  error
	)
	directDoneCh := make(chan struct{})
	directStart := time.Now()

	if p.Direct != nil {
		stunURI := ""
		if grant.EffectiveSTUN {
			stunURI = p.STUNURI
			if stunURI == "" {
				stunURI = DefaultSTUNURI
			}
		}
		// Owner-only TURN/UDP is strictly enabled in effective auto mode:
		// forced relay never enters EstablishHost, and forced direct never
		// receives TURN config or allocates TURN (spec §1 D4).
		turnURI := ""
		var turnCred TURNCredentialProvider
		if effTransport == TransportAuto && strings.TrimSpace(p.TURNURI) != "" && p.TURNCredential != nil {
			turnURI = p.TURNURI
			turnCred = p.TURNCredential
		}
		go func() {
			defer close(directDoneCh)
			res, err := p.Direct.EstablishHost(directCtx, DirectAttemptParams{
				Token:                  p.Boot.Token,
				Signaling:              p.Boot.Signaling,
				SignalingCtx:           sigCtx,
				Ticket:                 tk,
				HostPriv:               p.HostPriv,
				HostEphPriv:            p.HostEphPriv,
				ExpectedCallerPub:      p.ExpectedCallerPub,
				CheckFence:             p.CheckFence,
				CtlCheckFence:          p.CtlCheckFence,
				CheckDeadline:          checkDL,
				CtlCheckDeadline:       ctlCheckDL,
				STUNURI:                stunURI,
				STUNGatherTimeout:      p.STUNGatherTimeout,
				TURNURI:                turnURI,
				TURNCredential:         turnCred,
				DirectTimeout:          waitCap,
				DirectHandshakeTimeout: handshakeTimeout,
				Epoch:                  1,
				Watchdog:               p.Watchdog,
				Now:                    p.Now,
				NowMono:                p.NowMono,
				OnCommit:               p.OnHostCommit,
			}, remoteCandCh)
			directResDur = time.Since(directStart)
			directResAttr, directResFB = extractDirectAttribution(res, err)
			if err != nil {
				directResErr = err
				return
			}
			if res != nil {
				directResSess = res.Session
			}
		}()
	} else {
		directResErr = &DirectFallbackError{Reason: tunnel.FallbackNoCandidates, Err: errors.New("direct provider unavailable")}
		directResFB = tunnel.FallbackNoCandidates
		close(directDoneCh)
	}

	stopDirect := func(sess *tunnel.Session) {
		cancelHostDirect()
		if sess != nil {
			_ = sess.Close()
		}
	}

	finishDirectCommit := func(sess *tunnel.Session, commitDur time.Duration) (HostNegotiateResult, error) {
		cancelSig()
		ownerAttr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, commitDur, "")
		sess.SetLocalAttribution(ownerAttr)
		return HostNegotiateResult{
			Session:          sess,
			Phase:            tunnel.PhaseActive,
			SetupDuration:    sess.SetupDuration(),
			OwnerAttribution: &ownerAttr,
		}, nil
	}

	// hostRace runs the Host half of Happy Eyeballs (v0.9.0 spec §7): on
	// path_choose{relay_dial} it dials relay while ICE keeps running, and
	// takes whichever carrier the Caller commits on; the other one stops.
	// sess is the established, uncommitted direct carrier (nil while ICE
	// still runs or after it failed), commitCh its pending WaitCommit.
	hostRace := func(sess *tunnel.Session, commitCh <-chan error) (HostNegotiateResult, error) {
		raceCtx, raceCancel := context.WithCancel(ctx)
		defer raceCancel()
		type relayRes struct {
			res HostNegotiateResult
			err error
		}
		relayCh := make(chan relayRes, 1)
		// The direct attempt's attribution is read only once it finished
		// (its goroutine writes it before closing directDoneCh).
		var startAttr *tunnel.PathAttribution
		var startDur time.Duration
		select {
		case <-directDoneCh:
			startAttr, startDur = directResAttr, directResDur
		default:
		}
		go func() {
			r, err := dialAndAwaitRelayCommitIn(raceCtx, tunnel.FallbackRelayDial, tunnel.FallbackRelayDial, startAttr, startDur)
			relayCh <- relayRes{r, err}
		}()
		dDone := directDoneCh
		if sess != nil {
			dDone = nil
		}
		// dropRelay retires the relay attempt only while it is pending: a
		// relay that already failed has delivered its result (relayCh nil).
		dropRelay := func() {
			raceCancel()
			if relayCh == nil {
				return
			}
			if r := <-relayCh; r.res.Session != nil {
				_ = r.res.Session.Close()
			}
			relayCh = nil
		}
		for {
			select {
			case <-dDone:
				dDone = nil
				if directResErr == nil && directResSess != nil {
					sess = directResSess
					ch := make(chan error, 1)
					go func(s *tunnel.Session) {
						_, _, err := s.WaitCommit(waitCtx)
						ch <- err
					}(sess)
					commitCh = ch
					continue
				}
				if isNonReachabilityHostDirectErr(directResErr, directCanceledByHost.Load()) {
					dropRelay()
					cancelSig()
					attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
					return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, FallbackReason: directResFB, OwnerAttribution: &attr}, directResErr
				}
				if relayCh == nil {
					cancelSig()
					attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
					return HostNegotiateResult{Phase: tunnel.PhaseRelayDial, Cause: tunnel.CausePathNegotiationLost, FallbackReason: directResFB, OwnerAttribution: &attr}, directResErr
				}
			case cerr := <-commitCh:
				commitCh = nil
				if cerr == nil || !sess.ForbidCommitIfUncommitted() {
					dropRelay()
					return finishDirectCommit(sess, 0)
				}
				_ = sess.Close()
				sess = nil
			case r := <-relayCh:
				if r.err == nil {
					// Relay committed: ICE stops (a later upgrade path).
					if sess != nil {
						if !sess.ForbidCommitIfUncommitted() {
							_ = r.res.Session.Close()
							return finishDirectCommit(sess, 0)
						}
						stopDirect(sess)
					} else {
						cancelHostDirect()
						if dDone != nil {
							<-dDone
						}
						if directResSess != nil {
							_ = directResSess.Close()
						}
					}
					cancelSig()
					return r.res, nil
				}
				if sess == nil && dDone == nil {
					cancelSig()
					return r.res, r.err
				}
				relayCh = nil
			case <-waitCtx.Done():
				dropRelayIfRunning := relayCh != nil
				raceCancel()
				if dropRelayIfRunning {
					if r := <-relayCh; r.res.Session != nil {
						_ = r.res.Session.Close()
					}
				}
				if sess != nil {
					stopDirect(sess)
				} else {
					cancelHostDirect()
					if dDone != nil {
						<-dDone
					}
				}
				cause := tunnel.CausePathNegotiationLost
				if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
					cause = tunnel.CauseExpired
				}
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, FallbackReason: directResFB, OwnerAttribution: &attr}, waitCtx.Err()
			}
		}
	}

	// Phase 1: wait for direct session establishment, path_choose{relay},
	// /v1/lend loss, or absolute deadline/cancellation.
	var directSess *tunnel.Session
	var directFailed bool

	for directSess == nil {
		select {
		case choose := <-chooseCh:
			if choose.Reason == tunnel.FallbackRelayDial && !directFailed && effTransport == TransportAuto {
				return hostRace(nil, nil)
			}
			if !directFailed {
				cancelHostDirect()
				<-directDoneCh
				directFailed = true
			}
			// Atomic single-Commit check: if Commit already won on directResSess,
			// stay on direct; otherwise permanently forbid future Commit on it.
			if directResSess != nil {
				if !directResSess.ForbidCommitIfUncommitted() {
					return finishDirectCommit(directResSess, 0)
				}
				_ = directResSess.Close()
			}
			// Preserve non-reachability security/pin/fence/binding errors from
			// direct setup — NEVER fall back to relay on security failures.
			if isNonReachabilityHostDirectErr(directResErr, directCanceledByHost.Load()) {
				cancelSig()
				cause := tunnel.CausePathNegotiationLost
				if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
					cause = tunnel.CauseExpired
				}
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, FallbackReason: directResFB, OwnerAttribution: &attr}, directResErr
			}
			if effTransport == TransportDirect {
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, FallbackReason: directResFB, OwnerAttribution: &attr},
					envelope.New(envelope.CodeCapabilityUnsupported, "caller sent relay path_choose when effective_transport is direct")
			}
			return dialAndAwaitRelayCommit(choose.Reason, directResFB, directResAttr, directResDur)

		case <-directDoneCh:
			directFailed = true
			if directResErr == nil && directResSess != nil {
				directSess = directResSess
				break
			}
			// Direct failed on Host:
			// - If forced direct or non-reachability security/policy error: ABORT immediately.
			// - If auto + reachability error: DO NOT switch to relay on our own!
			//   Keep waiting strictly for Caller's path_choose{relay} or abort on
			//   /v1/lend loss / absolute deadline (spec §4 rule 2).
			_, isReach := AsDirectFallbackError(directResErr)
			if effTransport == TransportDirect || !isReach {
				cancelSig()
				cause := tunnel.CausePathNegotiationLost
				if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
					cause = tunnel.CauseExpired
				}
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, FallbackReason: directResFB, OwnerAttribution: &attr}, directResErr
			}
			// Disable directDoneCh in select and wait solely for chooseCh / sigLostCh / waitCtx.
			directDoneCh = nil

		case serr := <-sigLostCh:
			// Brief grace before cancelling EstablishHost in case Caller already
			// committed on direct and closed /v1/lend just before EstablishHost returned.
			if !directFailed && directDoneCh != nil {
				grace := time.NewTimer(commitSignalingRaceGrace)
				select {
				case <-directDoneCh:
					grace.Stop()
				case <-grace.C:
					cancelHostDirect()
					<-directDoneCh
				}
				directFailed = true
			}
			if tryAdoptCommittedDirect(directResSess, commitSignalingRaceGrace) {
				return finishDirectCommit(directResSess, 0)
			}
			var setupDur time.Duration
			if directResSess != nil {
				setupDur = directResSess.SetupDuration()
				_ = directResSess.Close()
			}
			if isNonReachabilityHostDirectErr(directResErr, directCanceledByHost.Load()) ||
				(effTransport == TransportDirect && !directCanceledByHost.Load() && directResErr != nil) {
				cause := tunnel.CausePathNegotiationLost
				if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
					cause = tunnel.CauseExpired
				}
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, FallbackReason: directResFB, SetupDuration: setupDur, OwnerAttribution: &attr}, directResErr
			}
			cause := tunnel.CausePathNegotiationLost
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				cause = tunnel.CauseExpired
			}
			attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
			return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, FallbackReason: directResFB, SetupDuration: setupDur, OwnerAttribution: &attr},
				sanitizeSignalingError("/v1/lend signaling lost before commit", serr)

		case <-waitCtx.Done():
			if !directFailed && directDoneCh != nil {
				cancelHostDirect()
				<-directDoneCh
				directFailed = true
			}
			if directResSess != nil && !directResSess.ForbidCommitIfUncommitted() {
				return finishDirectCommit(directResSess, 0)
			}
			var setupDur time.Duration
			if directResSess != nil {
				setupDur = directResSess.SetupDuration()
				_ = directResSess.Close()
			}
			cause := tunnel.CausePathNegotiationLost
			errOut := waitCtx.Err()
			if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
				cause = tunnel.CauseExpired
				errOut = envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before path commit", tk.LeaseID)
			} else if ctx.Err() == nil && errors.Is(errOut, context.DeadlineExceeded) {
				errOut = envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before path commit")
			}
			attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, directResFB)
			return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, FallbackReason: directResFB, SetupDuration: setupDur, OwnerAttribution: &attr}, errOut
		}
	}

	// Phase 2: direct QUIC + 2-lane handshakes succeeded. Wait for Caller's
	// authenticated Commit on direct ctl, OR path_choose{relay}, OR /v1/lend
	// loss before Commit, OR absolute deadline (spec §4).
	directSetupDur := directSess.SetupDuration()
	commitStart := time.Now()
	commitCh := make(chan error, 1)
	go func() {
		_, _, err := directSess.WaitCommit(waitCtx)
		commitCh <- err
	}()

	select {
	case cerr := <-commitCh:
		if cerr == nil {
			// Authenticated Commit accepted on direct ctl -> ACTIVE(direct)!
			return finishDirectCommit(directSess, time.Since(commitStart))
		}
		// Atomic single-Commit check (G4S1-F6): if Commit already won on
		// directSess concurrently with commitCh error, stay on direct and NEVER
		// close/fall through to dial a second WS relay session.
		if !directSess.ForbidCommitIfUncommitted() {
			return finishDirectCommit(directSess, time.Since(commitStart))
		}
		// Direct session died before Commit. Check if Caller already sent
		// path_choose{relay} (e.g. Caller closed QUIC first, then sent path_choose).
		_ = directSess.Close()
		if effTransport == TransportAuto {
			select {
			case choose := <-chooseCh:
				return dialAndAwaitRelayCommit(choose.Reason, directResFB, directResAttr, directResDur)
			case serr := <-sigLostCh:
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, "")
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, SetupDuration: directSetupDur, OwnerAttribution: &attr},
					sanitizeSignalingError("/v1/lend signaling lost after direct drop", serr)
			case <-waitCtx.Done():
				cause := tunnel.CausePathNegotiationLost
				if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
					cause = tunnel.CauseExpired
				}
				attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, "")
				return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, SetupDuration: directSetupDur, OwnerAttribution: &attr}, waitCtx.Err()
			}
		}
		cancelSig()
		attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, "")
		return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, SetupDuration: directSetupDur, OwnerAttribution: &attr}, cerr

	case choose := <-chooseCh:
		if choose.Reason == tunnel.FallbackRelayDial && effTransport == TransportAuto {
			return hostRace(directSess, commitCh)
		}
		// Atomic single-Commit gate under commitMu: either Commit already won
		// (stay on direct) or future Commit is permanently forbidden before
		// closing direct and switching to relay.
		if !directSess.ForbidCommitIfUncommitted() {
			return finishDirectCommit(directSess, time.Since(commitStart))
		}
		stopDirect(directSess)
		if effTransport == TransportDirect {
			attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, "")
			return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, SetupDuration: directSetupDur, OwnerAttribution: &attr},
				envelope.New(envelope.CodeCapabilityUnsupported, "caller sent relay path_choose when effective_transport is direct")
		}
		return dialAndAwaitRelayCommit(choose.Reason, directResFB, directResAttr, directResDur)

	case serr := <-sigLostCh:
		// Brief grace in case Caller just received CommitAck and closed /v1/lend
		// in the same millisecond that our ctlReadLoop processed Commit.
		grace := time.NewTimer(commitSignalingRaceGrace)
		select {
		case cerr := <-commitCh:
			grace.Stop()
			if cerr == nil {
				return finishDirectCommit(directSess, time.Since(commitStart))
			}
		case choose := <-chooseCh:
			grace.Stop()
			if !directSess.ForbidCommitIfUncommitted() {
				return finishDirectCommit(directSess, time.Since(commitStart))
			}
			stopDirect(directSess)
			if effTransport == TransportAuto {
				return dialAndAwaitRelayCommit(choose.Reason, directResFB, directResAttr, directResDur)
			}
		case <-grace.C:
		}
		if !directSess.ForbidCommitIfUncommitted() {
			return finishDirectCommit(directSess, time.Since(commitStart))
		}
		stopDirect(directSess)
		attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, "")
		return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: tunnel.CausePathNegotiationLost, SetupDuration: directSetupDur, OwnerAttribution: &attr},
			sanitizeSignalingError("/v1/lend signaling lost before commit", serr)

	case <-waitCtx.Done():
		if !directSess.ForbidCommitIfUncommitted() {
			return finishDirectCommit(directSess, time.Since(commitStart))
		}
		stopDirect(directSess)
		cause := tunnel.CausePathNegotiationLost
		if p.LeaseDL != nil && p.LeaseDL.IsExpired() {
			cause = tunnel.CauseExpired
		}
		attr := mergePathAttribution(directResAttr, time.Since(negotiateStart), directResDur, 0, 0, "")
		return HostNegotiateResult{Phase: tunnel.PhaseDirectAttempt, Cause: cause, SetupDuration: directSetupDur, OwnerAttribution: &attr}, waitCtx.Err()
	}
}
