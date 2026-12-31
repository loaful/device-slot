package screenui

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeScreenSock is a hermetic AF_UNIX screen.sock speaking just enough
// device-slot-screen/2: a hello with the configured rights, echo acks for
// control records, and ok acks for input records (which it records).
type fakeScreenSock struct {
	path   string
	ln     net.Listener
	rights string
	// stall makes the fake stop reading after its hello, like a host busy
	// on a remote round trip.
	stall atomic.Bool

	mu     sync.Mutex
	inputs []map[string]any
	conns  int
}

func startFakeScreenSock(t *testing.T, rights string) *fakeScreenSock {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-sui-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := filepath.Join(dir, "screen.sock")
	ln, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeScreenSock{path: p, ln: ln, rights: rights}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns++
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	return f
}

func writeRecord(w io.Writer, typ byte, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	rec := make([]byte, 5+len(body))
	binary.BigEndian.PutUint32(rec[:4], uint32(1+len(body)))
	rec[4] = typ
	copy(rec[5:], body)
	_, err = w.Write(rec)
	return err
}

func (f *fakeScreenSock) serve(c net.Conn) {
	defer c.Close()
	if err := writeRecord(c, recordHello, map[string]any{
		"protocol": "device-slot-screen/2", "rights": f.rights, "codec": "h264",
		"platform": "android", "device_kind": "physical",
		"input": []string{"touch", "key", "text", "scroll", "back_or_screen_on"},
		"epoch": 1, "width": 320, "height": 240,
	}); err != nil {
		return
	}
	if f.stall.Load() {
		time.Sleep(8 * time.Second)
		return
	}
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
		if _, err := io.ReadFull(c, buf); err != nil {
			return
		}
		var body map[string]any
		dec := json.NewDecoder(bytes.NewReader(buf[1:]))
		dec.UseNumber() // keep uint64 nonces/ids exact
		_ = dec.Decode(&body)
		switch buf[0] {
		case recordControl:
			if body["op"] == "echo" {
				_ = writeRecord(c, recordAck, map[string]any{"ok": true, "echo_nonce": body["nonce"]})
			}
		case recordInput:
			f.mu.Lock()
			f.inputs = append(f.inputs, body)
			f.mu.Unlock()
			_ = writeRecord(c, recordAck, map[string]any{"ok": true, "id": body["id"]})
		}
	}
}

func (f *fakeScreenSock) inputCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.inputs)
}

func startServer(t *testing.T, sock string) *Server {
	t.Helper()
	srv, err := Start(Config{SocketPath: sock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func bootFromURL(t *testing.T, srv *Server, u string) string {
	t.Helper()
	prefix := "http://" + srv.Host() + "/#boot="
	if !strings.HasPrefix(u, prefix) {
		t.Fatalf("launch URL %q lacks %q", u, prefix)
	}
	return strings.TrimPrefix(u, prefix)
}

type reqOpt func(*http.Request)

func withHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }
func withHost(h string) reqOpt      { return func(r *http.Request) { r.Host = h } }

func do(t *testing.T, srv *Server, method, path, body string, opts ...reqOpt) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, srv.Origin()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opts {
		o(req)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func sessionPost(srv *Server, extra ...reqOpt) []reqOpt {
	return append([]reqOpt{
		withHeader("Origin", srv.Origin()),
		withHeader("Sec-Fetch-Site", "same-origin"),
		withHeader("Content-Type", "application/json"),
	}, extra...)
}

func exchange(t *testing.T, srv *Server) string {
	t.Helper()
	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	resp, b := do(t, srv, http.MethodPost, "/api/session", `{"boot":"`+bootFromURL(t, srv, u)+`"}`, sessionPost(srv)...)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session exchange status=%d body=%s", resp.StatusCode, b)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.Token == "" {
		t.Fatalf("bad session body %s: %v", b, err)
	}
	return out.Token
}

func TestStaticAssetsAndSecurityHeaders(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	if !strings.HasPrefix(srv.Host(), "127.0.0.1:") || srv.Origin() != "http://"+srv.Host() {
		t.Fatalf("unexpected host/origin %q %q", srv.Host(), srv.Origin())
	}
	for path, want := range map[string][]byte{"/": embeddedIndexHTML, "/app.js": embeddedAppJS, "/app.css": embeddedAppCSS, "/tokens.css": embeddedTokensCSS} {
		resp, b := do(t, srv, http.MethodGet, path, "")
		if resp.StatusCode != http.StatusOK || !bytes.Equal(b, want) {
			t.Fatalf("GET %s status=%d len=%d want len=%d", path, resp.StatusCode, len(b), len(want))
		}
		csp := resp.Header.Get("Content-Security-Policy")
		for _, frag := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'", "connect-src 'self' ws://" + srv.Host() + ";"} {
			if !strings.Contains(csp, frag) {
				t.Fatalf("GET %s CSP %q lacks %q", path, csp, frag)
			}
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s missing frame/cache headers: %v", path, resp.Header)
		}
		for k := range resp.Header {
			if strings.EqualFold(k, "Set-Cookie") || strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Fatalf("GET %s sets forbidden header %s", path, k)
			}
		}
	}
	if resp, _ := do(t, srv, http.MethodGet, "/", "", withHost("localhost:"+strings.TrimPrefix(srv.Host(), "127.0.0.1:"))); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong Host status=%d, want 403", resp.StatusCode)
	}
	if resp, _ := do(t, srv, http.MethodPost, "/", ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST / status=%d, want 405", resp.StatusCode)
	}
	if resp, _ := do(t, srv, http.MethodGet, "/healthz", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status=%d, want 404", resp.StatusCode)
	}
}

