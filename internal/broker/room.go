package broker

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

// --- Lease room (<prefix>/v1/room): the wire is in internal/relayproto/room.go ---

const (
	// DefaultRoomMaxLifetime bounds one stay. It outlasts the longest lease
	// (2 h), so only a room its lease forgot ever meets it.
	DefaultRoomMaxLifetime = 4 * time.Hour
	// DefaultRoomMaxUnpaired bounds a stay that only one role ever joined:
	// anybody can invent a room, and each one takes a place from the leases.
	DefaultRoomMaxUnpaired = time.Minute
	// DefaultRoomMaxMessages and DefaultRoomMaxBytes bound one stay in both
	// directions and all lanes. A two-hour relay lease with picture and input
	// is about 640,000 messages while something moves all the time (90 a
	// second), 1,120,000 when the Caller asked for the fastest picture, and
	// 58,000 while nothing moves.
	DefaultRoomMaxMessages = 1_500_000
	DefaultRoomMaxBytes    = 4 << 30

	// defaultRoomWriteBound is how long a peer may leave one message untaken
	// before its socket counts as dead. Until then it holds back the sender.
	defaultRoomWriteBound = 30 * time.Second
	// replacedWriteBound is the same once a newer socket has the seat: the old
	// one is most likely dead, and what follows is for the new one.
	replacedWriteBound = 50 * time.Millisecond
)

// roomAt is one place in a room.
type roomAt struct{ role, lane string }

func (a roomAt) peer() roomAt {
	if a.role == relayproto.RoleHost {
		return roomAt{relayproto.RoleCaller, a.lane}
	}
	return roomAt{relayproto.RoleHost, a.lane}
}

// room is one stay: it begins with the first join and ends when the last
// seat empties or a limit is reached. The next join begins another.
type room struct {
	name  string
	began time.Time
	// limit ends the stay: at its lifetime, or earlier while only one role
	// has joined.
	limit *time.Timer
	// refs counts joins in flight and taken seats; guarded by Server.mu.
	// The room leaves Server.rooms when it reaches zero.
	refs int

	mu       sync.Mutex
	over     bool
	first    string // the role that began the stay
	paired   bool   // both roles have been in it
	seats    map[roomAt]*roomSeat
	messages int64
	bytes    int64
}

// roomSeat is one joined socket.
type roomSeat struct {
	room   *room
	at     roomAt
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	// writes ends before ctx when the seat goes to a newer socket.
	writes    context.Context
	endWrites context.CancelFunc
	// sending admits one sender at a time, so a replaced sender's last
	// message never lands behind its successor's first.
	sending sync.Mutex
	// closed is set, under room.mu, once the broker closes the socket itself,
	// and is closed when that close handshake is over.
	closed chan struct{}
}

type roomJoin struct {
	name string
	at   roomAt
}

var roomHexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// parseRoomJoin reads a join request. ok is false when any field is missing,
// malformed, repeated, or unknown; proven is false when the token and the peer
// hash do not make the name. The caller supplies every input of that
// comparison, so it reveals nothing and needs no constant time.
func parseRoomJoin(r *http.Request) (j roomJoin, ok, proven bool) {
	q := map[string]string{}
	for _, item := range strings.Split(r.URL.RawQuery, "&") {
		k, v, _ := strings.Cut(item, "=")
		if _, again := q[k]; again {
			return j, false, false
		}
		q[k] = v
	}
	j = roomJoin{name: q["name"], at: roomAt{role: q["role"], lane: q["lane"]}}
	if len(q) != 3 || !roomHexRe.MatchString(j.name) {
		return j, false, false
	}
	switch j.at.lane {
	case relayproto.RoomLaneInteractive, relayproto.RoomLanePicture, relayproto.RoomLaneBulk:
	default:
		return j, false, false
	}
	auth, peer := r.Header.Values("Authorization"), r.Header.Values(relayproto.RoomPeerHeader)
	if len(auth) != 1 || len(peer) != 1 || !roomHexRe.MatchString(peer[0]) {
		return j, false, false
	}
	bearer, found := strings.CutPrefix(auth[0], "Bearer ")
	if !found || !roomHexRe.MatchString(bearer) {
		return j, false, false
	}
	var token, other [relayproto.RoomTokenBytes]byte
	_, _ = hex.Decode(token[:], []byte(bearer))
	_, _ = hex.Decode(other[:], []byte(peer[0]))
	own := relayproto.RoomTokenHash(token)
	switch j.at.role {
	case relayproto.RoleCaller:
		return j, true, relayproto.RoomName(own, other) == j.name
	case relayproto.RoleHost:
		return j, true, relayproto.RoomName(other, own) == j.name
	}
	return j, false, false
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleRoomWS(w http.ResponseWriter, r *http.Request) {
	if !s.admitHandler() {
		writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "code": string(envelope.CodeBrokerUnreachable), "error": "broker is closing"})
		return
	}
	defer s.wg.Done()

	j, ok, proven := parseRoomJoin(r)
	if !ok {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": "invalid room join"})
		return
	}
	if !proven {
		writeJSONResp(w, http.StatusForbidden, map[string]any{"ok": false, "code": string(envelope.CodeTicketInvalid), "error": "room name does not match the tokens"})
		return
	}
	if r.Method != http.MethodGet || !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket") {
		// Not an upgrade: Accept only writes the refusal.
		_, _ = websocket.Accept(w, r, nil)
		return
	}
	m := s.joinRoom(w, r, j)
	if m == nil {
		return
	}
	defer m.cancel()
	defer func() {
		s.untrackConn(m.ws)
		_ = m.ws.CloseNow()
	}()
	s.runRoomSeat(m)
}

