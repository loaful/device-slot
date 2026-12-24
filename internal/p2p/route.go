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
// one settled way, the pair ICE selected, until its user settles another. A
// round that found no pair leaves a route without one. Which frames are the
// peer's, only its user knows: it holds the lease's key.
//
// A route over TURN stays on its allocation. Its Host's end goes through ICE,
// which owns that.
type Route struct {
	conn *icePacketConn
	may  func() error // the Grant still allows sockets
	turn bool
	loop bool // loopback peers are allowed (tests)
	in   chan datagram

	bind   sync.Mutex // Rebind, Adopt and Close, which open and close sockets
	closed bool
	over   chan struct{}
	once   sync.Once

	mu  sync.Mutex
	at  *way // the settled one
	lan bool
	own *ends // where it last worked
	new *ends // what a later round left that found nothing
}

// ends are the sockets of one round and what the peer named in it. The sockets
// of one round ask only there: the peer's end belongs to the same round.
type ends struct {
	net   *FilteredNet
	socks []*pinnedUDPConn // nil: frames go through ICE
	peers []netip.AddrPort
	last  netip.AddrPort // the peer's address on the last settled way
	close func()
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
	at, byICE := r.at, r.own.socks == nil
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
	if r.own.socks == nil || r.at != nil {
		r.mu.Unlock()
		return r.Send(b)
	}
	var ask []way
	for _, e := range r.ends() {
		peers := e.peers
		if !slices.Contains(peers, e.last) {
			peers = append(slices.Clone(peers), e.last)
		}
		for _, s := range e.socks {
			for _, p := range peers {
				if s.isIPv6 == p.Addr().Is6() {
					ask = append(ask, way{sock: s, peer: p})
				}
			}
		}
	}
	r.mu.Unlock()
	for _, w := range ask {
		w.sock.sendFrame(b, w.peer)
	}
	return nil
}

func (r *Route) ends() []*ends {
	if r.new == nil {
		return []*ends{r.own}
	}
	return []*ends{r.own, r.new}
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
func (r *Route) Settle(w route.Way) bool {
	to, ok := w.(way)
	if !ok {
		return true
	}
	r.mu.Lock()
	if r.endOf(to.sock) == nil {
		r.mu.Unlock()
		return false
	}
	if r.new != nil && to.sock.owner == r.new.net {
		r.own, r.new = r.new, r.own
	}
	r.at, r.own.last = &to, to.peer
	r.lan = r.own.net.onLink(to.sock, to.peer)
	r.mu.Unlock()
	r.conn.Detach()
	return true
}

// endOf is the end that uses s, nil when the route has given s up.
func (r *Route) endOf(s *pinnedUDPConn) *ends {
	for _, e := range r.ends() {
		if slices.Contains(e.socks, s) {
			return e
		}
	}
	return nil
}

// Seek leaves the settled way.
func (r *Route) Seek() {
	r.mu.Lock()
	if r.own.socks == nil || r.turn {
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
	byICE := r.own.socks == nil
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
		case d := <-r.in:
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
	e := r.endOf(d.sock)
	if e == nil {
		return nil, false // it came before the socket was closed
	}
	known := from == e.last || slices.Contains(e.peers, from)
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
	r.mu.Lock()
	all := r.ends()
	r.mu.Unlock()
	open := 0
	for _, e := range all {
		socks, err := e.net.renew()
		if err != nil {
			continue
		}
		r.mu.Lock()
		e.socks = socks
		r.mu.Unlock()
		open += len(socks)
	}
	return open > 0
}

// Adopt takes over the sockets of u, which a later round left without a way,
// and what the peer named in it, in place of what it adopted before. Its own
// ends, where it last worked, stay: the peer's side of a round may have ended
// otherwise, and then only those have a counterpart. u is not to be used after
// it, and stays the caller's when Adopt says no.
func (r *Route) Adopt(u lend.UDPRoute) bool {
	o, ok := u.(*Route)
	if !ok {
		return false
	}
	r.bind.Lock()
	defer r.bind.Unlock()
	select {
	case <-r.over:
		return false
	default:
	}
	r.mu.Lock()
	if r.closed || r.turn || r.own.socks == nil || r.conn.Aborted() || o.at != nil {
		r.mu.Unlock()
		return false
	}
	before := r.new
	r.new = o.own
	r.new.net.frames.Store(&r.in)
	r.mu.Unlock()
	if before != nil {
		before.close()
	}
	return true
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
			_ = r.conn.Close()
			r.mu.Lock()
			all := r.ends()
			r.mu.Unlock()
			for _, e := range all {
				e.close()
			}
		}()
	})
	return nil
}

// Round runs one ICE round, controlling on the Caller, and returns the route
// it found. The attribution is never nil once sockets were involved. When no
// pair answered, it returns beside the error a route without a settled way,
// over the round's own sockets to the addresses the peer named; so it does when
// ctx ended first, once the peer has named some.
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
		var peers []netip.AddrPort
		if res != nil && p.Class != lend.ClassTURN {
			peers = res.named()
		}
		if len(peers) == 0 {
			closeAll()
			return nil, rec.pathAttribution(), err
		}
		r := pr.newRoute(noICE(), fnet, p, closeAll)
		r.own.peers, r.own.last, r.own.socks = peers, peers[0], fnet.keep()
		_ = agent.Close() // with its TURN allocation
		return r, rec.pathAttribution(), err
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
	r := pr.newRoute(res.pktConn, fnet, p, closeAll)
	r.turn, r.lan = res.pathKind == tunnel.PathTurnUDP, res.pathKind == tunnel.PathDirectLAN
	if res.sock != nil {
		r.at = &way{res.sock, res.pktConn.remoteKey, true}
		r.own.last, r.own.peers, r.own.socks = r.at.peer, res.named(), fnet.keep()
	}
	return r, rec.pathAttribution(), nil
}

func (pr *Provider) newRoute(conn *icePacketConn, fnet *FilteredNet, p lend.RoundParams, closeAll func()) *Route {
	return &Route{
		conn: conn, loop: pr.AllowLoopbackForTest, in: *fnet.frames.Load(),
		may: func() error { return mayOpenSockets(p) }, over: make(chan struct{}),
		own: &ends{net: fnet, close: closeAll},
	}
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