func TestBootExchangeIsSingleUseAndMutationGuarded(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	boot := bootFromURL(t, srv, u)
	if len(boot) != 43 {
		t.Fatalf("boot token %q is not 256-bit base64url", boot)
	}
	body := `{"boot":"` + boot + `"}`
	cases := []struct {
		name   string
		method string
		body   string
		opts   []reqOpt
		want   int
	}{
		{"GET", http.MethodGet, "", nil, http.StatusMethodNotAllowed},
		{"no origin", http.MethodPost, body, []reqOpt{withHeader("Sec-Fetch-Site", "same-origin"), withHeader("Content-Type", "application/json")}, http.StatusForbidden},
		{"cross origin", http.MethodPost, body, []reqOpt{withHeader("Origin", "http://evil.example"), withHeader("Sec-Fetch-Site", "same-origin"), withHeader("Content-Type", "application/json")}, http.StatusForbidden},
		{"cross site", http.MethodPost, body, []reqOpt{withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "cross-site"), withHeader("Content-Type", "application/json")}, http.StatusForbidden},
		{"form post", http.MethodPost, body, []reqOpt{withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "same-origin"), withHeader("Content-Type", "text/plain")}, http.StatusUnsupportedMediaType},
		{"unknown field", http.MethodPost, `{"boot":"` + boot + `","x":1}`, sessionPost(srv), http.StatusBadRequest},
		{"wrong boot", http.MethodPost, `{"boot":"AAAA"}`, sessionPost(srv), http.StatusUnauthorized},
	}
	for _, tc := range cases {
		if resp, b := do(t, srv, tc.method, "/api/session", tc.body, tc.opts...); resp.StatusCode != tc.want {
			t.Fatalf("%s: status=%d body=%s, want %d", tc.name, resp.StatusCode, b, tc.want)
		}
	}
	resp, b := do(t, srv, http.MethodPost, "/api/session", body, sessionPost(srv)...)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first exchange status=%d body=%s", resp.StatusCode, b)
	}
	if resp, _ := do(t, srv, http.MethodPost, "/api/session", body, sessionPost(srv)...); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("boot reuse status=%d, want 401", resp.StatusCode)
	}
}

func dialWS(ctx context.Context, srv *Server, origin string, protocols ...string) (*websocket.Conn, *http.Response, error) {
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	return websocket.Dial(ctx, "ws://"+srv.Host()+"/ws", &websocket.DialOptions{
		HTTPHeader:   h,
		Subprotocols: protocols,
	})
}

func readRecord(ctx context.Context, t *testing.T, c *websocket.Conn) (byte, map[string]any) {
	t.Helper()
	typ, msg, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if typ != websocket.MessageBinary || len(msg) < 5 || int(binary.BigEndian.Uint32(msg[:4])) != len(msg)-4 {
		t.Fatalf("bad ws record framing (%v, %d bytes)", typ, len(msg))
	}
	var body map[string]any
	if err := json.Unmarshal(msg[5:], &body); err != nil {
		t.Fatalf("record body: %v", err)
	}
	return msg[4], body
}

func sendRecord(ctx context.Context, t *testing.T, c *websocket.Conn, typ byte, v any) {
	t.Helper()
	var buf bytes.Buffer
	if err := writeRecord(&buf, typ, v); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageBinary, buf.Bytes()); err != nil {
		t.Fatalf("ws write: %v", err)
	}
}

