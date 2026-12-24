package p2p

import (
	"context"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// RoundParams is what one ICE round of a lease needs. Every address, socket
// and TURN allocation stays behind the same post-Accept GrantedPath gate as
// before, whichever round of the lease it is.
type RoundParams struct {
	Token               lend.GrantedPath
	TicketExpiresAtUnix int64
	STUNURI             string
	STUNGatherTimeout   time.Duration
	// Owner-only TURN/UDP, never populated on the Caller.
	TURNURI        string
	TURNCredential lend.TURNCredentialProvider
	Class          lend.PathClass
	Timeout        time.Duration // default lend.DefaultDirectTimeout
	CheckDeadline  tunnel.DeadlineCheck
	Now            func() time.Time

	// Send carries this side's candidate waves to the peer, and Remote brings
	// the peer's.
	Send   func(context.Context, lend.PathCandidates) error
	Remote <-chan lend.PathCandidates
}

// Route is one UDP route between the two sides: a selected ICE pair, pinned to
// its sockets. It carries opaque frames.
type Route struct {
	conn  *icePacketConn
	path  tunnel.PathKind
	once  sync.Once
	close func()
}

// Path is the kind of route the round found.
func (r *Route) Path() tunnel.PathKind { return r.path }

// Send writes one frame to the pinned peer.
func (r *Route) Send(b []byte) error {
	_, err := r.conn.WriteTo(b, r.conn.remoteAddr)
	return err
}

// Read returns the next frame from the pinned peer.
func (r *Route) Read(b []byte) (int, error) {
	n, _, err := r.conn.ReadFrom(b)
	return n, err
}

// SetReadBuffer and SetWriteBuffer size the route's real socket.
func (r *Route) SetReadBuffer(n int) error  { return r.conn.SetReadBuffer(n) }
func (r *Route) SetWriteBuffer(n int) error { return r.conn.SetWriteBuffer(n) }

// Close returns at once. A TURN allocation is given back in the background.
func (r *Route) Close() error {
	r.once.Do(func() { go r.close() })
	return nil
}

// Round runs one ICE round, controlling on the Caller, and returns the route
// it found. The attribution is never nil once sockets were involved.
func (pr *Provider) Round(ctx context.Context, p RoundParams) (*Route, *tunnel.PathAttribution, error) {
	if p.Send == nil || p.Remote == nil {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "an ICE round requires a signal channel")
	}
	if p.CheckDeadline != nil {
		if err := p.CheckDeadline(); err != nil {
			return nil, nil, err
		}
	}
	role := p.Token.Role()
	rec := newAttemptRecorder()
	defer func() {
		if pr.OnAttemptMetrics != nil {
			pr.OnAttemptMetrics(role, rec.snapshot())
		}
	}()
	if p.Timeout <= 0 {
		p.Timeout = lend.DefaultDirectTimeout
	}
	iceCtx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()

	agent, fnet, stunEnabled, turnEnabled, err := pr.newGrantedICEAgent(ctx, p.Token, role, p.STUNURI, p.STUNGatherTimeout, p.TURNURI, p.TURNCredential, p.TicketExpiresAtUnix, p.Now, p.Class, true)
	if err != nil {
		return nil, nil, err
	}
	rec.lanDenied = fnet.LocalNetworkDenied
	closeAll := func() {
		fnet.AbortTURNPeerOps()
		_ = agent.Close()
		fnet.CloseAll()
	}
	res, err := pr.runICENegotiation(iceCtx, ctx, ctx, agent, fnet, stunEnabled, turnEnabled, role == "caller", lend.DirectAttemptParams{
		Token: p.Token, STUNGatherTimeout: p.STUNGatherTimeout, Class: p.Class, CheckDeadline: p.CheckDeadline,
	}, p.Remote, nil, rec, p.Send)
	if err != nil {
		rec.attributeCanceled(err)
		closeAll()
		return nil, rec.pathAttribution(), err
	}
	res.stopWaves()
	path := res.pathKind
	if res.recheckPath != nil {
		path = res.recheckPath()
	}
	if path == tunnel.PathTurnUDP && p.Token.EffectiveTransport() == lend.TransportDirect {
		err = envelope.New(envelope.CodeGuardRefused, "TURN relay path disallowed under forced direct transport")
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && res.pktConn.Aborted() {
		err = rec.fallbackError(FailureICEPairAborted, errPairAborted)
	}
	if err != nil {
		_ = res.pktConn.Close()
		closeAll()
		return nil, rec.pathAttribution(), err
	}
	return &Route{conn: res.pktConn, path: path, close: func() {
		_ = res.pktConn.Close()
		closeAll()
	}}, rec.pathAttribution(), nil
}
