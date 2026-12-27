// Package leaseconn is the transport of one remote lease: up to three QUIC
// connections between Caller and Host over network routes that come and go below
// them. The interactive one is the lease. The picture and the bulk connection
// are made when something needs them, and then live as long as the lease does.
// A route change resets congestion control and sends again what was
// outstanding; no stream ends for it.
//
// It is the only user of quic-go. It opens no socket: UDP routes come from
// internal/p2p and room sockets from internal/roomroute, both wired by
// internal/cli.
package leaseconn

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// Grace is how long a lease lives without any route.
	Grace = 120 * time.Second
	// aliveEvery keeps the interactive connection from idling out.
	aliveEvery = 15 * time.Second
	// interactiveIdle is above Grace: the routes decide when a lease is lost.
	interactiveIdle = Grace + 30*time.Second
	// otherIdle is above the longest lease: the picture and bulk connections
	// may stay silent, and end with the interactive one.
	otherIdle = 3 * time.Hour
	// handshakeLimit is how long the interactive connection's handshake goes on
	// without a word of the peer, also while a socket is still being opened, and
	// laneLimit the Caller's of the others, which it tries again: by then QUIC
	// asks only every few seconds. The Host gives none of these up while the
	// lease lives: the Caller may have it already, its last word being lost.
	handshakeLimit = 40 * time.Second
	laneLimit      = 5 * time.Second
	// openWait is how long an open waits for the peer's stream credit, and
	// how long what was opened waits for an answer while no route works.
	openWait = 15 * time.Second
	// maxStreams is how many streams this side may have open at once.
	maxStreams = 32
	// maxGroups is how many picture groups may be on their way at once.
	maxGroups = 32
	// goodbye bounds the attempt to tell the peer before the routes stop.
	goodbye = 50 * time.Millisecond
	// takeBackWait is how long a Host that was stopped during the commit waits
	// for the Caller to confirm that it heard so.
	takeBackWait = 250 * time.Millisecond
	tick         = 10 * time.Millisecond
)

// alpns name the three connections, so that none can stand in for another.
var alpns = [route.Classes]string{
	route.Interactive: "device-slot-lease/2-interactive",
	route.Picture:     "device-slot-lease/2-picture",
	route.Bulk:        "device-slot-lease/2-bulk",
}

// Room opens room sockets (internal/roomroute).
type Room interface {
	Dial(sel *route.Selector, c route.Class, n uint64, deliver func(route.Class, []byte)) route.Dialing
}

// Config is one side of one lease.
type Config struct {
	lend.LeaseConfig
	Room Room
	// Observe receives the selector's events (tests and measurements).
	Observe func(route.Event)
	// Grace is how long the lease lives without any route, default Grace
	// (tests).
	Grace time.Duration
}

var modes = map[lend.TransportMode]route.Mode{
	lend.TransportAuto: route.Auto, lend.TransportDirect: route.DirectOnly, lend.TransportRelay: route.RelayOnly,
}

var _ lend.Lease = (*Conn)(nil)

// status is what a lease knows of its network.
type status struct {
	path tunnel.PathKind // the serving route, or the last one that served
	route.Status
}

// Conn is the transport of one lease.
type Conn struct {
	cfg   Config
	sel   *route.Selector
	start time.Time
	lanes [route.Classes]*lane
	ctl   *tunnel.FramedLane

	ctx       context.Context // ends with the lease
	cancel    context.CancelFunc
	access    context.Context // ends with the access to the device, before ctx
	endAccess context.CancelFunc
	wg        sync.WaitGroup

	accepted      chan tunnel.Stream
	open          atomic.Int64
	streamsOpened atomic.Uint64
	heard         [route.Classes]atomic.Int64 // when a packet last arrived, in Unix nanoseconds
	first         *flight
	bytes         counters
	pictureFell   atomic.Pointer[func()] // of a picture too big for the room
	pace          pace

	mu         sync.Mutex
	dataClosed bool
	streams    map[*guarded]struct{}
	routes     [2]lend.UDPRoute // the last direct and the last TURN route
	status     status
	timing     lend.LeaseTiming
	begun      bool
	untold     bool          // of the route that serves: nobody was there to tell
	changed    chan struct{} // closed at the next change of status

	statusWake chan struct{}
	fellWake   chan struct{}
	rounds     *rounds

	connected  chan struct{} // closed once the interactive connection is there, or connectErr
	connectErr error
	leased     chan struct{} // closed once the lease is made

	done     chan struct{}
	doneOnce sync.Once
	downOnce sync.Once

	handlerMu    sync.Mutex
	notice       *tunnel.TerminalNotice
	onTerminal   func(tunnel.TerminalNotice)
	terminalSync func(tunnel.TerminalNotice)
	termAck      chan tunnel.CloseCause

	reportMu          sync.Mutex
	report            report
	peerAttribution   *tunnel.PathAttribution
	onPeerAttribution func(tunnel.PathAttribution)
}

