package roomroute

import (
	"bufio"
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
	quiet          int           // so many sockets from now on open and carry nothing
	late           int           // so many requests are met at once and answered after 2.5 s
	turns          time.Duration // by turns, a request arrives so late or is answered so late
	turn           bool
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

// takeover wraps the connection that the broker takes over for a WebSocket.
type takeover struct {
	http.ResponseWriter
	wrap func(net.Conn) net.Conn
	hold bool // the answer too, which is written before
}

func (t takeover) WriteHeader(code int) {
	if !t.hold {
		t.ResponseWriter.WriteHeader(code)
	}
}

func (t takeover) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, _, err := t.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	c = t.wrap(c)
	if t.hold {
		h := &bytes.Buffer{}
		h.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
		_ = t.Header().Write(h)
		h.WriteString("\r\n")
		_, _ = c.Write(h.Bytes())
	}
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// quietConn carries nothing either way, once the upgrade is answered.
type quietConn struct{ net.Conn }

func (c *quietConn) Write(b []byte) (int, error) { return len(b), nil }

func (c *quietConn) Read(b []byte) (int, error) {
	for {
		if _, err := c.Conn.Read(b); err != nil {
			return 0, err
		}
	}
}

// lateConn holds back what the broker writes, but not the broker.
type lateConn struct {
	net.Conn
	from time.Time
	mu   sync.Mutex
	held []byte
}

func (c *lateConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().After(c.from) && len(c.held) == 0 {
		return c.Conn.Write(b)
	}
	if len(c.held) == 0 {
		time.AfterFunc(time.Until(c.from), func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			_, _ = c.Conn.Write(c.held)
			c.held = nil
		})
	}
	c.held = append(c.held, b...)
	return len(b), nil
}

// Close leaves what is held its time.
func (c *lateConn) Close() error {
	time.AfterFunc(time.Until(c.from)+50*time.Millisecond, func() { _ = c.Conn.Close() })
	return nil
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
		slow, quiet, late := w.slow, w.quiet > 0, w.quiet == 0 && w.late > 0
		if quiet {
			w.quiet--
		}
		lateBy := 2500 * time.Millisecond
		if late {
			w.late--
		}
		if w.turns > 0 {
			if w.turn = !w.turn; w.turn {
				late, lateBy = true, w.turns
			} else {
				slow = w.turns
			}
		}
		w.mu.Unlock()
		if quiet {
			rw = takeover{rw, func(c net.Conn) net.Conn { return &quietConn{Conn: c} }, false}
		}
		if late {
			from := time.Now().Add(lateBy)
			rw = takeover{rw, func(c net.Conn) net.Conn { return &lateConn{Conn: c, from: from} }, true}
		}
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
	sel  *route.Selector
	met  sync.Map // the room sockets on which the peer was heard, by name
	open sync.Map // the room sockets that opened, by name
	in   chan string
	got  []string // of in, that seen has taken
}

func startSide(t *testing.T, url string, secret []byte, caller bool, mode route.Mode) *side {
	t.Helper()
	return startSideWith(t, url, secret, caller, mode, route.Interactive, route.Picture, route.Bulk)
}

// startSideWith starts a side that has something to send in these classes.
func startSideWith(t *testing.T, url string, secret []byte, caller bool, mode route.Mode, classes ...route.Class) *side {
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
		Observe: func(e route.Event) {
			switch e.What {
			case "opened":
				s.met.Delete(e.Slot)
				s.open.Store(e.Slot, true)
			case "met":
				s.met.Store(e.Slot, true)
			}
		},
	})
	if mode == route.RelayOnly {
		for _, c := range classes { // it has a socket from its first packet on; there is no way for that one yet
			if err := s.sel.Send(c, []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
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

func (s *side) isOpen(slot string) bool { _, ok := s.open.Load(slot); return ok }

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
			for c := range route.Class(route.Classes) {
				if _, ok := s.met.Load("relay/" + c.String()); !ok {
					return false
				}
			}
		}
		return true
	}
}

// One request that is never answered costs a lease about a second. The first
// one is left waiting, because it may only be slow, and ends with its dial.
func TestARequestWithoutAnAnswerIsMadeAgain(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.mute = 6 // the first of every socket
	secret := bytes.Repeat([]byte{4}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 2*time.Second, "every socket of both sides", metEverywhere(a, b))
	time.Sleep(2 * time.Second)
	if opened, _ := w.counts(); opened != 12 {
		t.Errorf("%d connections, want 12: one more for each lost request", opened)
	}
	eventually(t, dialBound+time.Second, "the requests without an answer end", func() bool { _, live := w.counts(); return live == 6 })
}

