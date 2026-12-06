package broker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

func genKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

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
	rp.FlushInterval = -1 // reverse proxy response buffering off (spec §2)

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

func issueLoginToken(t *testing.T, brokerBase, principal string, pub ed25519.PublicKey, priv ed25519.PrivateKey, ts int64, ttlSec int) string {
	t.Helper()
	nonce := hex.EncodeToString([]byte("login-nonce-" + principal))
	sig := ed25519.Sign(priv, relayproto.LoginSigningPayload(principal, ts, nonce))
	loginPayload, _ := json.Marshal(map[string]any{
		"principal": principal,
		"pub_key":   base64.StdEncoding.EncodeToString(pub),
		"sig":       base64.StdEncoding.EncodeToString(sig),
		"nonce":     nonce,
		"timestamp": ts,
		"ttl_sec":   ttlSec,
	})
	lresp, err := http.Post(brokerBase+"/v1/auth/login", "application/json", bytes.NewReader(loginPayload))
	if err != nil {
		t.Fatalf("auth login: %v", err)
	}
	var loginDoc map[string]any
	_ = json.NewDecoder(lresp.Body).Decode(&loginDoc)
	lresp.Body.Close()
	if lresp.StatusCode != 200 || loginDoc["ok"] != true {
		t.Fatalf("auth login failed: %d %v", lresp.StatusCode, loginDoc)
	}
	token, _ := loginDoc["token"].(string)
	if token == "" {
		t.Fatal("empty auth token")
	}
	return token
}

func TestBrokerSharedPortProxyAuthAndRevocation(t *testing.T) {
	brokerBase, srv := startSharedPortProxyBroker(t, Config{
		PathPrefix:        "/slot",
		StateDir:          t.TempDir(),
		RequireCallerAuth: true,
	})

	// 1. Verify the other site sharing the same port responds cleanly while
	//    /slot/... proxies to the broker.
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

	// 2. Verify broker healthz behind the reverse proxy.
	hresp, err := http.Get(brokerBase + "/healthz")
	if err != nil {
		t.Fatalf("GET /slot/healthz: %v", err)
	}
	hresp.Body.Close()
	if hresp.StatusCode != 200 {
		t.Fatalf("healthz status = %d, want 200", hresp.StatusCode)
	}

	// 3. Perform auth login with Ed25519 proof of possession.
	pub, priv := genKey(t)
	token := issueLoginToken(t, brokerBase, "alice", pub, priv, time.Now().Unix(), 600)

	// 4. Named caller without token is rejected when RequireCallerAuth=true.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleCaller,
		ID:        "alice",
		PrivKey:   priv,
	}); err == nil {
		t.Fatal("expected named caller without auth token to be rejected")
	}

	// 5. Named caller WITH valid token succeeds inside WS behind the proxy.
	callerCC, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleCaller,
		ID:        "alice",
		PrivKey:   priv,
		Token:     token,
	})
	if err != nil {
		t.Fatalf("DialControl with valid token failed: %v", err)
	}
	defer callerCC.Close()

	// 6. Diskless caller presenting a principal or token is rejected, while
	//    a true diskless caller (empty ID, empty Token) is admitted for §2.1.
	if _, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleDisklessCaller,
		ID:        "fake-principal",
	}); err == nil {
		t.Fatal("expected diskless caller with principal to be rejected")
	}
	disklessCC, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleDisklessCaller,
	})
	if err != nil {
		t.Fatalf("diskless caller connect failed: %v", err)
	}
	defer disklessCC.Close()

	// 7. Actively OFFER permessage-deflate from the client and verify the
	//    broker STILL refuses to negotiate WebSocket compression (S1-08, H12).
	wsBase, _ := relayproto.NormalizeWSURL(brokerBase)
	rawWS, httpResp, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl-nocomp&channel=c1&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		t.Fatalf("dial data ws: %v", err)
	}
	if ext := httpResp.Header.Get("Sec-WebSocket-Extensions"); strings.Contains(strings.ToLower(ext), "deflate") {
		t.Fatalf("broker negotiated forbidden WebSocket compression despite server disabled: %q", ext)
	}
	_ = rawWS.CloseNow()

	// 8. auth logout revokes the session server-side, drops live WS, and blocks reconnect.
	logoutBody, _ := json.Marshal(map[string]any{"token": token})
	loResp, err := http.Post(brokerBase+"/v1/auth/logout", "application/json", bytes.NewReader(logoutBody))
	if err != nil {
		t.Fatalf("auth logout: %v", err)
	}
	loResp.Body.Close()
	if loResp.StatusCode != 200 {
		t.Fatalf("auth logout status = %d", loResp.StatusCode)
	}
	if srv.Auth().ActiveCount() != 0 {
		t.Fatalf("active auth count after logout = %d, want 0", srv.Auth().ActiveCount())
	}
	// Already-open callerCC MUST fail on its next request after server-side logout!
	if _, _, err := callerCC.ListSlots(ctx); err == nil {
		t.Fatal("already-open WS stayed usable after server-side logout")
	}
	if _, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleCaller,
		ID:        "alice",
		PrivKey:   priv,
		Token:     token,
	}); err == nil {
		t.Fatal("revoked auth token was still accepted after logout")
	}
}