// New prepares the transport of a lease. It has no route yet: AddRoute and
// UseRoom bring them, and Handshake makes the lease.
func New(cfg Config) (*Conn, error) {
	if len(cfg.PeerKey) == 0 && cfg.Ticket != nil {
		cfg.PeerKey = pinned(cfg.Ticket, cfg.Caller)
	}
	if len(cfg.PeerKey) != ed25519.PublicKeySize || len(cfg.Key) != ed25519.PrivateKeySize || cfg.Room == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "lease transport requires both sides' keys and a room")
	}
	if cfg.Ticket != nil && !cfg.PeerKey.Equal(pinned(cfg.Ticket, cfg.Caller)) {
		return nil, bindingFailed("peer key")
	}
	mode, ok := modes[cfg.Transport]
	if !ok {
		return nil, envelope.New(envelope.CodeInvalidInput, "lease transport requires a transport mode")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	keys, err := route.DeriveKeys(cfg.Secret, cfg.Caller)
	if err != nil {
		return nil, err
	}
	c := &Conn{
		cfg: cfg, start: time.Now(),
		accepted:   make(chan tunnel.Stream, maxStreams),
		streams:    map[*guarded]struct{}{},
		changed:    make(chan struct{}),
		statusWake: make(chan struct{}, 1),
		fellWake:   make(chan struct{}, 1),
		done:       make(chan struct{}),
		connected:  make(chan struct{}),
		leased:     make(chan struct{}),
		termAck:    make(chan tunnel.CloseCause, 1),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.access, c.endAccess = context.WithCancel(c.ctx)
	c.rounds = newRounds(c)
	c.status.Serving = route.None
	c.timing.Opened = c.start
	rc := route.Config{
		Caller: cfg.Caller, Mode: mode, Keys: keys,
		Now: func() time.Duration { return time.Since(c.start) },
		Dial: func(k route.Class, n uint64) route.Dialing {
			return c.cfg.Room.Dial(c.sel, k, n, c.deliverRoom)
		},
		PathChanged: func(k route.Class, window int64) { c.lanes[k].pathChanged(window) },
		Signal:      c.rounds.receive,
		PictureFell: func() { wake(c.fellWake) },
		Changed:     func(route.Status) { wake(c.statusWake) },
		Observe:     cfg.Observe,
	}
	for i := range c.lanes {
		pc := newPacketConn(route.Class(i), func(k route.Class, b []byte) error { return c.sel.Send(k, b) })
		c.lanes[i] = &lane{pc: pc, tr: &quic.Transport{Conn: pc}, ready: make(chan struct{})}
	}
	c.first = c.newFlight()
	c.lanes[route.Interactive].pc.flight.Store(c.first)
	c.sel = route.New(rc)
	c.wg.Add(2)
	go c.clock()
	go c.notify()
	return c, nil
}

// pinned is the key that tk names for the peer of the Caller, or of the Host.
func pinned(tk *tunnel.Ticket, caller bool) ed25519.PublicKey {
	if caller {
		return tk.HostPubKey
	}
	return tk.CallerIDPub
}

// Grant gives the lease its terms. Handshake needs them.
func (c *Conn) Grant(t lend.LeaseTerms) error {
	if t.Ticket == nil || !c.cfg.PeerKey.Equal(pinned(t.Ticket, c.cfg.Caller)) {
		return bindingFailed("peer key")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dataClosed || c.ctx.Err() != nil {
		return envelope.New(envelope.CodeInternal, "the lease has ended")
	}
	if c.cfg.Ticket != nil {
		return envelope.New(envelope.CodeInternal, "the lease has its terms already")
	}
	c.cfg.LeaseTerms = t
	c.untold = c.status.path != ""
	wake(c.statusWake)
	return nil
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (c *Conn) deliverRoom(k route.Class, b []byte) { c.deliver(k, b, true) }
func (c *Conn) deliverUDP(k route.Class, b []byte)  { c.deliver(k, b, false) }

func (c *Conn) deliver(k route.Class, b []byte, room bool) {
	c.heard[k].Store(time.Now().UnixNano())
	c.lanes[k].pc.deliver(b, room)
}

// clock drives the selector and ends a lease that nothing reaches any more.
func (c *Conn) clock() {
	defer c.wg.Done()
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.sel.Tick()
			c.giveUpUnrouted()
			if c.sel.Unheard() > cmp.Or(c.cfg.Grace, Grace) {
				c.end(tunnel.CauseLivenessLost)
				return
			}
		}
	}
}

// notify passes the selector's news on, outside its lock.
func (c *Conn) notify() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.fellWake:
			if fell := c.pictureFell.Load(); fell != nil {
				(*fell)()
			}
		case <-c.statusWake:
			st := c.sel.Status()
			c.mu.Lock()
			next := status{path: c.status.path, Status: st}
			switch st.Serving {
			case route.Direct, route.TURN:
				next.path = c.routes[st.Serving].Path()
			case route.Relay:
				next.path = tunnel.PathRelay
			}
			same := next == c.status
			if !same {
				if c.timing.Began.IsZero() && onRoute(next) {
					c.timing.Began = time.Now()
				}
				c.status = next
				close(c.changed)
				c.changed = make(chan struct{})
			}
			onLink, tell := c.cfg.OnLink, !same || c.untold
			c.untold = false
			c.mu.Unlock()
			if !paced(next.Serving) {
				c.pace.forgive()
			}
			if tell && onLink != nil {
				onLink(c.LinkStatus())
			}
		}
	}
}

