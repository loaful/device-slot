package leaseconn

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/roomroute"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// wire is a UDP path between the two sides: a delay, and a switch that
// silently loses everything.
type wire struct {
	path  tunnel.PathKind
	delay time.Duration
	cut   atomic.Bool
	loss  atomic.Int64 // percent
	ends  [2]*wireEnd
}

type wireEnd struct {
	w    *wire
	peer *wireEnd
	cut  atomic.Bool // of what this end sends
	in   chan []byte
	done chan struct{}
	once sync.Once
}

func newWire(path tunnel.PathKind) *wire {
	w := &wire{path: path, delay: time.Millisecond}
	for i := range w.ends {
		w.ends[i] = &wireEnd{w: w, in: make(chan []byte, 4096), done: make(chan struct{})}
	}
	w.ends[0].peer, w.ends[1].peer = w.ends[1], w.ends[0]
	return w
}

func (e *wireEnd) Path() tunnel.PathKind { return e.w.path }

func (e *wireEnd) Send(b []byte) error {
	if e.w.cut.Load() || e.cut.Load() || mathrand.Int64N(100) < e.w.loss.Load() {
		return nil
	}
	b = bytes.Clone(b)
	time.AfterFunc(e.w.delay, func() {
		select {
		case e.peer.in <- b:
		default:
		}
	})
	return nil
}

// The wire has one way, which neither side can leave.
func (e *wireEnd) Ask(b []byte) error                 { return e.Send(b) }
func (e *wireEnd) Answer(_ route.Way, b []byte) error { return e.Send(b) }
func (e *wireEnd) Settle(route.Way) bool              { return true }
func (e *wireEnd) Seek()                              {}
func (e *wireEnd) Rebind() bool                       { return false }
func (e *wireEnd) Adopt(lend.UDPRoute) bool           { return false }

func (e *wireEnd) Read(b []byte) (int, route.Way, error) {
	select {
	case p := <-e.in:
		return copy(b, p), nil, nil
	case <-e.done:
		return 0, nil, net.ErrClosed
	}
}

func (e *wireEnd) Close() error {
	e.once.Do(func() { close(e.done) })
	return nil
}

func startBroker(t *testing.T) (string, *stallable) {
	t.Helper()
	srv, err := broker.NewServer(broker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.Close()
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	path := &stallable{Listener: ln, to: ts.Listener.Addr().String()}
	t.Cleanup(func() { path.stall.Store(false); _ = ln.Close() })
	go path.serve()
	return "http://" + ln.Addr().String() + "/slot", path
}

// stallable is the TCP path to the broker. While stall is set nothing passes.
// delay is one way of one side, connect what a new connection costs beside the
// round trips on it. Bytes in flight are not limited: the delay is no window.
// large is how late the first large packet of a connection to the broker comes,
// with all that follows it: TCP sends it four times before it is small enough.
type stallable struct {
	net.Listener
	to             string
	stall          atomic.Bool
	cut            atomic.Bool // connections end, new ones are refused
	delay, connect atomic.Int64
	large          atomic.Int64
}

func (s *stallable) serve() {
	for {
		in, err := s.Accept()
		if err != nil {
			return
		}
		go func() {
			time.Sleep(time.Duration(s.connect.Load()))
			out, err := net.Dial("tcp", s.to)
			if err != nil || s.cut.Load() {
				_ = in.Close()
				return
			}
			go s.pipe(out, in, true)
			s.pipe(in, out, false)
		}()
	}
}

type late struct {
	at time.Time
	b  []byte
}

func (s *stallable) pipe(dst, src net.Conn, up bool) {
	defer src.Close()
	q := make(chan late, 64)
	go func() {
		defer dst.Close()
		for l := range q {
			time.Sleep(time.Until(l.at))
			for s.stall.Load() {
				time.Sleep(5 * time.Millisecond)
			}
			if _, err := dst.Write(l.b); err != nil || s.cut.Load() {
				_ = src.Close()
				break
			}
		}
		for range q { // the reader ends with its connection
		}
	}()
	defer close(q)
	for {
		buf := make([]byte, 16<<10)
		n, err := src.Read(buf)
		if n > 0 {
			at := time.Now().Add(time.Duration(s.delay.Load()))
			if up && n > 1350 {
				up = false // the next ones are smaller
				at = at.Add(time.Duration(s.large.Load()))
			}
			q <- late{at, buf[:n]}
		}
		if err != nil {
			return
		}
	}
}

type pair struct {
	caller, host *Conn
	net          *stallable
}

// newPair prepares both sides of one lease. edit changes a side's config
// before it starts.
func newPair(t *testing.T, mode lend.TransportMode, edit func(*Config)) pair {
	t.Helper()
	url, path := startBroker(t)
	hostPub, hostKey, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerPub, callerKey, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	tk := &tunnel.Ticket{LeaseID: "lease-1", Fence: 7, HostPubKey: hostPub, CallerIDPub: callerPub}
	side := func(caller bool, key ed25519.PrivateKey) *Conn {
		cfg := Config{LeaseConfig: lend.LeaseConfig{Caller: caller, Transport: mode, Key: key, Secret: secret, LeaseTerms: lend.LeaseTerms{Ticket: tk}}}
		tr := relayproto.NewRoomTransport(nil, nil)
		t.Cleanup(tr.CloseIdleConnections)
		if cfg.Room, err = roomroute.New(url, tr, cfg.Secret, caller); err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(&cfg)
		}
		c, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	return pair{caller: side(true, callerKey), host: side(false, hostKey), net: path}
}

func (p pair) handshake(t *testing.T) (callerErr, hostErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hang)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.host.Handshake(ctx) }()
	callerErr = p.caller.Handshake(ctx)
	if callerErr != nil {
		cancel()
	}
	return callerErr, <-done
}

