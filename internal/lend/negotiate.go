package lend

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// DefaultRelayDialTimeout bounds how long a lease waits for the relay
	// once it asked for it.
	DefaultRelayDialTimeout = 20 * time.Second

	// DefaultRelayAfter is how long an unresolved direct attempt has the
	// lease to itself before the relay is dialed beside it.
	DefaultRelayAfter = 700 * time.Millisecond

	// signalingRaceGrace lets a route that is just being found win over the
	// end of /v1/lend.
	signalingRaceGrace = 50 * time.Millisecond

	// lateRoundGrace is how long the Host's first round may still run after
	// the Caller, whose side ends first, closed /v1/lend.
	lateRoundGrace = 2 * time.Second

	// attributionTimeout bounds what a commit waits for its attribution to
	// be queued, which takes no round trip.
	attributionTimeout = 500 * time.Millisecond
)

// NegotiateParams is one side's part in giving a granted lease its transport.
type NegotiateParams struct {
	Boot       *BootstrapResult
	Key        ed25519.PrivateKey // Csk on the Caller, Hsk on the Host
	Broker     string
	HTTPClient *http.Client // nil in production
	Open       LeaseOpener
	Direct     DirectProvider // nil: the relay only

	STUNURI           string
	STUNGatherTimeout time.Duration
	DisableSTUN       bool // `borrow --no-stun`
	// Owner-only TURN/UDP, used in auto mode only.
	TURNURI        string
	TURNCredential TURNCredentialProvider

	DirectTimeout    time.Duration // the Caller's first round; default DefaultDirectTimeout
	RelayAfter       time.Duration // default DefaultRelayAfter, negative: never
	RelayDialTimeout time.Duration // default DefaultRelayDialTimeout
	Limit            time.Duration // default DefaultPostAcceptNegotiationCap

	LeaseDL       *tunnel.DualDeadline
	CtlDL         *tunnel.DualDeadline
	CheckFence    tunnel.FenceCheck
	CheckCtlFence tunnel.FenceCheck
	Now           func() time.Time

	OnLink      func(LinkStatus)
	OnBootPhase func(string)
}

// Negotiated is the outcome of Negotiate. Lease is nil after an error.
type Negotiated struct {
	Lease          Lease
	Phase          tunnel.ClosePhase
	Cause          tunnel.CloseCause
	FallbackReason tunnel.FallbackReason // why the lease began on the relay
	Setup          time.Duration
	Attribution    tunnel.PathAttribution
}

// negotiation is the state of one Negotiate.
type negotiation struct {
	p      NegotiateParams
	caller bool
	mode   TransportMode
	tk     *tunnel.Ticket
	start  time.Time
	lease  Lease

	roundAttr *tunnel.PathAttribution
	roundTook time.Duration
	roomAt    time.Time             // when this side let the relay in
	reason    tunnel.FallbackReason // why the relay was let in
	own       tunnel.FallbackReason // why this side's first round failed
}

type roundResult struct {
	attr *tunnel.PathAttribution
	err  error
}