// Path is the kind of route that serves, or the last one that did.
func (c *Conn) Path() tunnel.PathKind {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status.path
}

// LinkStatus is the state of the routes as a lease shows it.
func (c *Conn) LinkStatus() lend.LinkStatus {
	c.mu.Lock()
	st := c.status
	c.mu.Unlock()
	out := lend.LinkStatus{
		State: lend.LinkStateLive, Path: string(st.path), Epoch: uint64(st.Epoch),
		RTTMs: lend.RTTMs(c.RTT()), Reconnects: st.Reconnects, Switches: st.Switches,
	}
	if st.Reconnecting {
		out.State = lend.LinkStateReconnecting
	}
	select {
	case <-c.done:
		return out.Ended()
	default:
		return out
	}
}

// Timing is how long the parts of the handshake took.
func (c *Conn) Timing() lend.LeaseTiming {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timing
}

// RTT is the round trip of the serving route, 0 before one was measured.
func (c *Conn) RTT() time.Duration { return c.sel.RTT() }

// Busy says that a command, a transfer or a viewer is open on this side until
// the returned function is called: the lease then watches its route closely.
func (c *Conn) Busy() (release func()) {
	c.sel.Open(1)
	return sync.OnceFunc(func() { c.sel.Open(-1) })
}

// HoldPicture says that the picture now sent is too big for the room, and what
// to do when it has to go there after all. nil says that it is not.
func (c *Conn) HoldPicture(fell func()) {
	if fell == nil {
		c.sel.SetPictureHigh(false)
		c.pictureFell.Store(nil)
		return
	}
	c.pictureFell.Store(&fell)
	c.sel.SetPictureHigh(true)
}

// UseRoom lets the lease begin over the room.
func (c *Conn) UseRoom() { c.sel.UseRoom() }

// AddRoute installs a UDP route that both sides just found.
func (c *Conn) AddRoute(r lend.UDPRoute) error {
	if c.access.Err() != nil {
		_ = r.Close()
		return envelope.New(envelope.CodeSlotOffline, "the lease has ended")
	}
	path := r.Path()
	if path == tunnel.PathRelay || !path.Valid() || !c.allowed(path) {
		_ = r.Close()
		return envelope.New(envelope.CodeGuardRefused, "route is not allowed on this lease")
	}
	kind := udpKind(path)
	c.mu.Lock()
	c.routes[kind] = r
	c.mu.Unlock()
	if err := c.sel.AddUDP(kind, r); err != nil {
		return err
	}
	c.read(kind, r)
	return nil
}