func (p pair) connect(t *testing.T) {
	t.Helper()
	if cerr, herr := p.handshake(t); cerr != nil || herr != nil {
		t.Fatalf("handshake: caller %v, host %v", cerr, herr)
	}
}

// everyLane makes the connections that a lease makes when it needs them.
func (p pair) everyLane(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hang)
	defer cancel()
	for _, k := range []route.Class{route.Picture, route.Bulk} {
		p.caller.Prepare(k)
		for _, c := range []*Conn{p.caller, p.host} {
			if _, err := c.made(ctx, k); err != nil {
				t.Fatalf("the %v connection: %v", k, err)
			}
		}
	}
}

func (p pair) add(t *testing.T, w *wire) {
	t.Helper()
	if err := p.caller.AddRoute(w.ends[0]); err != nil {
		t.Fatal(err)
	}
	if err := p.host.AddRoute(w.ends[1]); err != nil {
		t.Fatal(err)
	}
}

// hang is how long a test waits for what has to come. It only ends a test that
// would wait for ever: what is promised about time is said with promised.
const hang = time.Minute

// promised checks a bound on time. The race detector slows everything down, so
// that `make gate` measures the times in a run without it.
func promised(t *testing.T, what string, took, most time.Duration) {
	t.Helper()
	if took <= most {
		return
	}
	if raceDetector {
		t.Logf("%s took %v (promised %v)", what, took, most)
	} else {
		t.Errorf("%s took %v, want at most %v", what, took, most)
	}
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not within %v: %s", within, what)
}

// echo serves every stream the Caller opens until the lease ends.
func echo(c *Conn) {
	for {
		st, err := c.AcceptStream(context.Background())
		if err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(st, st)
			_ = st.CloseWrite()
		}()
	}
}

