package broker

import (
	"bytes"
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/relayproto"
)

func TestDataPendingFirstPeerDisconnectEvictsEntry(t *testing.T) {
	obs := &chanEvents{}
	srv, err := NewServer(Config{
		PathPrefix:        "/slot",
		RendezvousTimeout: 20 * time.Second,
		Observer:          obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(closeCtx)
		ts.Close()
	}()

	wsBase, err := relayproto.NormalizeWSURL(ts.URL + "/slot")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dial := func(lease, ch, role string) *websocket.Conn {
		t.Helper()
		ws, _, derr := websocket.Dial(ctx, wsBase+"/v1/data?lease_id="+lease+"&channel="+ch+"&role="+role, &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if derr != nil {
			t.Fatalf("dial %s/%s (%s): %v", lease, ch, role, derr)
		}
		return ws
	}

	// Subcase 1: graceful WS close by first host frees slot immediately so a
	// same-role retry is NOT rejected with 1008 and pairs cleanly with caller.
	staleHost := dial("L1", "d1", relayproto.RoleHost)
	obs.waitFor(t, "L1/d1:pending")
	_ = staleHost.Close(websocket.StatusNormalClosure, "gone")

	evictDeadline := time.Now().Add(1 * time.Second)
	for {
		srv.mu.RLock()
		_, stillPending := srv.pendingData["L1/d1"]
		srv.mu.RUnlock()
		if !stillPending {
			break
		}
		if time.Now().After(evictDeadline) {
			t.Fatal("pending L1/d1 entry was not evicted within 1s after first peer graceful close")
		}
		time.Sleep(10 * time.Millisecond)
	}
	obs.waitFor(t, "L1/d1:pending_gone")

	freshHost := dial("L1", "d1", relayproto.RoleHost)
	defer freshHost.CloseNow()
	caller := dial("L1", "d1", relayproto.RoleCaller)
	defer caller.CloseNow()

	obs.waitFor(t, "L1/d1:paired")

	// Verify bidirectional frame delivery between fresh host and caller.
	c2h := []byte("caller-to-fresh-host")
	if err := caller.Write(ctx, websocket.MessageBinary, c2h); err != nil {
		t.Fatalf("caller write: %v", err)
	}
	typ, got, err := freshHost.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, c2h) {
		t.Fatalf("fresh host read = (%v, %q, %v), want binary %q", typ, got, err, c2h)
	}
	h2c := []byte("fresh-host-to-caller")
	if err := freshHost.Write(ctx, websocket.MessageBinary, h2c); err != nil {
		t.Fatalf("fresh host write: %v", err)
	}
	typ, got, err = caller.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, h2c) {
		t.Fatalf("caller read = (%v, %q, %v), want binary %q", typ, got, err, h2c)
	}

	// Verify no spurious 1008 rejection occurred on the same-role retry.
	obs.mu.Lock()
	for _, ev := range obs.evs {
		if ev == "L1/d1:rejected_1008" {
			obs.mu.Unlock()
			t.Fatalf("unexpected 1008 rejection on same-role retry: %v", obs.evs)
		}
	}
	obs.mu.Unlock()

	// Subcase 2: abrupt TCP close (CloseNow) by first host also evicts immediately.
	abruptHost := dial("L1", "d2", relayproto.RoleHost)
	obs.waitFor(t, "L1/d2:pending")
	_ = abruptHost.CloseNow()

	evictDeadline = time.Now().Add(1 * time.Second)
	for {
		srv.mu.RLock()
		_, stillPending := srv.pendingData["L1/d2"]
		srv.mu.RUnlock()
		if !stillPending {
			break
		}
		if time.Now().After(evictDeadline) {
			t.Fatal("pending L1/d2 entry was not evicted within 1s after first peer abrupt close")
		}
		time.Sleep(10 * time.Millisecond)
	}
	obs.waitFor(t, "L1/d2:pending_gone")

	caller2 := dial("L1", "d2", relayproto.RoleCaller)
	defer caller2.CloseNow()
	host2 := dial("L1", "d2", relayproto.RoleHost)
	defer host2.CloseNow()

	msg := []byte("abrupt-recovery-ok")
	if err := caller2.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatalf("caller2 write: %v", err)
	}
	typ, got, err = host2.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, msg) {
		t.Fatalf("host2 read = (%v, %q, %v), want binary %q", typ, got, err, msg)
	}
}

type dirRecorder struct {
	mu   sync.Mutex
	dirs []string
}

func (d *dirRecorder) OnDataFrame(_, _, dir string, _ []byte) ([]byte, bool) {
	d.mu.Lock()
	d.dirs = append(d.dirs, dir)
	d.mu.Unlock()
	return nil, false
}