// joinRoom upgrades the request and seats the socket, replacing the one that
// sat there. It returns nil when it answered or lost the request instead.
func (s *Server) joinRoom(w http.ResponseWriter, r *http.Request, j roomJoin) *roomSeat {
	for {
		rm := s.enterRoom(j.name)
		if rm == nil {
			writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker active data channel limit reached"})
			return nil
		}
		rm.mu.Lock()
		if rm.over {
			rm.mu.Unlock()
			s.leaveRoom(rm)
			continue
		}
		// The lock is held across the upgrade, so whoever sees the 101 is
		// already seated for every message sent after it.
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode:    websocket.CompressionDisabled,
			InsecureSkipVerify: true,
		})
		if err != nil {
			rm.mu.Unlock()
			s.leaveRoom(rm)
			return nil
		}
		ws.SetReadLimit(-1) // runRoomSeat bounds each message itself
		ctx, cancel := context.WithCancel(r.Context())
		m := &roomSeat{room: rm, at: j.at, ws: ws, ctx: ctx, cancel: cancel}
		m.writes, m.endWrites = context.WithCancel(ctx)
		if !s.trackConn(ws, cancel) {
			rm.mu.Unlock()
			s.leaveRoom(rm)
			cancel()
			_ = ws.CloseNow()
			return nil
		}
		s.countRoleLocked(rm, j.at.role)
		old := rm.seats[j.at]
		rm.seats[j.at] = m
		if old != nil {
			old.closeLocked(relayproto.RoomCloseReplaced, "replaced by a newer join")
			time.AfterFunc(replacedWriteBound, old.endWrites)
		}
		rm.mu.Unlock()
		if old != nil {
			s.leaveRoom(rm)
		}
		return m
	}
}

// enterRoom takes a reference on the named room, beginning a stay when there
// is none. It returns nil at the active channel limit, which never refuses a
// join to an occupied room.
func (s *Server) enterRoom(name string) *room {
	s.mu.Lock()
	defer s.mu.Unlock()
	rm := s.rooms[name]
	if rm == nil {
		if int(s.activeSplic.Add(1)) > s.cfg.MaxActiveChannels {
			s.activeSplic.Add(-1)
			return nil
		}
		rm = &room{name: name, began: time.Now(), seats: map[roomAt]*roomSeat{}}
		rm.limit = time.AfterFunc(min(s.cfg.RoomMaxUnpaired, s.cfg.RoomMaxLifetime), func() { s.roomLimit(rm) })
		s.rooms[name] = rm
	}
	rm.refs++
	return rm
}

// leaveRoom drops one reference; the last one ends the stay.
func (s *Server) leaveRoom(rm *room) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rm.refs--
	if rm.refs == 0 {
		s.forgetRoomLocked(rm)
	}
}

// forgetRoomLocked takes rm off the table, once. s.mu is held.
func (s *Server) forgetRoomLocked(rm *room) {
	if s.rooms[rm.name] != rm {
		return
	}
	delete(s.rooms, rm.name)
	rm.limit.Stop()
	s.activeSplic.Add(-1)
}

// countRoleLocked notes who joined; the second role gives the stay its full
// lifetime. rm.mu is held.
func (s *Server) countRoleLocked(rm *room, role string) {
	if rm.first == "" {
		rm.first = role
	}
	if rm.paired || role == rm.first {
		return
	}
	rm.paired = true
	rm.limit.Reset(time.Until(rm.began.Add(s.cfg.RoomMaxLifetime)))
}

