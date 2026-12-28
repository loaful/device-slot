package screen

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// proxyWait is one request written to the lane whose answer is owed.
type proxyWait struct {
	ch  chan AckMessage
	gen uint64
	// continuous: a MOVE or a scroll, acked cumulatively by the Host (spec
	// §14): any later input ack resolves it.
	continuous bool
}

// sendProxyRequest assigns the next wire id, registers its ack waiter, and
// writes the record inside one laneWriteMu critical section, so wire
// RecordInput ids strictly increase in lane write order across every local
// connection (docs/screen-wire.md §4.3; the host rejects a smaller id with
// invalid_input). The record carries gen, the attachment it was accepted
// under: it is written only while that capture still runs, and the Host
// answers it as interrupted otherwise. Lock order: laneWriteMu -> muxMu, then
// laneMu, never nested.
func sendProxyRequest(p *RemoteProxy, lane *tunnel.ScreenLane, gen uint64, ctrl *ControlMessage, in *InputMessage) (<-chan AckMessage, error) {
	ch := make(chan AckMessage, 1)
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()

	if cur, curGen := p.currentLane(); cur != lane || curGen != gen {
		return nil, errProxySuspended
	}

	p.muxMu.Lock()
	p.nextReq++
	key := p.nextReq
	p.waits[key] = proxyWait{ch: ch, gen: gen, continuous: ctrl == nil && ContinuousInput(in)}
	p.muxMu.Unlock()

	var (
		raw []byte
		err error
	)
	genStr := FormatStreamGen(gen)
	if ctrl != nil {
		c := *ctrl
		c.Nonce = key
		c.StreamGen = genStr
		raw, err = encodeJSONRecordBytes(RecordControl, c)
	} else {
		msg := *in
		msg.ID = key
		msg.StreamGen = genStr
		// Only the issuer's own piggyback crosses the WAN.
		msg.CreditSeq = p.takeCredit()
		raw, err = encodeJSONRecordBytes(RecordInput, msg)
	}
	if err == nil {
		err = writeProxyControl(lane, raw)
	}
	if err != nil {
		p.muxMu.Lock()
		delete(p.waits, key)
		p.muxMu.Unlock()
		return nil, err
	}
	return ch, nil
}

const (
	// proxyPendingCap bounds the items one local connection may queue ahead
	// of its lane sender; the local reader blocks when it is full.
	proxyPendingCap = 256
	// proxyInflightCap bounds the requests written to the lane whose acks the
	// connection's responder has not delivered yet.
	proxyInflightCap = 256
	// proxyAckDrainTimeout bounds how long a closing connection keeps
	// delivering acks for requests already written to the lane.
	proxyAckDrainTimeout = 5 * time.Second
)

type proxyItemKind uint8

const (
	proxyItemInput proxyItemKind = iota
	proxyItemEcho
	// proxyItemCoalesced is a queued move superseded by a later move for the
	// same (pointer_id, epoch); it is acked locally and never sent.
	proxyItemCoalesced
)

type proxyItem struct {
	kind   proxyItemKind
	origID uint64 // local RecordInput.id, or local echo nonce
	in     InputMessage
	gen    uint64 // stream generation the item was accepted under (0: stale)
}

func isProxyMove(it proxyItem) bool {
	return it.kind == proxyItemInput && it.in.Op == "touch" && it.in.Action == "move"
}

// proxyInputQueue orders one local connection's inputs and echoes between its
// reader and its single lane sender, coalescing touch moves that pile up
// while the sender is busy.
type proxyInputQueue struct {
	mu     sync.Mutex
	items  []proxyItem
	closed bool
	wake   chan struct{} // sender: items available or closed
	space  chan struct{} // reader: room freed or closed
}

func newProxyInputQueue() *proxyInputQueue {
	return &proxyInputQueue{wake: make(chan struct{}, 1), space: make(chan struct{}, 1)}
}