// One transfer goes on, byte for byte, while its direct route dies, the room
// carries it, and a new direct route takes over.
func TestStreamOutlivesEveryRoute(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportAuto, nil)
	first := newWire(tunnel.PathDirectLAN)
	p.add(t, first)
	p.connect(t)
	if got := p.host.Path(); got != tunnel.PathDirectLAN {
		t.Fatalf("host path = %q", got)
	}
	go echo(p.host)
	defer p.caller.Busy()()
	st, err := p.caller.OpenStream(t.Context(), route.Bulk)
	if err != nil {
		t.Fatal(err)
	}
	want, got := sha256.New(), sha256.New()
	stop := make(chan struct{})
	wrote := make(chan error, 1)
	go func() {
		buf := make([]byte, 16<<10)
		for {
			select {
			case <-stop:
				wrote <- st.CloseWrite()
				return
			default:
			}
			_, _ = rand.Read(buf)
			want.Write(buf)
			if _, err := st.Write(buf); err != nil {
				wrote <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	var moved atomic.Int64
	read := make(chan error, 1)
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := st.Read(buf)
			got.Write(buf[:n])
			moved.Add(int64(n))
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				read <- err
				return
			}
		}
	}()
	grows := func(what string) {
		t.Helper()
		from := moved.Load()
		eventually(t, what, hang, func() bool { return moved.Load() > from+256<<10 })
	}
	grows("bytes on the first route")
	first.cut.Store(true)
	eventually(t, "the room serves", hang, func() bool { return p.caller.Path() == tunnel.PathRelay })
	grows("bytes in the room")
	second := newWire(tunnel.PathDirectP2P)
	p.add(t, second)
	eventually(t, "the new route serves", hang, func() bool { return p.caller.Path() == tunnel.PathDirectP2P })
	grows("bytes on the second route")
	close(stop)
	for _, ch := range []chan error{wrote, read} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("the transfer broke: %v", err)
			}
		case <-time.After(hang):
			t.Fatal("the transfer did not finish")
		}
	}
	if !bytes.Equal(want.Sum(nil), got.Sum(nil)) {
		t.Fatal("the bytes changed on the way")
	}
	if s := p.caller.LinkStatus(); s.Reconnects != 1 || s.Switches != 1 || s.Epoch != 3 {
		t.Fatalf("status = %+v, want one outage, one switch, epoch 3", s)
	}
}

func TestWrongKeysNeverMakeALease(t *testing.T) {
	t.Parallel()
	_, other, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	for name, caller := range map[string]bool{"caller": true, "host": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPair(t, lend.TransportAuto, func(c *Config) {
				if c.Caller == caller {
					c.Key = other
				}
			})
			p.add(t, newWire(tunnel.PathDirectLAN))
			cerr, herr := p.handshake(t)
			if cerr == nil || herr == nil {
				t.Fatalf("caller %v, host %v", cerr, herr)
			}
			// Not a route that does not work: nobody tries another.
			wantBindingFailed(t, cerr)
		})
	}
}

// A ticket of an earlier fence makes no lease with a Host that granted anew.
func TestAStaleTicketMakesNoLease(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportAuto, func(c *Config) {
		if c.Caller {
			return
		}
		tk := *c.Ticket
		tk.Fence++
		c.Ticket = &tk
	})
	p.add(t, newWire(tunnel.PathDirectLAN))
	if cerr, herr := p.handshake(t); cerr == nil || herr == nil {
		t.Fatalf("caller %v, host %v", cerr, herr)
	}
}

func TestForcedModesRefuseOtherRoutes(t *testing.T) {
	t.Parallel()
	for mode, path := range map[lend.TransportMode]tunnel.PathKind{lend.TransportRelay: tunnel.PathDirectLAN, lend.TransportDirect: tunnel.PathTurnUDP} {
		p := newPair(t, mode, nil)
		w := newWire(path)
		if err := p.caller.AddRoute(w.ends[0]); err == nil {
			t.Fatalf("mode %v took a %s route", mode, path)
		}
		select {
		case <-w.ends[0].done:
		default:
			t.Fatalf("the refused %s route stayed open", path)
		}
	}
}

