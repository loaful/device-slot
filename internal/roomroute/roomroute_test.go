package roomroute

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/route"
)

// watched counts the TCP connections a broker holds.
type watched struct {
	net.Listener
	mu             sync.Mutex
	opened, closed int
	hold           chan struct{} // non-nil: requests wait for it
	mute           int           // so many requests from now on are never answered
	slow           time.Duration // how late a request is answered
}

func (w *watched) Accept() (net.Conn, error) {
	c, err := w.Listener.Accept()
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.opened++
	w.mu.Unlock()
	return &watchedConn{Conn: c, w: w}, nil
}

func (w *watched) counts() (opened, live int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.opened, w.opened - w.closed
}

type watchedConn struct {
	net.Conn
	w    *watched
	once sync.Once
}

func (c *watchedConn) Close() error {
	c.once.Do(func() { c.w.mu.Lock(); c.w.closed++; c.w.mu.Unlock() })
	return c.Conn.Close()
}

func startBroker(t *testing.T) (*watched, string) {
	t.Helper()
	srv, err := broker.NewServer(broker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	w := &watched{}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		hold := w.hold
		if w.mute > 0 {
			w.mute--
			hold = make(chan struct{})
		}
		slow := w.slow
		w.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done(): // the client hung up
				return
			}
		}
		select {
		case <-time.After(slow):
		case <-r.Context().Done():
			return
		}
		srv.Handler().ServeHTTP(rw, r)
	}))
	w.Listener = ts.Listener
	ts.Listener = w
	ts.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.Close()
	})
	return w, ts.URL + "/slot"
}

type side struct {
	sel *route.Selector
	in  chan string
	got []string // of in, that seen has taken
}

func startSide(t *testing.T, url string, secret []byte, caller bool, mode route.Mode) *side {
	t.Helper()
	room, err := New(url, relayproto.NewRoomTransport(nil, nil), secret, caller)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := route.DeriveKeys(secret, caller)
	if err != nil {
		t.Fatal(err)
	}
	s := &side{in: make(chan string, 1000)}
	start := time.Now()
	deliver := func(c route.Class, b []byte) { s.in <- c.String() + " " + string(b) }
	s.sel = route.New(route.Config{
		Caller: caller, Mode: mode, Keys: keys, Now: func() time.Duration { return time.Since(start) },
		Dial: func(c route.Class, n uint64) route.Dialing { return room.Dial(s.sel, c, n, deliver) },
	})
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				s.sel.Tick()
			}
		}
	}()
	t.Cleanup(func() { close(stop); s.sel.Close() })
	return s
}

func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not within %v: %s", within, what)
}

func (s *side) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-s.in:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%q did not arrive", want)
	}
}

