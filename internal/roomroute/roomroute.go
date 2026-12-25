// Package roomroute connects one side of a lease to its room at the broker:
// three replaceable WebSockets, one per traffic class, opened only when the
// route selector asks for them. It dials out and never listens.
package roomroute

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/route"
)

const (
	// dialBound ends the requests of a dial that the broker has not answered.
	dialBound = 20 * time.Second
	// maxTries is how many requests one dial makes.
	maxTries = 6
	// readLimit is above the largest message a peer composes.
	readLimit = 64 << 10
)

// Room is one side's way into the room of its lease.
type Room struct {
	client   *http.Client
	endpoint string // without the lane
	header   http.Header
	pad      bool               // send padding on every new socket
	answers  relayproto.Answers // to the requests of all classes

	mu    sync.Mutex
	dials [route.Classes]int // under way
}

// lead is how many requests the dial of c may make a second apart while the
// broker answers none (relayproto.Answers). One class leads all that dial at the
// moment, and has the requests of those that do not: a lease begins with one
// socket and opens the others alone, and a side that hears nothing makes as many
// requests for one socket as for three.
func (r *Room) lead(c route.Class) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	tries := relayproto.LeadTries
	for other, n := range r.dials {
		switch {
		case n == 0:
			tries++
		case other < int(c):
			return 0
		}
	}
	return tries
}

func (r *Room) underWay(c route.Class, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dials[c] += n
}

// New derives this side's role token and the room's name from the lease
// secret. The broker learns that whoever joins knows the secret, not the
// secret, and nothing is registered with it beforehand. transport makes the
// connections; it must not prepare any that nobody asked for.
func New(broker string, transport http.RoundTripper, secret []byte, caller bool) (*Room, error) {
	base, err := relayproto.NormalizeBrokerURL(broker)
	if err != nil {
		return nil, err
	}
	if base, err = relayproto.NormalizeWSURL(base); err != nil {
		return nil, err
	}
	if len(secret) < 32 {
		return nil, envelope.New(envelope.CodeInternal, "lease secret too short")
	}
	token := func(role string) (t [relayproto.RoomTokenBytes]byte) {
		b, err := hkdf.Expand(sha256.New, secret, "device-slot room "+role, len(t))
		if err != nil {
			panic(err) // fixed, valid length
		}
		copy(t[:], b)
		return t
	}
	callerToken, hostToken := token("caller"), token("host")
	callerHash, hostHash := relayproto.RoomTokenHash(callerToken), relayproto.RoomTokenHash(hostToken)
	role, own, peer := "host", hostToken, callerHash
	if caller {
		role, own, peer = "caller", callerToken, hostHash
	}
	q := url.Values{"name": {relayproto.RoomName(callerHash, hostHash)}, "role": {role}}
	return &Room{
		// The Caller's first flight is large itself. The Host's answer to it is,
		// too, and would be lost only after that one has come through.
		pad:      !caller,
		client:   &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		endpoint: base + "/v1/room?" + q.Encode(),
		header: http.Header{
			"Authorization":           {"Bearer " + hex.EncodeToString(own[:])},
			relayproto.RoomPeerHeader: {hex.EncodeToString(peer[:])},
		},
	}, nil
}

var lanes = [route.Classes]string{
	route.Interactive: relayproto.RoomLaneInteractive,
	route.Picture:     relayproto.RoomLanePicture,
	route.Bulk:        relayproto.RoomLaneBulk,
}

// Dial serves route.Config.Dial: it opens the socket of c as dial n of sel
// and hands every packet that arrives on it to deliver.
//
// One dial may make several requests (relayproto.Answers): the next when the
// last has no answer in time, or when its socket is quiet. The room gives the
// seat to the request that reached it last, so a dial goes on until all of its
// requests are answered: what opens later replaces what opened before, if the
// room says so too.
func (r *Room) Dial(sel *route.Selector, c route.Class, n uint64, deliver func(route.Class, []byte)) route.Dialing {
	d := &dial{
		room: r, sel: sel, c: c, n: n, deliver: deliver,
		asked: make(chan struct{}, 1), outcomes: make(chan outcome), news: make(chan struct{}),
	}
	d.ctx, d.cancel = context.WithTimeout(context.Background(), dialBound)
	r.underWay(c, 1)
	go d.run()
	return d.dialing()
}