// addHope keeps what a round left that found no path yet: as a part of the
// route there is, or as one that never worked.
func (c *Conn) addHope(r lend.UDPRoute) {
	if c.access.Err() != nil || !c.allowed(r.Path()) {
		_ = r.Close()
		return
	}
	kind := udpKind(r.Path())
	c.mu.Lock()
	at := c.routes[kind]
	c.mu.Unlock()
	if at != nil && at.Adopt(r) {
		c.sel.Adopted(kind, at)
		return
	}
	if !c.sel.AddHope(kind, r) {
		return
	}
	c.mu.Lock()
	c.routes[kind] = r
	c.mu.Unlock()
	c.read(kind, r)
}

// read takes the frames of r until it ends.
func (c *Conn) read(kind route.Kind, r lend.UDPRoute) {
	go func() {
		buf := make([]byte, 2048)
		for {
			n, way, err := r.Read(buf)
			if err != nil {
				c.sel.UDPClosed(kind, r)
				_ = r.Close()
				return
			}
			c.sel.Receive(kind, r, way, buf[:n], c.deliverUDP)
		}
	}()
}

func udpKind(path tunnel.PathKind) route.Kind {
	if path == tunnel.PathTurnUDP {
		return route.TURN
	}
	return route.Direct
}

func (c *Conn) quicConfig(k route.Class) *quic.Config {
	idle, limit := otherIdle, laneLimit
	switch {
	case k == route.Interactive:
		idle, limit = interactiveIdle, handshakeLimit
	case !c.cfg.Caller:
		limit = otherIdle
	}
	return &quic.Config{
		HandshakeIdleTimeout: limit, MaxIdleTimeout: idle,
		InitialPacketSize: 1200, DisablePathMTUDiscovery: true,
		InitialStreamReceiveWindow: 4 << 20, MaxStreamReceiveWindow: 8 << 20,
		InitialConnectionReceiveWindow: 8 << 20, MaxConnectionReceiveWindow: 16 << 20,
		MaxIncomingStreams: 2 * maxStreams, MaxIncomingUniStreams: maxGroups,
	}
}

// Begin starts to make the interactive connection over whatever route appears.
// Each side proves its key in it, but until Handshake commits the lease nothing
// is accepted on it.
func (c *Conn) Begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.begun || c.ctx.Err() != nil {
		return // Close may have joined everything already
	}
	c.begun = true
	c.run(func() {
		c.connectErr = c.connectLane(c.ctx, route.Interactive)
		c.mu.Lock()
		if began := c.timing.Began; !began.IsZero() {
			c.timing.QUIC = max(time.Since(began), 0)
		}
		c.mu.Unlock()
		close(c.connected)
	})
}

// Handshake makes the interactive connection, unless it is being made already,
// and commits the lease. After an error the lease has ended.
func (c *Conn) Handshake(ctx context.Context) error {
	c.mu.Lock()
	if err := c.ctx.Err(); err != nil {
		c.mu.Unlock()
		return err // Close may have joined everything already
	}
	if c.cfg.Ticket == nil {
		c.mu.Unlock()
		c.end(tunnel.CausePathNegotiationLost)
		return envelope.New(envelope.CodeInternal, "the lease has no terms")
	}
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	err := c.permitted()
	if err == nil {
		c.Begin()
		select {
		case <-c.connected:
			err = c.connectErr
		case <-ctx.Done():
			err = publicError(ctx.Err())
		}
	}
	connected := time.Now()
	if err == nil {
		err = c.commit(ctx)
	}
	c.mu.Lock()
	if !c.timing.Began.IsZero() {
		c.timing.Commit = time.Since(connected)
	}
	c.mu.Unlock()
	if err != nil {
		c.end(tunnel.CausePathNegotiationLost)
		// The Caller's side of a TLS 1.3 handshake is done before the Host
		// looks at its key, so a refusal may only show in the commit.
		var te *quic.TransportError
		if errors.As(err, &te) && te.ErrorCode.IsCryptoError() {
			return bindingFailed("TLS")
		}
		return err
	}
	c.sel.Begun()
	close(c.leased)
	c.run(func() { c.acceptLoop(route.Interactive) })
	c.run(c.ctlLoop)
	c.run(c.alive)
	c.rounds.begin()
	return nil
}

