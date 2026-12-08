package broker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/relayproto"
)

func lendTestRID(n int) string {
	return fmt.Sprintf("%032x", n)
}

func startLendBroker(t *testing.T, cfg Config) (string, string, *Server) {
	t.Helper()
	if cfg.PathPrefix == "" {
		cfg.PathPrefix = "/slot"
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.Close()
	})
	wsBase, err := relayproto.NormalizeWSURL(ts.URL + srv.PathPrefix())
	if err != nil {
		t.Fatal(err)
	}
	return ts.URL + srv.PathPrefix(), wsBase, srv
}

func TestLendQueryValidationAndNonWebSocketRefusal(t *testing.T) {
	httpBase, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-lend-val"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r0 := lendTestRID(0xabcdef)
	past := time.Now().Add(-5 * time.Second).Unix()
	future := time.Now().Add(2 * time.Minute).Unix()

	badQueries := []string{
		"id=bad&role=caller",
		"id=" + "00000000000000000000000000ABCDEF" + "&role=caller",
		"id=" + r0[:30] + "&role=caller",
		"id=" + r0 + "&role=admin",
		"role=caller",
		"id=" + r0 + "&role=caller&i=secret",
		"id=" + r0 + "&role=caller&id=" + r0,
		fmt.Sprintf("id=%s&role=host&exp=%d", r0, future),
		fmt.Sprintf("id=%s&role=caller&exp=%d", r0, past),
		"id=" + r0 + "&role=caller&exp=0",
		"id=" + r0 + "&role=caller&exp=%31%32",
	}
	for _, q := range badQueries {
		ws, resp, err := websocket.Dial(ctx, wsBase+"/v1/lend?"+q, &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err == nil {
			_ = ws.CloseNow()
			t.Fatalf("query %q unexpectedly upgraded", q)
		}
		if resp == nil || resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("query %q status = %v, want 400", q, resp)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != `{"code":"invalid_input","error":"invalid lend id, role, or exp","ok":false}`+"\n" {
			t.Fatalf("query %q body = %q", q, body)
		}
	}

	// Plain GET without Upgrade -> 426; POST -> 405.
	resp, err := http.Get(httpBase + "/v1/lend?id=" + r0 + "&role=host")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain GET status = %d, want 426", resp.StatusCode)
	}
	postResp, err := http.Post(httpBase+"/v1/lend?id="+r0+"&role=caller", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postResp.StatusCode)
	}
}