func TestWebSocketUpgradeRefusals(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	tok := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cases := []struct {
		name      string
		origin    string
		protocols []string
		want      int
	}{
		{"no token", srv.Origin(), []string{WSSubprotocol}, http.StatusUnauthorized},
		{"wrong token", srv.Origin(), []string{WSSubprotocol, "auth.deadbeef"}, http.StatusUnauthorized},
		{"boot token is not a session", srv.Origin(), []string{WSSubprotocol, "auth." + bootFromURL(t, srv, mustMint(t, srv))}, http.StatusUnauthorized},
		{"cross origin", "http://evil.example", []string{WSSubprotocol, "auth." + tok}, http.StatusForbidden},
		{"no origin", "", []string{WSSubprotocol, "auth." + tok}, http.StatusForbidden},
		{"no subprotocol", srv.Origin(), []string{"auth." + tok}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		c, resp, err := dialWS(ctx, srv, tc.origin, tc.protocols...)
		if err == nil {
			_ = c.CloseNow()
			t.Fatalf("%s: upgrade unexpectedly succeeded", tc.name)
		}
		if resp == nil || resp.StatusCode != tc.want {
			got := 0
			if resp != nil {
				got = resp.StatusCode
			}
			t.Fatalf("%s: status=%d, want %d (%v)", tc.name, got, tc.want, err)
		}
	}
	// A refused upgrade never dials screen.sock.
	fake.mu.Lock()
	conns := fake.conns
	fake.mu.Unlock()
	if conns != 0 {
		t.Fatalf("refused upgrades dialed screen.sock %d times", conns)
	}
}

func mustMint(t *testing.T, srv *Server) string {
	t.Helper()
	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestWebSocketBridgesInteractStream(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	tok := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, resp, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, "auth."+tok)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	if c.Subprotocol() != WSSubprotocol || resp.Header.Get("Sec-WebSocket-Protocol") != WSSubprotocol {
		t.Fatalf("negotiated subprotocol %q; the auth token must never be echoed", c.Subprotocol())
	}
	typ, hello := readRecord(ctx, t, c)
	if typ != recordHello || hello["rights"] != "interact" {
		t.Fatalf("first record %#x %v, want interact hello", typ, hello)
	}
	// uint64 beyond 2^53 survives the bridge byte-for-byte.
	var buf bytes.Buffer
	_ = writeRecord(&buf, recordControl, json.RawMessage(`{"op":"echo","nonce":9007199254740995}`))
	if err := c.Write(ctx, websocket.MessageBinary, buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	_, msg, err := c.Read(ctx)
	if err != nil || !bytes.Contains(msg, []byte(`"echo_nonce":9007199254740995`)) {
		t.Fatalf("echo ack %q err=%v", msg, err)
	}
	sendRecord(ctx, t, c, recordInput, map[string]any{"id": 1, "epoch": 1, "op": "key", "action": "down", "keycode": 4})
	typ, ack := readRecord(ctx, t, c)
	if typ != recordAck || ack["ok"] != true || ack["id"] != float64(1) {
		t.Fatalf("input ack %#x %v", typ, ack)
	}
	if fake.inputCount() != 1 {
		t.Fatalf("fake screen.sock saw %d inputs, want 1", fake.inputCount())
	}
}

func TestWebSocketRefusesInputForViewRights(t *testing.T) {
	fake := startFakeScreenSock(t, "view")
	srv := startServer(t, fake.path)
	tok := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, "auth."+tok)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	if typ, hello := readRecord(ctx, t, c); typ != recordHello || hello["rights"] != "view" {
		t.Fatalf("want view hello, got %#x %v", typ, hello)
	}
	for i, op := range []map[string]any{
		{"id": 7, "epoch": 1, "op": "touch", "action": "down", "x": 1, "y": 1, "width": 320, "height": 240},
		{"id": 8, "epoch": 1, "op": "text", "text": "hi"},
	} {
		sendRecord(ctx, t, c, recordInput, op)
		typ, ack := readRecord(ctx, t, c)
		if typ != recordAck || ack["ok"] != false || ack["code"] != "service_not_allowed" || ack["id"] != float64(op["id"].(int)) {
			t.Fatalf("view input %d ack %#x %v, want service_not_allowed", i, typ, ack)
		}
	}
	// Control records still flow for view sessions.
	sendRecord(ctx, t, c, recordControl, map[string]any{"op": "echo", "nonce": 5})
	if typ, ack := readRecord(ctx, t, c); typ != recordAck || ack["echo_nonce"] != float64(5) {
		t.Fatalf("view echo ack %#x %v", typ, ack)
	}
	if n := fake.inputCount(); n != 0 {
		t.Fatalf("view-tier bridge forwarded %d input records to screen.sock", n)
	}
}

func TestWebSocketClosesOnBadFrames(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for name, send := range map[string]func(*websocket.Conn) error{
		"text frame": func(c *websocket.Conn) error { return c.Write(ctx, websocket.MessageText, []byte("hi")) },
		"length mismatch": func(c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageBinary, []byte{0, 0, 0, 9, recordControl, '{', '}'})
		},
		"host-only record type": func(c *websocket.Conn) error {
			var buf bytes.Buffer
			_ = writeRecord(&buf, recordHello, map[string]any{})
			return c.Write(ctx, websocket.MessageBinary, buf.Bytes())
		},
	} {
		tok := exchange(t, srv)
		c, _, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, "auth."+tok)
		if err != nil {
			t.Fatalf("%s: dial: %v", name, err)
		}
		readRecord(ctx, t, c)
		if err := send(c); err != nil {
			t.Fatalf("%s: send: %v", name, err)
		}
		_, _, err = c.Read(ctx)
		var ce websocket.CloseError
		if !errors.As(err, &ce) || ce.Code == websocket.StatusNormalClosure {
			t.Fatalf("%s: want a policy/protocol close, got %v", name, err)
		}
		_ = c.CloseNow()
	}
}