// Negotiate gives a lease its transport, after Accept and not before: the
// lease begins over whichever route answers first. A direct round starts at
// once; when it finds nothing, or nothing yet, the Caller lets the relay in on
// both sides with path_choose. The round goes on beside it, and what it finds
// late takes over by itself.
//
// Only the Caller decides this; the Host never brings the relay in on a timer
// of its own. Under forced relay there is no round at all, and under forced
// direct no relay. A failure that is not one of reachability (a pin, a
// binding, a fence, a deadline, a policy) ends the lease.
func Negotiate(ctx context.Context, p NegotiateParams) (Negotiated, error) {
	n := &negotiation{p: p, start: time.Now()}
	if p.Boot != nil {
		defer func() { // unless it was taken over
			if p.Boot.begun != nil {
				_ = p.Boot.begun.Close()
				p.Boot.begun = nil
			}
		}()
	}
	if p.Boot == nil || p.Boot.Grant == nil || p.Boot.Grant.Ticket == nil || p.Boot.Signaling == nil || p.Open == nil {
		return n.failed(tunnel.PhaseSignaling, envelope.New(envelope.CodeInvalidInput, "path negotiation requires a completed bootstrap"))
	}
	n.caller, n.mode, n.tk = p.Boot.Token.Role() == "caller", p.Boot.Grant.EffectiveTransport, p.Boot.Grant.Ticket
	keepSignaling := false
	defer func() {
		if !keepSignaling {
			_ = p.Boot.Signaling.Close()
		}
	}()
	if !n.mode.Valid() || !p.Boot.Token.Valid() {
		return n.failed(tunnel.PhaseSignaling, envelope.New(envelope.CodeApprovalBindingFailed, "grant missing valid effective_transport"))
	}
	if n.mode == TransportDirect && p.Direct == nil {
		return n.failed(tunnel.PhaseDirectAttempt, envelope.New(envelope.CodeCapabilityUnsupported, "direct transport requested but direct provider is unavailable"))
	}
	limit := p.Limit
	if limit <= 0 {
		limit = DefaultPostAcceptNegotiationCap
	}
	if p.LeaseDL != nil {
		limit = min(limit, p.LeaseDL.Remaining())
	}
	if limit <= 0 {
		return n.failed(tunnel.PhaseSignaling, n.expired())
	}
	var err error
	if cfg := n.leaseConfig(); p.Boot.begun == nil {
		n.lease, err = p.Open(cfg)
	} else if err = p.Boot.begun.Grant(cfg.LeaseTerms); err == nil {
		n.lease, p.Boot.begun = p.Boot.begun, nil
	}
	if err != nil {
		return n.failed(tunnel.PhaseSignaling, err)
	}
	keepLease := false
	shaken := make(chan struct{})
	defer func() {
		if !keepLease {
			<-shaken // its context has ended
			_ = n.lease.Close()
		}
	}()

	nctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// What outlives a commit: the peer's messages, and the first round.
	late, endLate := context.WithCancel(context.WithoutCancel(ctx))
	defer func() {
		if !keepSignaling {
			endLate()
		}
	}()

	remote := make(chan PathCandidates, 4)
	choose := make(chan PathChoose, 1)
	lost := make(chan error, 1)
	go func() { lost <- readSignaling(late, p.Boot.Signaling, remote, choose) }()

	shook := make(chan error, 1)
	go func() {
		defer close(shaken)
		shook <- n.lease.Handshake(nctx)
	}()

	var rounds chan roundResult
	var relayAfter <-chan time.Time
	switch {
	case n.mode == TransportRelay:
		n.useRoom(tunnel.FallbackForcedRelay)
	case p.Direct == nil:
		if n.caller {
			if err := n.chooseRelay(nctx, tunnel.FallbackNoCandidates); err != nil {
				return n.failed(tunnel.PhaseSignaling, err)
			}
		}
	default:
		rounds = make(chan roundResult, 1)
		r := RoundRequest{Timeout: limit, Send: p.Boot.Signaling.SendCandidates, Remote: remote}
		if n.caller {
			if r.Timeout = p.DirectTimeout; r.Timeout <= 0 {
				r.Timeout = DefaultDirectTimeout
			}
			r.Timeout = min(r.Timeout, limit)
		}
		go func() {
			attr, err := n.lease.FirstRound(late, r)
			rounds <- roundResult{attr, err}
		}()
		if n.caller && n.mode == TransportAuto && p.RelayAfter >= 0 {
			after := p.RelayAfter
			if after == 0 {
				after = DefaultRelayAfter
			}
			relayAfter = time.After(after)
		}
	}

	relayWait := p.RelayDialTimeout
	if relayWait <= 0 {
		relayWait = DefaultRelayDialTimeout
	}
	var relayGone, signalingGone <-chan time.Time
	var signalingErr error
	for {
		if !n.roomAt.IsZero() && relayGone == nil {
			relayGone = time.After(relayWait)
		}
		select {
		case err := <-shook:
			if err != nil {
				return n.failed(n.phase(), n.why(ctx, nctx, err))
			}
			keepLease, keepSignaling = true, true
			out := n.done()
			if n.caller {
				// Before anything the lease is used for: a release may
				// follow at once, and the Host keeps both in its history.
				actx, cancelSend := context.WithTimeout(ctx, attributionTimeout)
				_ = n.lease.SendAttribution(actx, out.Attribution)
				cancelSend()
			}
			go n.afterCommit(late, endLate, rounds, lost, signalingErr != nil)
			return out, nil

		case r := <-rounds:
			rounds = nil
			n.roundAttr, n.roundTook = r.attr, time.Since(n.start)
			if r.err == nil {
				relayAfter = nil
				break
			}
			fb, reach := AsDirectFallbackError(r.err)
			if !reach {
				return n.failed(tunnel.PhaseDirectAttempt, n.why(ctx, nctx, r.err))
			}
			n.own = fb.Reason
			if n.roundAttr == nil {
				n.roundAttr = fb.Attribution
			}
			if n.mode == TransportDirect {
				n.reason = fb.Reason
				return n.failed(tunnel.PhaseDirectAttempt, envelope.New(envelope.CodeBrokerUnreachable, "direct transport unreachable (%s)", fb.Reason))
			}
			if n.caller && n.roomAt.IsZero() {
				relayAfter = nil
				if err := n.chooseRelay(nctx, fb.Reason); err != nil {
					return n.failed(tunnel.PhaseSignaling, err)
				}
			}

		case <-relayAfter:
			relayAfter = nil
			if err := n.chooseRelay(nctx, tunnel.FallbackRelayDial); err != nil {
				return n.failed(tunnel.PhaseSignaling, err)
			}

		case c := <-choose:
			if n.caller || n.mode == TransportDirect {
				return n.failed(tunnel.PhaseDirectAttempt, envelope.New(envelope.CodeCapabilityUnsupported, "peer chose the relay on a lease that has none"))
			}
			if n.roomAt.IsZero() {
				n.useRoom(c.Reason)
			}

		case signalingErr = <-lost:
			lost = nil
			// The relay no longer needs it.
			if n.roomAt.IsZero() {
				signalingGone = time.After(signalingRaceGrace)
			}

		case <-signalingGone:
			signalingGone = nil
			if n.lease.Timing().Answered {
				// The Caller closes /v1/lend once it has the answer, and its
				// last word may still be on its way: the lease finds another
				// route by itself, or ends. Before the answer the Caller has
				// no lease, so it is gone.
				break
			}
			return n.failed(n.phase(), signalingLost(signalingErr))

		case <-relayGone:
			return n.failed(tunnel.PhaseRelayDial, envelope.New(envelope.CodeBrokerUnreachable, "relay did not connect in time"))

		case <-nctx.Done():
			return n.failed(n.phase(), n.why(ctx, nctx, nctx.Err()))
		}
	}
}