func TestLendCallerFirstImmediateHostRefusalAndReentry(t *testing.T) {
	_, wsBase, srv := startLendBroker(t, Config{BrokerID: "brk-lend-pair"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r0 := lendTestRID(10)

	// Host with no waiting caller gets an immediate 404 refusal (no 15s hang).
	start := time.Now()
	hWS, hResp, hErr := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if hErr == nil {
		_ = hWS.CloseNow()
		t.Fatal("host upgraded with no waiting caller")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("host refusal hung for %s", time.Since(start))
	}
	if hResp == nil || hResp.StatusCode != http.StatusNotFound {
		t.Fatalf("host status = %v, want 404", hResp)
	}
	var errBody map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&errBody)
	_ = hResp.Body.Close()
	if errBody["code"] != "not_found" {
		t.Fatalf("host error body = %+v, want not_found", errBody)
	}

	// Caller arrives first.
	exp := time.Now().Add(2 * time.Minute).Unix()
	callerWS, _, err := websocket.Dial(ctx, fmt.Sprintf("%s/v1/lend?id=%s&role=caller&exp=%d", wsBase, r0, exp), &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("caller dial: %v", err)
	}

	// Duplicate caller is refused immediately with 409.
	dupWS, dupResp, dupErr := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if dupErr == nil {
		_ = dupWS.CloseNow()
		t.Fatal("duplicate caller upgraded")
	}
	if dupResp == nil || dupResp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate caller status = %v, want 409", dupResp)
	}
	_ = dupResp.Body.Close()

	// Host arrives second and pairs.
	hostWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("host dial: %v", err)
	}

	// Second host while paired is refused with 409.
	h2WS, h2Resp, h2Err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if h2Err == nil {
		_ = h2WS.CloseNow()
		t.Fatal("second host upgraded on occupied lend route")
	}
	if h2Resp == nil || h2Resp.StatusCode != http.StatusConflict {
		t.Fatalf("second host status = %v, want 409", h2Resp)
	}
	_ = h2Resp.Body.Close()

	// Bidirectional opaque binary splice.
	if err := hostWS.Write(ctx, websocket.MessageBinary, []byte{22, 3, 1, 0, 5}); err != nil {
		t.Fatalf("host write: %v", err)
	}
	mt, got, err := callerWS.Read(ctx)
	if err != nil || mt != websocket.MessageBinary || !bytes.Equal(got, []byte{22, 3, 1, 0, 5}) {
		t.Fatalf("caller read = (%v, %x, %v)", mt, got, err)
	}
	if err := callerWS.Write(ctx, websocket.MessageBinary, []byte{23, 3, 3, 0, 1}); err != nil {
		t.Fatalf("caller write: %v", err)
	}
	mt, got, err = hostWS.Read(ctx)
	if err != nil || mt != websocket.MessageBinary || !bytes.Equal(got, []byte{23, 3, 3, 0, 1}) {
		t.Fatalf("host read = (%v, %x, %v)", mt, got, err)
	}
	if srv.ActiveLendChannels() != 1 {
		t.Fatalf("active_lend_channels = %d, want 1", srv.ActiveLendChannels())
	}

	// Closing host tears down caller and allows caller to re-enter with the same rid.
	_ = hostWS.Close(websocket.StatusNormalClosure, "cancel")
	_, _, rerr := callerWS.Read(ctx)
	if rerr == nil {
		t.Fatal("caller did not observe close after host closed")
	}
	_ = callerWS.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && srv.ActiveLendChannels() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.ActiveLendChannels() != 0 {
		t.Fatalf("active_lend_channels did not return to 0: %d", srv.ActiveLendChannels())
	}

	// Re-entry with the exact same rid succeeds.
	caller2, _, err := websocket.Dial(ctx, fmt.Sprintf("%s/v1/lend?id=%s&role=caller&exp=%d", wsBase, r0, exp), &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("caller re-entry dial: %v", err)
	}
	defer caller2.CloseNow()
	host2, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("host re-entry dial: %v", err)
	}
	defer host2.CloseNow()
	if err := host2.Write(ctx, websocket.MessageBinary, []byte("re-entered")); err != nil {
		t.Fatal(err)
	}
	_, got2, err := caller2.Read(ctx)
	if err != nil || string(got2) != "re-entered" {
		t.Fatalf("re-entry splice got %q, %v", got2, err)
	}
}

