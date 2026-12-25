package leaseconn

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	codeDone  quic.StreamErrorCode = 0
	codeStale quic.StreamErrorCode = 1 // a picture group nobody needs any more
	codeEnded quic.StreamErrorCode = 2 // the lease's access ended
)

// counters are the payload bytes of the lease, over all its streams.
type counters struct{ tx, rx atomic.Uint64 }

// stream is a native QUIC stream as a FenceGuard gates it.
type stream struct {
	*quic.Stream
	n *counters

	mu    sync.Mutex
	until time.Time     // the write deadline
	moved chan struct{} // closed when until changes
}

func (s *stream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	s.n.rx.Add(uint64(n))
	return n, publicError(err)
}

func (s *stream) Write(p []byte) (int, error) {
	n, err := s.Stream.Write(p)
	s.n.tx.Add(uint64(n))
	return n, publicError(err)
}

func (s *stream) CloseWrite() error { return s.Stream.Close() }

func (s *stream) SetDeadline(t time.Time) error {
	s.moveDeadline(t)
	return s.Stream.SetDeadline(t)
}

func (s *stream) SetWriteDeadline(t time.Time) error {
	s.moveDeadline(t)
	return s.Stream.SetWriteDeadline(t)
}

func (s *stream) moveDeadline(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.until = t
	if s.moved != nil {
		close(s.moved)
		s.moved = nil
	}
}

// pause holds a writer back for d, and no longer than a Write would block: it
// ends with the write side and at the write deadline, also one set meanwhile.
// So a peer that slows bulk down holds up nobody who closes the stream, and
// CloseDataLane, which aborts every stream, ends every pause.
func (s *stream) pause(d time.Duration, freed <-chan struct{}) {
	for end := time.Now().Add(d); ; {
		s.mu.Lock()
		if s.moved == nil {
			s.moved = make(chan struct{})
		}
		moved, left := s.moved, time.Until(end)
		if !s.until.IsZero() {
			left = min(left, time.Until(s.until))
		}
		s.mu.Unlock()
		if left <= 0 {
			return
		}
		select {
		case <-moved:
		case <-time.After(left):
			return
		case <-s.Context().Done():
			return
		case <-freed:
			return
		}
	}
}

// Close ends both directions; what was written still arrives. A Write blocked
// on flow control is expired first: quic-go does not wake a writer when Close
// queues the FIN. The peer may have closed before: quic-go then calls this
// stream canceled, which is no failure of whoever closes it second.
func (s *stream) Close() error {
	_ = s.SetWriteDeadline(time.Unix(1, 0))
	s.CancelRead(codeDone)
	_ = s.Stream.Close()
	return nil
}

// abort ends both directions and forgets what was written and not delivered.
func (s *stream) abort() {
	s.CancelRead(codeEnded)
	s.CancelWrite(codeEnded)
}

// publicError strips the reason text a peer supplied from QUIC errors.
func publicError(err error) error {
	var app *quic.ApplicationError
	if errors.As(err, &app) {
		return &quic.ApplicationError{Remote: app.Remote, ErrorCode: app.ErrorCode}
	}
	var tr *quic.TransportError
	if errors.As(err, &tr) && (tr.Remote || tr.ErrorMessage != "") {
		return &quic.TransportError{Remote: tr.Remote, FrameType: tr.FrameType, ErrorCode: tr.ErrorCode}
	}
	return err
}

// guard gates raw and remembers it until it closes, so that CloseDataLane can
// abort it.
func (c *Conn) guard(raw abortable, class route.Class, opened bool) (*guarded, error) {
	g := &guarded{FenceGuard: tunnel.NewFenceGuard(raw, c.guardConfig()), raw: raw, c: c, class: class, opened: opened}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dataClosed {
		raw.abort()
		return nil, io.EOF
	}
	c.streams[g] = struct{}{}
	return g, nil
}

type abortable interface {
	tunnel.GuardedRaw
	abort()
}

type guarded struct {
	*tunnel.FenceGuard
	raw      abortable
	c        *Conn
	class    route.Class
	opened   bool         // by this side, and so counted
	asked    atomic.Int64 // when it first wrote, in Unix nanoseconds, or 0
	answered atomic.Bool  // the peer sent something
	unrouted atomic.Bool  // given up by giveUpUnrouted
	gone     atomic.Bool
}

func (g *guarded) Read(p []byte) (int, error) {
	n, err := g.FenceGuard.Read(p)
	if n > 0 {
		g.answered.Store(true)
	}
	return n, g.why(err)
}

func (g *guarded) Write(p []byte) (int, error) {
	if g.asked.Load() == 0 {
		g.asked.CompareAndSwap(0, time.Now().UnixNano())
	}
	if g.class != route.Bulk {
		n, err := g.FenceGuard.Write(p)
		return n, g.why(err)
	}
	// The guard checks the fence after each wait.
	for n := 0; ; {
		part := p[n:min(len(p), n+bulkChunk)]
		g.c.awaitBulk(g.raw.(*stream), len(part))
		m, err := g.FenceGuard.Write(part)
		if n += m; err != nil || n == len(p) {
			return n, g.why(err)
		}
	}
}

func unrouted() error {
	return envelope.New(envelope.CodeSlotOffline, "no route to the lender for %d s; a request that was just being sent may have arrived", int(openWait/time.Second))
}

func (g *guarded) why(err error) error {
	if err != nil && g.unrouted.Load() {
		return unrouted()
	}
	return err
}