// Owner Stop: access ends first and the Caller still hears why.
func TestOwnerStopIsHeardAfterTheDataEnds(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportRelay, nil)
	p.connect(t)
	go echo(p.host)
	st, err := p.caller.OpenStream(t.Context(), route.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(st, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	heard := make(chan tunnel.TerminalNotice, 1)
	p.caller.OnTerminal(func(n tunnel.TerminalNotice) { heard <- n })
	begin := time.Now()
	_ = p.host.CloseDataLane()
	ctx, cancel := context.WithTimeout(t.Context(), hang)
	defer cancel()
	if err := p.host.SendTerminal(ctx, tunnel.CtlTypeOwnerRevoked, ""); err != nil {
		t.Fatalf("not confirmed: %v", err)
	}
	_ = p.host.Close()
	promised(t, "the stop", time.Since(begin), 500*time.Millisecond)
	if n := <-heard; n.Op != tunnel.CtlTypeOwnerRevoked || n.LeaseID != "lease-1" || n.Fence != 7 {
		t.Fatalf("notice = %+v", n)
	}
	if _, err := st.Read(make([]byte, 1)); err == nil {
		t.Fatal("the stream outlived the stop")
	}
	if _, err := p.caller.OpenStream(t.Context(), route.Interactive); err == nil {
		t.Fatal("a stream opened after the stop")
	}
	if got := p.caller.CloseReport().Cause; got != tunnel.CauseOwnerRevoked {
		t.Fatalf("cause = %q", got)
	}
}

// An Owner who stops once the Host has answered stops a lease that the Caller
// may hold already: it hears why, and not that the transport failed.
func TestAStopDuringTheCommitIsHeard(t *testing.T) {
	t.Parallel()
	for why, want := range map[envelope.Code]tunnel.CloseCause{
		envelope.CodePreempted:    tunnel.CauseOwnerRevoked,
		envelope.CodeLeaseExpired: tunnel.CauseExpired,
	} {
		t.Run(string(why), func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			asked := 0
			p := newPair(t, lend.TransportRelay, func(c *Config) {
				if c.Caller {
					c.CheckFence = func(string, uint64) error {
						if asked++; asked == 2 { // the Host has answered, and waits for the last word
							stop(envelope.New(why, "stopped"))
						}
						return nil
					}
				}
			})
			shook := make(chan error, 1)
			go func() { shook <- p.host.Handshake(ctx) }()
			if err := p.caller.Handshake(t.Context()); err != nil {
				t.Fatalf("the Caller has no lease: %v", err)
			}
			heard := make(chan tunnel.TerminalNotice, 1)
			p.caller.OnTerminal(func(n tunnel.TerminalNotice) { heard <- n })
			if err := <-shook; err == nil {
				t.Fatal("the Host made the lease after the stop")
			}
			select {
			case n := <-heard:
				if n.Op != tunnel.CtlTypeOwnerRevoked || n.Cause != want {
					t.Fatalf("notice = %+v", n)
				}
			case <-time.After(hang):
				t.Fatal("the Caller never heard of the stop")
			}
			if got := p.caller.CloseReport().Cause; got != want {
				t.Fatalf("cause = %q", got)
			}
		})
	}
}

// A Caller that leaves right after it answered still counts as having heard.
func TestLeavingConfirmsTheTerminalMessage(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportRelay, nil)
	p.connect(t)
	p.host.OnTerminal(func(tunnel.TerminalNotice) { _ = p.host.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), hang)
	defer cancel()
	begin := time.Now()
	if err := p.caller.SendTerminal(ctx, tunnel.CtlTypeCallerReleased, ""); err != nil {
		t.Fatalf("not confirmed: %v", err)
	}
	promised(t, "the confirmation", time.Since(begin), 2*time.Second)
	if got := p.host.CloseReport().Cause; got != tunnel.CauseCallerReleased {
		t.Fatalf("cause = %q", got)
	}
}