func signalProxyQueue(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

var errProxyQueueClosed = envelope.New(envelope.CodeSlotOffline, "screen connection input queue closed")

// push appends it in arrival order. A touch move supersedes the pending
// move of the same (pointer_id, epoch, gen) when only moves of other
// pointers lie between them, and a scroll absorbs the pending scroll past
// moves: no discrete event or echo is ever crossed. A run of moves ahead of
// a discrete event is thus at most one move per pointer, each of which the
// relay pacer spaces 50 or 25 ms apart (spec §14, codex-02 S3).
func (q *proxyInputQueue) push(ctx context.Context, it proxyItem) error {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return errProxyQueueClosed
		}
		if len(q.items) < proxyPendingCap {
			if isProxyMove(it) {
				for j := len(q.items) - 1; j >= 0; j-- {
					prev := q.items[j]
					if prev.kind == proxyItemCoalesced {
						continue
					}
					if isProxyMove(prev) && prev.in.PointerID == it.in.PointerID {
						if prev.in.Epoch == it.in.Epoch && prev.gen == it.gen {
							q.items[j] = proxyItem{kind: proxyItemCoalesced, origID: prev.origID}
						}
						break
					}
					if !isProxyMove(prev) {
						break // never cross a scroll, a discrete event or an echo
					}
				}
			}
			if it.kind == proxyItemInput && it.in.Op == "scroll" {
				// A scroll absorbs the newest pending scroll of the same
				// (epoch, gen): relay paces scrolls too (spec §14).
				for j := len(q.items) - 1; j >= 0; j-- {
					prev := q.items[j]
					if prev.kind == proxyItemCoalesced {
						continue
					}
					if prev.kind == proxyItemInput && prev.in.Op == "scroll" {
						if prev.in.Epoch == it.in.Epoch && prev.gen == it.gen {
							it.in.HScroll = max(-16, min(16, it.in.HScroll+prev.in.HScroll))
							it.in.VScroll = max(-16, min(16, it.in.VScroll+prev.in.VScroll))
							q.items[j] = proxyItem{kind: proxyItemCoalesced, origID: prev.origID}
						}
						break
					}
					if !isProxyContinuous(prev) {
						break
					}
				}
			}
			q.items = append(q.items, it)
			q.mu.Unlock()
			signalProxyQueue(q.wake)
			return nil
		}
		q.mu.Unlock()
		select {
		case <-q.space:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pop returns the oldest item; ok is false once the queue is closed and
// drained, or ctx ends.
func (q *proxyInputQueue) pop(ctx context.Context) (proxyItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = proxyItem{}
			q.items = q.items[1:]
			q.mu.Unlock()
			signalProxyQueue(q.space)
			return it, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return proxyItem{}, false
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			return proxyItem{}, false
		}
	}
}

// proxyRelayContinuousGap paces MOVE and scroll on relay to <= 20 Hz; later
// moves of the same pointer coalesce into the held one. A list moves on the
// phone only when a move arrives, so a drag shows no more pictures than this:
// a lease whose relay picture is faster than 20 fps sends them every
// proxyRelayFastGap.
const (
	proxyRelayContinuousGap = 50 * time.Millisecond
	proxyRelayFastGap       = 25 * time.Millisecond
)

// isProxyContinuous reports a pending MOVE or scroll.
func isProxyContinuous(it proxyItem) bool {
	return it.kind == proxyItemInput && ContinuousInput(&it.in)
}

// isProxyUrgent reports a queued discrete input or echo (never a coalesced
// move tombstone or continuous MOVE/scroll).
func isProxyUrgent(it proxyItem) bool {
	switch it.kind {
	case proxyItemEcho:
		return true
	case proxyItemInput:
		return !ContinuousInput(&it.in)
	default:
		return false
	}
}

func hasProxyUrgentBehind(items []proxyItem) bool {
	return slices.ContainsFunc(items, isProxyUrgent)
}

// proxyPacer is the relay lane's one continuous-input clock (spec §14):
// every local connection's sender claims its MOVE/SCROLL slot from it, so
// the carrier carries <= 20 Hz of continuous input in aggregate, or <= 40 Hz
// for a fast picture.
type proxyPacer struct {
	mu      sync.Mutex
	last    time.Time
	fast    bool            // proxyRelayFastGap
	onClaim func(time.Time) // tests: every slot taken, under mu
}

