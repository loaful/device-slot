package tunnel

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Group is one group of the picture, a keyframe and what follows it, on a
// one-way stream of its own.
type Group interface {
	io.ReadWriteCloser
	// Finish ends a group that was written completely; what it holds still
	// arrives. Close gives up one that was not.
	Finish() error
	// Cancel gives a group up, finished or not: nothing of it is sent again.
	Cancel()
}

// ScreenLink is what the screen needs of a lease's network.
type ScreenLink interface {
	OpenGroup(ctx context.Context) (Group, error)
	AcceptGroup(ctx context.Context) (Group, error)
	// Path is the kind of route that serves, or the last one that did.
	Path() PathKind
	// RTT is its round trip, 0 before one was measured.
	RTT() time.Duration
	// HoldPicture says that the running picture is more than the relay can
	// carry. When it loses its route it then waits a moment for that route
	// instead of moving to the relay, and fell runs when the wait is over: the
	// picture must start again at the relay's tier. nil ends this.
	HoldPicture(fell func())
	// Busy says that something on this side waits for the network until the
	// returned function is called.
	Busy() (release func())
}

// ScreenOpenRequest is the picture a Caller asks for; zero leaves the default.
// It is part of the `open_screen` request of every platform as it is here.
type ScreenOpenRequest struct {
	// MaxSize, MaxFPS and VideoBitRate lower the picture on every path.
	MaxSize      int `json:"max_size,omitempty"`
	MaxFPS       int `json:"max_fps,omitempty"`
	VideoBitRate int `json:"video_bit_rate,omitempty"`
	// RelayMaxFPS and RelayVideoBitRate replace the defaults of the relay and
	// of TURN, up to their ceilings. A direct picture does not follow them.
	RelayMaxFPS       int `json:"relay_max_fps,omitempty"`
	RelayVideoBitRate int `json:"relay_video_bit_rate,omitempty"`
	// ReportDeviceSize opts into receiving physical device_width/device_height
	// in HelloMessage. Older Callers omit it so strict Hello decoders never
	// see unknown fields.
	ReportDeviceSize bool `json:"report_device_size,omitempty"`
}

// ScreenStats counts what the screens of a lease carried, in records and their
// bytes.
type ScreenStats struct {
	Sessions           uint64
	TxBytes, RxBytes   uint64
	TxFrames, RxFrames uint64
}

// ScreenLane is the lease's screen between the two sides. The stream that
// opened it carries hello, input, acknowledgements, credits, status and the
// end; the picture comes in groups on the link. A lane outlives every route
// and every capture: it ends with the screen or with the lease.
type ScreenLane struct {
	Control Stream
	Link    ScreenLink
	Rights  string
	// Asked is what the Caller asked for, before the ceilings of the path.
	Asked ScreenOpenRequest

	txBytes, rxBytes, txFrames, rxFrames atomic.Uint64
	closeOnce                            sync.Once
}

// ScreenHostHandler serves one lane on the Host until the screen or the lane
// ends.
type ScreenHostHandler func(ctx context.Context, lane *ScreenLane) error

// OnRelay reports whether the relay carries the lease now.
func (l *ScreenLane) OnRelay() bool { return l.Link.Path() == PathRelay }

// NoteTx and NoteRx count one record of n bytes.
func (l *ScreenLane) NoteTx(n int) { l.txFrames.Add(1); l.txBytes.Add(uint64(n)) }
func (l *ScreenLane) NoteRx(n int) { l.rxFrames.Add(1); l.rxBytes.Add(uint64(n)) }

// Close ends the lane for both sides.
func (l *ScreenLane) Close() error {
	if l == nil {
		return nil
	}
	var err error
	l.closeOnce.Do(func() { err = l.Control.Close() })
	return err
}

// ScreenTracker holds a session's current lane and the counters of those
// before it. A session has one screen: a new lane ends the one before.
type ScreenTracker struct {
	mu      sync.Mutex
	current *ScreenLane
	past    ScreenStats
	cancel  context.CancelFunc
	served  chan struct{} // closed when the current lane's handler has returned
}

// Set makes l the current lane and closes the one it replaces (Caller).
func (t *ScreenTracker) Set(l *ScreenLane) {
	t.mu.Lock()
	prev := t.setLocked(l)
	t.mu.Unlock()
	_ = prev.Close()
}

func (t *ScreenTracker) setLocked(l *ScreenLane) (prev *ScreenLane) {
	prev = t.current
	t.past = t.statsLocked()
	if l != nil {
		t.past.Sessions++
	}
	t.current = l
	return prev
}

// Serve makes l the current lane, waits until the handler of the one before
// has returned, and runs handler on l until that ends (Host).
func (t *ScreenTracker) Serve(ctx context.Context, l *ScreenLane, handler ScreenHostHandler) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan struct{})
	defer close(served)
	t.mu.Lock()
	prev, stop, before := t.setLocked(l), t.cancel, t.served
	t.cancel, t.served = cancel, served
	t.mu.Unlock()
	if before != nil {
		stop()
		_ = prev.Close()
		<-before
	}
	defer l.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	return handler(ctx, l)
}

// End ends the current lane and waits up to grace for its handler, which
// releases the inputs that are still held.
func (t *ScreenTracker) End(grace time.Duration) {
	t.mu.Lock()
	l, stop, served := t.current, t.cancel, t.served
	t.mu.Unlock()
	if stop != nil {
		stop()
	}
	_ = l.Close()
	if served != nil && grace > 0 {
		select {
		case <-served:
		case <-time.After(grace):
		}
	}
}

func (t *ScreenTracker) Stats() ScreenStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statsLocked()
}

func (t *ScreenTracker) statsLocked() ScreenStats {
	s := t.past
	if l := t.current; l != nil {
		s.TxBytes += l.txBytes.Load()
		s.RxBytes += l.rxBytes.Load()
		s.TxFrames += l.txFrames.Load()
		s.RxFrames += l.rxFrames.Load()
	}
	return s
}

// RelayTier reports whether path carries the picture under the relay's
// ceilings: the relay itself, and TURN.
func RelayTier(path PathKind) bool { return path != PathDirectLAN && path != PathDirectP2P }