func TestLendRejectsFrameBeforePairing(t *testing.T) {
	_, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-lend-early"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r0 := lendTestRID(20)
	callerWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("caller dial: %v", err)
	}
	defer callerWS.CloseNow()

	if err := callerWS.Write(ctx, websocket.MessageBinary, []byte("early-frame")); err != nil {
		t.Fatalf("caller write: %v", err)
	}
	_, _, rerr := callerWS.Read(ctx)
	if rerr == nil {
		t.Fatal("waiting caller stayed open after sending a frame before pairing")
	}
	if status := websocket.CloseStatus(rerr); status != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %v, want %v (err=%v)", status, websocket.StatusPolicyViolation, rerr)
	}

	// Host must see 404 because the waiting caller was evicted.
	deadline := time.Now().Add(2 * time.Second)
	for {
		ws, resp, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=host", &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err == nil {
			_ = ws.CloseNow()
			t.Fatal("host paired with evicted caller")
		}
		if resp != nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("host did not observe 404 after caller eviction: resp=%v err=%v", resp, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLendWaitTimeoutExpiresCaller(t *testing.T) {
	_, wsBase, _ := startLendBroker(t, Config{
		BrokerID:    "brk-lend-timeout",
		LendMaxWait: 120 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r0 := lendTestRID(30)
	callerWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("caller dial: %v", err)
	}
	defer callerWS.CloseNow()

	_, _, rerr := callerWS.Read(ctx)
	if rerr == nil {
		t.Fatal("caller did not expire after LendMaxWait")
	}
	if status := websocket.CloseStatus(rerr); status != websocket.StatusNormalClosure {
		t.Fatalf("timeout close status = %v, want 1000 (err=%v)", status, rerr)
	}
}

func TestLendFreeTierCapsPendingActiveBytesFramesRate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Independent lend pending cap (2) + active cap (2) without shrinking /v1/data quotas (S2-5).
	_, wsBase, srvCaps := startLendBroker(t, Config{
		BrokerID:          "brk-lend-caps",
		MaxPendingRend:    2,
		MaxActiveChannels: 2,
		LendMaxPending:    2,
		LendMaxActive:     2,
		LendMaxFrames:     4,
		LendMaxBytes:      2048,
		LendRatePerMin:    100,
	})

	c1, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(100)+"&role=caller", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	defer c1.CloseNow()
	c2, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(101)+"&role=caller", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.CloseNow()
	if ws, resp, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(102)+"&role=caller", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled}); err == nil {
		_ = ws.CloseNow()
		t.Fatal("3rd pending caller exceeded LendMaxPending=2")
	} else if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd pending status = %v, want 429", resp)
	} else {
		_ = resp.Body.Close()
	}

	// /v1/data must still get its full MaxPendingRend=2 while lend pending is full (S2-5).
	d1, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl1&channel=c0&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatalf("/v1/data waiter 1 failed while lend pending full: %v", err)
	}
	defer d1.CloseNow()
	d2, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl2&channel=c0&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatalf("/v1/data waiter 2 failed while lend pending full: %v", err)
	}
	defer d2.CloseNow()

	// Pair both lend channels to fill LendMaxActive=2.
	h1, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(100)+"&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	defer h1.CloseNow()
	h2, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(101)+"&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.CloseNow()

	if ws, resp, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(103)+"&role=caller", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled}); err == nil {
		_ = ws.CloseNow()
		t.Fatal("active cap LendMaxActive=2 exceeded")
	} else if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("active cap status = %v, want 429", resp)
	} else {
		_ = resp.Body.Close()
	}

	// /v1/data active channels stay independent of LendMaxActive (S2-5).
	if srvCaps.StatusSnapshot().ActiveChannels != 0 {
		t.Fatalf("/v1/data active_channels = %d while only lend paired, want 0", srvCaps.StatusSnapshot().ActiveChannels)
	}
	dc1, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl1&channel=c0&role=caller", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatalf("/v1/data pairing failed while lend active full: %v", err)
	}
	defer dc1.CloseNow()
	if err := dc1.Write(ctx, websocket.MessageBinary, []byte("data-ok")); err != nil {
		t.Fatal(err)
	}
	if _, got, err := d1.Read(ctx); err != nil || string(got) != "data-ok" {
		t.Fatalf("/v1/data splice failed while lend active full: %q %v", got, err)
	}
	_ = d1.CloseNow()
	_ = dc1.CloseNow()
	_ = d2.CloseNow()

	// 2. Frame cap (LendMaxFrames=4) on pair 1.
	var received atomic.Int64
	readDone := make(chan error, 1)
	go func() {
		for {
			_, _, rerr := c1.Read(ctx)
			if rerr != nil {
				readDone <- rerr
				return
			}
			received.Add(1)
		}
	}()
	for i := 0; i < 6; i++ {
		_ = h1.Write(ctx, websocket.MessageBinary, []byte{byte(i)})
	}
	rerr := <-readDone
	if received.Load() != 4 {
		t.Fatalf("frame cap received %d frames, want 4 (err=%v)", received.Load(), rerr)
	}
	if status := websocket.CloseStatus(rerr); status != websocket.StatusPolicyViolation {
		t.Fatalf("frame cap close status = %v, want 1008", status)
	}

	// 3. Byte cap (LendMaxBytes=2048) on pair 2.
	var gotChunks atomic.Int64
	readDone2 := make(chan error, 1)
	go func() {
		for {
			_, _, rerr := c2.Read(ctx)
			if rerr != nil {
				readDone2 <- rerr
				return
			}
			gotChunks.Add(1)
		}
	}()
	chunk := make([]byte, 1024)
	for i := 0; i < 4; i++ {
		_ = h2.Write(ctx, websocket.MessageBinary, chunk)
	}
	rerr2 := <-readDone2
	if gotChunks.Load() != 2 {
		t.Fatalf("byte cap received %d chunks, want 2 (err=%v)", gotChunks.Load(), rerr2)
	}
	if status := websocket.CloseStatus(rerr2); status != websocket.StatusPolicyViolation {
		t.Fatalf("byte cap close status = %v, want 1008", status)
	}

	// 4. Rate cap (LendRatePerMin=3) with fake clock window reset.
	var clkMu sync.Mutex
	cur := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return cur
	}
	_, rateWSBase, _ := startLendBroker(t, Config{
		BrokerID:       "brk-lend-rate",
		LendRatePerMin: 3,
		Now:            nowFn,
	})
	for i := 0; i < 3; i++ {
		ws, resp, err := websocket.Dial(ctx, rateWSBase+"/v1/lend?id="+lendTestRID(200)+"&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		if err == nil {
			_ = ws.CloseNow()
			t.Fatal("expected 404")
		}
		if resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("req %d status = %v, want 404", i, resp)
		}
		_ = resp.Body.Close()
	}
	ws, resp, err := websocket.Dial(ctx, rateWSBase+"/v1/lend?id="+lendTestRID(200)+"&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err == nil {
		_ = ws.CloseNow()
		t.Fatal("4th request bypassed LendRatePerMin=3")
	}
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("4th request status = %v, want 429", resp)
	}
	_ = resp.Body.Close()

	// Advancing clock by 1 minute resets the rate window.
	clkMu.Lock()
	cur = cur.Add(time.Minute)
	clkMu.Unlock()
	ws, resp, err = websocket.Dial(ctx, rateWSBase+"/v1/lend?id="+lendTestRID(200)+"&role=host", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	if err == nil {
		_ = ws.CloseNow()
		t.Fatal("expected 404 after window reset")
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("post-window status = %v, want 404", resp)
	}
	_ = resp.Body.Close()
}

