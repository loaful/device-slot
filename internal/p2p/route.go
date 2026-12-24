package p2p

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Route is one UDP route between the two sides. An ICE round finds it, and from
// then on it carries opaque frames over the round's sockets by itself. It has
// one settled way, the pair ICE selected, until its user settles another. Which
// frames are the peer's, only its user knows: it holds the lease's key.
//
// A route over TURN stays on its allocation. Its Host's end goes through ICE,
// which owns that.
type Route struct {
	conn *icePacketConn
	net  *FilteredNet
	may  func() error // the Grant still allows sockets
	turn bool
	loop bool // loopback peers are allowed (tests)

	bind   sync.Mutex // Rebind and Close, which open and close sockets
	closed bool
	over   chan struct{}
	once   sync.Once
	close  func()

	mu    sync.Mutex
	at    *way // the settled one
	lan   bool
	last  netip.AddrPort   // the peer's address on the last settled way
	peers []netip.AddrPort // what its candidates named
	socks []*pinnedUDPConn // nil: frames go through ICE
}

// way is a socket and an address of the peer. It implements route.Way.
type way struct {
	sock  *pinnedUDPConn
	peer  netip.AddrPort
	known bool
}

func (w way) Known() bool { return w.known }

var _ lend.UDPRoute = (*Route)(nil)

// Path is the kind of route this is now.
func (r *Route) Path() tunnel.PathKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.turn:
		return tunnel.PathTurnUDP
	case r.lan:
		return tunnel.PathDirectLAN
	default:
		return tunnel.PathDirectP2P
	}
}

// Send writes one frame on the settled way, and drops it without one.
func (r *Route) Send(b []byte) error {
	r.mu.Lock()
	at, byICE := r.at, r.socks == nil
	r.mu.Unlock()
	switch {
	case byICE:
		_, err := r.conn.WriteTo(b, r.conn.remoteAddr)
		return err
	case r.conn.Aborted():
		return errPairAborted
	case at == nil:
		return nil
	default:
		at.sock.sendFrame(b, at.peer)
		return nil
	}
}

// Ask writes one frame on the settled way or, without one, from every socket
// to every address the peer is known by.
func (r *Route) Ask(b []byte) error {
	r.mu.Lock()
	if r.socks == nil || r.at != nil {
		r.mu.Unlock()
		return r.Send(b)
	}
	socks, peers := r.socks, r.peers
	if !slices.Contains(peers, r.last) {
		peers = append(slices.Clone(peers), r.last)
	}
	r.mu.Unlock()
	for _, s := range socks {
		for _, p := range peers {
			if s.isIPv6 == p.Addr().Is6() {
				s.sendFrame(b, p)
			}
		}
	}
	return nil
}

// Answer writes one frame on w.
func (r *Route) Answer(w route.Way, b []byte) error {
	if w, ok := w.(way); ok {
		w.sock.sendFrame(b, w.peer)
		return nil
	}
	return r.Send(b)
}

// Settle makes w the way of the route. Its own ICE has nothing more to say.
func (r *Route) Settle(w route.Way) {
	to, ok := w.(way)
	if !ok {
		return
	}
	r.mu.Lock()
	r.at, r.last = &to, to.peer
	r.lan = r.net.onLink(to.sock, to.peer)
	r.mu.Unlock()
	r.conn.Detach()
}

// Seek leaves the settled way.
func (r *Route) Seek() {
	r.mu.Lock()
	if r.socks == nil || r.turn {
		r.mu.Unlock() // the allocation is the only way there is
		return
	}
	r.at = nil
	r.mu.Unlock()
	r.conn.Detach()
}

// Read returns the next frame and the way it came on, nil for the settled one.
// Of a peer at an address nobody named, it lets through what a candidate could
// have been.
func (r *Route) Read(b []byte) (int, route.Way, error) {
	r.mu.Lock()
	byICE := r.socks == nil
	r.mu.Unlock()
	if byICE {
		n, _, err := r.conn.ReadFrom(b)
		return n, nil, err
	}
	for {
		select {
		case <-r.over:
			return 0, nil, net.ErrClosed
		case <-r.conn.over:
			return 0, nil, errPairAborted
		case d := <-r.net.frames:
			if w, ok := r.wayOf(d); ok {
				return copy(b, d.b), w, nil
			}
		}
	}
}

