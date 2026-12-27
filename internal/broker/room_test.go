package broker

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/relayproto"
)

func startRoomBroker(t *testing.T, cfg Config) (base string, bs *Server) {
	t.Helper()
	bs, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(ts.Close)
	return ts.URL + bs.PathPrefix(), bs
}

func mustJoin(t *testing.T, ctx context.Context, base string, k roomKeys, role, lane string) *websocket.Conn {
	t.Helper()
	ws, err := k.dial(ctx, base, role, lane)
	if err != nil {
		t.Fatalf("join %s/%s: %v", role, lane, err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

// A two-hour relay lease with picture and input is about 504,000 messages.
func TestRoomDefaultsFitATwoHourLease(t *testing.T) {
	bs, err := NewServer(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if c := bs.cfg; c.RoomMaxMessages < 1_500_000 || c.RoomMaxBytes < 4<<30 || c.RoomMaxLifetime <= 2*time.Hour {
		t.Fatalf("defaults %d messages, %d bytes, %v do not fit a two-hour lease", c.RoomMaxMessages, c.RoomMaxBytes, c.RoomMaxLifetime)
	}
}

// Every replacement of a busy sender cuts over cleanly: once the peer has seen
// a message of the newer socket it never sees one of an older socket, and
// within one socket the order holds.
func TestRoomReplacementNeverReordersSenders(t *testing.T) {
	base, _ := startRoomBroker(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	k := newRoomKeys()
	host := mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk)

	const sockets = 30
	go func() {
		var wg sync.WaitGroup
		defer wg.Wait()
		for g := range uint32(sockets) {
			ws, err := k.dial(ctx, base, relayproto.RoleCaller, relayproto.RoomLaneBulk)
			if err != nil {
				t.Errorf("join %d: %v", g, err)
				return
			}
			first := make(chan struct{})
			wg.Go(func() {
				defer ws.CloseNow()
				msg := make([]byte, 4096)
				for i := uint32(0); ; i++ {
					binary.BigEndian.PutUint32(msg, g)
					binary.BigEndian.PutUint32(msg[4:], i)
					if ws.Write(ctx, websocket.MessageBinary, msg) != nil {
						return
					}
					if i == 0 {
						close(first)
					}
					if g == sockets-1 && i == 100 {
						return
					}
				}
			})
			<-first
		}
	}()

	lastGen, lastSeq, seen := int64(-1), int64(-1), 0
	for !(lastGen == sockets-1 && lastSeq == 100) {
		_, raw, err := host.Read(ctx)
		if err != nil {
			t.Fatalf("host after %d messages: %v", seen, err)
		}
		g, i := int64(binary.BigEndian.Uint32(raw)), int64(binary.BigEndian.Uint32(raw[4:]))
		if g < lastGen || (g == lastGen && i != lastSeq+1) || (g > lastGen && i != 0 && g == sockets-1) {
			t.Fatalf("message %d.%d after %d.%d", g, i, lastGen, lastSeq)
		}
		lastGen, lastSeq = g, i
		seen++
	}
}

// A message a socket sent before it was replaced, but whose turn to be written
// comes after, is dropped: its successor may already have written.
func TestRoomReplacedSenderIsNotDeliveredLate(t *testing.T) {
	base, bs := startRoomBroker(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	k := newRoomKeys()
	host := mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk)
	_ = mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneBulk)
	at := roomAt{relayproto.RoleCaller, relayproto.RoomLaneBulk}
	bs.mu.Lock()
	rm := bs.rooms[k.name()]
	bs.mu.Unlock()
	rm.mu.Lock()
	replaced, peer := rm.seats[at], rm.seats[at.peer()]
	rm.mu.Unlock()
	c2 := mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneBulk)
	peer.deliver(replaced, []byte("late"), time.Second)
	if err := c2.Write(ctx, websocket.MessageBinary, []byte("next")); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := host.Read(ctx); err != nil || string(raw) != "next" {
		t.Fatalf("host read %q, %v; want next", raw, err)
	}
}

// fillUntilBlocked sends until the peer's unread backlog stops the socket.
func fillUntilBlocked(ctx context.Context, ws *websocket.Conn) {
	msg := make([]byte, 256*1024)
	for {
		done := make(chan error, 1)
		go func() { done <- ws.Write(ctx, websocket.MessageBinary, msg) }()
		select {
		case err := <-done:
			if err != nil {
				return
			}
		case <-time.After(300 * time.Millisecond):
			return
		}
	}
}

// A sender that vanishes while its peer is behind takes neither the peer's
// socket nor its place with it: the peer reads on and hears the next sender.
func TestRoomSenderVanishingKeepsAStalledPeer(t *testing.T) {
	base, _ := startRoomBroker(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	k := newRoomKeys()
	host := mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk)
	host.SetReadLimit(-1)
	c1 := mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneBulk)
	fillUntilBlocked(ctx, c1)
	_ = c1.CloseNow()

	c2 := mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneBulk)
	if err := c2.Write(ctx, websocket.MessageBinary, []byte("next")); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := host.Read(ctx)
		if err != nil {
			t.Fatalf("the stalled peer lost its socket: %v", err)
		}
		if string(raw) == "next" {
			return
		}
	}
}