// TestBrokerLiveTokenExpiryAndPruning verifies S1-04 & S1-07:
//   - An already-open control WS loses authorization immediately once its
//     token expires on the broker clock (checked per request).
//   - Expired auth records are pruned on subsequent write rather than growing
//     unboundedly.
func TestBrokerLiveTokenExpiryAndPruning(t *testing.T) {
	var clkMu sync.Mutex
	cur := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		cur = cur.Add(d)
		clkMu.Unlock()
	}

	brokerBase, srv := startSharedPortProxyBroker(t, Config{
		PathPrefix:        "/slot",
		StateDir:          t.TempDir(),
		RequireCallerAuth: true,
		Now:               nowFn,
	})
	pub, priv := genKey(t)
	tok1 := issueLoginToken(t, brokerBase, "alice", pub, priv, nowFn().Unix(), 20)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cc, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleCaller,
		ID:        "alice",
		PrivKey:   priv,
		Token:     tok1,
	})
	if err != nil {
		t.Fatalf("DialControl: %v", err)
	}
	defer cc.Close()

	// Works while unexpired.
	if _, _, err := cc.ListSlots(ctx); err != nil {
		t.Fatalf("ListSlots before expiry: %v", err)
	}

	// Advance clock past 20s TTL: already-open WS MUST fail with ticket_invalid!
	advance(60 * time.Second)
	if _, ok := srv.Auth().Validate(tok1, "alice", pub); ok {
		t.Fatal("expired token still validated")
	}
	if _, _, err := cc.ListSlots(ctx); err == nil {
		t.Fatal("already-open control WS remained authorized after token expired (S1-04)")
	} else if envelope.As(err).Code != envelope.CodeTicketInvalid && envelope.As(err).Code != envelope.CodeBrokerUnreachable {
		t.Fatalf("unexpected error after expiry: %v", err)
	}

	// Issuing a new login prunes the expired tok1 record (S1-07).
	pub2, priv2 := genKey(t)
	_ = issueLoginToken(t, brokerBase, "bob", pub2, priv2, nowFn().Unix(), 60)
	if stored := srv.Auth().StoredCount(); stored != 1 {
		t.Fatalf("stored auth count after prune = %d, want 1", stored)
	}
}

// TestBrokerCloseRejectsNewAdmissions verifies S1-05: calling Server.Close on
// a Handler()-mounted broker closes pre-auth sockets and rejects new WebSocket
// admissions immediately.
func TestBrokerCloseRejectsNewAdmissions(t *testing.T) {
	brokerBase, srv := startSharedPortProxyBroker(t, Config{PathPrefix: "/slot"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Open a pre-auth control socket (read challenge, never send hello) AND an
	// authenticated diskless session before Close.
	wsBase, _ := relayproto.NormalizeWSURL(brokerBase)
	preAuthWS, _, err := websocket.Dial(ctx, wsBase+"/v1/control", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("dial pre-auth ws: %v", err)
	}
	defer preAuthWS.CloseNow()

	disklessCC, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleDisklessCaller,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer disklessCC.Close()

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := srv.Close(closeCtx); err != nil {
		t.Fatalf("srv.Close returned error (possible pre-auth leak): %v", err)
	}

	// Any new control or data WebSocket MUST be rejected after Close.
	if _, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleDisklessCaller,
	}); err == nil {
		t.Fatal("new control WS succeeded after Server.Close (S1-05)")
	}
	if ws, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl-1&channel=c1&role=caller", nil); err == nil {
		_ = ws.CloseNow()
		t.Fatal("new data WS succeeded after Server.Close (S1-05)")
	}
}

