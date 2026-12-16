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
}

// newCallerLink wraps the Caller's activation carrier in the lease-scoped
// session (v0.9.0 spec §6, §8). A lost carrier is replaced over the
// rendezvous ladder within the grace window, unless the lease is forced
// direct: a forced-direct lease never carries data over the relay.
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
	if p.forced != lend.TransportDirect && p.grant.EffectiveTransport != lend.TransportDirect {
		cfg.Recover = func(ctx context.Context, r session.Round) (session.Carrier, error) {
			a := auth
			return tunnel.RelayRecovery{
				Ticket: p.ticket,
				Caller: &a,
				Mux:    tunnel.MuxConfig{DialData: p.dialer, Now: p.now, NowMono: p.nowMono},
			}.Dial(ctx, r.RGens())
		}
	}
	return session.NewLink(first, cfg)
}