// roomLimit runs when rm's timer does. The second role may have joined just
// then: its stay goes on, and the timer runs again.
func (s *Server) roomLimit(rm *room) {
	rm.mu.Lock()
	paired := rm.paired
	rm.mu.Unlock()
	switch left := time.Until(rm.began.Add(s.cfg.RoomMaxLifetime)); {
	case left <= 0:
		s.endRoom(rm, "room lifetime reached")
	case !paired:
		s.endRoom(rm, "peer did not join in time")
	}
}

// endRoom ends the stay at a limit: every socket is closed and the next join
// begins a new one.
func (s *Server) endRoom(rm *room, reason string) {
	s.mu.Lock()
	s.forgetRoomLocked(rm)
	s.mu.Unlock()
	rm.mu.Lock()
	rm.over = true
	for _, m := range rm.seats {
		m.closeLocked(websocket.StatusPolicyViolation, reason)
	}
	clear(rm.seats)
	rm.mu.Unlock()
}

// closeLocked closes the socket with a code, off the caller's path because the
// handshake waits for the client. room.mu is held, and m is losing its seat.
func (m *roomSeat) closeLocked(code websocket.StatusCode, reason string) {
	m.closed = make(chan struct{})
	go func() {
		defer close(m.closed)
		_ = m.ws.Close(code, reason)
	}()
}

// vacate gives up m's seat if m still holds it, closing the socket when code
// is not zero. A socket that was replaced has no seat left to give up.
func (s *Server) vacate(m *roomSeat, code websocket.StatusCode, reason string) {
	m.room.mu.Lock()
	held := m.room.seats[m.at] == m
	if held {
		delete(m.room.seats, m.at)
		if code != 0 {
			m.closeLocked(code, reason)
		}
	}
	m.room.mu.Unlock()
	if held {
		s.leaveRoom(m.room)
	}
}

// runRoomSeat forwards m's messages until its socket ends. Neither a missing
// peer nor a failed one ends it.
func (s *Server) runRoomSeat(m *roomSeat) {
	defer func() {
		s.vacate(m, 0, "")
		m.room.mu.Lock()
		closed := m.closed
		m.room.mu.Unlock()
		if closed != nil {
			<-closed
		}
	}()
	for {
		typ, rd, err := m.ws.Reader(m.ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary {
			s.vacate(m, websocket.StatusUnsupportedData, "room messages are binary")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(rd, maxDataMessageBytes+1))
		if err != nil {
			return
		}
		if len(raw) > maxDataMessageBytes {
			s.vacate(m, websocket.StatusMessageTooBig, "message too big")
			return
		}
		peer, limit, seated := s.countRoomMessage(m, int64(len(raw)))
		if limit != "" {
			s.endRoom(m.room, limit)
			return
		}
		if !seated {
			return
		}
		if peer != nil && !s.partitioned.Load() {
			if o := s.cfg.Observer; o != nil {
				dir := "c2h"
				if m.at.role == relayproto.RoleHost {
					dir = "h2c"
				}
				out, drop := o.OnDataFrame("room", m.at.lane, dir, raw)
				if drop {
					continue
				}
				if out != nil {
					raw = out
				}
			}
			peer.deliver(m, raw, s.roomWriteBound)
		}
	}
}

// countRoomMessage charges one message of m to the stay and finds who gets it.
// limit names the cap the message would break; it is then not forwarded.
func (s *Server) countRoomMessage(m *roomSeat, n int64) (peer *roomSeat, limit string, seated bool) {
	rm := m.room
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.seats[m.at] != m {
		return nil, "", false
	}
	if rm.messages+1 > s.cfg.RoomMaxMessages {
		return nil, "room message cap reached", true
	}
	if rm.bytes+n > s.cfg.RoomMaxBytes {
		return nil, "room byte cap reached", true
	}
	rm.messages++
	rm.bytes += n
	return rm.seats[m.at.peer()], "", true
}

// deliver writes one message of from to m within bound. It runs under m's own context: a
// sender that goes away must not break the peer's socket mid-message.
func (m *roomSeat) deliver(from *roomSeat, raw []byte, bound time.Duration) {
	m.sending.Lock()
	defer m.sending.Unlock()
	from.room.mu.Lock()
	seated := from.room.seats[from.at] == from
	from.room.mu.Unlock()
	if !seated {
		return
	}
	ctx, cancel := context.WithTimeout(m.writes, bound)
	defer cancel()
	if err := m.ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		m.cancel() // its own reader gives up the seat
	}
}
