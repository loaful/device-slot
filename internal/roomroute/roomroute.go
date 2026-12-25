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
	answers  relayproto.Answers // to the requests of all classes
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
		asked: make(chan struct{}, 1), outcomes: make(chan outcome), news: make(chan *socket),
	}
	d.ctx, d.cancel = context.WithTimeout(context.Background(), dialBound)
	go d.run()
	return route.Dialing{Cancel: d.cancel, Asked: d.everAsked.Load}
}

type dial struct {
	room    *Room
	sel     *route.Selector
	c       route.Class
	n       uint64
	deliver func(route.Class, []byte)

	ctx    context.Context
	cancel context.CancelFunc

	everAsked atomic.Bool
	lastAsked atomic.Int64  // Unix nanoseconds; 0 while the last request waits for its connection
	asked     chan struct{} // lastAsked changed
	outcomes  chan outcome
	news      chan *socket // one was proven, or lost its seat
	current   atomic.Pointer[socket]
	waiting   atomic.Pointer[socket] // open, and to prove that it has the seat
}

// outcome is how one request ended.
type outcome struct {
	ws      *websocket.Conn
	took    time.Duration
	refused bool
}

func (d *dial) run() {
	defer d.cancel()
	var (
		tries, live int
		again       = time.NewTimer(time.Hour) // the next request, or the end of current's proof
		unseated    *socket                    // lost its seat, most likely to a request still under way
		handover    <-chan time.Time           // the end of the wait for that one
	)
	defer func() {
		if unseated != nil {
			d.sel.RoomClosed(d.c, unseated)
			_ = unseated.Close()
		}
	}()
	defer again.Stop()
	start := func() {
		tries, live = tries+1, live+1
		d.lastAsked.Store(0)
		go d.request()
	}
	start()
	for {
		cur := d.current.Load()
		if cur != nil {
			unseated, handover = nil, nil
		}
		if live == 0 && cur == nil {
			d.sel.RoomFailed(d.c, d.n)
			return
		}
		if live == 0 && cur.proven.Load() {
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
			at, answers = d.room.answers.Again(time.Unix(0, asked), tries, d.c == route.Interactive)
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
		case s := <-d.news:
			if s.unseated.Load() && d.current.CompareAndSwap(s, nil) {
				if w := d.waiting.Load(); w != nil && w.use() {
					continue
				}
				unseated, handover = s, time.After(relayproto.OverdueAfter(s.took))
			}
		case <-handover:
			return
		case <-again.C:
			if !at.IsZero() {
				start()
			}
		case o := <-d.outcomes:
			live--
			if o.ws != nil {
				if !d.open(o, tries) {
					return
				}
			} else if cur := d.current.Load(); !o.refused && tries < maxTries && (live > 0 || cur != nil && !cur.proven.Load()) {
				start() // the others may be lost as well
			}
		}
	}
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

// open puts a new socket to use. false: nobody wants one any more.
func (d *dial) open(o outcome, try int) bool {
	o.ws.SetReadLimit(readLimit)
	s := &socket{ws: o.ws, dial: d, try: try, took: o.took, until: time.Now().Add(relayproto.OverdueAfter(o.took))}
	s.ctx, s.end = context.WithCancel(context.Background())
	if cur := d.current.Load(); cur != nil && cur.proven.Load() {
		// The room may have seated this one before the current one, whose answer
		// was faster. Then it closes it now, and no ping is answered.
		if older := d.waiting.Swap(s); older != nil {
			_ = older.Close()
		}
		time.AfterFunc(time.Until(s.until), func() {
			if d.waiting.CompareAndSwap(s, nil) {
				_ = s.Close()
			}
		})
	} else if !s.use() {
		return false
	}
	go s.read()
	relayproto.Prove(s.ctx, s.ws, func() {
		s.proven.Store(true)
		if d.waiting.Load() == s {
			s.use()
		}
		s.tell()
	})
	return true
}

// socket is one open room socket.
type socket struct {
	ws   *websocket.Conn
	dial *dial
	try  int // how many requests there had been when it opened
	ctx  context.Context
	end  context.CancelFunc
	once sync.Once

	took     time.Duration // of the answer that opened it
	until    time.Time     // when it counts as quiet
	proven   atomic.Bool   // the broker answers on it
	used     atomic.Bool   // it is, or was, the socket of its class
	unseated atomic.Bool   // the room gave the seat to a later request
}

// use makes s the socket of its class. false: it is not wanted any more, and
// neither is another one of this dial.
func (s *socket) use() bool {
	d := s.dial
	if s.used.Swap(true) {
		return true
	}
	old := d.current.Swap(s)
	d.waiting.CompareAndSwap(s, nil)
	if !d.sel.RoomOpened(d.c, d.n, s) {
		d.current.CompareAndSwap(s, old)
		_ = s.Close()
		d.cancel()
		return false
	}
	go d.sel.RunRoom(d.c, s)
	return true
}

// tell wakes the dial, if it still runs.
func (s *socket) tell() bool {
	select {
	case s.dial.news <- s:
		return true
	case <-s.dial.ctx.Done():
		return false
	}
}

func (s *socket) Send(frame []byte) error {
	if s.unseated.Load() {
		return nil // lost like all else until the next socket is there
	}
	return s.ws.Write(s.ctx, websocket.MessageBinary, frame)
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
			if websocket.CloseStatus(err) == relayproto.RoomCloseReplaced && s.dial.current.Load() == s {
				s.unseated.Store(true)
				if s.tell() {
					return
				}
			}
			s.dial.current.CompareAndSwap(s, nil)
			s.dial.sel.RoomClosed(s.dial.c, s)
			_ = s.Close()
			return
		}
		if typ == websocket.MessageBinary {
			s.dial.sel.ReceiveRoom(s.dial.c, s, msg, s.dial.deliver)
		}
	}
}