func (r *Route) wayOf(d datagram) (route.Way, bool) {
	from, ok := parseUDPAddrPort(d.from)
	if !ok {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.at != nil && r.at.sock == d.sock && r.at.peer == from {
		return nil, true
	}
	if r.turn {
		return nil, false
	}
	known := from == r.last || slices.Contains(r.peers, from)
	if !known {
		if _, err := ValidateRemoteEndpoint(from.Addr().String(), int(from.Port()), r.loop); err != nil {
			return nil, false
		}
	}
	return way{sock: d.sock, peer: from, known: known}, true
}

// Rebind opens sockets on the addresses this side has now, and closes those on
// addresses that are gone. It reports whether the route may be found again over
// them.
func (r *Route) Rebind() bool {
	r.bind.Lock()
	defer r.bind.Unlock()
	if r.closed || r.turn || r.may() != nil {
		return false
	}
	socks, err := r.net.renew()
	if err != nil {
		return false
	}
	r.mu.Lock()
	r.socks = socks
	r.mu.Unlock()
	return len(socks) > 0
}

// SetReadBuffer and SetWriteBuffer size the route's real socket.
func (r *Route) SetReadBuffer(n int) error  { return r.conn.SetReadBuffer(n) }
func (r *Route) SetWriteBuffer(n int) error { return r.conn.SetWriteBuffer(n) }

// Close returns at once. A TURN allocation is given back in the background.
func (r *Route) Close() error {
	r.once.Do(func() {
		close(r.over)
		go func() {
			r.bind.Lock()
			defer r.bind.Unlock()
			r.closed = true
			r.close()
		}()
	})
	return nil
}

// Round runs one ICE round, controlling on the Caller, and returns the route
// it found. The attribution is never nil once sockets were involved.
func (pr *Provider) Round(ctx context.Context, p lend.RoundParams) (lend.UDPRoute, *tunnel.PathAttribution, error) {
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

	agent, fnet, stunEnabled, turnEnabled, err := pr.newGrantedICEAgent(ctx, p.Token, role, p.STUNURI, p.STUNGatherTimeout, p.TURNURI, p.TURNCredential, p.TicketExpiresAtUnix, p.Now, p.Class)
	if err != nil {
		return nil, nil, err
	}
	rec.lanDenied = fnet.LocalNetworkDenied
	closeAll := func() {
		fnet.AbortTURNPeerOps()
		_ = agent.Close()
		fnet.CloseAll()
	}
	res, err := pr.runICENegotiation(iceCtx, ctx, agent, fnet, stunEnabled, turnEnabled, role == "caller", p, rec)
	if err != nil {
		rec.attributeCanceled(err)
		closeAll()
		return nil, rec.pathAttribution(), err
	}
	res.stopWaves()
	err = ctx.Err()
	if err == nil && res.pktConn.Aborted() {
		err = rec.fallbackError(FailureICEPairAborted, errPairAborted)
	}
	if err != nil {
		_ = res.pktConn.Close()
		closeAll()
		return nil, rec.pathAttribution(), err
	}
	r := &Route{
		conn: res.pktConn, net: fnet, loop: pr.AllowLoopbackForTest,
		turn: res.pathKind == tunnel.PathTurnUDP, lan: res.pathKind == tunnel.PathDirectLAN,
		may: func() error { return mayOpenSockets(p) }, over: make(chan struct{}),
		close: func() {
			_ = res.pktConn.Close()
			closeAll()
		},
	}
	if res.sock != nil {
		r.last = res.pktConn.remoteKey
		r.at, r.peers, r.socks = &way{res.sock, r.last, true}, res.named(), fnet.keep()
	}
	return r, rec.pathAttribution(), nil
}

// mayOpenSockets is the gate of every socket after the round's own.
func mayOpenSockets(p lend.RoundParams) error {
	if !p.Token.Valid() || p.Token.EffectiveTransport() == lend.TransportRelay {
		return envelope.New(envelope.CodeGuardRefused, "the grant allows no direct route")
	}
	if p.CheckDeadline != nil {
		return p.CheckDeadline()
	}
	return nil
}
