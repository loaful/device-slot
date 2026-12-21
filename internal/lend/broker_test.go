package lend_test

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

func TestNoRedirectHTTPClientSharedTransportAndRedirectRefusal(t *testing.T) {
	c1 := lend.NoRedirectHTTPClient(nil)
	c2 := lend.NoRedirectHTTPClient(nil)
	if c1 == nil || c2 == nil || c1 == c2 {
		t.Fatalf("NoRedirectHTTPClient(nil) must return distinct non-nil *http.Client copies")
	}
	tr1, ok := c1.Transport.(*http.Transport)
	if !ok || tr1 == nil {
		t.Fatalf("NoRedirectHTTPClient(nil) Transport = %T, want non-nil *http.Transport", c1.Transport)
	}
	if c2.Transport != tr1 {
		t.Fatalf("NoRedirectHTTPClient(nil) did not share package-level *http.Transport")
	}
	if c1.Transport == http.DefaultTransport {
		t.Fatalf("NoRedirectHTTPClient(nil) reused uncloned http.DefaultTransport")
	}
	if tr1.TLSClientConfig == nil {
		t.Fatalf("shared broker transport TLSClientConfig is nil")
	}
	if tr1.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("shared broker transport MinVersion = %#x, want TLS 1.2 (%#x)", tr1.TLSClientConfig.MinVersion, tls.VersionTLS12)
	}
	if tr1.TLSClientConfig.ClientSessionCache == nil {
		t.Fatalf("shared broker transport ClientSessionCache is nil; want LRU session ticket cache")
	}

	// Base client with nil Transport gets sharedBrokerTransport without mutating base.
	baseNilTr := &http.Client{Timeout: 7 * time.Second}
	c3 := lend.NoRedirectHTTPClient(baseNilTr)
	if c3.Transport != tr1 {
		t.Fatalf("NoRedirectHTTPClient(base with nil Transport) did not attach sharedBrokerTransport")
	}
	if c3.Timeout != 7*time.Second {
		t.Fatalf("NoRedirectHTTPClient lost Timeout: got %v, want 7s", c3.Timeout)
	}
	if baseNilTr.Transport != nil || baseNilTr.CheckRedirect != nil {
		t.Fatalf("NoRedirectHTTPClient mutated caller's *http.Client in place")
	}

	// Base client with custom non-nil Transport keeps that Transport untouched.
	customTr := &http.Transport{}
	baseCustom := &http.Client{Transport: customTr}
	c4 := lend.NoRedirectHTTPClient(baseCustom)
	if c4.Transport != customTr {
		t.Fatalf("NoRedirectHTTPClient overwrote custom non-nil Transport")
	}

	// All variants refuse 3xx redirects fail-closed with zero target hits.
	var targetHits atomic.Int64
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	for name, cli := range map[string]*http.Client{
		"nil_base":         c1,
		"nil_transport":    c3,
		"custom_transport": c4,
	} {
		resp, err := cli.Get(redirectSrv.URL + "/slot/v1/lend")
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("%s: NoRedirectHTTPClient followed redirect", name)
		}
		if got := envelope.As(err).Code; got != envelope.CodeBrokerUnreachable {
			t.Fatalf("%s: redirect error code = %q, want %q (%v)", name, got, envelope.CodeBrokerUnreachable, err)
		}
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target received %d hits, want 0", got)
	}
}

func TestNoRedirectHTTPClientTLSSessionTicketResumption(t *testing.T) {
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		resumed := byte(0)
		if r.TLS != nil && r.TLS.DidResume {
			resumed = 1
		}
		_ = ws.Write(r.Context(), websocket.MessageBinary, []byte{resumed})
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}))
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	ts.StartTLS()
	defer ts.Close()

	sharedTr := lend.NoRedirectHTTPClient(nil).Transport.(*http.Transport)
	if sharedTr.TLSClientConfig == nil || sharedTr.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("sharedBrokerTransport missing ClientSessionCache")
	}

	// Clone sharedTr solely to trust the loopback httptest TLS certificate while
	// keeping the exact ClientSessionCache instance from sharedBrokerTransport.
	testTr := sharedTr.Clone()
	testTr.TLSClientConfig.RootCAs = ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	if testTr.TLSClientConfig.ClientSessionCache != sharedTr.TLSClientConfig.ClientSessionCache {
		t.Fatal("cloned transport did not retain shared ClientSessionCache")
	}

	dialer, err := lend.NewLendDataDialer(ts.URL+"/slot", "dr-tls13-resume", &http.Client{Transport: testTr})
	if err != nil {
		t.Fatalf("NewLendDataDialer: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialAndReadResumeBit := func(channel string) bool {
		t.Helper()
		ws, derr := dialer(ctx, "lease-1", channel, "caller")
		if derr != nil {
			t.Fatalf("dial %s: %v", channel, derr)
		}
		defer ws.CloseNow()
		_, msg, rerr := ws.Read(ctx)
		if rerr != nil || len(msg) != 1 {
			t.Fatalf("read %s: len=%d err=%v", channel, len(msg), rerr)
		}
		return msg[0] == 1
	}

	if dialAndReadResumeBit("c1") {
		t.Fatal("first cold TLS 1.3 WebSocket dial unexpectedly reported DidResume=true")
	}
	if !dialAndReadResumeBit("d1") {
		t.Fatal("second TLS 1.3 WebSocket dial did not resume session ticket from ClientSessionCache")
	}
}
