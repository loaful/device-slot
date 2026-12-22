package relayproto

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type countingConn struct {
	net.Conn
	closed *atomic.Int32
}

func (c countingConn) Close() error { c.closed.Add(1); return c.Conn.Close() }

func tlsServer(t *testing.T) (addr string, cfg *tls.Config) {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String(), &tls.Config{RootCAs: ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"}
}

func realDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// A connect whose packets were lost never answers. The dial must come back
// one hedge later, not after the caller's whole budget.
func TestBrokerDialHedgesASilentConnect(t *testing.T) {
	addr, cfg := tlsServer(t)
	var dials atomic.Int32
	d := newBrokerDialer(cfg, func(ctx context.Context, network, a string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return realDial(ctx, network, a)
	})
	d.hedgeDelay = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	conn, err := d.dialTLS(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("dial took %v with one silent attempt", took)
	}
}

func TestBrokerDialReportsARefusalAtOnce(t *testing.T) {
	refused := errors.New("refused")
	d := newBrokerDialer(&tls.Config{}, func(context.Context, string, string) (net.Conn, error) { return nil, refused })
	start := time.Now()
	if _, err := d.dialTLS(context.Background(), "tcp", "127.0.0.1:1"); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if took := time.Since(start); took > brokerHedgeDelay/2 {
		t.Fatalf("a refusal took %v", took)
	}
}

func waitSpare(t *testing.T, d *brokerDialer, addr string, want bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		d.mu.Lock()
		have := d.spares[addr] != nil
		d.mu.Unlock()
		if have == want {
			return
		}
	}
	t.Fatalf("spare present = %v never became %v", !want, want)
}

// The second lane of a sequence takes the spare: it waits for no connect.
func TestBrokerDialUsesTheSpareForTheNextLane(t *testing.T) {
	addr, cfg := tlsServer(t)
	const rtt = 200 * time.Millisecond
	d := newBrokerDialer(cfg, func(ctx context.Context, network, a string) (net.Conn, error) {
		time.Sleep(rtt)
		return realDial(ctx, network, a)
	})
	first, err := d.dialTLS(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	waitSpare(t, d, addr, true)
	start := time.Now()
	second, err := d.dialTLS(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if took := time.Since(start); took > rtt/2 {
		t.Fatalf("the next lane took %v, want the spare at once", took)
	}
	if _, err := second.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if n, err := second.Read(make([]byte, 64)); n == 0 {
		t.Fatalf("the spare is not usable: %v", err)
	}
}

func TestBrokerDialClosesAnUnusedSpare(t *testing.T) {
	addr, cfg := tlsServer(t)
	var closed atomic.Int32
	d := newBrokerDialer(cfg, func(ctx context.Context, network, a string) (net.Conn, error) {
		c, err := realDial(ctx, network, a)
		if err != nil {
			return nil, err
		}
		return countingConn{c, &closed}, nil
	})
	d.spareTTL = 100 * time.Millisecond
	conn, err := d.dialTLS(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitSpare(t, d, addr, true)
	waitSpare(t, d, addr, false)
	for end := time.Now().Add(2 * time.Second); closed.Load() == 0; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the expired spare was never closed")
		}
	}
}