func TestStreamLimitAndCloseTearsDown(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv, err := Start(Config{SocketPath: fake.path})
	if err != nil {
		t.Fatal(err)
	}
	tok := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var conns []*websocket.Conn
	for i := 0; i < maxActiveStreams; i++ {
		c, _, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, "auth."+tok)
		if err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
		readRecord(ctx, t, c)
		conns = append(conns, c)
	}
	if _, resp, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, "auth."+tok); err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("stream over limit: err=%v resp=%v, want 429", err, resp)
	}
	pending := mustMint(t, srv)

	closed := make(chan error, 1)
	go func() { closed <- srv.Close() }()
	select {
	case <-closed:
	case <-time.After(8 * time.Second):
		t.Fatal("Close did not return with live streams")
	}
	for i, c := range conns {
		if _, _, err := c.Read(ctx); err == nil {
			t.Fatalf("stream %d still readable after Close", i)
		}
	}
	if _, err := srv.MintLaunchURL(); err == nil {
		t.Fatal("MintLaunchURL succeeded after Close")
	}
	if _, err := (&http.Client{Timeout: time.Second}).Get(srv.Origin() + "/"); err == nil {
		t.Fatal("listener still accepting after Close")
	}
	if strings.TrimSpace(pending) == "" {
		t.Fatal("empty launch URL")
	}
}

func TestStartRequiresAbsoluteSocketPath(t *testing.T) {
	if _, err := Start(Config{SocketPath: "screen.sock"}); err == nil {
		t.Fatal("relative socket path accepted")
	}
}

func TestStateAndReleaseRequireSessionAndReleaseOnce(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	now := time.Unix(1_800_000_000, 0)
	expires := now.Add(25 * time.Minute)
	var releases atomic.Int32
	releaseErr := atomic.Pointer[error]{}
	srv, err := Start(Config{
		SocketPath: fake.path,
		Now:        func() time.Time { return now },
		Lease: func() (Lease, bool) {
			return Lease{LeaseID: "sl-ui1", Serial: "emulator-5554", ExpiresAt: expires,
				Link: &LinkView{State: "live", Path: "203.0.113.7:4433", Epoch: 3, RTTMs: 112, Reconnects: 1}}, true
		},
		Release: func(context.Context) error {
			releases.Add(1)
			if p := releaseErr.Load(); p != nil {
				return *p
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	token := exchange(t, srv)
	auth := withHeader(HeaderSessionToken, token)

	// GET /api/state: session token required, cross-origin refused.
	if resp, b := do(t, srv, http.MethodGet, "/api/state", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("state without token: %d %s", resp.StatusCode, b)
	}
	if resp, b := do(t, srv, http.MethodGet, "/api/state", "", withHeader(HeaderSessionToken, "nope")); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("state with bad token: %d %s", resp.StatusCode, b)
	}
	if resp, b := do(t, srv, http.MethodGet, "/api/state", "", auth, withHeader("Origin", "http://evil.example")); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin state: %d %s", resp.StatusCode, b)
	}
	if resp, b := do(t, srv, http.MethodGet, "/api/state", "", auth, withHost("localhost:1")); resp.StatusCode != http.StatusMisdirectedRequest && resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong-host state: %d %s", resp.StatusCode, b)
	}
	resp, b := do(t, srv, http.MethodGet, "/api/state", "", auth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state: %d %s", resp.StatusCode, b)
	}
	var st StateView
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if st.NowUnix != now.Unix() || st.Released || st.Lease == nil || st.Lease.ExpiresUnix != expires.Unix() || !st.Lease.Release || st.Lease.LeaseID != "sl-ui1" {
		t.Fatalf("unexpected state %s", b)
	}
	// The zero-secret link telemetry: a value outside the closed path
	// enum never reaches the page.
	if l := st.Lease.Link; l == nil || *l != (LinkView{State: "live", Epoch: 3, RTTMs: 112, Reconnects: 1}) {
		t.Fatalf("lease link = %+v", st.Lease.Link)
	}

	// POST /api/release: same mutation guards as /api/session plus the token.
	guarded := []struct {
		name string
		opts []reqOpt
		want int
	}{
		{"no token", sessionPost(srv), http.StatusUnauthorized},
		{"no origin", []reqOpt{auth, withHeader("Sec-Fetch-Site", "same-origin"), withHeader("Content-Type", "application/json")}, http.StatusForbidden},
		{"cross site", []reqOpt{auth, withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "cross-site"), withHeader("Content-Type", "application/json")}, http.StatusForbidden},
		{"form post", []reqOpt{auth, withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "same-origin"), withHeader("Content-Type", "text/plain")}, http.StatusUnsupportedMediaType},
	}
	for _, tc := range guarded {
		if resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", tc.opts...); resp.StatusCode != tc.want {
			t.Fatalf("release %s: %d %s, want %d", tc.name, resp.StatusCode, b, tc.want)
		}
	}
	if resp, b := do(t, srv, http.MethodPost, "/api/release", `{"x":1}`, sessionPost(srv, auth)...); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("release with unknown field: %d %s", resp.StatusCode, b)
	}
	if n := releases.Load(); n != 0 {
		t.Fatalf("refused requests reached Release %d times", n)
	}

	// A failed release is reported and can be retried.
	failure := error(errors.New("owner did not confirm"))
	releaseErr.Store(&failure)
	if resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", sessionPost(srv, auth)...); resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), "owner did not confirm") {
		t.Fatalf("failed release: %d %s", resp.StatusCode, b)
	}
	releaseErr.Store(nil)
	resp, b = do(t, srv, http.MethodPost, "/api/release", "{}", sessionPost(srv, auth)...)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("release: %d %s", resp.StatusCode, b)
	}
	if err := json.Unmarshal(b, &st); err != nil || !st.Released || st.Lease == nil || st.Lease.Release {
		t.Fatalf("post-release state %s (%v)", b, err)
	}
	// Repeating a successful release is idempotent and never calls Release again.
	if resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", sessionPost(srv, auth)...); resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat release: %d %s", resp.StatusCode, b)
	}
	if n := releases.Load(); n != 2 {
		t.Fatalf("Release called %d times, want 2 (one failure, one success)", n)
	}
}

