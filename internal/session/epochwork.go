package session

import (
	"context"
	"sync"

	"github.com/loaful/device-slot/internal/tunnel"
)

// carrierWork tracks the streams one carrier carried (v0.9.0 spec §11,
// EpochRegistry GJoin): when the carrier is lost they are reset and their
// context is cancelled, and the Host joins them before it accepts the next
// epoch, so no handler of an older epoch can still reach the device.
//
// A governed switch replaces a carrier that still works. Its exclusive work
// (what HoldStreamWork marked: a screen attachment and its device writer) is
// reset and joined like that of a lost one, because the next carrier takes
// it over. Its other streams are independent of each other and of the
// carrier that serves, so they drain: they run on until their own end.
type carrierWork struct {
	ctx    context.Context // ends when the carrier is lost
	cancel context.CancelFunc
	// exclusiveCtx ends when the carrier is lost or replaced: exclusive
	// work outlives the stream that started it, never the carrier's turn.
	exclusiveCtx context.Context
	endExclusive context.CancelFunc
	epoch        uint64

	mu       sync.Mutex
	streams  map[*epochStream]struct{}
	opening  int  // opens in flight on the carrier
	draining bool // replaced while it worked: no new opens or exclusive work
	ended    bool
	wg       sync.WaitGroup // handlers and held work
	held     sync.WaitGroup // the exclusive part of wg
	idle     chan struct{}  // closed once draining with nothing left
	idleOnce sync.Once
}

func newCarrierWork(parent context.Context, epoch uint64) *carrierWork {
	w := &carrierWork{epoch: epoch, streams: map[*epochStream]struct{}{}, idle: make(chan struct{})}
	w.ctx, w.cancel = context.WithCancel(parent)
	w.exclusiveCtx, w.endExclusive = context.WithCancel(w.ctx)
	return w
}

// enter admits one open on the carrier until leave; it refuses once the
// carrier was replaced or lost.
func (w *carrierWork) enter() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended || w.draining {
		return false
	}
	w.opening++
	return true
}

func (w *carrierWork) leave() {
	w.mu.Lock()
	w.opening--
	w.settleLocked()
	w.mu.Unlock()
}

func (w *carrierWork) settleLocked() {
	if w.draining && w.opening == 0 && len(w.streams) == 0 {
		w.idleOnce.Do(func() { close(w.idle) })
	}
}

// wrap tracks st until it is closed. joined streams (accepted ones, whose
// handler runs on this side) are also joined before the next epoch when the
// carrier is lost. A stream that arrives after that is closed at once.
func (w *carrierWork) wrap(st tunnel.Stream, joined bool) tunnel.Stream {
	es := &epochStream{Stream: st, w: w, joined: joined}
	w.mu.Lock()
	if w.ended {
		w.mu.Unlock()
		_ = st.Close()
		return es
	}
	w.streams[es] = struct{}{}
	if joined {
		w.wg.Add(1)
	}
	w.mu.Unlock()
	return es
}

// drain ends the carrier's exclusive work and joins it within ctx; the other
// streams stay open.
func (w *carrierWork) drain(ctx context.Context) error {
	w.mu.Lock()
	w.draining = true
	var held []*epochStream
	for es := range w.streams {
		if es.exclusive {
			held = append(held, es)
		}
	}
	w.settleLocked()
	w.mu.Unlock()
	w.endExclusive()
	for _, es := range held {
		_ = es.Stream.Close()
	}
	return waitGroup(ctx, &w.held)
}

// reset cancels the carrier's work and closes every stream it carried.
func (w *carrierWork) reset() {
	w.mu.Lock()
	w.ended = true
	open := make([]*epochStream, 0, len(w.streams))
	for es := range w.streams {
		open = append(open, es)
	}
	w.mu.Unlock()
	w.cancel()
	for _, es := range open {
		_ = es.Stream.Close()
	}
}

// join waits until every stream the carrier carried was closed by its
// handler, or ctx ends.
func (w *carrierWork) join(ctx context.Context) error { return waitGroup(ctx, &w.wg) }

func waitGroup(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// epochStream is a stream of one carrier: it reports the carrier's epoch
// (stamped in the typed stream header) and a context that ends when the
// carrier is lost.
type epochStream struct {
	tunnel.Stream
	w         *carrierWork
	joined    bool
	exclusive bool // it holds exclusive work (guarded by w.mu)
	once      sync.Once
}

func (s *epochStream) Close() error {
	err := s.Stream.Close()
	s.once.Do(func() {
		w := s.w
		w.mu.Lock()
		_, tracked := w.streams[s]
		delete(w.streams, s)
		exclusive := s.exclusive
		w.settleLocked()
		w.mu.Unlock()
		if tracked && s.joined {
			w.wg.Done()
			if exclusive {
				w.held.Done()
			}
		}
	})
	return err
}

// hold adds one unit of the carrier's join for work that outlives the
// stream's own handler (a screen attachment's pump and device writer) and
// marks the stream exclusive. It fails once the carrier was replaced or lost.
func (s *epochStream) hold() (func(), bool) {
	w := s.w
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, open := w.streams[s]; !open || w.ended || w.draining || !s.joined {
		return nil, false
	}
	// The stream's own unit is still held (its handler is running), so wg
	// is above zero: Add never races a Wait that saw zero. held is waited
	// for only once draining is set, under the same lock.
	if !s.exclusive {
		s.exclusive = true
		w.held.Add(1)
	}
	w.wg.Add(1)
	w.held.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			w.held.Done()
			w.wg.Done()
		})
	}, true
}

// HoldStreamWork declares that st carries work only one carrier may do at a
// time, and keeps the carrier st arrived on from being replaced until
// release is called: a handler that hands work to a goroutine (a
// screen attachment) holds it until that work quiesced, so the Host never
// accepts the next epoch while it can still reach the device (spec §11,
// EpochRegistry GJoin). ok is false when the carrier was already lost; a
// stream outside a Link holds nothing.
func HoldStreamWork(st tunnel.Stream) (release func(), ok bool) {
	if es, isEpoch := st.(*epochStream); isEpoch {
		return es.hold()
	}
	return func() {}, true
}

// StreamContext is the context of st on its carrier, whether st is still open
// or not: it ends when that carrier is lost, or, once HoldStreamWork was
// called for st, when the carrier is replaced. A stream outside a Link has none (nil).
func StreamContext(st tunnel.Stream) context.Context { return streamContext(st) }

// Epoch is the committed epoch of the carrier this stream rides.
func (s *epochStream) Epoch() uint64 { return s.w.epoch }

// Context is StreamContext.
func (s *epochStream) Context() context.Context {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if s.exclusive {
		return s.w.exclusiveCtx
	}
	return s.w.ctx
}

// streamEpoch reports the carrier epoch of st (Epoch for a bare carrier).
func streamEpoch(st tunnel.Stream) uint64 {
	if e, ok := st.(interface{ Epoch() uint64 }); ok {
		return e.Epoch()
	}
	return Epoch
}

// streamContext reports the carrier context of st, if it has one.
func streamContext(st tunnel.Stream) context.Context {
	if c, ok := st.(interface{ Context() context.Context }); ok {
		return c.Context()
	}
	return nil
}