// TestBrokerCorrelationAndHostRouteOwnership verifies S1-07:
//   - Concurrent callers sending identical RequestIDs receive their own exact
//     responses via broker-generated correlation IDs.
//   - A different host key cannot hijack an owned host_id route, while the
//     owning host key can reconnect and re-announce within 1 s.
func TestBrokerCorrelationAndHostRouteOwnership(t *testing.T) {
	brokerBase, srv := startSharedPortProxyBroker(t, Config{PathPrefix: "/slot"})
	_, hostPriv := genKey(t)
	_, intruderPriv := genKey(t)
	_, caller1Priv := genKey(t)
	_, caller2Priv := genKey(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostCC, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleHost,
		ID:        "mac-lab-1",
		PrivKey:   hostPriv,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Intruder with a different Ed25519 key trying to claim "mac-lab-1" MUST be refused!
	if _, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleHost,
		ID:        "mac-lab-1",
		PrivKey:   intruderPriv,
	}); err == nil || envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("intruder host hijack = %v, want held_by_other", err)
	}

	// Host echoes each RouteReq payload back after a brief staggered delay so
	// both callers are in-flight simultaneously with the EXACT same RequestID!
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		for i := 0; i < 2; i++ {
			msg, rerr := hostCC.Recv(ctx)
			if rerr != nil {
				return
			}
			go func(req relayproto.ControlMessage) {
				time.Sleep(30 * time.Millisecond)
				_ = hostCC.Send(ctx, relayproto.ControlMessage{
					Type:      relayproto.TypeRouteResp,
					RequestID: req.RequestID,
					OK:        true,
					Payload:   req.Payload,
				})
			}(msg)
		}
	}()

	c1, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleCaller,
		ID:        "caller-1",
		PrivKey:   caller1Priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleCaller,
		ID:        "caller-2",
		PrivKey:   caller2Priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	// Both callers deliberately send the IDENTICAL RequestID "dup-id-1".
	var wg sync.WaitGroup
	var got1, got2 string
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		err1 = c1.Send(ctx, relayproto.ControlMessage{
			Type:       relayproto.TypeRouteReq,
			RequestID:  "dup-id-1",
			TargetHost: "mac-lab-1",
			Kind:       "echo",
			Payload:    json.RawMessage(`"from-caller-1"`),
		})
		if err1 != nil {
			return
		}
		resp, rerr := c1.Recv(ctx)
		if rerr != nil {
			err1 = rerr
			return
		}
		if resp.RequestID != "dup-id-1" {
			err1 = envelope.New(envelope.CodeInternal, "c1 got wrong req id %q", resp.RequestID)
			return
		}
		got1 = string(resp.Payload)
	}()
	go func() {
		defer wg.Done()
		err2 = c2.Send(ctx, relayproto.ControlMessage{
			Type:       relayproto.TypeRouteReq,
			RequestID:  "dup-id-1",
			TargetHost: "mac-lab-1",
			Kind:       "echo",
			Payload:    json.RawMessage(`"from-caller-2"`),
		})
		if err2 != nil {
			return
		}
		resp, rerr := c2.Recv(ctx)
		if rerr != nil {
			err2 = rerr
			return
		}
		if resp.RequestID != "dup-id-1" {
			err2 = envelope.New(envelope.CodeInternal, "c2 got wrong req id %q", resp.RequestID)
			return
		}
		got2 = string(resp.Payload)
	}()
	wg.Wait()
	<-hostDone
	if err1 != nil || err2 != nil || got1 != `"from-caller-1"` || got2 != `"from-caller-2"` {
		t.Fatalf("duplicate RequestID correlation failed: c1=(%q,%v) c2=(%q,%v)", got1, err1, got2, err2)
	}
	_ = hostCC.Close()

	// Simulate broker restart and verify owning host key reconnects & re-announces within <1s.
	srv.DisconnectAll()
	start := time.Now()
	hostCC2, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL: brokerBase,
		Role:      relayproto.RoleHost,
		ID:        "mac-lab-1",
		PrivKey:   hostPriv,
	})
	if err != nil {
		t.Fatalf("owning host reconnect: %v", err)
	}
	defer hostCC2.Close()
	if err := hostCC2.Send(ctx, relayproto.ControlMessage{
		Type: relayproto.TypeHostAnnounce,
		Slots: []relayproto.AnnouncedSlot{
			{ID: "mac-lab-1/DEV01", Serial: "DEV01", Platform: "android", Kind: "physical", Role: "physical", State: "free", Fence: 5},
		},
	}); err != nil {
		t.Fatal(err)
	}
	deadline := start.Add(1 * time.Second)
	for time.Now().Before(deadline) {
		snap := srv.StatusSnapshot()
		if len(snap.Hosts) == 1 && len(snap.Hosts[0].Slots) == 1 && snap.Hosts[0].Slots[0].Fence == 5 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("host failed to re-announce updated fence within 1s: %+v", srv.StatusSnapshot())
}