type hijackPauseResponseWriter struct {
	http.ResponseWriter
	onHijack func()
}

func (w *hijackPauseResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.onHijack != nil {
		w.onHijack()
	}
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying ResponseWriter is not a Hijacker")
	}
	return hj.Hijack()
}

func (w *hijackPauseResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// TestLendPendingCapCountsInFlightCallerUpgrades reproduces S2-3: two
// concurrent callers racing at the WebSocket Hijack boundary under
// LendMaxPending=1 must admit at most one waiter.
func TestLendPendingCapCountsInFlightCallerUpgrades(t *testing.T) {
	srv, err := NewServer(Config{
		BrokerID:       "brk-lend-inflight",
		LendMaxPending: 1,
		LendRatePerMin: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	inHijack := make(chan struct{})
	releaseHijack := make(chan struct{})
	var firstOnce sync.Once
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hw := &hijackPauseResponseWriter{
			ResponseWriter: w,
			onHijack: func() {
				firstOnce.Do(func() {
					close(inHijack)
					<-releaseHijack
				})
			},
		}
		srv.Handler().ServeHTTP(hw, r)
	})
	ts := httptest.NewServer(wrapped)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.Close()
	}()
	wsBase, err := relayproto.NormalizeWSURL(ts.URL + srv.PathPrefix())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	firstDone := make(chan error, 1)
	var firstWS *websocket.Conn
	go func() {
		ws, _, derr := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(301)+"&role=caller", &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		firstWS = ws
		firstDone <- derr
	}()

	<-inHijack

	// While caller 1 is paused mid-upgrade, caller 2 must be refused with 429.
	ws2, resp2, err2 := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(302)+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	close(releaseHijack)

	if err2 == nil {
		_ = ws2.CloseNow()
		t.Fatal("second concurrent caller bypassed LendMaxPending=1 while first upgrade was in flight")
	}
	if resp2 == nil || resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second caller status = %v, want 429", resp2)
	}
	_ = resp2.Body.Close()

	if derr := <-firstDone; derr != nil {
		t.Fatalf("first caller dial failed: %v", derr)
	}
	_ = firstWS.CloseNow()
}

