package lend

import (
	"context"
	"errors"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// DirectRecovery builds replacement direct (or owner TURN/UDP) carriers for
// one side of a lease (v0.9.0 spec §7, §8). It pairs an authenticated
// signaling lane rs-<rgen>-<s> on the rendezvous ladder, runs the ICE/QUIC
// path of Provider over it (encrypted ICE signaling only: the lane never
// carries lease data), and returns an uncommitted carrier. A forced-direct
// lease recovers only this way; an auto lease races it against the relay
// ladder (session.RaceRecover).
type DirectRecovery struct {
	// Ladder carries the lane auth (Caller or Host), the ticket and the
	// broker dialer of the signaling ladder.
	Ladder   tunnel.RelayRecovery
	Provider DirectProvider
	// Params is the side's direct attempt template from activation (token,
	// credentials, checks, STUN/TURN, budgets); Signaling, Epoch and
	// CommitGuard are set per pair.
	Params DirectAttemptParams
}

// recoveryAttempt is the EpochHello attempt of the carrier built on the
// signaling pair (rgen, slot): both sides derive it from the pair they
// found, and it never collides with the activation attempt 1.
//
// A governed candidate (seq > 0) sets the top slot bit and its sequence,
// so its attempt never equals a recovery attempt of the same pair.
func recoveryAttempt(rgen uint64, slot int, seq uint32) (uint64, error) {
	if rgen >= 1<<15 || slot < 0 || slot >= 1<<8 || seq >= 1<<7 {
		return 0, envelope.New(envelope.CodeInternal, "recovery attempt out of range")
	}
	s := uint64(slot)
	if seq > 0 {
		s |= 1<<15 | uint64(seq)<<8
	}
	return (rgen+1)<<16 | s, nil
}

// recoverySignal is a SignalingConn transport over an authenticated ladder
// lane. EncryptedConn has no per-direction deadlines: a past deadline (a
// cancelled read or write) closes the lane, and a future one is left to the
// context watchers of SignalingConn.
type recoverySignal struct{ *tunnel.EncryptedConn }

func (c recoverySignal) SetReadDeadline(t time.Time) error  { return c.SetDeadline(t) }
func (c recoverySignal) SetWriteDeadline(t time.Time) error { return c.SetDeadline(t) }

func (d DirectRecovery) signaling(ctx context.Context, conn *tunnel.EncryptedConn) *SignalingConn {
	sig := &SignalingConn{
		rid:       d.Params.Token.rid,
		conn:      recoverySignal{conn},
		closeConn: func() { _ = conn.Close() },
		closedCh:  make(chan struct{}),
	}
	// The signaling lane lives as long as this recovery round: the carrier
	// it set up never reads it.
	context.AfterFunc(ctx, func() { _ = sig.Close() })
	return sig
}

// classifyRecoveryErr marks a direct attempt's failure fatal unless it is a
// pure reachability failure (DirectFallbackError), the loss of the paired
// signaling lane (broker_unreachable: the peer's pair ended, e.g. its own
// attempt failed, before this side completed anything), or the round's
// own cancellation, the activation rule (isNonReachabilityHostDirectErr): a
// pin, binding, fence or policy failure never falls back to relay.
func classifyRecoveryErr(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, ok := AsDirectFallbackError(err); ok {
		return err
	}
	if envelope.As(err).Code == envelope.CodeBrokerUnreachable {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return session.Fatal(err)
}

// Dial returns the next replacement direct carrier.
func (d DirectRecovery) Dial(ctx context.Context, rgens []uint64, guard func(tunnel.PathKind, uint64, uint64) error) (*tunnel.Session, error) {
	if err := d.ready(); err != nil {
		return nil, err
	}
	cfg := d.Ladder.CtlLadder(rgens, d.names().Signal)
	if d.Ladder.Caller != nil {
		res, err := tunnel.DialLadder(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return d.callerOn(ctx, res.Conn, res.RGen, res.Slot)
	}
	return tunnel.DialHostCarrier(ctx, cfg, func(ctx context.Context, conn *tunnel.EncryptedConn, rgen uint64, slot int) (*tunnel.Session, error) {
		return d.hostOn(ctx, conn, rgen, slot, guard)
	})
}

// names are the ladder's lanes (RecoveryNames, or a governed candidate's).
func (d DirectRecovery) names() tunnel.LadderNames {
	if d.Ladder.Names.Signal == nil {
		return tunnel.RecoveryNames()
	}
	return d.Ladder.Names
}

func (d DirectRecovery) ready() error {
	if d.Provider == nil || !d.Params.Token.sealed {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct recovery requires a post-Accept GrantedPath and a direct provider")
	}
	return nil
}

// callerOn runs the Caller's direct attempt over a paired signaling lane.
func (d DirectRecovery) callerOn(ctx context.Context, conn *tunnel.EncryptedConn, rgen uint64, slot int) (*tunnel.Session, error) {
	attempt, err := recoveryAttempt(rgen, slot, d.names().Candidate)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	p := d.Params
	p.Signaling = d.signaling(ctx, conn)
	p.SignalingCtx = ctx
	p.Epoch = attempt
	out, err := d.Provider.EstablishCaller(ctx, p)
	if err != nil {
		return nil, classifyRecoveryErr(ctx, err)
	}
	if out == nil || out.Session == nil {
		return nil, errors.New("direct recovery returned no carrier")
	}
	out.Session.SetPairedRGen(rgen)
	return out.Session, nil
}

// hostOn runs the Host's direct attempt over a paired signaling lane.
func (d DirectRecovery) hostOn(ctx context.Context, conn *tunnel.EncryptedConn, rgen uint64, slot int, guard func(tunnel.PathKind, uint64, uint64) error) (*tunnel.Session, error) {
	attempt, err := recoveryAttempt(rgen, slot, d.names().Candidate)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	// The pair's own context: a failed pair closes its signaling lane.
	pctx, cancel := context.WithCancel(ctx)
	sig := d.signaling(pctx, conn)
	cands := make(chan PathCandidates, 4)
	go func() {
		defer close(cands)
		for {
			msg, err := sig.ReadMessage(pctx)
			if err != nil {
				return
			}
			if msg.Candidates == nil {
				continue
			}
			select {
			case cands <- *msg.Candidates:
			case <-pctx.Done():
				return
			}
		}
	}()
	p := d.Params
	p.Signaling = sig
	p.SignalingCtx = pctx
	p.Epoch = attempt
	p.CommitGuard = guard
	out, err := d.Provider.EstablishHost(pctx, p, cands)
	if err != nil || out == nil || out.Session == nil {
		cancel()
		if err == nil {
			err = errors.New("direct recovery returned no carrier")
		}
		return nil, classifyRecoveryErr(pctx, err)
	}
	// The signaling lane ends with the recovery round.
	context.AfterFunc(ctx, cancel)
	out.Session.SetPairedRGen(rgen)
	return out.Session, nil
}

// AutoRecovery is the recovery of an auto lease (spec §7, §8): both sides
// pair once on the windowed signaling ladder, then race the direct attempt
// on that lane (t=0) against the relay carrier dialed by name from the
// same rgen and slot (the Caller at Delay or at a direct reachability
// failure; the Host at once). A side holds one windowed ladder per rgen
// (<= 3 waiting sockets), never one per path (codex S2-13).
type AutoRecovery struct {
	Direct DirectRecovery
	Relay  tunnel.RelayRecovery
	Delay  time.Duration
}

// autoHostCommitBound is how long the Host keeps a pair's two attempts
// waiting for the Caller's Commit before the slot is dialed again.
const autoHostCommitBound = 4 * time.Second

// Dial returns the next replacement carrier the Caller committed on.
func (a AutoRecovery) Dial(ctx context.Context, rgens []uint64, guard func(tunnel.PathKind, uint64, uint64) error) (*tunnel.Session, error) {
	if err := a.Direct.ready(); err != nil {
		return nil, err
	}
	cfg := a.Direct.Ladder.CtlLadder(rgens, a.Direct.names().Signal)
	if a.Direct.Ladder.Caller != nil {
		res, err := tunnel.DialLadder(ctx, cfg)
		if err != nil {
			return nil, err
		}
		direct := func(ctx context.Context, _ session.Round) (session.Carrier, error) {
			return asCarrier(a.Direct.callerOn(ctx, res.Conn, res.RGen, res.Slot))
		}
		relay := func(ctx context.Context, _ session.Round) (session.Carrier, error) {
			return asCarrier(a.Relay.DialPaired(ctx, res.RGen, res.Slot))
		}
		c, err := session.RaceRecover(direct, relay, a.Delay, true)(ctx, session.Round{})
		if err != nil {
			_ = res.Conn.Close()
			return nil, err
		}
		return c, nil
	}
	return tunnel.DialHostCarrier(ctx, cfg, func(ctx context.Context, conn *tunnel.EncryptedConn, rgen uint64, slot int) (*tunnel.Session, error) {
		// Each attempt returns only a carrier the Caller committed on, so
		// the first one is the Caller's choice.
		committed := func(build func(context.Context) (*tunnel.Session, error)) session.RecoverFunc {
			return func(ctx context.Context, _ session.Round) (session.Carrier, error) {
				s, err := build(ctx)
				if err != nil {
					return nil, err
				}
				cctx, cancel := context.WithTimeout(ctx, autoHostCommitBound)
				defer cancel()
				if _, _, err := s.WaitCommit(cctx); err != nil {
					_ = s.Close()
					return nil, err
				}
				return s, nil
			}
		}
		direct := committed(func(ctx context.Context) (*tunnel.Session, error) {
			return a.Direct.hostOn(ctx, conn, rgen, slot, guard)
		})
		relay := committed(func(ctx context.Context) (*tunnel.Session, error) {
			r := a.Relay
			r.Guard = guard
			return r.DialPaired(ctx, rgen, slot)
		})
		pctx, cancel := context.WithTimeout(ctx, autoHostCommitBound+tunnel.DefaultRelayDialTimeout)
		defer cancel()
		c, err := session.RaceRecover(direct, relay, a.Delay, false)(pctx, session.Round{})
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		return c, nil
	})
}

func asCarrier(s *tunnel.Session, err error) (session.Carrier, error) {
	if err == nil && s == nil {
		err = errors.New("recovery returned no carrier")
	}
	return s, err
}

// CallerRecoveryParams is the Caller's direct attempt template for
// recovery, derived from the same inputs as its activation attempt (token,
// keys, deadline checks, effective STUN, ICE and handshake budgets).
func CallerRecoveryParams(p CallerNegotiateParams) DirectAttemptParams {
	out := DirectAttemptParams{
		STUNGatherTimeout:      p.STUNGatherTimeout,
		DirectTimeout:          p.DirectTimeout,
		DirectHandshakeTimeout: p.DirectHandshakeTimeout,
		Watchdog:               p.Watchdog,
		Now:                    p.Now,
		NowMono:                p.NowMono,
	}
	if p.Boot != nil {
		out.Token = p.Boot.Token
		if g := p.Boot.Grant; g != nil {
			out.Ticket = g.Ticket
			out.ExpectedHostPub = g.HostPubKey
			if g.EffectiveSTUN && !p.DisableSTUN {
				out.STUNURI = p.STUNURI
				if out.STUNURI == "" {
					out.STUNURI = DefaultSTUNURI
				}
			}
		}
	}
	if p.Secret != nil {
		out.CallerPriv = p.Secret.CallerPriv
		out.CallerDataPriv = p.Secret.CallerDataPriv
	}
	if p.LeaseDL != nil {
		out.CheckDeadline = p.LeaseDL.Check
	}
	if p.CtlDL != nil {
		out.CtlCheckDeadline = p.CtlDL.Check
	}
	if out.DirectTimeout <= 0 {
		out.DirectTimeout = DefaultDirectTimeout
	}
	if out.DirectHandshakeTimeout <= 0 {
		out.DirectHandshakeTimeout = DefaultDirectHandshakeTimeout
	}
	return out
}

// HostRecoveryParams is the Host's direct attempt template for recovery.
// Owner TURN/UDP is passed only in effective auto mode (forced direct never
// allocates TURN, spec §1 D4).
func HostRecoveryParams(p HostNegotiateParams) DirectAttemptParams {
	out := DirectAttemptParams{
		HostPriv:               p.HostPriv,
		HostEphPriv:            p.HostEphPriv,
		ExpectedCallerPub:      p.ExpectedCallerPub,
		CheckFence:             p.CheckFence,
		CtlCheckFence:          p.CtlCheckFence,
		STUNGatherTimeout:      p.STUNGatherTimeout,
		DirectHandshakeTimeout: p.DirectHandshakeTimeout,
		Watchdog:               p.Watchdog,
		Now:                    p.Now,
		NowMono:                p.NowMono,
	}
	// The Host waits a little longer than the Caller's ICE budget.
	out.DirectTimeout = DefaultDirectTimeout + time.Second
	if out.DirectHandshakeTimeout <= 0 {
		out.DirectHandshakeTimeout = DefaultDirectHandshakeTimeout
	}
	if p.LeaseDL != nil {
		out.CheckDeadline = p.LeaseDL.Check
	}
	if p.CtlDL != nil {
		out.CtlCheckDeadline = p.CtlDL.Check
	}
	if p.Boot != nil {
		out.Token = p.Boot.Token
		if g := p.Boot.Grant; g != nil {
			out.Ticket = g.Ticket
			if g.EffectiveSTUN {
				out.STUNURI = p.STUNURI
				if out.STUNURI == "" {
					out.STUNURI = DefaultSTUNURI
				}
			}
			if g.EffectiveTransport == TransportAuto && p.TURNURI != "" && p.TURNCredential != nil {
				out.TURNURI = p.TURNURI
				out.TURNCredential = p.TURNCredential
			}
		}
	}
	return out
}