// permitted reports why this side may no longer make or confirm the lease.
func (c *Conn) permitted() error {
	if c.cfg.CheckFence != nil {
		if err := c.cfg.CheckFence(c.cfg.Ticket.LeaseID, c.cfg.Ticket.Fence); err != nil {
			return err
		}
	}
	if c.cfg.CheckDeadline != nil {
		return c.cfg.CheckDeadline()
	}
	return nil
}

func (c *Conn) run(f func()) {
	c.wg.Add(1)
	go func() { defer c.wg.Done(); f() }()
}

// Prepare begins to make the connection of k. The Caller makes every one, so on
// the Host it does nothing.
func (c *Conn) Prepare(k route.Class) {
	if c.cfg.Caller && k != route.Interactive {
		c.want(k)
	}
}

// want makes the picture or the bulk connection, once, and serves it when the
// lease is made. One that ends is the end of the lease.
func (c *Conn) want(k route.Class) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.lanes[k]
	if l.wanted || c.dataClosed || c.ctx.Err() != nil {
		return
	}
	l.wanted = true
	c.run(func() {
		if c.cfg.Caller && !c.awaitLease() {
			return
		}
		for {
			err := c.connectLane(c.access, k)
			if err == nil {
				break
			}
			var idle *quic.IdleTimeoutError
			var slow *quic.HandshakeTimeoutError
			switch {
			case c.access.Err() != nil:
				return
			case errors.As(err, &idle), errors.As(err, &slow):
				// Nothing came through. A new handshake asks at once, and this
				// one would by now ask only every few seconds.
			default:
				c.end(tunnel.CauseTransportError)
				return
			}
		}
		if c.awaitLease() {
			c.acceptLoop(k)
		}
	})
}

// awaitLease waits until the lease is made. false: it has ended.
func (c *Conn) awaitLease() bool {
	select {
	case <-c.leased:
		return true
	case <-c.access.Done():
		return false
	}
}

// made returns the connection of k. It begins to make one that nobody needed
// yet, and waits for it.
func (c *Conn) made(ctx context.Context, k route.Class) (*quic.Conn, error) {
	l := c.lanes[k]
	c.Prepare(k)
	select {
	case <-l.ready:
		return l.conn.Load(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.access.Done():
		return nil, io.EOF
	}
}

// connectLane makes the connection of k. All but the interactive one need that
// one first, to prove that they belong to it.
func (c *Conn) connectLane(ctx context.Context, k route.Class) error {
	var (
		l     = c.lanes[k]
		since = l.changes.Load()
		proof lend.ConnProof
		q     *quic.Conn
		err   error
	)
	if k != route.Interactive {
		if proof, err = c.proof(k); err != nil {
			return err
		}
	}
	if c.cfg.Caller {
		tlsCfg, terr := lend.PinnedClientTLS(c.cfg.Key, c.cfg.PeerKey, c.cfg.Now(), alpns[k], proof)
		if terr != nil {
			return terr
		}
		stop := func() {}
		if k == route.Interactive {
			// Over the relay for certain, the flight is made at once: it may
			// travel beside the Grant.
			st, err := c.await(ctx, func(st status) bool { return onRoute(st) || c.cfg.Transport == lend.TransportRelay })
			if err != nil {
				return err
			}
			if st.Met {
				l.pc.flight.Store(nil)
			} else {
				stop = c.repeatFlight()
			}
		}
		since = l.changes.Load()
		q, err = l.tr.Dial(ctx, laneAddr{k}, tlsCfg, c.quicConfig(k))
		stop()
		if err != nil {
			return publicError(err)
		}
	} else {
		tlsCfg, terr := lend.PinnedServerTLS(c.cfg.Key, c.cfg.PeerKey, c.cfg.Now(), alpns[k], proof)
		if terr != nil {
			return terr
		}
		ln, lerr := l.tr.Listen(tlsCfg, c.quicConfig(k))
		if lerr != nil {
			return envelope.New(envelope.CodeInternal, "listen on lease transport: %v", lerr)
		}
		defer ln.Close()
		if q, err = ln.Accept(ctx); err != nil {
			return publicError(err)
		}
		l.pc.flight.Store(nil)
	}
	if k != route.Interactive {
		c.sel.Made(k)
	}
	l.established(q, since)
	return nil
}

// await waits until the routes are as ok wants them.
func (c *Conn) await(ctx context.Context, ok func(status) bool) (status, error) {
	for {
		c.mu.Lock()
		st, changed := c.status, c.changed
		c.mu.Unlock()
		if ok(st) {
			return st, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return st, ctx.Err()
		}
	}
}

// alive keeps the interactive connection from idling out.
func (c *Conn) alive() {
	t := time.NewTicker(aliveEvery)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			if c.sendCtl(message{Type: msgAlive}) != nil {
				return
			}
		}
	}
}

