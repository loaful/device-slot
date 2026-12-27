package screen

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// Spec §14 input-ack rule, Host side: a successful MOVE or scroll is acked
// cumulatively (its ack is held one credit tick and dropped when a later
// ack covers it); a discrete event and every failure are acked at once.
func TestLaneAcksCumulativeContinuousAndImmediateDiscrete(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lane, _, _ := NewPipeLaneForTest(tunnel.PathDirectLAN)
	l := &hostLane{ctx: ctx, lane: lane, acks: make(chan laneAck, 16), out: make(chan []byte, 16)}
	out := l.out
	done := make(chan struct{})
	go func() { defer close(done); l.writeAcks() }()

	ack := func(a AckMessage, continuous bool) {
		ch := make(chan AckMessage, 1)
		ch <- a
		l.acks <- laneAck{ch: ch, continuous: continuous}
	}
	next := func(within time.Duration) (AckMessage, bool) {
		select {
		case raw := <-out:
			rec, err := ReadRawRecord(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			var a AckMessage
			if err := DecodeJSONRecord(rec.Body, &a); err != nil {
				t.Fatal(err)
			}
			return a, true
		case <-time.After(within):
			return AckMessage{}, false
		}
	}

	// Three moves then a DOWN: only the DOWN's ack goes out, at once; it
	// covers the moves.
	for id := uint64(1); id <= 3; id++ {
		ack(AckMessage{ID: id, OK: true}, true)
	}
	ack(AckMessage{ID: 4, OK: true}, false)
	if a, ok := next(40 * time.Millisecond); !ok || a.ID != 4 {
		t.Fatalf("first ack = %+v (ok=%t), want the discrete id 4 at once", a, ok)
	}
	if a, ok := next(2 * CreditCadenceDirect); ok {
		t.Fatalf("a covered move ack went out: %+v", a)
	}

	// Moves with nothing after them: one ack, the last, within one tick.
	ack(AckMessage{ID: 5, OK: true}, true)
	ack(AckMessage{ID: 6, OK: true}, true)
	start := time.Now()
	if a, ok := next(4 * CreditCadenceDirect); !ok || a.ID != 6 {
		t.Fatalf("held move ack = %+v (ok=%t), want id 6", a, ok)
	}
	if d := time.Since(start); d > 2*CreditCadenceDirect {
		t.Fatalf("held move ack took %v, want <= one credit tick", d)
	}
	if a, ok := next(2 * CreditCadenceDirect); ok {
		t.Fatalf("extra ack %+v after the cumulative one", a)
	}

	// A failed move is acked at once, never held.
	ack(AckMessage{ID: 7, OK: false, Code: "invalid_input"}, true)
	if a, ok := next(40 * time.Millisecond); !ok || a.ID != 7 || a.OK {
		t.Fatalf("failed move ack = %+v (ok=%t), want id 7 ok:false at once", a, ok)
	}

	cancel()
	<-done
}

// Spec §14, Caller side: an ack for id X resolves every earlier MOVE or
// scroll still owed on that generation as OK, and leaves discrete waits
// and other generations alone.
func TestProxyAckSweepResolvesEarlierContinuousWaits(t *testing.T) {
	p := &RemoteProxy{nowFn: time.Now, waits: map[uint64]proxyWait{}}
	mk := func(id, gen uint64, continuous bool) chan AckMessage {
		ch := make(chan AckMessage, 1)
		p.waits[id] = proxyWait{ch: ch, gen: gen, continuous: continuous}
		return ch
	}
	m1 := mk(1, 2, true)
	d2 := mk(2, 2, false)
	m3 := mk(3, 2, true)
	old := mk(4, 1, true) // another generation
	m6 := mk(6, 2, true)  // after the acked id
	d5 := mk(5, 2, false)

	dispatchProxyAck(p, AckMessage{ID: 5, OK: true, StreamGen: "2"})

	for name, ch := range map[string]chan AckMessage{"move 1": m1, "move 3": m3} {
		select {
		case a := <-ch:
			if !a.OK || a.StreamGen != "2" {
				t.Fatalf("%s resolved as %+v, want ok on gen 2", name, a)
			}
		default:
			t.Fatalf("%s is still owed after a later ack", name)
		}
	}
	select {
	case a := <-d5:
		if a.ID != 5 {
			t.Fatalf("id 5 got %+v", a)
		}
	default:
		t.Fatal("the acked id 5 was not resolved")
	}
	for name, ch := range map[string]chan AckMessage{"discrete 2": d2, "gen 1 move": old, "move 6": m6} {
		select {
		case a := <-ch:
			t.Fatalf("%s resolved by a cumulative ack: %+v", name, a)
		default:
		}
	}
	if len(p.waits) != 3 {
		t.Fatalf("waits left = %d, want 3 (discrete 2, gen 1 move, move 6)", len(p.waits))
	}
}

// Spec §14: on relay a MOVE goes out at most every 50 ms (<= 20 Hz) and
// later moves of the pointer coalesce into it; a discrete event behind a
// held move releases it at once.
func TestProxyInputQueueRelayPacesMovesAndKeepsOrder(t *testing.T) {
	ctx := context.Background()
	q := newProxyInputQueue()
	move := func(id uint64, x int32) proxyItem {
		return proxyItem{kind: proxyItemInput, origID: id, gen: 1, in: InputMessage{Op: "touch", Action: "move", PointerID: 1, X: x, Epoch: 1}}
	}
	pacer := &proxyPacer{last: time.Now()} // a move just went out
	if err := q.push(ctx, move(1, 10)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, ok := q.popPaced(ctx, pacer, time.Now)
	if !ok || got.origID != 1 {
		t.Fatalf("popPaced = %+v %t", got, ok)
	}
	if d := time.Since(start); d < proxyRelayContinuousGap-5*time.Millisecond {
		t.Fatalf("a move was released after %v, want >= %v (<= 20 Hz)", d, proxyRelayContinuousGap)
	}

	// A move held for pacing, then an UP behind it: borrowing at most 1 slot of
	// burst debt flushes both in 0 ms (docs/screen-wire.md §4.4), while an
	// immediate second move+DOWN behind that borrowed debt still waits one
	// 50 ms slot so continuous rate stays <= 20 Hz (spec §14).
	_ = q.push(ctx, move(2, 20))
	_ = q.push(ctx, proxyItem{kind: proxyItemInput, origID: 3, gen: 1, in: InputMessage{Op: "touch", Action: "up", PointerID: 1, Epoch: 1}})
	start = time.Now()
	a, _ := q.popPaced(ctx, pacer, time.Now)
	b, _ := q.popPaced(ctx, pacer, time.Now)
	if a.origID != 2 || b.origID != 3 {
		t.Fatalf("order = %d, %d; want 2, 3", a.origID, b.origID)
	}
	if d := time.Since(start); d > 20*time.Millisecond {
		t.Fatalf("move then UP waited %v, want immediate 0 ms flush via 1 borrowed slot", d)
	}
	_ = q.push(ctx, move(20, 25))
	_ = q.push(ctx, proxyItem{kind: proxyItemInput, origID: 21, gen: 1, in: InputMessage{Op: "touch", Action: "down", PointerID: 1, Epoch: 1}})
	start = time.Now()
	a2, _ := q.popPaced(ctx, pacer, time.Now)
	b2, _ := q.popPaced(ctx, pacer, time.Now)
	if a2.origID != 20 || b2.origID != 21 {
		t.Fatalf("order = %d, %d; want 20, 21", a2.origID, b2.origID)
	}
	if d := time.Since(start); d < proxyRelayContinuousGap-5*time.Millisecond {
		t.Fatalf("second consecutive move+discrete under active debt waited %v, want >= %v", d, proxyRelayContinuousGap)
	}

	// Moves pushed while one is held coalesce: only the newest is sent.
	_ = q.push(ctx, move(4, 30))
	_ = q.push(ctx, move(5, 40))
	_ = q.push(ctx, move(6, 50))
	var sent []uint64
	for i := 0; i < 3; i++ {
		it, _ := q.popPaced(ctx, nil, time.Now)
		if it.kind != proxyItemCoalesced {
			sent = append(sent, it.origID)
		}
	}
	if len(sent) != 1 || sent[0] != 6 {
		t.Fatalf("sent moves %v, want only the newest [6]", sent)
	}
}

// Spec §14, codex-02 S3 round 2 + §4.4 1-slot burst debt: early-release behind
// a discrete event or echo may borrow at most 1 slot of burst debt. From idle,
// pointer 2's move takes the unborrowed slot and pointer 1's move borrows the
// single allowed debt slot so echo+UP flush without delay, while further moves
// ahead of discrete/echo events wait >= 50 ms per slot.
func TestProxyRelayPacingIsHardBehindDiscreteAndEcho(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	move := func(id uint64, ptr int64) proxyItem {
		return proxyItem{kind: proxyItemInput, origID: id, gen: 1, in: InputMessage{Op: "touch", Action: "move", PointerID: ptr, Epoch: 1}}
	}
	q := newProxyInputQueue()
	var claims []time.Time
	pacer := &proxyPacer{onClaim: func(at time.Time) { claims = append(claims, at) }}
	for _, it := range []proxyItem{
		move(1, 1),
		move(2, 2),
		move(3, 1),
		{kind: proxyItemEcho, origID: 4, gen: 1},
		{kind: proxyItemInput, origID: 5, gen: 1, in: InputMessage{Op: "touch", Action: "up", PointerID: 1, Epoch: 1}},
		move(6, 2),
		move(7, 3),
		{kind: proxyItemEcho, origID: 8, gen: 1},
	} {
		if err := q.push(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	var sent []uint64
	var firstEchoAt, secondEchoAt time.Time
	start := time.Now()
	for len(sent) < 7 {
		it, ok := q.popPaced(ctx, pacer, time.Now)
		if !ok {
			t.Fatal("queue ended")
		}
		if it.kind == proxyItemCoalesced {
			if it.origID != 1 {
				t.Fatalf("coalesced %d, want pointer 1's first move (1)", it.origID)
			}
			continue
		}
		if it.kind == proxyItemEcho {
			if it.origID == 4 {
				firstEchoAt = time.Now()
			} else {
				secondEchoAt = time.Now()
			}
		}
		sent = append(sent, it.origID)
	}
	if !slices.Equal(sent, []uint64{2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("sent %v, want [2 3 4 5 6 7 8] (pointer 1's move 1 superseded by 3)", sent)
	}
	if len(claims) != 4 {
		t.Fatalf("%d continuous slots, want 4", len(claims))
	}
	if d := firstEchoAt.Sub(start); d > 20*time.Millisecond {
		t.Fatalf("first echo+UP waited %v, want immediate 0 ms flush via 1 borrowed slot", d)
	}
	if firstEchoAt.Before(claims[1]) {
		t.Fatal("first echo went out before the move ahead of it")
	}
	const tol = 5 * time.Millisecond
	if g := claims[2].Sub(claims[1]); g < proxyRelayContinuousGap-tol {
		t.Fatalf("moves 3 and 6 ahead of echo went out %v apart after 1-slot debt exhausted, want >= %v", g, proxyRelayContinuousGap)
	}
	if g := claims[3].Sub(claims[2]); g < proxyRelayContinuousGap-tol {
		t.Fatalf("moves 6 and 7 ahead of echo went out %v apart under active debt, want >= %v", g, proxyRelayContinuousGap)
	}
	if secondEchoAt.Before(claims[3]) {
		t.Fatal("second echo went out before the move ahead of it")
	}
}

func TestProxyRelayZeroDelayDiscreteFlushAndBoundedBurstLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	move := func(id uint64, ptr int64, x int32) proxyItem {
		return proxyItem{kind: proxyItemInput, origID: id, gen: 1, in: InputMessage{Op: "touch", Action: "move", PointerID: ptr, X: x, Epoch: 1}}
	}
	up := func(id uint64, ptr int64) proxyItem {
		return proxyItem{kind: proxyItemInput, origID: id, gen: 1, in: InputMessage{Op: "touch", Action: "up", PointerID: ptr, Epoch: 1}}
	}
	down := func(id uint64, ptr int64) proxyItem {
		return proxyItem{kind: proxyItemInput, origID: id, gen: 1, in: InputMessage{Op: "touch", Action: "down", PointerID: ptr, Epoch: 1}}
	}

	// 1. A move already blocked on popPaced's 50 ms timer wakes and flushes in
	//    0 ms as soon as a discrete touch UP arrives behind it.
	q := newProxyInputQueue()
	pacer := &proxyPacer{last: time.Now()}
	_ = q.push(ctx, move(1, 1, 10))
	flushed := make(chan time.Duration, 1)
	var upPushedAt time.Time
	go func() {
		a, okA := q.popPaced(ctx, pacer, time.Now)
		b, okB := q.popPaced(ctx, pacer, time.Now)
		if okA && okB && a.origID == 1 && b.origID == 2 {
			flushed <- time.Since(upPushedAt)
		}
	}()
	time.Sleep(10 * time.Millisecond) // move 1 is mid-wait (~40 ms left on timer)
	upPushedAt = time.Now()
	_ = q.push(ctx, up(2, 1))
	select {
	case d := <-flushed:
		if d > 15*time.Millisecond {
			t.Fatalf("discrete UP behind sleeping move waited %v, want ~0 ms wake+flush", d)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for sleeping move + UP flush")
	}

	// 2. Coalesced move tombstones across two pointers are NOT urgent and must
	//    not trigger early-release.
	q2 := newProxyInputQueue()
	pacer2 := &proxyPacer{last: time.Now()}
	_ = q2.push(ctx, move(10, 2, 10))
	_ = q2.push(ctx, move(11, 1, 20))
	_ = q2.push(ctx, move(12, 1, 30)) // turns item 11 into proxyItemCoalesced behind item 10
	tCoalesce := time.Now()
	first, ok := q2.popPaced(ctx, pacer2, time.Now)
	if !ok || first.origID != 10 {
		t.Fatalf("popPaced = %+v %t, want move 10", first, ok)
	}
	if d := time.Since(tCoalesce); d < proxyRelayContinuousGap-5*time.Millisecond {
		t.Fatalf("coalesced tombstone falsely released move early after %v, want >= %v", d, proxyRelayContinuousGap)
	}

	// 3. Pathological rapid move/up/down loop: 22 continuous moves interspersed
	//    with discrete events still obey <= 20 Hz after the single borrowed slot.
	qLoop := newProxyInputQueue()
	var claims []time.Time
	loopPacer := &proxyPacer{onClaim: func(at time.Time) { claims = append(claims, at) }}
	const pairs = 22
	var id uint64
	for i := 0; i < pairs; i++ {
		id++
		_ = qLoop.push(ctx, down(id, 1))
		id++
		_ = qLoop.push(ctx, move(id, 1, int32(i)))
		id++
		_ = qLoop.push(ctx, up(id, 1))
	}
	qLoop.close()
	loopStart := time.Now()
	for {
		if _, ok := qLoop.popPaced(ctx, loopPacer, time.Now); !ok {
			break
		}
	}
	elapsed := time.Since(loopStart)
	if len(claims) != pairs {
		t.Fatalf("claimed %d continuous slots, want %d", len(claims), pairs)
	}
	// Slot 0 is free from idle, slot 1 borrows 1 slot, slots 2..21 (20 intervals)
	// must each wait 50 ms => >= 20 * 50ms = 1.0s.
	const tol = 5 * time.Millisecond
	wantMin := time.Duration(pairs-2)*proxyRelayContinuousGap - 2*tol
	if elapsed < wantMin {
		t.Fatalf("%d rapid move/up loops finished in %v (%.1f Hz), want >= %v (<= 20 Hz)", pairs, elapsed, float64(pairs)/elapsed.Seconds(), wantMin)
	}
	// The slots are a schedule: one that is taken late, because this process
	// woke late, does not move the next one. So each is held to the schedule,
	// not to the slot before it.
	for i := 2; i < len(claims); i++ {
		if at, want := claims[i].Sub(claims[0]), time.Duration(i-1)*proxyRelayContinuousGap; at < want-tol {
			t.Fatalf("burst loop took slot %d after %v, want >= %v", i, at, want)
		}
	}
}

// Spec §14: the relay pacing holds for a move that arrives at an empty
// queue (the sender was already waiting), and for the carrier as a whole:
// two local connections dragging at once share one <= 20 Hz clock, and a
// move of another pointer never releases a paced one (codex-02 S3).
func TestProxyRelayPacingHoldsForArrivalsAndAcrossLocals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	move := func(id uint64, ptr int64) proxyItem {
		return proxyItem{kind: proxyItemInput, origID: id, gen: 1, in: InputMessage{Op: "touch", Action: "move", PointerID: ptr, Epoch: 1}}
	}
	const tol = 5 * time.Millisecond

	// An arrival at an empty queue.
	t0 := time.Now()
	pacer := &proxyPacer{last: t0}
	q := newProxyInputQueue()
	popped := make(chan time.Time, 1)
	go func() {
		if _, ok := q.popPaced(ctx, pacer, time.Now); ok {
			popped <- time.Now()
		}
	}()
	time.Sleep(20 * time.Millisecond)
	_ = q.push(ctx, move(1, 1))
	if at := <-popped; at.Sub(t0) < proxyRelayContinuousGap-tol {
		t.Fatalf("a move arriving at an empty queue went out %v after the previous one, want >= %v", at.Sub(t0), proxyRelayContinuousGap)
	}

	// Two local connections, each dragging two pointers every 5 ms; the
	// pacer's own claim times are the send times.
	var mu sync.Mutex
	var sent []time.Time
	pacer = &proxyPacer{onClaim: func(at time.Time) {
		mu.Lock()
		sent = append(sent, at)
		mu.Unlock()
	}}
	var wg sync.WaitGroup
	for l := 0; l < 2; l++ {
		lq := newProxyInputQueue()
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				if _, ok := lq.popPaced(ctx, pacer, time.Now); !ok {
					return
				}
			}
		}()
		go func(l int) {
			defer wg.Done()
			defer lq.close()
			for i := 0; i < 100; i++ {
				_ = lq.push(ctx, move(uint64(i), int64(2*l+i%2)))
				time.Sleep(5 * time.Millisecond)
			}
		}(l)
	}
	wg.Wait()
	slices.SortFunc(sent, func(a, b time.Time) int { return a.Compare(b) })
	for i := 1; i < len(sent); i++ {
		if d := sent[i].Sub(sent[i-1]); d < proxyRelayContinuousGap-tol {
			t.Fatalf("continuous inputs %d and %d went out %v apart across two locals, want >= %v (<= 20 Hz per carrier)", i-1, i, d, proxyRelayContinuousGap)
		}
	}
	if len(sent) < 5 {
		t.Fatalf("only %d moves went out", len(sent))
	}
}

// helloCapture is a capture of which only the hello is asked.
type helloCapture struct {
	hostCapture
	gen string
}

func (c helloCapture) Info() HelloMessage { return HelloMessage{StreamGen: c.gen} }

// A Caller may answer a hello the moment it has it: its first shot or tap finds
// the capture of that hello, neither none nor the one before.
func TestACaptureServesFromItsHelloOn(t *testing.T) {
	lane, _, _ := NewPipeLaneForTest(tunnel.PathRelay)
	for range 500 {
		l := &hostLane{ctx: t.Context(), lane: lane, out: make(chan []byte)}
		for _, gen := range []uint64{1, 2} {
			name := FormatStreamGen(gen)
			attached := make(chan struct{})
			go func() {
				defer close(attached)
				l.attach(helloCapture{gen: name}, gen)
			}()
			<-l.out
			if l.current().stale(name) {
				t.Fatalf("a record that answers the hello of capture %s is taken for one of another", name)
			}
			<-attached
		}
	}
}
