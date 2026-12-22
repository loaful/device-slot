package session

import (
	"context"
	"sync"
	"time"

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
	opening  int           // opens in flight on the carrier
	work     int           // handlers and held work, for join
	held     int           // the exclusive part of work, for drain
	draining bool          // replaced while it worked: no new opens or exclusive work
	ended    bool          // takes nothing any more: work only falls
	changed  chan struct{} // closed at the next change; nil while nobody waits
}

func newCarrierWork(parent context.Context, epoch uint64) *carrierWork {
	w := &carrierWork{epoch: epoch, streams: map[*epochStream]struct{}{}}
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
	w.changedLocked()
	w.mu.Unlock()
}

func (w *carrierWork) changedLocked() {
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
}

// nextLocked returns a channel that closes at the next change.
func (w *carrierWork) nextLocked() <-chan struct{} {
	if w.changed == nil {
		w.changed = make(chan struct{})
	}
	return w.changed
}

// awaitZero waits until *n (guarded by w.mu) is zero, or ctx ends.
func (w *carrierWork) awaitZero(ctx context.Context, n *int) error {
	for {
		w.mu.Lock()
		if *n == 0 {
			w.mu.Unlock()
			return nil
		}
		next := w.nextLocked()
		w.mu.Unlock()
		select {
		case <-next:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// awaitIdle waits until the carrier had no stream and no open in flight for
// a whole interval of quiet, or ctx ends. A stream that arrives meanwhile
// starts the interval over once it ended.
func (w *carrierWork) awaitIdle(ctx context.Context, quiet time.Duration) error {
	for {
		w.mu.Lock()
		idle := w.opening == 0 && len(w.streams) == 0
		next := w.nextLocked()
		w.mu.Unlock()
		var over <-chan time.Time
		if idle {
			if quiet <= 0 {
				return nil
			}
			over = time.After(quiet)
		}
		select {
		case <-over:
			select {
			case <-next: // a stream arrived at the last moment
			default:
				return nil
			}
		case <-next:
		case <-ctx.Done():
			return ctx.Err()
		}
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
		w.work++
	}
	w.changedLocked()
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
	w.mu.Unlock()
	w.endExclusive()
	for _, es := range held {
		_ = es.Stream.Close()
	}
	return w.awaitZero(ctx, &w.held)
}

// end stops the work from taking anything more: every later stream is closed
// at once and every hold refused, so a join that starts now misses nothing.
func (w *carrierWork) end() {
	w.mu.Lock()
	w.ended = true
	w.mu.Unlock()
}

// reset ends the carrier's work, cancels it, and closes every stream it
// carried.
func (w *carrierWork) reset() {
	w.end()
	w.mu.Lock()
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
func (w *carrierWork) join(ctx context.Context) error { return w.awaitZero(ctx, &w.work) }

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
		defer w.mu.Unlock()
		if _, tracked := w.streams[s]; !tracked {
			return
		}
		delete(w.streams, s)
		if s.joined {
			w.work--
			if s.exclusive {
				w.held--
			}
		}
		w.changedLocked()
	})
	return err
}

// HoldWork adds one unit of the carrier's join for work that outlives the
// stream's own handler (a screen attachment's pump and device writer) and
// marks the stream exclusive. It fails once the carrier was replaced or lost.
func (s *epochStream) HoldWork() (func(), bool) {
	w := s.w
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, open := w.streams[s]; !open || w.ended || w.draining || !s.joined {
		return nil, false
	}
	if !s.exclusive {
		s.exclusive = true
		w.held++
	}
	w.work++
	w.held++
	var once sync.Once
	return func() {
		once.Do(func() {
			w.mu.Lock()
			w.work--
			w.held--
			w.changedLocked()
			w.mu.Unlock()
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
	if h, ok := st.(interface{ HoldWork() (func(), bool) }); ok {
		return h.HoldWork()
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
