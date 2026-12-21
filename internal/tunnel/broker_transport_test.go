package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
)

func TestBrokerHTTPClientSharedTransportAndRedirectRefusal(t *testing.T) {
	c1 := brokerHTTPClient(nil)
	c2 := brokerHTTPClient(nil)
	if c1 == nil || c2 == nil || c1 == c2 {
		t.Fatal("brokerHTTPClient(nil) must return distinct non-nil *http.Client copies")
	}
	tr, ok := c1.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("brokerHTTPClient(nil) Transport = %T, want *http.Transport", c1.Transport)
	}
	if c2.Transport != tr || tr == http.DefaultTransport {
		t.Fatal("brokerHTTPClient(nil) must share cloned sharedBrokerTransport")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 || tr.TLSClientConfig.ClientSessionCache == nil {
		t.Fatalf("sharedBrokerTransport TLSClientConfig invalid: %+v", tr.TLSClientConfig)
	}

	// Nil Transport on non-nil client attaches sharedBrokerTransport without mutating caller's client.
	baseNilTr := &http.Client{Timeout: 4 * time.Second}
	c3 := brokerHTTPClient(baseNilTr)
	if c3.Transport != tr || c3.Timeout != 4*time.Second {
		t.Fatalf("brokerHTTPClient(baseNilTr) = (Transport=%T, Timeout=%v)", c3.Transport, c3.Timeout)
	}
	if baseNilTr.Transport != nil || baseNilTr.CheckRedirect != nil {
		t.Fatal("brokerHTTPClient mutated caller's *http.Client")
	}

	// Custom Transport and custom CheckRedirect are preserved untouched.
	customTr := &http.Transport{}
	sentinelRedirectErr := errors.New("custom-redirect-sentinel")
	baseCustom := &http.Client{
		Transport: customTr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return sentinelRedirectErr
		},
	}
	c4 := brokerHTTPClient(baseCustom)
	if c4.Transport != customTr {
		t.Fatal("brokerHTTPClient overwrote custom Transport")
	}
	if err := c4.CheckRedirect(nil, nil); !errors.Is(err, sentinelRedirectErr) {
		t.Fatalf("brokerHTTPClient overwrote custom CheckRedirect: got %v", err)
	}

	// NewBrokerDataDialer(..., nil) refuses 3xx redirects fail-closed with zero target hits.
	var targetHits atomic.Int64
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer redirectSrv.Close()

	dialer, err := NewBrokerDataDialer(redirectSrv.URL+"/slot", nil)
	if err != nil {
		t.Fatalf("NewBrokerDataDialer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if ws, derr := dialer(ctx, "lease-redir", ChannelCtl, "caller"); derr == nil {
		_ = ws.CloseNow()
		t.Fatal("NewBrokerDataDialer followed HTTP redirect")
	} else if got := envelope.As(derr).Code; got != envelope.CodeBrokerUnreachable {
		t.Fatalf("redirect dial error code = %q, want %q (%v)", got, envelope.CodeBrokerUnreachable, derr)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target received %d hits, want 0", got)
	}
}

func TestNewBrokerDataDialerTLSSessionTicketResumption(t *testing.T) {
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		b := byte(0)
		if r.TLS != nil && r.TLS.DidResume {
			b = 1
		}
		_ = ws.Write(r.Context(), websocket.MessageBinary, []byte{b})
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}))
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	ts.StartTLS()
	defer ts.Close()

	testTr := sharedBrokerTransport.Clone()
	testTr.TLSClientConfig.RootCAs = ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	if testTr.TLSClientConfig.ClientSessionCache != sharedBrokerTransport.TLSClientConfig.ClientSessionCache {
		t.Fatal("cloned transport lost sharedBrokerTransport ClientSessionCache")
	}

	dialer, err := NewBrokerDataDialer(ts.URL+"/slot", &http.Client{Transport: testTr})
	if err != nil {
		t.Fatalf("NewBrokerDataDialer: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	readResumed := func(ch string) bool {
		t.Helper()
		ws, derr := dialer(ctx, "lease-tls13", ch, "caller")
		if derr != nil {
			t.Fatalf("dial %s: %v", ch, derr)
		}
		defer ws.CloseNow()
		_, msg, rerr := ws.Read(ctx)
		if rerr != nil || len(msg) != 1 {
			t.Fatalf("read %s: len=%d err=%v", ch, len(msg), rerr)
		}
		return msg[0] == 1
	}

	if readResumed(ChannelCtl) {
		t.Fatal("cold TLS 1.3 dial unexpectedly resumed")
	}
	if !readResumed(ChannelData) {
		t.Fatal("second TLS 1.3 dial did not resume session ticket")
	}
}