// Two in a row cost two seconds, once the broker is known to answer others.
func TestTwoRequestsWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	secret := bytes.Repeat([]byte{7}, 32)
	a := startSide(t, url, secret, true, route.RelayOnly)
	eventually(t, 5*time.Second, "one side in the room", func() bool { opened, _ := w.counts(); return opened == 3 })
	time.Sleep(100 * time.Millisecond)
	w.mu.Lock()
	w.mute = 4 // the first of every socket and one of the next
	w.mu.Unlock()
	b := startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 3*time.Second, "every socket of both sides", metEverywhere(a, b))
}

// A lease begins with one socket and opens the others alone, when nothing else
// tells a dial whether the broker answers. Four requests in a row without an
// answer cost it four seconds, not the lease.
func TestALoneDialAsksAsOftenAsThree(t *testing.T) {
	t.Parallel()
	begin := func(t *testing.T, mute int) (*watched, *side, string) {
		t.Parallel()
		w, url := startBroker(t)
		w.mute = mute
		return w, startSideWith(t, url, bytes.Repeat([]byte{8}, 32), true, route.RelayOnly, route.Interactive), url
	}
	t.Run("the first", func(t *testing.T) {
		w, s, _ := begin(t, 4)
		eventually(t, 5*time.Second, "its socket", func() bool { return s.isOpen("relay/interactive") })
		if opened, _ := w.counts(); opened != 5 {
			t.Errorf("%d requests, want 5", opened)
		}
	})
	t.Run("a later one", func(t *testing.T) {
		w, s, url := begin(t, 0)
		peer := startSideWith(t, url, bytes.Repeat([]byte{8}, 32), false, route.RelayOnly, route.Interactive)
		eventually(t, 5*time.Second, "the first sockets", func() bool { return s.isOpen("relay/interactive") && peer.isOpen("relay/interactive") })
		time.Sleep(5500 * time.Millisecond) // its answer tells nothing any more
		w.mu.Lock()
		w.mute = 4
		w.mu.Unlock()
		if err := s.sel.Send(route.Picture, []byte("x")); err != nil {
			t.Fatal(err)
		}
		// The peer opens one to answer on, and loses requests as well.
		eventually(t, 5*time.Second, "both its sockets", func() bool { return s.isOpen("relay/picture") && peer.isOpen("relay/picture") })
		if opened, _ := w.counts(); opened != 8 {
			t.Errorf("%d requests, want 8: 4 sockets and 4 without an answer", opened)
		}
	})
}

// A broker behind a slow way answers every request, but after 11 s. It is asked
// little more than a fast one meanwhile.
func TestASlowAnswerStillOpensTheRoom(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.slow = 11 * time.Second
	secret := bytes.Repeat([]byte{5}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 12*time.Second, "every socket of both sides", metEverywhere(a, b))
	time.Sleep(3 * time.Second) // the other requests of the lead are answered too
	if !metEverywhere(a, b)() {
		t.Error("a later answer took a socket away")
	}
	if opened, _ := w.counts(); opened > 12 {
		t.Errorf("%d connections, want at most twice the 6 of a fast broker", opened)
	}
}

// The requests of one dial may reach the room in another order than they were
// made, and their answers this side in yet another. The socket that has the seat
// in the end is one of theirs, and nobody asks again meanwhile: that would take
// the seat from it once more, 11 s later.
func TestAnswersOutOfOrderNeedNoOtherRequest(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.turns = 11 * time.Second
	secret := bytes.Repeat([]byte{6}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 14*time.Second, "every socket of both sides", metEverywhere(a, b))
	time.Sleep(2 * time.Second)
	if opened, _ := w.counts(); opened > 12 {
		t.Errorf("%d connections, want at most twice the 6 of a fast broker", opened)
	}
}

// A socket that opens and carries nothing is replaced as soon as a ping should
// have come back.
func TestAQuietSocketIsReplaced(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.quiet = 6
	secret := bytes.Repeat([]byte{8}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 1500*time.Millisecond, "every socket of both sides", metEverywhere(a, b))
	eventually(t, 3*time.Second, "the quiet ones closed", func() bool { _, live := w.counts(); return live == 6 })
	if opened, _ := w.counts(); opened != 12 {
		t.Errorf("%d connections were made, want 12", opened)
	}
}

