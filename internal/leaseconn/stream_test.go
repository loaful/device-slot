package leaseconn

import (
	"context"
	"crypto/tls"
	"errors"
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

// A confirmation is worth nothing on other connections, even of the same
// ticket and keys, nor when one of the three was exchanged, nor from the side
// that receives it.
func TestAConfirmationHoldsForItsThreeConnections(t *testing.T) {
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
	for _, k := range []route.Class{route.Picture, route.Bulk} {
		own := a.host.lanes[k].conn.Load()
		a.host.lanes[k].conn.Store(b.host.lanes[k].conn.Load())
		_, err = a.host.checkHello(hello, 'c')
		a.host.lanes[k].conn.Store(own)
		wantBindingFailed(t, err)
	}
}

// The three connections alone are no lease: the first stream has to confirm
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
			if err := liar.connect(ctx); err != nil {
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