type dial struct {
	room    *Room
	sel     *route.Selector
	c       route.Class
	n       uint64
	deliver func(route.Class, []byte)
	live    int // requests under way

	ctx    context.Context
	cancel context.CancelFunc

	everAsked atomic.Bool
	lastAsked atomic.Int64  // Unix nanoseconds; 0 while the last request waits for its connection
	asked     chan struct{} // lastAsked changed
	outcomes  chan outcome
	news      chan struct{} // something changed about a socket
	current   atomic.Pointer[socket]
	waiting   *socket // open, and to prove that it has the seat; only run knows it
}

func (d *dial) dialing() route.Dialing {
	return route.Dialing{Cancel: d.cancel, Asked: d.everAsked.Load}
}

// outcome is how one request ended.
type outcome struct {
	ws      *websocket.Conn
	took    time.Duration
	refused bool
}

// run makes the requests, and it alone decides which socket is the current one.
func (d *dial) run() {
	defer d.cancel()
	defer d.room.underWay(d.c, -1)
	defer func() { d.wait(nil) }()
	var (
		tries int
		again = time.NewTimer(time.Hour) // the next request, or the end of current's proof
	)
	defer again.Stop()
	start := func() {
		tries, d.live = tries+1, d.live+1
		d.lastAsked.Store(0)
		go d.request()
	}
	start()
	for {
		if !d.seat() {
			return
		}
		cur := d.current.Load()
		if d.live == 0 && d.waiting == nil && (cur == nil || cur.proven.Load()) {
			if cur == nil {
				d.sel.RoomFailed(d.c, d.n)
			}
			return
		}
		var (
			at      time.Time
			answers <-chan struct{}
		)
		switch asked := d.lastAsked.Load(); {
		case tries == maxTries || cur != nil && cur.proven.Load():
		case cur != nil && cur.try == tries:
			at = cur.until
		case asked != 0:
			at, answers = d.room.answers.Again(time.Unix(0, asked), tries, d.room.lead(d.c))
		}
		if at.IsZero() {
			again.Reset(time.Hour)
		} else {
			again.Reset(time.Until(at))
		}
		select {
		case <-d.ctx.Done():
			if d.current.Load() == nil {
				d.sel.RoomFailed(d.c, d.n)
			}
			return
		case <-d.asked:
		case <-answers:
		case <-d.news:
		case <-again.C:
			if !at.IsZero() {
				start()
			}
		case o := <-d.outcomes:
			d.live--
			if o.ws != nil {
				d.open(o, tries)
			} else if cur := d.current.Load(); !o.refused && tries < maxTries && (d.live > 0 || cur != nil && !cur.proven.Load()) {
				start() // the others may be lost as well
			}
		}
	}
}

// seat brings current and waiting up to date with what their readers and pongs
// said. false: nobody wants a socket any more.
func (d *dial) seat() bool {
	if w := d.waiting; w != nil && (w.ended.Load() || !w.proven.Load() && !time.Now().Before(w.until)) {
		d.wait(nil)
	}
	cur := d.current.Load()
	over := cur != nil && cur.ended.Load()
	if w := d.waiting; w != nil && (cur == nil || over || !cur.proven.Load() || w.proven.Load()) {
		d.waiting = nil
		if !w.use() {
			return false
		}
		if over {
			_ = cur.Close()
		}
		return true
	}
	if over && d.live == 0 {
		d.sel.RoomClosed(d.c, cur)
		_ = cur.Close()
		return false
	}
	if over {
		// Most likely the room gave the seat to a later request of this dial.
		d.current.Store(nil)
		wanted := d.sel.RoomLost(d.c, d.n, cur, d.dialing())
		_ = cur.Close()
		return wanted
	}
	return true
}

// wait makes s the waiting socket in place of an earlier one.
func (d *dial) wait(s *socket) {
	if d.waiting != nil {
		_ = d.waiting.Close()
	}
	d.waiting = s
}