// Close joins a handshake that runs.
func TestCloseJoinsAHandshake(t *testing.T) {
	t.Parallel()
	began, release := make(chan struct{}), make(chan struct{})
	p := newPair(t, lend.TransportAuto, func(c *Config) {
		if c.Caller {
			c.CheckFence = func(string, uint64) error {
				close(began)
				<-release
				return nil
			}
		}
	})
	shook, closed := make(chan error, 1), make(chan struct{})
	go func() { shook <- p.caller.Handshake(context.Background()) }()
	<-began
	go func() { _ = p.caller.Close(); close(closed) }()
	<-p.caller.ctx.Done()
	select {
	case <-closed:
		t.Error("Close left a handshake behind")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-shook; err == nil {
		t.Error("a closed side made a lease")
	}
	<-closed
}

// A handshake that comes with Close or after it is joined or refused.
func TestCloseMeetsAHandshake(t *testing.T) {
	t.Parallel()
	for range 40 {
		p := newPair(t, lend.TransportAuto, nil)
		p.add(t, newWire(tunnel.PathDirectLAN))
		shook := make(chan error, 1)
		go func() { shook <- p.caller.Handshake(context.Background()) }()
		_ = p.caller.Close()
		if err := <-shook; err == nil {
			t.Fatal("a closed side made a lease")
		}
	}
}

func TestCloseDoesNotWaitForAStalledRoute(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportRelay, nil)
	p.connect(t)
	p.everyLane(t)
	go func() {
		for {
			st, err := p.caller.AcceptStream(context.Background())
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, st) }()
		}
	}()
	st, err := p.host.OpenStream(t.Context(), route.Bulk)
	if err != nil {
		t.Fatal(err)
	}
	var written atomic.Int64
	blocked := make(chan struct{})
	go func() {
		defer close(blocked)
		buf := make([]byte, 64<<10)
		for {
			n, err := st.Write(buf)
			written.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	eventually(t, "the transfer runs", hang, func() bool { return written.Load() > 4<<20 })
	p.net.stall.Store(true)
	// Every buffer on the way fills up.
	from, since := written.Load(), time.Now()
	eventually(t, "the writer is blocked", hang, func() bool {
		if n := written.Load(); n != from {
			from, since = n, time.Now()
		}
		return time.Since(since) > 400*time.Millisecond
	})
	begin := time.Now()
	closed := make(chan struct{})
	go func() { _ = p.host.Close(); close(closed) }()
	for what, ch := range map[string]chan struct{}{"Close": closed, "the writer": blocked} {
		select {
		case <-ch:
		case <-time.After(hang): // the route is stalled all the time
			t.Fatalf("%s waits for a stalled route", what)
		}
	}
	promised(t, "the close", time.Since(begin), 200*time.Millisecond)
}

// What a finished group holds arrives, although its sender has let go of it
// and most of it was not on the way yet.
func TestGroupsOfThePicture(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportAuto, nil)
	w := newWire(tunnel.PathDirectLAN)
	w.delay = 40 * time.Millisecond
	p.add(t, w)
	p.connect(t)
	p.everyLane(t)
	whole := make([]byte, 600<<10)
	_, _ = rand.Read(whole)
	next := func() ([]byte, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		g, err := p.caller.AcceptGroup(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		return io.ReadAll(g)
	}
	send := func(b []byte) tunnel.Group {
		g, err := p.host.OpenGroup(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.Write(b); err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := send(whole)
	_ = g.Finish()
	_ = g.Close()
	if b, err := next(); err != nil || !bytes.Equal(b, whole) {
		t.Fatalf("a finished group arrived as %d bytes, %v", len(b), err)
	}
	for name, end := range map[string]func(tunnel.Group){
		"closed":   func(g tunnel.Group) { _ = g.Close() },
		"canceled": func(g tunnel.Group) { _ = g.Finish(); g.Cancel() },
	} {
		// What it held is lost on the way, and nobody sends it again.
		w.cut.Store(true)
		end(send(whole[:20<<10]))
		w.cut.Store(false)
		if b, err := next(); err == nil {
			t.Fatalf("a %s group arrived whole (%d bytes)", name, len(b))
		}
	}
	p.host.mu.Lock()
	defer p.host.mu.Unlock()
	if n := len(p.host.streams); n != 0 {
		t.Fatalf("%d groups are still tracked", n)
	}
}

// Without a route a command waits, and fails after 15 s; what runs already
// goes on when the route is back.
func TestCommandWithoutARoute(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportDirect, nil)
	w := newWire(tunnel.PathDirectLAN)
	p.add(t, w)
	p.connect(t)
	received, reply := make(chan struct{}), make(chan struct{})
	go func() {
		st, err := p.host.AcceptStream(t.Context())
		if err != nil {
			return
		}
		defer st.Close()
		buf := make([]byte, len("slow"))
		if _, err := io.ReadFull(st, buf); err != nil {
			t.Error(err)
		}
		close(received)
		go echo(p.host)
		<-reply
		_, _ = st.Write(buf)
	}()
	defer p.caller.Busy()()
	say := func(st tunnel.Stream, word string) error {
		if _, err := st.Write([]byte(word)); err != nil {
			return err
		}
		buf := make([]byte, len(word))
		if _, err := io.ReadFull(st, buf); err != nil {
			return err
		}
		if string(buf) != word {
			t.Errorf("echo = %q", buf)
		}
		return nil
	}
	open := func() tunnel.Stream {
		st, err := p.caller.OpenStream(t.Context(), route.Interactive)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	// The peer has this one and has not answered it when the route dies: it
	// may be doing it, so the Caller must not call it undone.
	slow := make(chan error, 1)
	go func() { slow <- say(open(), "slow") }()
	<-received
	unused := open()
	time.Sleep(300 * time.Millisecond) // more than a round trip
	running := open()
	if err := say(running, "before"); err != nil {
		t.Fatal(err)
	}
	w.cut.Store(true)
	time.Sleep(100 * time.Millisecond) // what was under way has arrived
	cut := time.Now()
	early := make(chan error, 1)
	go func() { early <- say(open(), "too early") }()
	// Opened while the route worked, but the request itself came too late.
	first := make(chan error, 1)
	go func() { first <- say(unused, "too early") }()
	time.Sleep(6 * time.Second)
	waiting := make(chan error, 1)
	go func() { waiting <- say(open(), "waits") }()
	err := <-early
	if d := time.Since(cut); err == nil || envelope.As(err).Code != envelope.CodeSlotOffline || d < 14900*time.Millisecond || d > 16*time.Second {
		t.Fatalf("the early command ended after %v with %v", d, err)
	}
	select {
	case err := <-first:
		if err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
			t.Fatalf("the command on the unused stream: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the command on the unused stream still waits")
	}
	w.cut.Store(false)
	if err := <-waiting; err != nil {
		t.Fatalf("the waiting command: %v", err)
	}
	if err := say(running, "after"); err != nil {
		t.Fatalf("the running stream: %v", err)
	}
	close(reply)
	if err := <-slow; err != nil {
		t.Fatalf("the command the peer had received: %v", err)
	}
}

// fakeICE pairs the rounds of both sides by the credentials in their waves.
type fakeICE struct {
	mu    sync.Mutex
	wires []*wire
	runs  [2]int
	size  int
}

func (f *fakeICE) round(caller bool) lend.RoundFunc {
	side := 1
	if caller {
		side = 0
	}
	return func(ctx context.Context, r lend.RoundRequest) (lend.UDPRoute, *tunnel.PathAttribution, error) {
		f.mu.Lock()
		f.runs[side]++
		f.mu.Unlock()
		sent := make(chan error, 1)
		go func() {
			for wave := range 2 {
				w := lend.PathCandidates{Attempt: 1, Ufrag: "u", Pwd: "p", Complete: wave == 1}
				for range 6 {
					w.Candidates = append(w.Candidates, string(bytes.Repeat([]byte{'c'}, f.size)))
				}
				if err := r.Send(ctx, w); err != nil {
					sent <- err
					return
				}
			}
			sent <- nil
		}()
		for wave := range 2 {
			select {
			case w := <-r.Remote:
				if w.Complete != (wave == 1) || len(w.Candidates) != 6 || len(w.Candidates[0]) != f.size {
					return nil, nil, errors.New("the wave changed on the way")
				}
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		if err := <-sent; err != nil {
			return nil, nil, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		n := min(f.runs[0], f.runs[1])
		for len(f.wires) < n {
			f.wires = append(f.wires, newWire(tunnel.PathDirectP2P))
		}
		return f.wires[n-1].ends[side], nil, nil
	}
}

// Either side's new address leads to a new direct route, its candidates
// carried by the lease itself.
func TestNewAddressMakesANewRoute(t *testing.T) {
	t.Parallel()
	for name, caller := range map[string]bool{"caller": true, "host": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ice := &fakeICE{size: 200}
			var address atomic.Value
			address.Store("a")
			p := newPair(t, lend.TransportAuto, func(c *Config) {
				c.Round = ice.round(c.Caller)
				c.Addresses = func() string { return "x" }
				if c.Caller == caller {
					c.Addresses = func() string { return address.Load().(string) }
				}
			})
			old := newWire(tunnel.PathDirectLAN)
			p.add(t, old)
			p.connect(t)
			defer p.caller.Busy()()
			old.cut.Store(true)
			address.Store("b")
			eventually(t, "a new direct route serves both", 8*time.Second, func() bool {
				return p.caller.Path() == tunnel.PathDirectP2P && p.host.Path() == tunnel.PathDirectP2P
			})
			ice.mu.Lock()
			defer ice.mu.Unlock()
			if ice.runs != [2]int{1, 1} {
				t.Fatalf("rounds = %v, want one on each side", ice.runs)
			}
		})
	}
}
