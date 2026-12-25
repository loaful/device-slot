package leaseconn

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// The reason a peer gives for closing a connection is its own text: nobody
// here gets to read it.
func TestThePeersReasonIsNotRepeated(t *testing.T) {
	t.Parallel()
	const text = "PEER-TEXT-198.51.100.1"
	p := newPair(t, lend.TransportDirect, nil)
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	p.everyLane(t)
	st, err := p.caller.OpenStream(t.Context(), route.Bulk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	_ = p.host.lanes[route.Bulk].conn.Load().CloseWithError(9, text)
	if _, err = st.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), text) {
		t.Errorf("read: %v, want an error without the peer's text", err)
	}
	for _, err := range []error{
		&quic.ApplicationError{Remote: true, ErrorCode: 9, ErrorMessage: text},
		&quic.TransportError{Remote: true, ErrorCode: 9, ErrorMessage: text},
	} {
		if got := publicError(err); got == nil || strings.Contains(got.Error(), text) {
			t.Errorf("publicError(%T) = %v", err, got)
		}
	}
}

func TestEveryConnectionIsAFreshTLS13Session(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportDirect, nil)
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	p.everyLane(t)
	for _, c := range []*Conn{p.caller, p.host} {
		for i, l := range c.lanes {
			cs := l.conn.Load().ConnectionState()
			if cs.TLS.Version != tls.VersionTLS13 || cs.TLS.DidResume || cs.Used0RTT || len(cs.TLS.PeerCertificates) != 1 || cs.TLS.NegotiatedProtocol != alpns[i] {
				t.Errorf("connection %v: version %x, resumed %t, 0-RTT %t, %d certificates, ALPN %q", route.Class(i),
					cs.TLS.Version, cs.TLS.DidResume, cs.Used0RTT, len(cs.TLS.PeerCertificates), cs.TLS.NegotiatedProtocol)
			}
		}
	}
}

func wantBindingFailed(t *testing.T, err error) {
	t.Helper()
	if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Errorf("err = %v, want %s", err, envelope.CodeApprovalBindingFailed)
	}
}

