package cli

import (
	"context"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type callerLinkParams struct {
	ticket  *tunnel.Ticket
	secret  *lend.CallerSecret
	grant   *lend.Grant
	dialer  tunnel.DataChannelDialer
	forced  lend.TransportMode
	leaseDL *tunnel.DualDeadline
	ctlDL   *tunnel.DualDeadline
	now     func() time.Time
	nowMono func() time.Duration
	// direct and neg build direct recovery (forced direct, auto); direct is
	// nil when no direct provider is wired.
	direct lend.DirectProvider
	neg    lend.CallerNegotiateParams
}

// newCallerLink wraps the Caller's activation carrier in the lease-scoped
// session (v0.9.0 spec §6, §8). A lost carrier is replaced within the grace
// window: over the relay ladder (forced relay), over ICE signaled on the
// rendezvous ladder (forced direct: never relay data), or by racing the two
// at 0/700 ms (auto).
func newCallerLink(first *tunnel.Session, p callerLinkParams) *session.Link {
	auth := tunnel.CallerAuth{
		ExpectedHostPub:    p.grant.HostPubKey,
		DisklessX25519Priv: p.secret.CallerDataPriv,
		CheckDeadline:      p.leaseDL.Check,
		CtlCheckDeadline:   p.ctlDL.Check,
		Route:              p.grant.DataRouteID,
	}
	if p.ticket.Executor == "share" {
		auth.Ed25519Priv = p.secret.CallerPriv
	}
	cfg := session.LinkConfig{
		Caller:        true,
		LeaseDeadline: func() time.Time { return time.Now().Add(p.leaseDL.Remaining()) },
		Admit:         p.leaseDL.Check,
	}
	ladder := func() tunnel.RelayRecovery {
		a := auth
		return tunnel.RelayRecovery{
			Ticket: p.ticket,
			Caller: &a,
			Mux:    tunnel.MuxConfig{DialData: p.dialer, Now: p.now, NowMono: p.nowMono},
		}
	}
	relay := func(ctx context.Context, r session.Round) (session.Carrier, error) {
		return ladder().Dial(ctx, r.RGens())
	}
	direct := func(ctx context.Context, r session.Round) (session.Carrier, error) {
		return lend.DirectRecovery{
			Ladder:   ladder(),
			Provider: p.direct,
			Params:   lend.CallerRecoveryParams(p.neg),
		}.Dial(ctx, r.RGens(), nil)
	}
	auto := func(ctx context.Context, r session.Round) (session.Carrier, error) {
		return lend.AutoRecovery{
			Direct: lend.DirectRecovery{Ladder: ladder(), Provider: p.direct, Params: lend.CallerRecoveryParams(p.neg)},
			Relay:  ladder(),
			Delay:  session.DefaultRaceDelay,
		}.Dial(ctx, r.RGens(), nil)
	}
	cfg.Recover = callerRecoverFor(effectiveTransport(p.forced, p.grant), p.direct != nil, relay, direct, auto)
	return session.NewLink(first, cfg)
}

// effectiveTransport is the lease's negotiated transport mode.
func effectiveTransport(forced lend.TransportMode, grant *lend.Grant) lend.TransportMode {
	if grant != nil && grant.EffectiveTransport.Valid() {
		return grant.EffectiveTransport
	}
	if forced.Valid() {
		return forced
	}
	return lend.TransportAuto
}

// callerRecoverFor picks the Caller's recovery by transport mode. Without a
// direct provider, forced direct has no recovery and auto recovers over
// the relay.
func callerRecoverFor(mode lend.TransportMode, haveDirect bool, relay, direct, auto session.RecoverFunc) session.RecoverFunc {
	switch {
	case mode == lend.TransportRelay:
		return relay
	case mode == lend.TransportDirect && haveDirect:
		return direct
	case mode == lend.TransportDirect:
		return nil
	case haveDirect:
		return auto
	default:
		return relay
	}
}