// A peer that takes nothing for the write bound is dead: it loses its seat,
// and the sender goes on.
func TestRoomDeadPeerReleasesTheSender(t *testing.T) {
	base, bs := startRoomBroker(t, Config{})
	bs.roomWriteBound = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	k := newRoomKeys()
	_ = mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk) // never reads
	c := mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneBulk)
	msg := make([]byte, 256*1024)
	for range 200 { // 50 MiB, far more than the sockets hold
		if err := c.Write(ctx, websocket.MessageBinary, msg); err != nil {
			t.Fatalf("the sender ended with its dead peer: %v", err)
		}
	}
	h2 := mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk)
	h2.SetReadLimit(-1)
	if err := c.Write(ctx, websocket.MessageBinary, []byte("next")); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := h2.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) == "next" {
			return
		}
	}
}

// A peer that lost its network comes back on a new socket while a message for
// the old one is stuck: what follows reaches the new one at once. The first
// message ends the wait for the old socket; behind it come some MiB that the
// sender had on its way, which take a busy machine a while of their own.
func TestRoomReplacedPeerReleasesTheSender(t *testing.T) {
	base, _ := startRoomBroker(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	k := newRoomKeys()
	_ = mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk) // never reads
	c := mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneBulk)
	fillUntilBlocked(ctx, c)
	h2 := mustJoin(t, ctx, base, k, relayproto.RoleHost, relayproto.RoomLaneBulk)
	h2.SetReadLimit(-1)
	joined := time.Now()
	go func() { _ = c.Write(ctx, websocket.MessageBinary, []byte("next")) }()
	for first := true; ; first = false {
		_, raw, err := h2.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if d := time.Since(joined); first && d > time.Second {
			t.Fatalf("the new socket waited %v for the old one", d)
		}
		if string(raw) == "next" {
			return
		}
	}
}

// Joins, replacements, leaves and lifetime ends in any order leave no room and
// no count behind.
func TestRoomChurnLeavesNothing(t *testing.T) {
	base, bs := startRoomBroker(t, Config{RoomMaxLifetime: 40 * time.Millisecond, RoomMaxMessages: 50})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rooms := []roomKeys{newRoomKeys(), newRoomKeys()}
	lanes := []string{relayproto.RoomLaneInteractive, relayproto.RoomLanePicture, relayproto.RoomLaneBulk}
	roles := []string{relayproto.RoleCaller, relayproto.RoleHost}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			for range 40 {
				ws, err := rooms[rand.IntN(2)].dial(ctx, base, roles[rand.IntN(2)], lanes[rand.IntN(3)])
				if err != nil {
					t.Errorf("join: %v", err)
					return
				}
				for range rand.IntN(5) {
					_ = ws.Write(ctx, websocket.MessageBinary, []byte("x"))
				}
				_ = ws.CloseNow()
			}
		})
	}
	wg.Wait()
	if n := waitActiveChannels(base, 0); n != 0 {
		t.Fatalf("active_channels = %d after every socket left", n)
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if len(bs.rooms) != 0 {
		t.Fatalf("%d rooms left behind", len(bs.rooms))
	}
}

// Close ends occupied rooms and does not wait for their clients.
func TestRoomServerCloseEndsRooms(t *testing.T) {
	base, bs := startRoomBroker(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	k := newRoomKeys()
	c := mustJoin(t, ctx, base, k, relayproto.RoleCaller, relayproto.RoomLaneInteractive)
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := bs.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("the socket outlived the broker")
	}
	if n := bs.StatusSnapshot().ActiveChannels; n != 0 {
		t.Fatalf("active_channels = %d after Close", n)
	}
	if ws, err := k.dial(ctx, base, relayproto.RoleCaller, relayproto.RoomLaneBulk); err == nil {
		_ = ws.CloseNow()
		t.Fatal("a join succeeded after Close")
	}
}