func TestReleaseRefusedWithoutBoundLease(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	token := exchange(t, srv)
	auth := withHeader(HeaderSessionToken, token)
	resp, b := do(t, srv, http.MethodGet, "/api/state", "", auth)
	var st StateView
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &st) != nil || st.Lease != nil {
		t.Fatalf("unbound state: %d %s", resp.StatusCode, b)
	}
	if resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", sessionPost(srv, auth)...); resp.StatusCode != http.StatusConflict {
		t.Fatalf("unbound release: %d %s", resp.StatusCode, b)
	}
}

// TestScreenUIPageHarness is the Playwright E2E's page harness for the lease
// half of the UI (countdown and release), which needs a bound lease: it
// serves a real Server over the given screen.sock with a fake lease expiring
// in DEVICE_SLOT_SCREENUI_HARNESS_TTL seconds, prints the launch URL, and
// reports each release call. It runs only when the E2E asks for it.
func TestScreenUIPageHarness(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_SCREENUI_HARNESS") != "1" {
		t.Skip("set DEVICE_SLOT_SCREENUI_HARNESS=1 to run the screen ui page harness")
	}
	sock := os.Getenv("DEVICE_SLOT_SCREENUI_HARNESS_SOCKET")
	ttl, err := time.ParseDuration(os.Getenv("DEVICE_SLOT_SCREENUI_HARNESS_TTL") + "s")
	if err != nil {
		t.Fatalf("DEVICE_SLOT_SCREENUI_HARNESS_TTL: %v", err)
	}
	expires := time.Now().Add(ttl)
	var mu sync.Mutex
	// DEVICE_SLOT_SCREENUI_HARNESS_LINK_FLIP_FILE: the link reads as a
	// reconnecting direct_lan epoch 1 until that file exists, then as the
	// live relay epoch 2, re-read at most once per second like a borrow
	// --hold lease's link over its control socket.
	flipFile := os.Getenv("DEVICE_SLOT_SCREENUI_HARNESS_LINK_FLIP_FILE")
	live := LinkView{State: "live", Path: "relay", Epoch: 2, RTTMs: 112, Reconnects: 1}
	var (
		linkMu   sync.Mutex
		link     = live
		linkRead time.Time
	)
	readLink := func() LinkView {
		if flipFile == "" {
			return live
		}
		linkMu.Lock()
		defer linkMu.Unlock()
		if time.Since(linkRead) >= time.Second {
			linkRead = time.Now()
			if _, err := os.Stat(flipFile); err == nil {
				link = live
			} else {
				link = LinkView{State: "reconnecting", Path: "direct_lan", Epoch: 1}
			}
		}
		return link
	}
	srv, err := Start(Config{
		SocketPath: sock,
		Lease: func() (Lease, bool) {
			l := readLink()
			return Lease{LeaseID: "sl-page-harness", Serial: "fake-browser-1", ExpiresAt: expires, Link: &l}, true
		},
		Release: func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			fmt.Println("DS_UI_EVENT=release")
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	fmt.Printf("DS_UI_READY=%s\n", u)
	mu.Unlock()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-sigCh:
	case <-time.After(60 * time.Second):
	}
}

// setTimeouts shortens the socket deadlines for one test.
func setTimeouts(t *testing.T, read, write, host time.Duration) {
	t.Helper()
	r, w, h := httpReadTimeout, httpWriteTimeout, hostWriteTimeout
	httpReadTimeout, httpWriteTimeout, hostWriteTimeout = read, write, host
	t.Cleanup(func() { httpReadTimeout, httpWriteTimeout, hostWriteTimeout = r, w, h })
}

func TestStalledHTTPClientIsDisconnected(t *testing.T) {
	setTimeouts(t, 300*time.Millisecond, 300*time.Millisecond, hostWriteTimeout)
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	// A refused request that promises a body it never sends: the server must
	// not keep the socket (and a goroutine) waiting for it.
	c, err := net.Dial("tcp4", srv.Host())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "POST /api/session HTTP/1.1\r\nHost: "+srv.Host()+"\r\nContent-Type: application/json\r\nContent-Length: 4096\r\n\r\n{"); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	_, err = io.Copy(io.Discard, c)
	if err != nil {
		t.Fatalf("connection still open after %v: %v", time.Since(start), err)
	}
}