func TestRoomCarriesEveryClassAndLeavesNothingOpen(t *testing.T) {
	w, url := startBroker(t)
	secret := bytes.Repeat([]byte{1}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	for _, s := range []*side{a, b} {
		eventually(t, 5*time.Second, "a relay-only side serves over the room", func() bool { return s.sel.Status().Serving == route.Relay })
	}
	eventually(t, 5*time.Second, "all six sockets open", func() bool { _, live := w.counts(); return live == 6 })
	time.Sleep(50 * time.Millisecond)
	for c := range route.Class(route.Classes) {
		msg := strings.Repeat("x", 100)
		if err := a.sel.Send(c, []byte(msg)); err != nil {
			t.Fatal(err)
		}
		b.expect(t, c.String()+" "+msg)
		if err := b.sel.Send(c, []byte(msg)); err != nil {
			t.Fatal(err)
		}
		a.expect(t, c.String()+" "+msg)
	}
	a.sel.Close()
	b.sel.Close()
	eventually(t, 2*time.Second, "every socket closed", func() bool { _, live := w.counts(); return live == 0 })
	if opened, _ := w.counts(); opened != 6 {
		t.Errorf("%d connections for six sockets: one was prepared or left behind", opened)
	}
}

func TestAbandonedDialClosesItsConnection(t *testing.T) {
	w, url := startBroker(t)
	w.hold = make(chan struct{})
	defer close(w.hold)
	s := startSide(t, url, bytes.Repeat([]byte{2}, 32), true, route.RelayOnly)
	eventually(t, 5*time.Second, "three dials under way", func() bool { _, live := w.counts(); return live == 3 })
	s.sel.Close()
	eventually(t, 2*time.Second, "the abandoned connections closed", func() bool { _, live := w.counts(); return live == 0 })
}

func metEverywhere(sides ...*side) func() bool {
	return func() bool {
		for _, s := range sides {
			if s.sel.Status().Met != [route.Classes]bool{true, true, true} {
				return false
			}
		}
		return true
	}
}

// A lease needs all of its sockets within the 20 s it has to start. One request
// that is never answered costs a part of them, and the socket that takes its
// place stays open.
func TestARequestWithoutAnAnswerIsMadeAgain(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.mute = 6 // the first of every socket
	secret := bytes.Repeat([]byte{4}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, dialBound/2, "every socket of both sides", metEverywhere(a, b))
	if opened, live := w.counts(); opened != 12 || live != 6 {
		t.Errorf("%d connections were made and %d are open, want 12 and 6", opened, live)
	}
	time.Sleep(answerBound + 500*time.Millisecond)
	if opened, live := w.counts(); opened != 12 || live != 6 {
		t.Errorf("later %d connections were made and %d are open, want 12 and 6", opened, live)
	}
}

// A broker behind a slow way answers every request, but later than the first
// dial waits: the next one waits long enough.
func TestASlowAnswerStillOpensTheRoom(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.slow = 2*answerBound + time.Second
	secret := bytes.Repeat([]byte{5}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, dialBound-time.Second, "every socket of both sides", metEverywhere(a, b))
}

// A request that was given up may still reach the broker, after the one that
// took its place, and then takes the seat from the socket in use. The side dials
// again and has it back.
func TestALateJoinDoesNotKeepTheSeat(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	secret := bytes.Repeat([]byte{6}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 5*time.Second, "every socket of both sides", metEverywhere(a, b))
	room, err := New(url, relayproto.NewRoomTransport(nil, nil), secret, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, lane := range lanes {
		ws, _, err := websocket.Dial(t.Context(), room.endpoint+"&lane="+lane, &websocket.DialOptions{HTTPClient: room.client, HTTPHeader: room.header})
		if err != nil {
			t.Fatal(err)
		}
		defer ws.CloseNow() // nobody reads it: it is on its way to a dial that is gone
	}
	for c := range route.Class(route.Classes) {
		want := c.String() + " again"
		var last time.Time
		eventually(t, answerBound, want, func() bool {
			if time.Since(last) > 100*time.Millisecond {
				last = time.Now()
				_, _ = a.sel.Send(c, []byte("again")), b.sel.Send(c, []byte("again"))
			}
			return seen(a, want) && seen(b, want)
		})
	}
	if opened, _ := w.counts(); opened != 12 {
		t.Errorf("%d connections, want 12: six, the three that took a seat late, and three that took it back", opened)
	}
}

// seen reports whether want has arrived at s, now or before.
func seen(s *side, want string) bool {
	for {
		select {
		case got := <-s.in:
			s.got = append(s.got, got)
		default:
			return slices.Contains(s.got, want)
		}
	}
}

func TestADialSaysWhenTheBrokerMayHaveTheRequest(t *testing.T) {
	w, url := startBroker(t)
	w.hold = make(chan struct{})
	defer close(w.hold)
	connect := make(chan struct{})
	room, err := New(url, relayproto.NewRoomTransport(nil, func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-connect
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}), bytes.Repeat([]byte{3}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	s := startSide(t, url, bytes.Repeat([]byte{3}, 32), true, route.RelayOnly)
	d := room.Dial(s.sel, route.Bulk, 1000, nil)
	defer d.Cancel()
	time.Sleep(20 * time.Millisecond)
	if d.Asked() {
		t.Fatal("asked before it is connected")
	}
	close(connect)
	eventually(t, 5*time.Second, "the request on its way", d.Asked)
}

func TestAnotherSecretIsAnotherRoom(t *testing.T) {
	a, err := New("https://broker.example/slot", http.DefaultTransport, bytes.Repeat([]byte{1}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New("https://broker.example/slot", http.DefaultTransport, bytes.Repeat([]byte{2}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	if a.endpoint == b.endpoint {
		t.Error("two secrets name one room")
	}
	for _, v := range a.header["Authorization"] {
		if strings.Contains(a.endpoint, strings.TrimPrefix(v, "Bearer ")) {
			t.Error("the token stands in the URL")
		}
	}
}

// The role token must not travel in the clear, nor to a broker that a user
// name or an odd host in the URL disguises.
func TestRoomRefusesUnsafeBrokers(t *testing.T) {
	for _, u := range []string{"http://broker.example/slot", "ws://192.0.2.1", "https://user:pass@broker.example", "ftp://broker.example", ""} {
		if _, err := New(u, http.DefaultTransport, make([]byte, 32), true); err == nil {
			t.Errorf("%q was taken", u)
		}
	}
	for _, u := range []string{"https://broker.example/slot/", "wss://broker.example", "http://127.0.0.1:9/slot", "ws://localhost:9"} {
		r, err := New(u, http.DefaultTransport, make([]byte, 32), true)
		if err != nil || !strings.HasPrefix(r.endpoint, "ws") {
			t.Errorf("%q: %v", u, err)
		}
	}
}
