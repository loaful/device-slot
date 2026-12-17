package broker

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/loaful/device-slot/internal/relayproto"
)

type chanEvents struct {
	mu  sync.Mutex
	evs []string
}

func (c *chanEvents) OnDataFrame(string, string, string, []byte) ([]byte, bool) { return nil, false }

func (c *chanEvents) OnDataChannel(lease, channel string, ev ChannelEvent) {
	c.mu.Lock()
	c.evs = append(c.evs, lease+"/"+channel+":"+string(ev))
	c.mu.Unlock()
}

func (c *chanEvents) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		got := strings.Join(c.evs, " ")
		c.mu.Unlock()
		if strings.Contains(got, want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("no %q in %v", want, c.evs)
}

// A ChannelObserver sees a channel reserved, paired and closed, a stale
// pending socket leave, and each refusal by its code: 1008 for a duplicate
// role, 1013 at the pending limit, and 429 at the active channel limit.
func TestChannelObserverSeesTheDataChannelLifecycle(t *testing.T) {
	obs := &chanEvents{}
	bs, err := NewServer(Config{PathPrefix: "/slot", Observer: obs, MaxActiveChannels: 1, MaxPendingRend: 2, RendezvousTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer ts.Close()
	wsBase, _ := relayproto.NormalizeWSURL(ts.URL + "/slot")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func(lease, ch, role string) (*websocket.Conn, error) {
		ws, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id="+lease+"&channel="+ch+"&role="+role, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		return ws, err
	}
	closeCode := func(ws *websocket.Conn) websocket.StatusCode {
		_, _, err := ws.Read(ctx)
		return websocket.CloseStatus(err)
	}

	host, err := dial("sl-a", "c1", relayproto.RoleHost)
	if err != nil {
		t.Fatal(err)
	}
	obs.waitFor(t, "sl-a/c1:pending")
	dup, err := dial("sl-a", "c1", relayproto.RoleHost)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(dup); code != websocket.StatusPolicyViolation {
		t.Fatalf("duplicate host closed %d, want 1008", code)
	}
	obs.waitFor(t, "sl-a/c1:rejected_1008")
	caller, err := dial("sl-a", "c1", relayproto.RoleCaller)
	if err != nil {
		t.Fatal(err)
	}
	obs.waitFor(t, "sl-a/c1:paired")
	obs.waitFor(t, "sl-a/c1:pending_gone")

	if _, err := dial("sl-b", "c1", relayproto.RoleHost); err == nil {
		t.Fatal("a dial past the active channel limit upgraded")
	}
	obs.waitFor(t, "sl-b/c1:rejected_429")

	_ = caller.Close(websocket.StatusNormalClosure, "")
	_ = host.Close(websocket.StatusNormalClosure, "")
	obs.waitFor(t, "sl-a/c1:closed")

	p1, err := dial("sl-c", "c1", relayproto.RoleHost)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := dial("sl-c", "d1", relayproto.RoleHost)
	if err != nil {
		t.Fatal(err)
	}
	obs.waitFor(t, "sl-c/d1:pending")
	p3, err := dial("sl-c", "v1-1", relayproto.RoleHost)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(p3); code != websocket.StatusTryAgainLater {
		t.Fatalf("third pending closed %d, want 1013", code)
	}
	obs.waitFor(t, "sl-c/v1-1:rejected_1013")
	closeCode(p1) // the stale pending sockets time out
	closeCode(p2)
	obs.waitFor(t, "sl-c/c1:pending_gone")
	obs.waitFor(t, "sl-c/d1:pending_gone")
}

// occupancy counts pending reservations as the observer sees them and
// records PendingGone only after a delay, like a slow observer.
type occupancy struct {
	mu        sync.Mutex
	now, peak int
	pending   chan string
}

func (o *occupancy) OnDataFrame(string, string, string, []byte) ([]byte, bool) { return nil, false }

func (o *occupancy) OnDataChannel(lease, channel string, ev ChannelEvent) {
	switch ev {
	case ChannelPending:
		o.mu.Lock()
		o.now++
		o.peak = max(o.peak, o.now)
		o.mu.Unlock()
		o.pending <- channel
	case ChannelPendingGone:
		time.Sleep(200 * time.Millisecond)
		o.mu.Lock()
		o.now--
		o.mu.Unlock()
	}
}

// The observed pending occupancy is the broker's own: with one pending
// reservation allowed, pairing c1 and then reserving d1 never reads as two
// pending channels, however slowly the observer records the departure.
func TestChannelObserverPendingPeakIsTheBrokers(t *testing.T) {
	obs := &occupancy{pending: make(chan string, 8)}
	bs, err := NewServer(Config{PathPrefix: "/slot", Observer: obs, MaxPendingRend: 1, RendezvousTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer ts.Close()
	wsBase, _ := relayproto.NormalizeWSURL(ts.URL + "/slot")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func(ch, role string) *websocket.Conn {
		ws, _, err := websocket.Dial(ctx, wsBase+"/v1/data?lease_id=sl-p&channel="+ch+"&role="+role, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	h1 := dial("c1", relayproto.RoleHost)
	defer h1.CloseNow()
	if got := <-obs.pending; got != "c1" {
		t.Fatalf("pending %q, want c1", got)
	}
	c1 := dial("c1", relayproto.RoleCaller)
	defer c1.CloseNow()
	d1 := dial("d1", relayproto.RoleHost)
	defer d1.CloseNow()
	select {
	case <-obs.pending:
	case <-time.After(5 * time.Second):
		t.Fatal("d1 was never reserved")
	}
	time.Sleep(300 * time.Millisecond)
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if obs.peak > 1 {
		t.Fatalf("observed pending peak %d with one reservation allowed", obs.peak)
	}
}