// claim takes the next continuous slot at now (zero) or reports how long
// until it is free. When urgent is true (a discrete input or echo is queued
// behind the held continuous item), early-release may borrow at most one
// slot of burst debt (advancing pc.last by one gap only while pc.last.Sub(now)
// is at most one gap after the advance), so human drag -> touch up flushes in
// 0 ms while tight move/discrete loops still strictly obey the bound
// (docs/screen-wire.md §4.4, spec §14).
func (pc *proxyPacer) claim(now time.Time, urgent bool) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.last.IsZero() {
		pc.last = now
		if pc.onClaim != nil {
			pc.onClaim(now)
		}
		return 0
	}
	next := pc.last.Add(pc.gap())
	if !now.Before(next) {
		pc.last = now
		if pc.onClaim != nil {
			pc.onClaim(now)
		}
		return 0
	}
	if urgent {
		if debt := next.Sub(now); debt <= pc.gap() {
			pc.last = next
			if pc.onClaim != nil {
				pc.onClaim(now)
			}
			return 0
		}
		return pc.last.Sub(now)
	}
	return next.Sub(now)
}

// gap is the pacer's distance between two slots (mu held).
func (pc *proxyPacer) gap() time.Duration {
	if pc.fast {
		return proxyRelayFastGap
	}
	return proxyRelayContinuousGap
}

// follow paces for the relay picture of a lane that was asked for asked.
func (pc *proxyPacer) follow(asked tunnel.ScreenOpenRequest) {
	enc, err := ResolveEncoderOptions(PathRelay, asked)
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.fast = err == nil && time.Second/time.Duration(enc.MaxFPS) < proxyRelayContinuousGap
}

// popPaced is pop, except that with a pacer (relay) a MOVE or scroll at the
// head goes out once it claims the pacer's slot (releasing immediately by
// borrowing at most one slot when a discrete input or echo stands behind it).
// Eligibility is rechecked on every wake, including a discrete arrival behind
// a waiting continuous item or an arrival at an empty queue.
func (q *proxyInputQueue) popPaced(ctx context.Context, pacer *proxyPacer, now func() time.Time) (proxyItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) == 0 {
			closed := q.closed
			q.mu.Unlock()
			if closed {
				return proxyItem{}, false
			}
			select {
			case <-q.wake:
			case <-ctx.Done():
				return proxyItem{}, false
			}
			continue
		}
		if pacer != nil && isProxyContinuous(q.items[0]) {
			urgent := hasProxyUrgentBehind(q.items[1:])
			if wait := pacer.claim(now(), urgent); wait > 0 {
				q.mu.Unlock()
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-q.wake:
				case <-ctx.Done():
					t.Stop()
					return proxyItem{}, false
				}
				t.Stop()
				continue
			}
		}
		it := q.items[0]
		q.items[0] = proxyItem{}
		q.items = q.items[1:]
		q.mu.Unlock()
		signalProxyQueue(q.space)
		return it, true
	}
}

// close stops new pushes; the sender still drains what is queued.
func (q *proxyInputQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signalProxyQueue(q.wake)
	signalProxyQueue(q.space)
}

// proxyInflight is one request whose ack the responder owes the local
// connection, in the order the connection queued it.
type proxyInflight struct {
	origID uint64
	echo   bool
	ch     <-chan AckMessage
	ack    *AckMessage // already resolved (coalesced move, interrupted)
}

func interruptedAck(gen uint64) *AckMessage {
	ack := &AckMessage{OK: false, Interrupted: true}
	if gen != 0 {
		ack.StreamGen = FormatStreamGen(gen)
	}
	return ack
}