// afterCommit ends what the lease no longer needs: /v1/lend once the first
// round is over, so that no connection to the broker outlives it.
func (n *negotiation) afterCommit(late context.Context, endLate func(), rounds <-chan roundResult, lost <-chan error, gone bool) {
	defer endLate()
	defer n.p.Boot.Signaling.Close()
	if n.caller && rounds == nil {
		return
	}
	var grace <-chan time.Time
	if gone || lost == nil {
		grace = time.After(lateRoundGrace)
	}
	for {
		select {
		case <-n.lease.Done():
			return
		case <-rounds:
			if n.caller || grace != nil {
				return
			}
			rounds = nil // the Caller closes /v1/lend
		case <-lost:
			if lost = nil; rounds == nil {
				return
			}
			grace = time.After(lateRoundGrace)
		case <-grace:
			return
		}
	}
}

func readSignaling(ctx context.Context, s *SignalingConn, remote chan<- PathCandidates, choose chan<- PathChoose) error {
	for {
		m, err := s.ReadMessage(ctx)
		if err != nil {
			return err
		}
		if m.Candidates != nil {
			select {
			case remote <- *m.Candidates:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if m.Choose != nil {
			select {
			case choose <- *m.Choose:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (n *negotiation) leaseConfig() LeaseConfig {
	p := n.p
	cfg := LeaseConfig{
		Caller: n.caller, Transport: n.mode, Key: p.Key, Secret: p.Boot.Secret,
		Broker: p.Broker, HTTPClient: p.HTTPClient, Now: p.Now,
		LeaseTerms: LeaseTerms{
			Ticket: n.tk, CheckFence: p.CheckFence, CheckCtlFence: p.CheckCtlFence,
			OnLink: p.OnLink, OnBootPhase: p.OnBootPhase,
		},
	}
	if p.LeaseDL != nil {
		cfg.CheckDeadline = p.LeaseDL.Check
	}
	if p.CtlDL != nil {
		cfg.CheckCtlDeadline = p.CtlDL.Check
	}
	if n.mode == TransportRelay || p.Direct == nil {
		return cfg
	}
	round := RoundParams{
		Token: p.Boot.Token, TicketExpiresAtUnix: n.tk.ExpiresAtUnix,
		STUNGatherTimeout: p.STUNGatherTimeout, CheckDeadline: cfg.CheckDeadline, Now: p.Now,
	}
	if p.Boot.Grant.EffectiveSTUN && !p.DisableSTUN {
		if round.STUNURI = p.STUNURI; round.STUNURI == "" {
			round.STUNURI = DefaultSTUNURI
		}
	}
	if !n.caller && n.mode == TransportAuto && strings.TrimSpace(p.TURNURI) != "" && p.TURNCredential != nil {
		cfg.TURN, round.TURNURI, round.TURNCredential = true, p.TURNURI, p.TURNCredential
	}
	cfg.Round = func(ctx context.Context, r RoundRequest) (UDPRoute, *tunnel.PathAttribution, error) {
		one := round
		one.RoundRequest = r
		return p.Direct.Round(ctx, one)
	}
	cfg.Addresses = func() string {
		d, err := p.Direct.LocalInterfaces(p.Boot.Token)
		if err != nil {
			return ""
		}
		return d
	}
	return cfg
}

// useRoom lets the relay in on this side.
func (n *negotiation) useRoom(why tunnel.FallbackReason) {
	n.roomAt, n.reason = time.Now(), why
	if n.mode == TransportRelay { // which had the relay from the start
		n.roomAt = n.lease.Timing().Opened
	}
	n.lease.UseRoom()
}

// chooseRelay lets the relay in on both sides.
func (n *negotiation) chooseRelay(ctx context.Context, why tunnel.FallbackReason) error {
	cctx, cancel := context.WithTimeout(ctx, defaultHandshakeTimeout)
	defer cancel()
	if err := n.p.Boot.Signaling.SendChoose(cctx, PathChoose{Path: tunnel.PathRelay, Attempt: 1, Reason: why}); err != nil {
		if n.p.LeaseDL != nil && n.p.LeaseDL.IsExpired() {
			return n.expired()
		}
		return signalingLost(err)
	}
	n.useRoom(why)
	return nil
}

func (n *negotiation) phase() tunnel.ClosePhase {
	if !n.roomAt.IsZero() {
		return tunnel.PhaseRelayDial
	}
	return tunnel.PhaseDirectAttempt
}

func (n *negotiation) expired() error {
	return envelope.New(envelope.CodeLeaseExpired, "lend lease %s expired before path commit", n.tk.LeaseID)
}

func signalingLost(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return envelope.New(envelope.CodeBrokerUnreachable, "/v1/lend signaling lost before commit (timed out)")
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "/v1/lend signaling lost before commit")
}

// why names what ended the negotiation: a lease that expired and a user who
// left before the limit, and the limit before the error it caused.
func (n *negotiation) why(ctx, nctx context.Context, err error) error {
	switch {
	case n.p.LeaseDL != nil && n.p.LeaseDL.IsExpired():
		return n.expired()
	case ctx.Err() != nil:
		return ctx.Err()
	case nctx.Err() != nil:
		return envelope.New(envelope.CodeBrokerUnreachable, "post-accept negotiation cap exceeded before path commit")
	}
	var ae *envelope.Error
	if errors.As(err, &ae) {
		return ae
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "lease transport could not be established")
}

// attribution is how this side found its first route, without any address.
func (n *negotiation) attribution() tunnel.PathAttribution {
	a := tunnel.PathAttribution{SelectedPair: tunnel.UnknownSelectedPair()}
	if n.roundAttr != nil {
		a = *n.roundAttr
	}
	a.NegotiateMS = tunnel.DurationMS(time.Since(n.start))
	if n.roundTook > 0 && a.DirectAttemptMS == 0 {
		a.DirectAttemptMS = tunnel.DurationMS(n.roundTook)
	}
	if n.lease != nil {
		t := n.lease.Timing()
		a.Phases.QUICMS, a.Phases.CommitMS = tunnel.DurationMS(t.QUIC), tunnel.DurationMS(t.Commit)
		if n.reason != "" && !t.Began.IsZero() {
			a.Phases.WSSetupMS = tunnel.DurationMS(t.Began.Sub(n.roomAt))
		}
	}
	if a.FallbackReason = n.reason; n.reason != "" && n.own != "" {
		a.FallbackReason = n.own // the peer may have failed otherwise
	}
	return a.Sanitized()
}

func (n *negotiation) done() Negotiated {
	if n.lease.Path() != tunnel.PathRelay {
		n.reason = "" // direct answered first after all
	}
	t := n.lease.Timing()
	setup := t.QUIC
	if n.reason != "" && !t.Began.IsZero() {
		setup += max(t.Began.Sub(n.roomAt), 0)
	}
	a := n.attribution()
	n.lease.SetSetup(setup, n.reason)
	n.lease.SetLocalAttribution(a)
	return Negotiated{Lease: n.lease, Phase: tunnel.PhaseActive, FallbackReason: n.reason, Setup: setup, Attribution: a}
}

func (n *negotiation) failed(phase tunnel.ClosePhase, err error) (Negotiated, error) {
	cause := tunnel.CausePathNegotiationLost
	switch {
	case n.p.LeaseDL != nil && n.p.LeaseDL.IsExpired():
		cause = tunnel.CauseExpired
	case phase == tunnel.PhaseRelayDial:
		cause = tunnel.CauseTransportError
	}
	return Negotiated{Phase: phase, Cause: cause, FallbackReason: n.reason, Attribution: n.attribution()}, err
}