// A confirmation is worth nothing on another connection, even of the same
// ticket and keys, nor from the side that receives it.
func TestAConfirmationHoldsForItsConnection(t *testing.T) {
	t.Parallel()
	a := newPair(t, lend.TransportDirect, nil)
	callerCfg, hostCfg := a.caller.cfg, a.host.cfg
	b := newPair(t, lend.TransportDirect, func(c *Config) {
		from := hostCfg
		if c.Caller {
			from = callerCfg
		}
		c.Ticket, c.Key, c.Secret = from.Ticket, from.Key, from.Secret
	})
	for _, p := range []pair{a, b} {
		p.add(t, newWire(tunnel.PathDirectLAN))
		p.connect(t)
	}
	hello, err := a.caller.hello('c', tunnel.PathDirectLAN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.host.checkHello(hello, 'c'); err != nil {
		t.Fatalf("its own Host refuses it: %v", err)
	}
	_, err = b.host.checkHello(hello, 'c')
	wantBindingFailed(t, err)
	_, err = a.host.checkHello(hello, 'h')
	wantBindingFailed(t, err)
}

// A picture or bulk connection belongs to the lease whose interactive
// connection its two ends share. One of another lease is refused by both sides,
// even of the same ticket, keys and route secret, and so is one for another
// class, one without a proof, and one whose proof is the other side's.
func TestALaterConnectionBelongsToItsLease(t *testing.T) {
	t.Parallel()
	a := newPair(t, lend.TransportDirect, nil)
	callerCfg, hostCfg := a.caller.cfg, a.host.cfg
	b := newPair(t, lend.TransportDirect, func(c *Config) {
		from := hostCfg
		if c.Caller {
			from = callerCfg
		}
		c.Ticket, c.Key, c.Secret = from.Ticket, from.Key, from.Secret
	})
	for _, p := range []pair{a, b} {
		p.add(t, newWire(tunnel.PathDirectLAN))
		p.connect(t)
	}
	proof := func(c *Conn, k route.Class) lend.ConnProof {
		p, err := c.proof(k)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	host, own := proof(a.host, route.Picture), proof(a.caller, route.Picture)
	ln, err := net.Listen("tcp4", "127.0.0.1:0") // net.Pipe has no buffer: two alerts would wait for each other
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for name, tc := range map[string]struct {
		caller lend.ConnProof
		ok     bool
	}{
		"its own":           {own, true},
		"of another lease":  {proof(b.caller, route.Picture), false},
		"for another class": {proof(a.caller, route.Bulk), false},
		"none":              {lend.ConnProof{}, false},
		"the peer's":        {host, false},
		"accepts anything the host shows, shows another's": {lend.ConnProof{Own: proof(b.caller, route.Picture).Own, Peer: own.Peer}, false},
		"shows its own, refuses the host's":                {lend.ConnProof{Own: own.Own, Peer: proof(b.caller, route.Picture).Peer}, false},
	} {
		srv, err := lend.PinnedServerTLS(a.host.cfg.Key, a.host.cfg.PeerKey, time.Now(), alpns[route.Picture], host)
		if err != nil {
			t.Fatal(err)
		}
		cli, err := lend.PinnedClientTLS(a.caller.cfg.Key, a.caller.cfg.PeerKey, time.Now(), alpns[route.Picture], tc.caller)
		if err != nil {
			t.Fatal(err)
		}
		c2, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c1, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			err := tls.Server(c1, srv).Handshake()
			_ = c1.Close()
			done <- err
		}()
		cerr := tls.Client(c2, cli).Handshake()
		_ = c2.Close()
		if serr := <-done; (cerr == nil && serr == nil) != tc.ok {
			t.Errorf("%s: caller %v, host %v, want a connection: %v", name, cerr, serr, tc.ok)
		}
	}
}

// Whoever brings a connection that is not the lease's gets none, and the lease
// takes no stream from it.
func TestAForeignLaterConnectionEndsTheLease(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportDirect, nil)
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	foreign, err := lend.PinnedClientTLS(p.caller.cfg.Key, p.caller.cfg.PeerKey, time.Now(), alpns[route.Bulk], lend.ConnProof{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	q, err := p.caller.lanes[route.Bulk].tr.Dial(ctx, laneAddr{route.Bulk}, foreign, p.caller.quicConfig(route.Bulk))
	if err == nil {
		_, _ = q.OpenStream()
		<-q.Context().Done()
	}
	if p.host.lanes[route.Bulk].conn.Load() != nil {
		t.Error("the Host took a connection without a proof")
	}
	// Its own is still welcome.
	go echo(p.host)
	st, err := p.caller.OpenStream(ctx, route.Bulk)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
}

// A route that dies while a later connection is made ends neither it nor the
// lease, whichever word of the handshake is lost with it.
func TestALaterConnectionOutlivesItsRoute(t *testing.T) {
	t.Parallel()
	const delay = 100 * time.Millisecond
	for name, tc := range map[string]struct {
		at  time.Duration // after the Caller's first word
		cut func(w *wire, on bool)
	}{
		"both ways":           {0, func(w *wire, on bool) { w.cut.Store(on) }},
		"the Host's answer":   {delay / 2, func(w *wire, on bool) { w.ends[1].cut.Store(on) }},
		"the Caller's answer": {delay * 3 / 2, func(w *wire, on bool) { w.ends[0].cut.Store(on) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPair(t, lend.TransportDirect, nil)
			w := newWire(tunnel.PathDirectLAN)
			w.delay = delay
			p.add(t, w)
			p.connect(t)
			go echo(p.host)
			if tc.at == 0 {
				tc.cut(w, true)
			}
			p.caller.Prepare(route.Bulk)
			time.Sleep(tc.at)
			tc.cut(w, true)
			time.Sleep(laneLimit + 2*time.Second)
			tc.cut(w, false)
			st, err := p.caller.OpenStream(t.Context(), route.Bulk)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := st.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			_ = st.SetDeadline(time.Now().Add(hang))
			if _, err := io.ReadFull(st, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			select {
			case <-p.caller.Done():
				t.Error("the lease ended")
			default:
			}
		})
	}
}

// The connection alone is no lease: the first stream has to confirm
// it, and a peer that sends something else, or leaves, gets none.
func TestConnectionsWithoutAConfirmationAreNoLease(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		callerLies bool
		say        string
	}{
		"data instead of a hello":      {true, "\x00\x00\x00\x05hello"},
		"nothing instead of a hello":   {true, ""},
		"data instead of an answer":    {false, "\x00\x00\x00\x05hello"},
		"nothing instead of an answer": {false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPair(t, lend.TransportDirect, nil)
			p.add(t, newWire(tunnel.PathDirectLAN))
			liar, honest := p.host, p.caller
			if c.callerLies {
				liar, honest = honest, liar
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- honest.Handshake(ctx) }()
			if err := liar.connectLane(ctx, route.Interactive); err != nil {
				t.Fatal(err)
			}
			var st *quic.Stream
			var err error
			if q := liar.lanes[route.Interactive].conn.Load(); c.callerLies {
				st, err = q.OpenStreamSync(ctx)
			} else {
				st, err = q.AcceptStream(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Write([]byte(c.say)); err != nil {
				t.Fatal(err)
			}
			_ = st.Close()
			err = <-done
			if err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("handshake: %v, want a refusal at once", err)
			}
			if _, err := honest.OpenStream(t.Context(), route.Interactive); err == nil {
				t.Error("a stream opened without a lease")
			}
		})
	}
}

// Close does not wait for a peer that reads nothing, and the writer that does
// is let go.
func TestCloseFreesABlockedWriter(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportDirect, nil)
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	st, err := p.caller.OpenStream(t.Context(), route.Bulk)
	if err != nil {
		t.Fatal(err)
	}
	wrote, ended := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		buf := make([]byte, 64<<10)
		for {
			if _, err := st.Write(buf); err != nil {
				ended <- err
				return
			}
			select {
			case wrote <- struct{}{}:
			default:
			}
		}
	}()
	for blocked := false; !blocked; {
		select {
		case <-wrote:
		case <-time.After(500 * time.Millisecond):
			blocked = true
		}
	}
	begin := time.Now()
	_ = st.Close()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the writer is still blocked")
	}
	if d := time.Since(begin); d > 500*time.Millisecond {
		t.Errorf("close took %v", d)
	}
}