// runProxyInputSender is the only writer of one local connection's inputs and
// echoes to the lane. It keeps draining queued items after the connection's
// reader stops (so a quick down/up/close still reaches the host) and exits
// when the queue is closed and empty or the proxy closes. An item whose
// stream generation is no longer the lane's, or that meets no lane, is
// answered as interrupted and never written (spec §11), and one for a screen that
// nobody has seen as superseded.
func runProxyInputSender(p *RemoteProxy, l *proxyLocal, q *proxyInputQueue, inflight chan<- proxyInflight) {
	defer close(inflight)
	for {
		var pacer *proxyPacer
		if lane, _ := p.currentLane(); lane != nil && lane.OnRelay() {
			pacer = &p.relayPacer
		}
		it, ok := q.popPaced(p.ctx, pacer, p.nowFn)
		if !ok {
			return
		}
		var fl proxyInflight
		switch it.kind {
		case proxyItemCoalesced:
			fl = proxyInflight{origID: it.origID, ack: &AckMessage{OK: true, Coalesced: true}}
		default:
			echo := it.kind == proxyItemEcho
			fl = proxyInflight{origID: it.origID, echo: echo}
			lane, gen := p.currentLane()
			if lane == nil || it.gen != gen {
				fl.ack = interruptedAck(it.gen)
				break
			}
			if !echo {
				if fl.ack = p.unseen(l, &it.in); fl.ack != nil {
					break
				}
			}
			var (
				ch  <-chan AckMessage
				err error
			)
			if echo {
				ch, err = sendProxyRequest(p, lane, gen, &ControlMessage{Op: "echo"}, nil)
			} else {
				ch, err = sendProxyRequest(p, lane, gen, nil, &it.in)
			}
			if err != nil {
				fl.ack = interruptedAck(it.gen)
				break
			}
			fl.ch = ch
		}
		if fl.ack != nil && fl.ack.Interrupted {
			p.muxMu.Lock()
			p.interrupts++
			p.muxMu.Unlock()
		}
		select {
		case inflight <- fl:
		case <-p.ctx.Done():
			return
		}
	}
}

// runProxyAckResponder delivers acks to the local connection in the order the
// connection queued its requests, rewriting wire ids back to local ids. After
// a local write failure or ctx end it only drains inflight so the sender
// never blocks on it.
func runProxyAckResponder(ctx context.Context, p *RemoteProxy, inflight <-chan proxyInflight, l *proxyLocal) {
	dead := false
	for fl := range inflight {
		if dead {
			continue
		}
		var ack AckMessage
		if fl.ack != nil {
			ack = *fl.ack
		} else {
			select {
			case ack = <-fl.ch:
			case <-ctx.Done():
				dead = true
				continue
			}
		}
		if ack.Code == envelope.CodeSuperseded {
			tellBeforeRefusal(p, l)
		}
		if fl.echo {
			ack.ID, ack.EchoNonce = 0, fl.origID
		} else {
			ack.ID, ack.EchoNonce = fl.origID, 0
		}
		var err error
		if ack.Code == envelope.CodeSuperseded {
			raw, _ := json.Marshal(ack)
			err = p.show(l, RawRecord{Type: RecordAck, Body: raw}, nil)
		} else {
			err = writeConnJSON(&l.writeMu, l.conn, RecordAck, ack)
		}
		if err != nil {
			dead = true
			_ = l.conn.Close()
		}
	}
}

func dispatchProxyAck(p *RemoteProxy, ack AckMessage) {
	p.muxMu.Lock()
	var ch chan AckMessage
	key := ack.EchoNonce
	if key == 0 {
		key = ack.ID
	}
	var covered []chan AckMessage
	if ack.EchoNonce == 0 && ack.ID != 0 {
		// Cumulative continuous acks (spec §14): the Host acks inputs in
		// order and every failure at once, so an ack for id X means every
		// earlier MOVE or scroll still owed on this lane succeeded.
		ackGen, _ := ParseStreamGen(ack.StreamGen)
		for k, w := range p.waits {
			if w.continuous && k < ack.ID && (ack.StreamGen == "" || w.gen == ackGen) {
				delete(p.waits, k)
				covered = append(covered, w.ch)
			}
		}
	}
	if key != 0 {
		if w, ok := p.waits[key]; ok {
			delete(p.waits, key)
			ch = w.ch
		}
	}
	p.muxMu.Unlock()
	if ch == nil && ack.EchoNonce != 0 {
		finishProxyShot(p, proxyShot{ack: ack})
	}
	for _, c := range covered {
		select {
		case c <- AckMessage{OK: true, StreamGen: ack.StreamGen}:
		default:
		}
	}
	if ch != nil {
		select {
		case ch <- ack:
		default:
		}
	}
}