// TestLendPruneDoesNotBlockUnrelatedHostOrStrandExpiredCaller reproduces S2-4:
// stepping the clock past a waiter's deadline and firing a host on an unrelated
// rid must return 404 immediately without waiting for the expired client's close
// handshake, close the expired caller with 1000, and let Server.Close finish
// cleanly without timing out.
func TestLendPruneDoesNotBlockUnrelatedHostOrStrandExpiredCaller(t *testing.T) {
	var clkMu sync.Mutex
	cur := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return cur
	}
	srv, err := NewServer(Config{
		BrokerID:    "brk-lend-prune",
		LendMaxWait: 100 * time.Millisecond,
		Now:         nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsBase, err := relayproto.NormalizeWSURL(ts.URL + srv.PathPrefix())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Caller connects and deliberately does NOT read yet.
	callerWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(401)+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer callerWS.CloseNow()

	// Step fake clock past the deadline before the real timer fires.
	clkMu.Lock()
	cur = cur.Add(200 * time.Millisecond)
	clkMu.Unlock()

	// An unrelated host request must get 404 immediately, not wait 5s for callerWS's close handshake.
	start := time.Now()
	hWS, hResp, hErr := websocket.Dial(ctx, wsBase+"/v1/lend?id="+lendTestRID(402)+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if hErr == nil {
		_ = hWS.CloseNow()
		t.Fatal("unrelated host unexpectedly upgraded")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("unrelated host 404 blocked for %s on expired waiter close", time.Since(start))
	}
	if hResp == nil || hResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unrelated host status = %v, want 404", hResp)
	}
	_ = hResp.Body.Close()

	// Wait past the real 100ms timer too so both prune and timer.C races are exercised,
	// then read the expired caller's close frame.
	time.Sleep(150 * time.Millisecond)
	_, _, rerr := callerWS.Read(ctx)
	if rerr == nil {
		t.Fatal("expired caller did not close")
	}
	if status := websocket.CloseStatus(rerr); status != websocket.StatusNormalClosure {
		t.Fatalf("expired caller close status = %v, want 1000 (err=%v)", status, rerr)
	}

	// Server.Close must finish promptly with zero stranded handlers.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := srv.Close(closeCtx); err != nil {
		t.Fatalf("Server.Close failed (stranded handler?): %v", err)
	}
}