// The room seats the request that reached it last. The answer to an earlier one
// may still come later, and its socket has no seat: it must not replace the one
// in use.
func TestAnOvertakenAnswerIsNotUsed(t *testing.T) {
	t.Parallel()
	w, url := startBroker(t)
	w.late = 1
	secret := bytes.Repeat([]byte{9}, 32)
	a, b := startSide(t, url, secret, true, route.RelayOnly), startSide(t, url, secret, false, route.RelayOnly)
	eventually(t, 2400*time.Millisecond, "every socket of both sides", metEverywhere(a, b))
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if !metEverywhere(a, b)() {
			t.Fatal("the late answer took a socket away")
		}
	}
	eventually(t, 3*time.Second, "the late one closed", func() bool { _, live := w.counts(); return live == 6 })
	if opened, _ := w.counts(); opened != 7 {
		t.Errorf("%d connections were made, want 7", opened)
	}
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
		eventually(t, 5*time.Second, want, func() bool {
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

// Of three overlapping requests the second may be answered, and its socket
// closed for the third, before the first one's socket is told that it lost the
// seat. The closed socket then is no successor: nothing would ever come on it,
// and the selector would leave it alone for five seconds.
func TestAnEndedSocketIsNoSuccessor(t *testing.T) {
	t.Parallel()
	_, url := startBroker(t)
	room, err := New(url, relayproto.NewRoomTransport(nil, nil), bytes.Repeat([]byte{4}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := route.DeriveKeys(bytes.Repeat([]byte{4}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	var number uint64
	sel := route.New(route.Config{
		Caller: true, Mode: route.RelayOnly, Keys: keys, Now: func() time.Duration { return time.Second },
		Dial: func(c route.Class, n uint64) route.Dialing {
			if c == route.Interactive {
				number = n
			}
			return route.Dialing{Cancel: func() {}}
		},
	})
	defer sel.Close()
	sel.UseRoom()
	d := &dial{room: room, sel: sel, c: route.Interactive, n: number, asked: make(chan struct{}, 1), outcomes: make(chan outcome), news: make(chan struct{})}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	defer d.cancel()
	open := func() *socket {
		ws, _, err := websocket.Dial(d.ctx, room.endpoint+"&lane="+lanes[d.c], &websocket.DialOptions{HTTPClient: room.client, HTTPHeader: room.header})
		if err != nil {
			t.Fatal(err)
		}
		s := &socket{ws: ws, dial: d, until: time.Now().Add(time.Minute)}
		s.ctx, s.end = context.WithCancel(context.Background())
		return s
	}
	first, second := open(), open()
	d.live = 1 // the third
	d.wait(first)
	if !d.seat() || d.current.Load() != first {
		t.Fatal("the first socket was not taken")
	}
	first.proven.Store(true)
	d.wait(second)
	if !d.seat() || d.current.Load() != first || d.waiting != second {
		t.Fatal("the second socket did not have to prove its seat")
	}
	second.ended.Store(true)
	first.ended.Store(true)
	if !d.seat() || d.current.Load() != nil || d.waiting != nil {
		t.Fatal("a socket that had ended took the seat, or the dial ended")
	}
	third := open()
	d.wait(third)
	if !d.seat() || d.current.Load() != third {
		t.Fatal("the dial did not go on with the third socket")
	}
	// With no other request under way that is the end of a socket and of its
	// dial, not a dial that failed.
	d.live = 0
	third.ended.Store(true)
	if d.seat() {
		t.Fatal("the dial went on after its only socket had ended")
	}
}

// The Host sends a large packet of nothing after its first frame, once on every
// socket, so that its answer to the Caller's flight is not the first to be lost
// on a way that loses large ones. The Caller sends its own flight then.
func TestTheHostsSocketsArePadded(t *testing.T) {
	t.Parallel()
	_, url := startBroker(t)
	secret := bytes.Repeat([]byte{6}, 32)
	open := func(caller bool) *socket {
		room, err := New(url, relayproto.NewRoomTransport(nil, nil), secret, caller)
		if err != nil {
			t.Fatal(err)
		}
		ws, _, err := websocket.Dial(t.Context(), room.endpoint+"&lane="+lanes[route.Bulk], &websocket.DialOptions{HTTPClient: room.client, HTTPHeader: room.header})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.CloseNow() })
		return &socket{ws: ws, ctx: t.Context(), padded: !room.pad}
	}
	caller, host := open(true), open(false)
	for _, side := range []struct {
		name     string
		from, to *socket
		want     []int
	}{
		{"Host", host, caller, []int{3, relayproto.LargePacket, 4}},
		{"Caller", caller, host, []int{3, 4}},
	} {
		_ = side.from.Send(make([]byte, 3))
		_ = side.from.Send(make([]byte, 4))
		for i, want := range side.want {
			_, b, err := side.to.ws.Read(t.Context())
			if err != nil || len(b) != want {
				t.Fatalf("message %d from the %s has %d bytes (%v), want %d", i+1, side.name, len(b), err, want)
			}
		}
	}
}