// giveUpUnrouted ends what was asked while no route worked and got no answer
// within openWait: a command waits that long and no longer. When packets of
// its connection still arrived a round trip after a stream first wrote, the
// peer may have the request and be running it, so that one outlives the
// outage, like everything the peer has answered.
func (c *Conn) giveUpUnrouted() {
	if c.sel.Unheard() < openWait {
		return
	}
	now, rtt := time.Now().UnixNano(), int64(c.sel.RTT())
	c.mu.Lock()
	var late []*guarded
	for g := range c.streams {
		asked := g.asked.Load()
		if g.opened && !g.answered.Load() && asked != 0 && now-asked > int64(openWait) && asked > c.heard[g.class].Load()-rtt {
			late = append(late, g)
		}
	}
	c.mu.Unlock()
	for _, g := range late {
		g.unrouted.Store(true)
		g.raw.abort()
		_ = g.Close()
	}
}

func (g *guarded) Close() error {
	if !g.gone.Swap(true) {
		g.c.mu.Lock()
		delete(g.c.streams, g)
		g.c.mu.Unlock()
		if g.opened {
			g.c.open.Add(-1)
		}
		if _, ok := g.raw.(*groupRaw); ok { // the peer may open other streams there
			g.c.pace.shown(-1)
		}
	}
	return g.FenceGuard.Close()
}

// OpenStream opens a bidirectional stream on the connection of class. Nothing
// is sent before the first Write, so an open travels with its first bytes, and
// it needs no route: what is written goes out when there is one. Without any
// for openWait, a stream the peer has not answered fails. The first bulk stream
// waits for its connection, a round trip.
func (c *Conn) OpenStream(ctx context.Context, class route.Class) (tunnel.Stream, error) {
	select {
	case <-c.done:
		return nil, io.EOF
	default:
	}
	if c.open.Add(1) > maxStreams {
		c.open.Add(-1)
		return nil, envelope.New(envelope.CodeResourceLocked, "max concurrent streams (%d) reached on this lease", maxStreams)
	}
	limited, cancel := context.WithTimeout(ctx, openWait)
	defer cancel()
	var st *quic.Stream
	q, err := c.made(limited, class)
	if err == nil {
		st, err = q.OpenStreamSync(limited)
	} else if ctx.Err() == nil && limited.Err() != nil {
		err = unrouted()
	}
	if err == nil {
		var g *guarded
		if g, err = c.guard(&stream{Stream: st, n: &c.bytes}, class, true); err == nil {
			c.streamsOpened.Add(1)
			return g, nil
		}
	}
	c.open.Add(-1)
	select {
	case <-c.done:
		return nil, io.EOF
	default:
	}
	return nil, publicError(err)
}

// AcceptStream returns the next stream the peer opened, on any connection.
func (c *Conn) AcceptStream(ctx context.Context) (tunnel.Stream, error) {
	select {
	case st := <-c.accepted:
		return st, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, io.EOF
	}
}

func (c *Conn) acceptLoop(class route.Class) {
	q := c.lanes[class].conn.Load()
	for {
		st, err := q.AcceptStream(context.Background())
		if err != nil {
			c.connEnded(err)
			return
		}
		g, err := c.guard(&stream{Stream: st, n: &c.bytes}, class, false)
		if err != nil {
			continue
		}
		select {
		case c.accepted <- g:
		case <-c.done:
			_ = g.Close()
			return
		}
	}
}

// group is one group of the picture: a keyframe and what follows it, on a
// one-way stream of its own. Finish ends one that was written completely, and
// what it holds still arrives. Close gives an unfinished one up, on either
// side: what has not arrived is not sent again. Cancel gives up a finished
// one, too.
type group struct {
	*guarded
	raw *groupRaw
}

func (g *group) Finish() error {
	err := g.CloseWrite()
	g.raw.finished.Store(true)
	_ = g.Close()
	return err
}

func (g *group) Cancel() {
	g.raw.abort()
	_ = g.Close()
}

type groupRaw struct {
	n        *counters
	w        *quic.SendStream
	r        *quic.ReceiveStream
	finished atomic.Bool
}

func (g *groupRaw) Write(p []byte) (int, error) {
	n, err := g.w.Write(p)
	g.n.tx.Add(uint64(n))
	return n, publicError(err)
}

func (g *groupRaw) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	g.n.rx.Add(uint64(n))
	return n, publicError(err)
}

func (g *groupRaw) CloseWrite() error { return g.w.Close() }

func (g *groupRaw) SetDeadline(t time.Time) error {
	if g.w != nil {
		return g.w.SetWriteDeadline(t)
	}
	return g.r.SetReadDeadline(t)
}

func (g *groupRaw) abort() {
	if g.w != nil {
		g.w.CancelWrite(codeStale)
	} else {
		g.r.CancelRead(codeStale)
	}
}

func (g *groupRaw) Close() error {
	if !g.finished.Load() {
		g.abort()
	}
	return nil
}

func (c *Conn) newGroup(raw *groupRaw) (tunnel.Group, error) {
	g, err := c.guard(raw, route.Picture, false)
	if err != nil {
		return nil, err
	}
	c.pace.shown(1)
	return &group{guarded: g, raw: raw}, nil
}

// OpenGroup begins a group (Host).
func (c *Conn) OpenGroup(ctx context.Context) (tunnel.Group, error) {
	q, err := c.made(ctx, route.Picture)
	if err != nil {
		return nil, err
	}
	w, err := q.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, publicError(err)
	}
	return c.newGroup(&groupRaw{n: &c.bytes, w: w})
}

// AcceptGroup returns the next group that arrives (Caller).
func (c *Conn) AcceptGroup(ctx context.Context) (tunnel.Group, error) {
	q, err := c.made(ctx, route.Picture)
	if err != nil {
		return nil, err
	}
	r, err := q.AcceptUniStream(ctx)
	if err != nil {
		return nil, publicError(err)
	}
	return c.newGroup(&groupRaw{n: &c.bytes, r: r})
}