// TestLendDeadlineExpiresEvenDuringHostUpgrade reproduces S2-7: if a host
// claims a waiting caller and stalls inside WebSocket Hijack past the
// invitation deadline, the caller still closes promptly at the deadline and the
// late host cleans up without publishing the expired pair.
func TestLendDeadlineExpiresEvenDuringHostUpgrade(t *testing.T) {
	srv, err := NewServer(Config{
		BrokerID:    "brk-lend-s27",
		LendMaxWait: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	hostInHijack := make(chan struct{})
	releaseHost := make(chan struct{})
	var hostOnce sync.Once
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("role") == "host" {
			hw := &hijackPauseResponseWriter{
				ResponseWriter: w,
				onHijack: func() {
					hostOnce.Do(func() {
						close(hostInHijack)
						<-releaseHost
					})
				},
			}
			srv.Handler().ServeHTTP(hw, r)
			return
		}
		srv.Handler().ServeHTTP(w, r)
	})
	ts := httptest.NewServer(wrapped)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.Close()
	}()
	wsBase, err := relayproto.NormalizeWSURL(ts.URL + srv.PathPrefix())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r0 := lendTestRID(501)
	callerWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer callerWS.CloseNow()

	hostDone := make(chan *websocket.Conn, 1)
	go func() {
		ws, _, derr := websocket.Dial(ctx, wsBase+"/v1/lend?id="+r0+"&role=host", &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if derr != nil {
			hostDone <- nil
			return
		}
		hostDone <- ws
	}()

	<-hostInHijack

	// While host is stalled inside Hijack, caller MUST close once the 150ms deadline passes.
	readCtx, readCancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer readCancel()
	_, _, rerr := callerWS.Read(readCtx)
	close(releaseHost)
	if rerr == nil || readCtx.Err() != nil {
		t.Fatalf("caller stayed open past 150ms deadline while host stalled in Hijack: rerr=%v ctx=%v", rerr, readCtx.Err())
	}

	if hws := <-hostDone; hws != nil {
		_, _, herr := hws.Read(ctx)
		_ = hws.CloseNow()
		if herr == nil {
			t.Fatal("late host remained open after expired pairing")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && srv.ActiveLendChannels() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.ActiveLendChannels() != 0 {
		t.Fatalf("ActiveLendChannels = %d after aborted pairing, want 0", srv.ActiveLendChannels())
	}
}

// TestLendPairedPostExpiryGrace verifies spec §3:
//   - Default LendPairedGrace is 35s.
//   - Unpaired /v1/lend still expires strictly at offerExpiry (no new pairing after exp).
//   - Already-paired /v1/lend survives past offerExpiry up to offerExpiry + pairedGrace
//     so post-Accept ICE/relay signaling is never truncated, then closes cleanly.
func TestLendPairedPostExpiryGrace(t *testing.T) {
	defSrv, err := NewServer(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if defSrv.cfg.LendPairedGrace != 35*time.Second {
		t.Fatalf("default LendPairedGrace = %s, want 35s", defSrv.cfg.LendPairedGrace)
	}

	srv, err := NewServer(Config{
		BrokerID:        "brk-lend-grace",
		LendMaxWait:     200 * time.Millisecond,
		LendPairedGrace: 350 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.Close()
	}()
	wsBase, err := relayproto.NormalizeWSURL(ts.URL + srv.PathPrefix())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Unpaired caller expires strictly at offerExpiry (200ms); late host gets 404.
	ridUnpaired := lendTestRID(601)
	unpairedCaller, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+ridUnpaired+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unpairedCaller.CloseNow()

	time.Sleep(260 * time.Millisecond)
	lateHost, lateResp, lateErr := websocket.Dial(ctx, wsBase+"/v1/lend?id="+ridUnpaired+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if lateErr == nil {
		_ = lateHost.CloseNow()
		t.Fatal("late host paired after offerExpiry on unpaired lend")
	}
	if lateResp == nil || lateResp.StatusCode != http.StatusNotFound {
		t.Fatalf("late host status = %v, want 404", lateResp)
	}
	_ = lateResp.Body.Close()

	// 2. Paired channel survives past offerExpiry (200ms) during pairedGrace (+350ms = 550ms).
	ridPaired := lendTestRID(602)
	cWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+ridPaired+"&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cWS.CloseNow()

	hWS, _, err := websocket.Dial(ctx, wsBase+"/v1/lend?id="+ridPaired+"&role=host", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hWS.CloseNow()

	// Wait past offerExpiry (200ms) while still well inside offerExpiry + pairedGrace (550ms).
	time.Sleep(280 * time.Millisecond)
	want := []byte("post-expiry-signaling-frame")
	if err := cWS.Write(ctx, websocket.MessageBinary, want); err != nil {
		t.Fatalf("paired caller write after offerExpiry failed: %v", err)
	}
	_, got, err := hWS.Read(ctx)
	if err != nil {
		t.Fatalf("paired host read after offerExpiry failed: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("forwarded frame = %q, want %q", got, want)
	}

	// 3. Once offerExpiry + pairedGrace elapses, the paired channel closes cleanly.
	readCtx, readCancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer readCancel()
	_, _, rerr := hWS.Read(readCtx)
	if rerr == nil || readCtx.Err() != nil {
		t.Fatalf("paired host did not close at offerExpiry + pairedGrace: rerr=%v ctx=%v", rerr, readCtx.Err())
	}
	if status := websocket.CloseStatus(rerr); status != websocket.StatusPolicyViolation {
		t.Fatalf("paired expiry close status = %v, want 1008 (PolicyViolation)", status)
	}
}