func (c *Conn) guardConfig() tunnel.FenceGuardConfig {
	return tunnel.FenceGuardConfig{
		LeaseID: c.cfg.Ticket.LeaseID, Fence: c.cfg.Ticket.Fence,
		CheckFence: c.cfg.CheckFence, CheckDeadline: c.cfg.CheckDeadline, HostPayload: !c.cfg.Caller,
	}
}

// Application codes a connection is closed with.
const (
	closeDone  quic.ApplicationErrorCode = 0
	closeHeard quic.ApplicationErrorCode = 1 // after the peer's terminal message, which arrived
)

// connEnded ends the lease after a connection ended with err. The error comes
// from a stream or an accept: quic-go ends those before the connection's
// context, which therefore may not know the reason yet.
func (c *Conn) connEnded(err error) {
	cause := tunnel.CauseTransportError
	var app *quic.ApplicationError
	var idle *quic.IdleTimeoutError
	switch {
	case errors.As(err, &app) && app.Remote && app.ErrorCode == closeHeard:
		select {
		case c.termAck <- "":
		default:
		}
	case errors.As(err, &idle):
		cause = tunnel.CauseLivenessLost
	}
	c.end(cause)
}

// CloseDataLane aborts every stream but the control stream, and refuses new
// ones. It never waits for the peer.
func (c *Conn) CloseDataLane() error {
	// Only the control stream still speaks: what the other two connections
	// would send again is a stream that must not arrive any more. Nor does
	// the lease look for new routes.
	c.endAccess()
	c.sel.EndData()
	c.mu.Lock()
	c.dataClosed = true
	streams := make([]*guarded, 0, len(c.streams))
	for g := range c.streams {
		streams = append(streams, g)
	}
	c.mu.Unlock()
	for _, g := range streams {
		g.raw.abort()
		_ = g.Close()
	}
	return nil
}

// Done is closed when the lease is over.
func (c *Conn) Done() <-chan struct{} { return c.done }

// finish publishes the end. The control stream may still speak.
func (c *Conn) finish() {
	c.doneOnce.Do(func() {
		c.finalizeReport()
		close(c.done)
	})
}

// end ends the lease: access first, then the routes, then QUIC. quic-go waits
// for its packet writer when it closes, so with the routes still up a stalled
// one would hold the end back.
func (c *Conn) end(cause tunnel.CloseCause) {
	c.downOnce.Do(func() {
		c.RecordCause(cause, tunnel.PhaseTeardown)
		_ = c.CloseDataLane()
		c.finish()
		c.mu.Lock()
		c.cancel() // from here on no Handshake begins
		c.mu.Unlock()
		code := closeDone
		if _, ok := c.TerminalNotice(); ok {
			code = closeHeard
		}
		var said sync.WaitGroup
		for _, l := range c.lanes {
			if q := l.conn.Load(); q != nil {
				said.Go(func() { _ = q.CloseWithError(code, "") })
			}
		}
		told, until := make(chan struct{}), time.Now().Add(goodbye)
		go func() { said.Wait(); close(told) }()
		select {
		case <-told:
			c.sel.Flush(route.Interactive, time.Until(until))
		case <-time.After(goodbye):
		}
		c.sel.Close()
		for _, l := range c.lanes {
			_ = l.pc.Close()
			_ = l.tr.Close()
		}
	})
}

// Close ends the lease and joins what it started.
func (c *Conn) Close() error {
	c.end(tunnel.CauseTransportError)
	c.wg.Wait()
	c.rounds.wait()
	return nil
}
