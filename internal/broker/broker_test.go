package broker

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/relayproto"
)

func startSharedPortProxyBroker(t *testing.T, cfg Config) (proxyURL string, srv *Server) {
	t.Helper()
	var err error
	srv, err = NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	backend := httptest.NewServer(srv.Handler())
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(backendURL)
	rp.FlushInterval = -1

	frontMux := http.NewServeMux()
	frontMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("other-site-ok"))
	})
	prefix := srv.PathPrefix()
	frontMux.Handle(prefix+"/", rp)

	front := httptest.NewServer(frontMux)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		front.Close()
		backend.Close()
	})
	return front.URL + prefix, srv
}

func TestBrokerSharedPortProxyRoutesAndCompressionDisabled(t *testing.T) {
	brokerBase, _ := startSharedPortProxyBroker(t, Config{
		BrokerID:   "brk-test-01",
		PathPrefix: "/slot",
	})

	// 1. Co-hosted site on shared port stays unaffected.
	siteURL := strings.TrimSuffix(brokerBase, "/slot") + "/"
	resp, err := http.Get(siteURL)
	if err != nil {
		t.Fatalf("GET other site: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "other-site-ok" {
		t.Fatalf("other site = (%d, %q), want (200, other-site-ok)", resp.StatusCode, string(body))
	}

	// 2. /healthz and /v1/status return expected JSON.
	hresp, err := http.Get(brokerBase + "/healthz")
	if err != nil {
		t.Fatalf("GET /slot/healthz: %v", err)
	}
	hbody, _ := io.ReadAll(hresp.Body)
	hresp.Body.Close()
	if hresp.StatusCode != 200 || !strings.Contains(string(hbody), `"broker_id":"brk-test-01"`) {
		t.Fatalf("healthz = (%d, %q)", hresp.StatusCode, string(hbody))
	}

	sresp, err := http.Get(brokerBase + "/v1/status")
	if err != nil {
		t.Fatalf("GET /slot/v1/status: %v", err)
	}
	var stDoc struct {
		OK   bool   `json:"ok"`
		Data Status `json:"data"`
	}
	if err := json.NewDecoder(sresp.Body).Decode(&stDoc); err != nil {
		t.Fatalf("decode /v1/status: %v", err)
	}
	sresp.Body.Close()
	if sresp.StatusCode != 200 || !stDoc.OK || stDoc.Data.BrokerID != "brk-test-01" || stDoc.Data.PathPrefix != "/slot" {
		t.Fatalf("/v1/status = (%d, %+v)", sresp.StatusCode, stDoc)
	}

	// 3. Retired Pool control & auth routes return 404.
	for _, retired := range []string{"/v1/control", "/v1/auth/login", "/v1/auth/logout", "/v1/auth/status"} {
		r, err := http.Get(brokerBase + retired)
		if err != nil {
			t.Fatalf("GET %s: %v", retired, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("retired route %s status = %d, want 404", retired, r.StatusCode)
		}
	}

	// 4. WebSocket compression (permessage-deflate) is always refused even when offered.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsBase, _ := relayproto.NormalizeWSURL(brokerBase)
	rawWS, httpResp, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl-nocomp&channel=c1&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		t.Fatalf("dial data ws: %v", err)
	}
	if ext := httpResp.Header.Get("Sec-WebSocket-Extensions"); strings.Contains(strings.ToLower(ext), "deflate") {
		t.Fatalf("broker negotiated forbidden WebSocket compression: %q", ext)
	}
	_ = rawWS.CloseNow()
}

func TestBrokerCloseRejectsNewAdmissions(t *testing.T) {
	brokerBase, srv := startSharedPortProxyBroker(t, Config{PathPrefix: "/slot"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsBase, _ := relayproto.NormalizeWSURL(brokerBase)

	waitWS, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl-open&channel=c1&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("dial waiting data ws: %v", err)
	}
	defer waitWS.CloseNow()

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := srv.Close(closeCtx); err != nil {
		t.Fatalf("srv.Close returned error: %v", err)
	}

	if ws, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl-1&channel=c1&role=caller", nil); err == nil {
		_ = ws.CloseNow()
		t.Fatal("new data WS succeeded after Server.Close")
	}
	if ws, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id=0123456789abcdef0123456789abcdef&role=caller", nil); err == nil {
		_ = ws.CloseNow()
		t.Fatal("new lend WS succeeded after Server.Close")
	}
}

// TestBrokerStandaloneServeCloseRace verifies concurrent Serve(ln) and
// Close(ctx) share one critical section and never leak a listener or hang.
func TestBrokerStandaloneServeCloseRace(t *testing.T) {
	for i := 0; i < 20; i++ {
		srv, err := NewServer(Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- srv.Serve(ln)
		}()
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if cerr := srv.Close(closeCtx); cerr != nil {
			cancel()
			t.Fatalf("iter %d Close: %v", i, cerr)
		}
		cancel()
		select {
		case serr := <-serveDone:
			if serr != nil {
				t.Fatalf("iter %d Serve returned error: %v", i, serr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d Serve hung after Close", i)
		}
	}
}
