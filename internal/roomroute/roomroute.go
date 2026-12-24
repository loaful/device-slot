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
	"net/http/httptrace"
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
	// dialBound ends a dial that neither opens nor fails.
	dialBound = 20 * time.Second
	// answerBound ends one whose connection is there while the broker does not
	// answer the request on it: the selector dials again. A lease has 20 s to
	// start and needs every socket of the room, so that one lost answer must not
	// take them all. Only the first dial of a socket ends so soon: the answer may
	// also be slow, and the next one waits for it.
	answerBound = 5 * time.Second
	// readLimit is above the largest message a peer composes.
	readLimit = 64 << 10
)

// Room is one side's way into the room of its lease.
type Room struct {
	client   *http.Client
	endpoint string // without the lane
	header   http.Header
	silent   [route.Classes]atomic.Bool // the last dial got no answer in time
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
func (r *Room) Dial(sel *route.Selector, c route.Class, n uint64, deliver func(route.Class, []byte)) route.Dialing {
	ctx, cancel := context.WithTimeout(context.Background(), dialBound)
	var asked atomic.Pointer[time.Timer] // ends the dial if no answer comes
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		bound := answerBound
		if r.silent[c].Load() {
			bound = dialBound
		}
		asked.Store(time.AfterFunc(bound, cancel))
	}})
	go func() {
		defer cancel()
		ws, resp, err := websocket.Dial(ctx, r.endpoint+"&lane="+lanes[c], &websocket.DialOptions{
			HTTPClient: r.client, HTTPHeader: r.header, CompressionMode: websocket.CompressionDisabled,
		})
		t := asked.Load()
		unanswered := t != nil && !t.Stop()
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if unanswered {
				r.silent[c].Store(true)
			}
			sel.RoomFailed(c, n)
			return
		}
		r.silent[c].Store(false)
		ws.SetReadLimit(readLimit)
		s := &socket{ws: ws}
		s.ctx, s.end = context.WithCancel(context.Background())
		if !sel.RoomOpened(c, n, s) {
			_ = s.Close()
			return
		}
		go sel.RunRoom(c, s)
		s.read(sel, c, deliver)
	}()
	return route.Dialing{Cancel: cancel, Asked: func() bool { return asked.Load() != nil }}
}

// socket is one open room socket.
type socket struct {
	ws   *websocket.Conn
	ctx  context.Context
	end  context.CancelFunc
	once sync.Once
}

func (s *socket) Send(frame []byte) error {
	return s.ws.Write(s.ctx, websocket.MessageBinary, frame)
}

// Close returns at once; a blocked Send or read ends with the context.
func (s *socket) Close() error {
	s.once.Do(func() {
		s.end()
		go func() { _ = s.ws.CloseNow() }()
	})
	return nil
}

func (s *socket) read(sel *route.Selector, c route.Class, deliver func(route.Class, []byte)) {
	for {
		typ, msg, err := s.ws.Read(s.ctx)
		if err != nil {
			sel.RoomClosed(c, s)
			_ = s.Close()
			return
		}
		if typ == websocket.MessageBinary {
			sel.ReceiveRoom(c, s, msg, deliver)
		}
	}
}
