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
type carrierWork struct {
	ctx    context.Context
	cancel context.CancelFunc
	epoch  uint64

	mu      sync.Mutex
	streams map[*epochStream]struct{}
	ended   bool
	wg      sync.WaitGroup
}

func newCarrierWork(parent context.Context, epoch uint64) *carrierWork {
	ctx, cancel := context.WithCancel(parent)
	return &carrierWork{ctx: ctx, cancel: cancel, epoch: epoch, streams: map[*epochStream]struct{}{}}
}

// wrap tracks st until it is closed. joined streams (accepted ones, whose
// handler runs on this side) are also joined before the next epoch. A
// stream that arrives after the carrier was lost is closed at once.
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
func (w *carrierWork) join(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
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
	w      *carrierWork
	joined bool
	once   sync.Once
}

func (s *epochStream) Close() error {
	err := s.Stream.Close()
	s.once.Do(func() {
		s.w.mu.Lock()
		_, tracked := s.w.streams[s]
		delete(s.w.streams, s)
		s.w.mu.Unlock()
		if tracked && s.joined {
			s.w.wg.Done()
		}
	})
	return err
}

// Epoch is the committed epoch of the carrier this stream rides.
func (s *epochStream) Epoch() uint64 { return s.w.epoch }

// Context ends when the carrier this stream rides is lost.
func (s *epochStream) Context() context.Context { return s.w.ctx }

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