// request makes one request and reports how it ended.
func (d *dial) request() {
	var asked atomic.Int64
	ctx := relayproto.WithAsked(d.ctx, func() {
		now := time.Now().UnixNano()
		asked.Store(now)
		d.lastAsked.Store(now)
		d.everAsked.Store(true)
		select {
		case d.asked <- struct{}{}:
		default:
		}
	})
	ws, resp, err := websocket.Dial(ctx, d.room.endpoint+"&lane="+lanes[d.c], &websocket.DialOptions{
		HTTPClient: d.room.client, HTTPHeader: d.room.header, CompressionMode: websocket.CompressionDisabled,
	})
	o := outcome{ws: ws, refused: resp != nil}
	if err != nil {
		o.ws = nil
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	} else {
		at := time.Unix(0, asked.Load())
		o.took = time.Since(at)
		d.room.answers.Answered(at)
	}
	select {
	case d.outcomes <- o:
	case <-d.ctx.Done():
		if o.ws != nil {
			_ = o.ws.CloseNow()
		}
	}
}

// open takes in a new socket. While the current one is proven it has to prove
// itself first: the room may have seated it before that one, whose answer was
// faster. Then the room closes it now, and no ping is answered.
func (d *dial) open(o outcome, try int) {
	o.ws.SetReadLimit(readLimit)
	s := &socket{ws: o.ws, dial: d, try: try, padded: !d.room.pad, until: time.Now().Add(relayproto.OverdueAfter(o.took))}
	s.ctx, s.end = context.WithCancel(context.Background())
	relayproto.Prove(s.ctx, s.ws, func() {
		s.proven.Store(true)
		s.tell()
	})
	d.wait(s)
	if !d.seat() { // before anything is read: the selector ignores other sockets
		return
	}
	time.AfterFunc(time.Until(s.until), s.tell)
	go s.read()
}

// socket is one open room socket.
type socket struct {
	ws   *websocket.Conn
	dial *dial
	try  int // how many requests there had been when it opened
	ctx  context.Context
	end  context.CancelFunc
	once sync.Once

	until  time.Time   // when it counts as quiet
	padded bool        // or needs no padding; only Send knows it
	proven atomic.Bool // the broker answers on it
	ended  atomic.Bool // its reader is gone
}

// use makes s the socket of its class. false: it is not wanted any more, and
// neither is another one of this dial.
func (s *socket) use() bool {
	d := s.dial
	old := d.current.Swap(s)
	if !d.sel.RoomOpened(d.c, d.n, s) {
		d.current.Store(old)
		_ = s.Close()
		d.cancel()
		return false
	}
	go d.sel.RunRoom(d.c, s)
	return true
}

// tell wakes the dial, if it still runs.
func (s *socket) tell() {
	select {
	case s.dial.news <- struct{}{}:
	case <-s.dial.ctx.Done():
	}
}

// Send leaves it to read to say that the socket ended: only read learns whether
// the room gave the seat away, and a write may fail before it did.
//
// The padding follows the first frame, which is small and which the peer waits
// for. No key made it, so every peer drops it.
func (s *socket) Send(frame []byte) error {
	_ = s.ws.Write(s.ctx, websocket.MessageBinary, frame)
	if !s.padded {
		s.padded = true
		_ = s.ws.Write(s.ctx, websocket.MessageBinary, make([]byte, relayproto.LargePacket))
	}
	return nil
}

// Close returns at once; a blocked Send or read ends with the context. With the
// socket in use its whole dial ends.
func (s *socket) Close() error {
	s.once.Do(func() {
		if s.dial.current.Load() == s {
			s.dial.cancel()
		}
		s.end()
		go func() { _ = s.ws.CloseNow() }()
	})
	return nil
}

func (s *socket) read() {
	for {
		typ, msg, err := s.ws.Read(s.ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageBinary {
			s.dial.sel.ReceiveRoom(s.dial.c, s, msg, s.dial.deliver)
		}
	}
	s.ended.Store(true)
	s.tell()
	<-s.dial.ctx.Done()
	// What the dial has not seen to by its end is seen to here.
	s.dial.sel.RoomClosed(s.dial.c, s)
	_ = s.Close()
}