func TestWebSocketOutlivesHTTPDeadlines(t *testing.T) {
	setTimeouts(t, 200*time.Millisecond, 200*time.Millisecond, hostWriteTimeout)
	fake := startFakeScreenSock(t, "interact")
	srv := startServer(t, fake.path)
	token := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, wsAuthPrefix+token)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if typ, _ := readRecord(ctx, t, c); typ != recordHello {
		t.Fatalf("first record type %d", typ)
	}
	time.Sleep(600 * time.Millisecond) // well past both HTTP deadlines
	sendRecord(ctx, t, c, recordControl, map[string]any{"op": "echo", "nonce": 7})
	if typ, body := readRecord(ctx, t, c); typ != recordAck || fmt.Sprint(body["echo_nonce"]) != "7" {
		t.Fatalf("echo after HTTP deadlines: %d %v", typ, body)
	}
}

func TestStalledScreenSockFreesStreamSlot(t *testing.T) {
	setTimeouts(t, httpReadTimeout, httpWriteTimeout, 300*time.Millisecond)
	fake := startFakeScreenSock(t, "interact")
	fake.stall.Store(true)
	srv := startServer(t, fake.path)
	token := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, wsAuthPrefix+token)
	if err != nil {
		t.Fatal(err)
	}
	if typ, _ := readRecord(ctx, t, c); typ != recordHello {
		t.Fatalf("first record type %d", typ)
	}
	// Fill the AF_UNIX buffer with large input records the host never reads,
	// then drop the tab.
	pad := strings.Repeat("x", 60*1024)
	for i := 1; i <= 32; i++ {
		var buf bytes.Buffer
		_ = writeRecord(&buf, recordInput, map[string]any{"id": i, "epoch": 1, "op": "text", "text": pad})
		wctx, wcancel := context.WithTimeout(ctx, time.Second)
		err := c.Write(wctx, websocket.MessageBinary, buf.Bytes())
		wcancel()
		if err != nil {
			break // the bridge stopped reading: the AF_UNIX buffer is full
		}
	}
	_ = c.CloseNow()
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.mu.Lock()
		n := len(srv.streams)
		srv.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d stream(s) still held by a stalled screen.sock after the tab left", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSlowReleaseOutlivesHTTPWriteTimeout(t *testing.T) {
	setTimeouts(t, 200*time.Millisecond, 200*time.Millisecond, hostWriteTimeout)
	fake := startFakeScreenSock(t, "interact")
	srv, err := Start(Config{
		SocketPath: fake.path,
		Lease:      func() (Lease, bool) { return Lease{LeaseID: "sl-slow", Serial: "s"}, true },
		Release: func(context.Context) error {
			time.Sleep(700 * time.Millisecond)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	token := exchange(t, srv)
	resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", sessionPost(srv, withHeader(HeaderSessionToken, token))...)
	var st StateView
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &st) != nil || !st.Released {
		t.Fatalf("slow release: %d %s", resp.StatusCode, b)
	}
}

func TestReleaseBodyMustBeEmptyObject(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	var calls atomic.Int32
	srv, err := Start(Config{
		SocketPath: fake.path,
		Lease:      func() (Lease, bool) { return Lease{LeaseID: "sl-b", Serial: "s"}, true },
		Release:    func(context.Context) error { calls.Add(1); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	opts := sessionPost(srv, withHeader(HeaderSessionToken, exchange(t, srv)))
	for _, body := range []string{"null", "[]", `""`, "0", "{} {}", `{"a":1}`} {
		if resp, b := do(t, srv, http.MethodPost, "/api/release", body, opts...); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("release body %s: %d %s, want 400", body, resp.StatusCode, b)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("malformed bodies reached Release %d times", n)
	}
}

// The production release removes the lease record it releases; a retry
// must still get the completed release, not "no releasable lease".
func TestReleaseReplaysAfterLeaseIsGone(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	var calls atomic.Int32
	var gone atomic.Bool
	srv, err := Start(Config{
		SocketPath: fake.path,
		Lease: func() (Lease, bool) {
			if gone.Load() {
				return Lease{}, false
			}
			return Lease{LeaseID: "sl-g", Serial: "s"}, true
		},
		Release: func(context.Context) error { calls.Add(1); gone.Store(true); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	opts := sessionPost(srv, withHeader(HeaderSessionToken, exchange(t, srv)))
	for i := 0; i < 2; i++ {
		resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", opts...)
		var st StateView
		if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &st) != nil || !st.Released {
			t.Fatalf("release #%d: %d %s", i+1, resp.StatusCode, b)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("Release called %d times, want 1", n)
	}
}

// An overlapping retry that reads the lease while the first release is
// still running, and only learns its result after that release removed the
// lease, must still report the completed release.
func TestOverlappingReleaseRetryReplays(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	var leaseCalls, releases atomic.Int32
	var gone atomic.Bool
	releaseStarted, finishRelease := make(chan struct{}), make(chan struct{})
	retryInLease, resumeRetry := make(chan struct{}), make(chan struct{})
	srv, err := Start(Config{
		SocketPath: fake.path,
		Lease: func() (Lease, bool) {
			if leaseCalls.Add(1) == 2 { // the retry's lookup
				close(retryInLease)
				<-resumeRetry
			}
			if gone.Load() {
				return Lease{}, false
			}
			return Lease{LeaseID: "sl-o", Serial: "s"}, true
		},
		Release: func(context.Context) error {
			releases.Add(1)
			close(releaseStarted)
			<-finishRelease
			gone.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	opts := sessionPost(srv, withHeader(HeaderSessionToken, exchange(t, srv)))
	type result struct {
		code int
		body []byte
	}
	post := func() <-chan result {
		ch := make(chan result, 1)
		go func() {
			resp, b := do(t, srv, http.MethodPost, "/api/release", "{}", opts...)
			ch <- result{resp.StatusCode, b}
		}()
		return ch
	}
	first := post()
	<-releaseStarted
	retry := post()
	<-retryInLease
	close(finishRelease)
	if r := <-first; r.code != http.StatusOK {
		t.Fatalf("first release: %d %s", r.code, r.body)
	}
	close(resumeRetry)
	if r := <-retry; r.code != http.StatusOK {
		t.Fatalf("overlapping retry after a completed release: %d %s", r.code, r.body)
	}
	if n := releases.Load(); n != 1 {
		t.Fatalf("Release called %d times, want 1", n)
	}
}

func TestPendingLendWebURLRequiresAuthAndClearsAfterActivation(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	var active atomic.Bool
	srv, err := Start(Config{
		SocketPath: fake.path,
		Pending: func() *PendingView {
			if active.Load() {
				return nil
			}
			return &PendingView{
				Stage:             "waiting_for_provider",
				CallerFingerprint: "8f3c91a4b20e7d55",
				Rights:            "interact",
				OfferExpiresUnix:  time.Now().Add(10 * time.Minute).Unix(),
				LendWebURL:        "https://relay.example.test/slot/open#v=2&r=deadbeef",
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Unauthenticated /api/state must fail closed with 401 and never leak lend_web_url.
	resp, b := do(t, srv, http.MethodGet, "/api/state", "", withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "same-origin"))
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(string(b), "deadbeef") {
		t.Fatalf("unauthenticated /api/state: %d %s", resp.StatusCode, b)
	}

	// Authenticated /api/state returns lend_web_url while pending.
	tok := exchange(t, srv)
	resp, b = do(t, srv, http.MethodGet, "/api/state", "", withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "same-origin"), withHeader(HeaderSessionToken, tok))
	var st StateView
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &st) != nil || st.Pending == nil || st.Pending.LendWebURL != "https://relay.example.test/slot/open#v=2&r=deadbeef" {
		t.Fatalf("pending /api/state: %d %s", resp.StatusCode, b)
	}

	// Once pending clears (after Grant activation), lend_web_url is omitted.
	active.Store(true)
	resp, b = do(t, srv, http.MethodGet, "/api/state", "", withHeader("Origin", srv.Origin()), withHeader("Sec-Fetch-Site", "same-origin"), withHeader(HeaderSessionToken, tok))
	st = StateView{}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &st) != nil || st.Pending != nil || strings.Contains(string(b), "deadbeef") {
		t.Fatalf("post-activation /api/state leaked pending: %d %s", resp.StatusCode, b)
	}
}

func TestWSDisconnectWhileResolvingFreesStreamSlot(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	readyCh := make(chan struct{})
	var activeResolves atomic.Int32
	resolveDoneCh := make(chan error, maxActiveStreams+4)

	srv, err := Start(Config{
		ResolveSocket: func(ctx context.Context) (string, error) {
			activeResolves.Add(1)
			defer activeResolves.Add(-1)
			select {
			case <-readyCh:
				return fake.path, nil
			case <-ctx.Done():
				resolveDoneCh <- ctx.Err()
				return "", ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	tok := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Simulate more than maxActiveStreams same-tab reloads while ResolveSocket is
	// blocked waiting for Grant. Each closed WebSocket must cancel ResolveSocket
	// promptly and free its stream slot so reload never hits HTTP 429.
	for i := 0; i < maxActiveStreams+2; i++ {
		c, resp, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, wsAuthPrefix+tok)
		if err != nil {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			t.Fatalf("reload cycle %d dial failed (status=%d): %v", i+1, status, err)
		}
		if i%2 == 0 {
			_ = c.Close(websocket.StatusNormalClosure, "tab reloaded")
		} else {
			_ = c.CloseNow()
		}

		select {
		case rerr := <-resolveDoneCh:
			if !errors.Is(rerr, context.Canceled) {
				t.Fatalf("reload cycle %d ResolveSocket err = %v, want context.Canceled", i+1, rerr)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("reload cycle %d: ResolveSocket did not cancel within 1s after client WS disconnect (activeResolves=%d)", i+1, activeResolves.Load())
		}

		deadline := time.Now().Add(1 * time.Second)
		for {
			srv.mu.Lock()
			n := len(srv.streams)
			srv.mu.Unlock()
			if n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("reload cycle %d: %d stream(s) still held after client WS disconnect", i+1, n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Next connection upgrades cleanly while pending, then bridges hello and
	// control records end-to-end once readyCh fires (never HTTP 429).
	c, resp, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, wsAuthPrefix+tok)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("final dial after %d reload cycles failed (status=%d): %v", maxActiveStreams+2, status, err)
	}
	defer c.CloseNow()

	// Send an early control echo frame before readyCh fires to verify pre-ready
	// frames are preserved and delivered once screen.sock connects.
	sendRecord(ctx, t, c, recordControl, map[string]any{"op": "echo", "nonce": 42})

	close(readyCh)

	typ, hello := readRecord(ctx, t, c)
	if typ != recordHello || hello["rights"] != "interact" {
		t.Fatalf("first record %#x %v, want interact hello", typ, hello)
	}
	typ, ack := readRecord(ctx, t, c)
	if typ != recordAck || ack["ok"] != true || fmt.Sprint(ack["echo_nonce"]) != "42" {
		t.Fatalf("early echo ack %#x %v, want echo_nonce=42", typ, ack)
	}
}

func TestWSEarlyInputRefusedWhileResolving(t *testing.T) {
	fake := startFakeScreenSock(t, "interact")
	readyCh := make(chan struct{})
	srv, err := Start(Config{
		ResolveSocket: func(ctx context.Context) (string, error) {
			select {
			case <-readyCh:
				return fake.path, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	tok := exchange(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, _, err := dialWS(ctx, srv, srv.Origin(), WSSubprotocol, wsAuthPrefix+tok)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()

	// Before host hello arrives, input records must be refused with service_not_allowed.
	sendRecord(ctx, t, c, recordInput, map[string]any{"id": 99, "epoch": 1, "op": "key", "action": "down", "keycode": 4})
	typ, ack := readRecord(ctx, t, c)
	if typ != recordAck || ack["ok"] != false || ack["code"] != "service_not_allowed" || ack["id"] != float64(99) {
		t.Fatalf("pre-hello input ack = %#x %v, want service_not_allowed for id 99", typ, ack)
	}

	close(readyCh)
	if typ, hello := readRecord(ctx, t, c); typ != recordHello || hello["rights"] != "interact" {
		t.Fatalf("post-ready record = %#x %v, want interact hello", typ, hello)
	}
	if n := fake.inputCount(); n != 0 {
		t.Fatalf("pre-hello input reached screen.sock (%d times)", n)
	}
}

func TestSetEndedAndWaitEndedDelivered(t *testing.T) {
	srv, err := Start(Config{
		ResolveSocket: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
		Pending: func() *PendingView {
			return &PendingView{Stage: "waiting_for_provider", Rights: "view"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	if srv.HasActiveSessions() {
		t.Fatal("HasActiveSessions should be false before boot exchange")
	}

	srv.SetEnded("not_found", "no device offer is waiting\nfor this link")
	// Second call must not overwrite the first terminal cause.
	srv.SetEnded("internal", "ignored")

	waitDone := make(chan struct{})
	go func() {
		srv.WaitEndedDelivered(context.Background(), 2*time.Second)
		close(waitDone)
	}()

	// Hold while the browser tab is still launching with the minted #boot= token.
	select {
	case <-waitDone:
		t.Fatal("WaitEndedDelivered returned before pending boot tab fetched /api/state")
	case <-time.After(50 * time.Millisecond):
	}

	boot := strings.TrimPrefix(launchURL[strings.Index(launchURL, "#boot="):], "#boot=")
	req, _ := http.NewRequest(http.MethodPost, srv.Origin()+"/api/session", strings.NewReader(`{"boot":"`+boot+`"}`))
	req.Header.Set("Origin", srv.Origin())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("session exchange: %v", err)
	}
	var ex struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ex); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ex.Token == "" {
		t.Fatalf("session exchange status=%d token=%q", resp.StatusCode, ex.Token)
	}
	if !srv.HasActiveSessions() {
		t.Fatal("HasActiveSessions should be true after boot exchange")
	}

	sreq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
	sreq.Header.Set(HeaderSessionToken, ex.Token)
	sresp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	var st StateView
	if err := json.NewDecoder(sresp.Body).Decode(&st); err != nil {
		t.Fatalf("decode /api/state: %v", err)
	}
	_ = sresp.Body.Close()
	if st.Pending != nil {
		t.Fatalf("ended state must clear pending, got %+v", st.Pending)
	}
	if st.End == nil || st.End.Code != "not_found" || !strings.Contains(st.End.Message, "no device offer is waiting") || strings.Contains(st.End.Message, "\n") {
		t.Fatalf("unexpected end view: %+v", st.End)
	}

	select {
	case <-waitDone:
	case <-time.After(1 * time.Second):
		t.Fatal("WaitEndedDelivered did not unblock after /api/state delivered end")
	}
}
