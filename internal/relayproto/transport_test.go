package relayproto

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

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
	d := &brokerDialer{cfg: cfg, hedgeDelay: 50 * time.Millisecond, dial: func(ctx context.Context, network, a string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return realDial(ctx, network, a)
	}}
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

// A path that was silent for longer than every retry of TCP is met by an
// attempt that began after it came back, whenever that is; the first attempt
// is never given up, for a path that is only slow.
func TestBrokerDialMeetsAPathThatComesBackLate(t *testing.T) {
	addr, cfg := tlsServer(t)
	const delay = 20 * time.Millisecond
	back := time.Now().Add(15 * delay)
	var live, most atomic.Int32
	var began atomic.Int64 // attempts
	var firstGone atomic.Bool
	d := &brokerDialer{cfg: cfg, hedgeDelay: delay, dial: func(ctx context.Context, network, a string) (net.Conn, error) {
		first := began.Add(1) == 1
		if n := live.Add(1); n > most.Load() {
			most.Store(n)
		}
		defer live.Add(-1)
		if time.Now().Before(back) {
			<-ctx.Done()
			if first && time.Now().Before(back) {
				firstGone.Store(true)
			}
			return nil, ctx.Err()
		}
		return realDial(ctx, network, a)
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := d.dialTLS(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if late := time.Since(back); late > time.Second {
		t.Fatalf("connected %v after the path came back", late)
	}
	if firstGone.Load() {
		t.Fatal("the first attempt was given up")
	}
	if n := most.Load(); n > brokerHedgeMax+1 { // one may still be returning
		t.Fatalf("%d attempts at a time", n)
	}
}

func TestBrokerDialReportsARefusalAtOnce(t *testing.T) {
	refused := errors.New("refused")
	d := &brokerDialer{cfg: &tls.Config{}, hedgeDelay: brokerHedgeDelay, dial: func(context.Context, string, string) (net.Conn, error) { return nil, refused }}
	start := time.Now()
	if _, err := d.dialTLS(context.Background(), "tcp", "127.0.0.1:1"); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if took := time.Since(start); took > brokerHedgeDelay/2 {
		t.Fatalf("a refusal took %v", took)
	}
}

// A connection nobody uses any more is closed, not kept: a lease on a direct
// route has none to the broker.
func TestBrokerTransportKeepsNoConnection(t *testing.T) {
	var open atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	ts.StartTLS()
	defer ts.Close()
	cfg := &tls.Config{RootCAs: ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"}
	for _, tr := range []*Transport{NewBrokerTransport(cfg), NewRoomTransport(cfg, nil)} {
		resp, err := (&http.Client{Transport: tr}).Get(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		time.Sleep(brokerHedgeDelay / 4)
		if n := open.Load(); n != 0 {
			t.Fatalf("%d connections stay open after the answer", n)
		}
	}
}

// The connect of a request that was given up ends with it, in the clear and with
// TLS, also when the request waits for a connection made ahead: none is made
// again, and none reaches the broker later.
func TestAGivenUpRequestGivesUpItsConnect(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		for _, ahead := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, %d ahead", scheme, ahead), func(t *testing.T) {
				t.Parallel()
				begun, ended := make(chan struct{}, 9), make(chan struct{}, 9)
				tr := NewRoomTransport(nil, func(ctx context.Context, _, _ string) (net.Conn, error) {
					begun <- struct{}{}
					<-ctx.Done() // a path that is silent for as long as somebody waits
					ended <- struct{}{}
					return nil, ctx.Err()
				})
				url := scheme + "://127.0.0.1:1"
				if ahead > 0 {
					var drop func()
					tr, drop = ConnectAhead(tr, url, ahead)
					defer drop()
				}
				ctx, cancel := context.WithCancel(t.Context())
				answer := make(chan error, 1)
				go func() {
					req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
					_, err := tr.RoundTrip(req)
					answer <- err
				}()
				<-begun
				time.Sleep(20 * time.Millisecond) // the request waits for it
				cancel()
				if err := <-answer; !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want the request's end", err)
				}
				select {
				case <-ended:
				case <-time.After(brokerHedgeDelay / 2):
					t.Fatal("the connect goes on without its request")
				}
				select {
				case <-begun:
					t.Fatal("another connect for a request that was given up")
				case <-time.After(brokerHedgeDelay * 3 / 2):
				}
			})
		}
	}
}

// One connection that is cut during TLS costs a new one, not the dial. A
// certificate that does not hold is no accident.
func TestBrokerDialMakesACutConnectionAgain(t *testing.T) {
	addr, cfg := tlsServer(t)
	cutter, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer cutter.Close()
	go func() {
		for {
			c, err := cutter.Accept()
			if err != nil {
				return
			}
			_, _ = c.Read(make([]byte, 1))
			_ = c.Close()
		}
	}()
	var dials atomic.Int32
	cut := func(ctx context.Context, network, a string) (net.Conn, error) {
		if dials.Add(1) <= 2 {
			a = cutter.Addr().String()
		}
		return realDial(ctx, network, a)
	}
	start := time.Now()
	conn, err := (&brokerDialer{cfg: cfg, hedgeDelay: brokerHedgeDelay, dial: cut}).dialTLS(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if n, took := dials.Load(), time.Since(start); n != 3 || took > brokerHedgeDelay {
		t.Errorf("%d connections in %v, want 3 at once", n, took)
	}

	dials.Store(2)
	if _, err := (&brokerDialer{cfg: &tls.Config{ServerName: "example.com"}, hedgeDelay: brokerHedgeDelay, dial: cut}).dialTLS(t.Context(), "tcp", addr); err == nil {
		t.Fatal("a certificate of nobody was taken")
	}
	if n := dials.Load(); n != 3 {
		t.Errorf("%d connections to a server without a good certificate, want 1", n-2)
	}
}