func TestDataFirstPeerEarlyFrameDeliveredAfterPairing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstRole string
		peerRole  string
		wantFirst string
		wantReply string
	}{
		{"caller_first", relayproto.RoleCaller, relayproto.RoleHost, "c2h", "h2c"},
		{"host_first", relayproto.RoleHost, relayproto.RoleCaller, "h2c", "c2h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &dirRecorder{}
			srv, err := NewServer(Config{
				PathPrefix:        "/slot",
				RendezvousTimeout: 5 * time.Second,
				Observer:          rec,
			})
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(srv.Handler())
			defer func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = srv.Close(closeCtx)
				ts.Close()
			}()

			wsBase, err := relayproto.NormalizeWSURL(ts.URL + "/slot")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			dial := func(role string) *websocket.Conn {
				t.Helper()
				ws, _, derr := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=L2&channel=c1&role="+role, &websocket.DialOptions{
					CompressionMode: websocket.CompressionDisabled,
				})
				if derr != nil {
					t.Fatalf("dial %s: %v", role, derr)
				}
				return ws
			}

			first := dial(tc.firstRole)
			defer first.CloseNow()

			early1 := []byte("early-handshake-frame-1")
			early2 := []byte("early-handshake-frame-2")
			if err := first.Write(ctx, websocket.MessageBinary, early1); err != nil {
				t.Fatalf("first early1 write: %v", err)
			}
			if err := first.Write(ctx, websocket.MessageBinary, early2); err != nil {
				t.Fatalf("first early2 write: %v", err)
			}

			time.Sleep(50 * time.Millisecond)

			second := dial(tc.peerRole)
			defer second.CloseNow()

			for i, want := range [][]byte{early1, early2} {
				typ, got, rerr := second.Read(ctx)
				if rerr != nil || typ != websocket.MessageBinary || !bytes.Equal(got, want) {
					t.Fatalf("second read early #%d = (%v, %q, %v), want binary %q", i+1, typ, got, rerr, want)
				}
			}

			// Verify bidirectional flow continues seamlessly after early flush.
			reply := []byte("peer-reply")
			if err := second.Write(ctx, websocket.MessageBinary, reply); err != nil {
				t.Fatalf("second reply write: %v", err)
			}
			typ, got, err := first.Read(ctx)
			if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, reply) {
				t.Fatalf("first read reply = (%v, %q, %v), want binary %q", typ, got, err, reply)
			}

			followUp := []byte("post-pair-frame")
			if err := first.Write(ctx, websocket.MessageBinary, followUp); err != nil {
				t.Fatalf("first follow-up write: %v", err)
			}
			typ, got, err = second.Read(ctx)
			if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, followUp) {
				t.Fatalf("second read follow-up = (%v, %q, %v), want binary %q", typ, got, err, followUp)
			}

			rec.mu.Lock()
			gotDirs := append([]string(nil), rec.dirs...)
			rec.mu.Unlock()
			wantDirs := []string{tc.wantFirst, tc.wantFirst, tc.wantReply, tc.wantFirst}
			if len(gotDirs) != len(wantDirs) {
				t.Fatalf("observer dirs = %v, want %v", gotDirs, wantDirs)
			}
			for i := range wantDirs {
				if gotDirs[i] != wantDirs[i] {
					t.Fatalf("observer dirs[%d] = %q, want %q (all=%v)", i, gotDirs[i], wantDirs[i], gotDirs)
				}
			}
		})
	}
}

func TestDataFirstPeerEarlyFrameOverflowEvictsPending(t *testing.T) {
	obs := &chanEvents{}
	srv, err := NewServer(Config{
		PathPrefix:        "/slot",
		RendezvousTimeout: 20 * time.Second,
		Observer:          obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(closeCtx)
		ts.Close()
	}()

	wsBase, err := relayproto.NormalizeWSURL(ts.URL + "/slot")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	flooder, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=L3&channel=d1&role=caller", &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("dial flooder: %v", err)
	}
	defer flooder.CloseNow()
	obs.waitFor(t, "L3/d1:pending")

	var closeErr error
	for i := 0; i <= maxEarlyDataFrames+4; i++ {
		if werr := flooder.Write(ctx, websocket.MessageBinary, []byte("x")); werr != nil {
			closeErr = werr
			break
		}
	}
	if closeErr == nil {
		_, _, closeErr = flooder.Read(ctx)
	}
	if status := websocket.CloseStatus(closeErr); status != websocket.StatusPolicyViolation {
		// If Write returned a broken pipe before Read saw the close frame, read once more.
		_, _, rerr := flooder.Read(ctx)
		if rstatus := websocket.CloseStatus(rerr); rstatus != websocket.StatusPolicyViolation {
			t.Fatalf("early-frame flood status = (%d, %d), want 1008 (writeErr=%v readErr=%v)", status, rstatus, closeErr, rerr)
		}
	}
	obs.waitFor(t, "L3/d1:pending_gone")
}

// TestDataPendingDisconnectRetryRace hammers simultaneous first-peer disconnect
// and immediate second-peer arrival on the same key under -race, verifying zero
// leaked handlers (Server.Close drains s.wg promptly) and zero deadlocks.
func TestDataPendingDisconnectRetryRace(t *testing.T) {
	srv, err := NewServer(Config{
		PathPrefix:        "/slot",
		RendezvousTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	wsBase, err := relayproto.NormalizeWSURL(ts.URL + "/slot")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for i := 0; i < 30; i++ {
		urlHost := wsBase + "/v1/data?lease_id=Lrace&channel=d1&role=host"
		ws1, _, err := websocket.Dial(ctx, urlHost, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			t.Fatalf("iter %d dial1: %v", i, err)
		}
		// Drop ws1 and immediately race a fresh same-role dial without waiting.
		_ = ws1.CloseNow()
		ws2, _, err := websocket.Dial(ctx, urlHost, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			t.Fatalf("iter %d dial2: %v", i, err)
		}
		_ = ws2.CloseNow()
	}

	// Server.Close waits on s.wg; any handler stuck on <-pc.done would hang here.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer closeCancel()
	if err := srv.Close(closeCtx); err != nil {
		t.Fatalf("srv.Close hung with leaked handlers: %v", err)
	}
}
