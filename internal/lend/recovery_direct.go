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
func recoveryAttempt(rgen uint64, slot int) (uint64, error) {
	if rgen >= 1<<15 || slot < 0 || slot >= 1<<16 {
		return 0, envelope.New(envelope.CodeInternal, "recovery attempt out of range")
	}
	return (rgen+1)<<16 | uint64(slot), nil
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
// pure reachability failure (DirectFallbackError) or the round's own
// cancellation, the activation rule (isNonReachabilityHostDirectErr): a
// pin, binding, fence or policy failure never falls back to relay.
func classifyRecoveryErr(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, ok := AsDirectFallbackError(err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return session.Fatal(err)
}

// Dial returns the next replacement direct carrier.
func (d DirectRecovery) Dial(ctx context.Context, rgens []uint64, guard func(tunnel.PathKind, uint64, uint64) error) (*tunnel.Session, error) {
	if d.Provider == nil || !d.Params.Token.sealed {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct recovery requires a post-Accept GrantedPath and a direct provider")
	}
	cfg := d.Ladder.CtlLadder(rgens, tunnel.LadderSignalChannel)
	if d.Ladder.Caller != nil {
		res, err := tunnel.DialLadder(ctx, cfg)
		if err != nil {
			return nil, err
		}
		attempt, err := recoveryAttempt(res.RGen, res.Slot)
		if err != nil {
			_ = res.Conn.Close()
			return nil, err
		}
		p := d.Params
		p.Signaling = d.signaling(ctx, res.Conn)
		p.SignalingCtx = ctx
		p.Epoch = attempt
		out, err := d.Provider.EstablishCaller(ctx, p)
		if err != nil {
			return nil, classifyRecoveryErr(ctx, err)
		}
		if out == nil || out.Session == nil {
			return nil, errors.New("direct recovery returned no carrier")
		}
		out.Session.SetPairedRGen(res.RGen)
		return out.Session, nil
	}
	return tunnel.DialHostCarrier(ctx, cfg, func(ctx context.Context, conn *tunnel.EncryptedConn, rgen uint64, slot int) (*tunnel.Session, error) {
		attempt, err := recoveryAttempt(rgen, slot)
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
	})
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