// TestBrokerPreUpgradeControlCapAndHostOwnerRetention verifies S1-07:
//   - Control connection capacity is reserved BEFORE WebSocket upgrade so a
//     second pre-auth dial is rejected with HTTP 429 before receiving a challenge.
//   - Disconnected host route ownership records are bounded by MaxHostOwners
//     and HostOwnerTTL while live host routes remain protected.
func TestBrokerPreUpgradeControlCapAndHostOwnerRetention(t *testing.T) {
	var clkMu sync.Mutex
	cur := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		cur = cur.Add(d)
		clkMu.Unlock()
	}

	brokerBase, srv := startSharedPortProxyBroker(t, Config{
		PathPrefix:      "/slot",
		MaxControlConns: 1,
		MaxHostOwners:   2,
		HostOwnerTTL:    30 * time.Second,
		Now:             nowFn,
	})
	wsBase, _ := relayproto.NormalizeWSURL(brokerBase)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Open one pre-auth control WS (receives challenge, never sends hello).
	ws1, _, err := websocket.Dial(ctx, wsBase+"/v1/control", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("first pre-auth control dial: %v", err)
	}
	var chMsg relayproto.ControlMessage
	if _, raw, err := ws1.Read(ctx); err != nil || json.Unmarshal(raw, &chMsg) != nil || chMsg.Type != relayproto.TypeChallenge {
		t.Fatalf("first pre-auth did not receive challenge: err=%v msg=%+v", err, chMsg)
	}

	// 2. Second simultaneous pre-auth control WS MUST fail BEFORE upgrade with 429!
	ws2, resp2, err2 := websocket.Dial(ctx, wsBase+"/v1/control", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err2 == nil {
		_ = ws2.CloseNow()
		t.Fatal("second pre-auth control WS upgraded past MaxControlConns=1 (S1-07)")
	}
	if resp2 == nil || resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second pre-auth status = %v, want 429 Too Many Requests", resp2)
	}
	_ = ws1.CloseNow()

	// Wait briefly for slot release, then verify bounded hostOwners retention.
	_, h1Priv := genKey(t)
	_, h2Priv := genKey(t)
	_, h3Priv := genKey(t)
	_, roguePriv := genKey(t)

	connectAndCloseHost := func(id string, priv ed25519.PrivateKey) {
		var cc *relayproto.ControlClient
		var derr error
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			cc, derr = relayproto.DialControl(ctx, relayproto.DialConfig{
				BrokerURL: brokerBase,
				Role:      relayproto.RoleHost,
				ID:        id,
				PrivKey:   priv,
			})
			if derr == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if derr != nil {
			t.Fatalf("connect host %s: %v", id, derr)
		}
		_ = cc.Close()
		time.Sleep(30 * time.Millisecond)
	}

	connectAndCloseHost("host-1", h1Priv)
	advance(5 * time.Second)
	connectAndCloseHost("host-2", h2Priv)
	advance(5 * time.Second)
	// Third distinct host evicts oldest disconnected entry ("host-1"), capping at MaxHostOwners=2.
	var h3CC *relayproto.ControlClient
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h3CC, err = relayproto.DialControl(ctx, relayproto.DialConfig{
			BrokerURL: brokerBase,
			Role:      relayproto.RoleHost,
			ID:        "host-3",
			PrivKey:   h3Priv,
		})
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("connect host-3: %v", err)
	}
	if got := srv.HostOwnerCount(); got > 2 {
		t.Fatalf("HostOwnerCount = %d, want <= 2 (S1-07)", got)
	}
	_ = h3CC.Close()
	waitOff := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitOff) && srv.StatusSnapshot().ConnectedHosts > 0 {
		time.Sleep(10 * time.Millisecond)
	}

	// After advancing past HostOwnerTTL, disconnected entries expire cleanly and
	// a new key may claim the expired disconnected ID.
	advance(60 * time.Second)
	connectAndCloseHost("host-3", roguePriv)
}

// TestBrokerStandaloneServeCloseRace verifies S1-05: concurrent Serve(ln) and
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
			t.Fatalf("iter %d Serve hung after Close (S1-05)", i)
		}
	}
}
