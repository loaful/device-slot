package wda

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// Gesture classification thresholds (v1.0.0 spec §5).
	TapMaxTravelPx      = 8.0
	TapMaxDuration      = 180 * time.Millisecond
	LongPressMinDur     = 350 * time.Millisecond
	SwipeMinWaypoints   = 3
	SwipeMaxWaypoints   = 6
	maxRecordedRawMoves = 256
)

// GestureKind identifies how the host coalescer classified a pointer sequence.
type GestureKind string

const (
	GestureTap       GestureKind = "tap"
	GestureLongPress GestureKind = "long_press"
	GestureSwipe     GestureKind = "swipe"
)

// Point is one recorded pixel sample in screen coordinates.
type Point struct {
	X  int32
	Y  int32
	At time.Time
}

// CompiledGesture is a complete host-built W3C touch gesture ready for one
// POST /session/{sid}/actions call.
type CompiledGesture struct {
	Kind  GestureKind
	Steps []PointerStep
}

// ScalePixelToPoint maps screen pixel coordinate (px, py) inside (screenW, screenH)
// to WDA window points inside (win.Width, win.Height), clamped to bounds.
func ScalePixelToPoint(px, py int32, screenW, screenH uint32, win WindowSize) (int, int) {
	if win.Width <= 0 || win.Height <= 0 {
		return 0, 0
	}
	if screenW == 0 || screenH == 0 {
		return clampInt(int(px), 0, win.Width), clampInt(int(py), 0, win.Height)
	}
	x := int(math.Round(float64(px) * float64(win.Width) / float64(screenW)))
	y := int(math.Round(float64(py) * float64(win.Height) / float64(screenH)))
	return clampInt(x, 0, win.Width), clampInt(y, 0, win.Height)
}

// CompilePointerGesture turns a completed down -> move* -> up sequence into one
// W3C touch pointer gesture following v1.0.0 spec §5:
//   - tap: < 8 px travel and < 180 ms (and 180..349 ms dwell with < 8 px)
//   - long press: < 8 px travel and >= 350 ms (pause capped at 2000 ms)
//   - swipe / drag: >= 8 px travel, resampled to 3..6 waypoints.
func CompilePointerGesture(points []Point, screenW, screenH uint32, win WindowSize) (CompiledGesture, error) {
	if len(points) == 0 {
		return CompiledGesture{}, envelope.New(envelope.CodeInvalidInput, "empty pointer sequence")
	}
	if win.Width <= 0 || win.Height <= 0 {
		return CompiledGesture{}, envelope.New(envelope.CodeInvalidInput, "invalid WDA window size")
	}
	p0 := points[0]
	pLast := points[len(points)-1]
	maxTravel := 0.0
	for _, p := range points[1:] {
		d := math.Hypot(float64(p.X-p0.X), float64(p.Y-p0.Y))
		if d > maxTravel {
			maxTravel = d
		}
	}
	dur := pLast.At.Sub(p0.At)
	if dur < 0 {
		dur = 0
	}

	if maxTravel < TapMaxTravelPx {
		x, y := ScalePixelToPoint(p0.X, p0.Y, screenW, screenH, win)
		if dur >= LongPressMinDur {
			pauseMS := clampInt(int(dur.Milliseconds()), int(LongPressMinDur.Milliseconds()), MaxPauseMS)
			return CompiledGesture{
				Kind: GestureLongPress,
				Steps: []PointerStep{
					{Kind: "pointerMove", X: x, Y: y, DurationMS: 0},
					{Kind: "pointerDown"},
					{Kind: "pause", DurationMS: pauseMS},
					{Kind: "pointerUp"},
				},
			}, nil
		}
		pauseMS := clampInt(int(dur.Milliseconds()), 20, int(LongPressMinDur.Milliseconds())-1)
		return CompiledGesture{
			Kind: GestureTap,
			Steps: []PointerStep{
				{Kind: "pointerMove", X: x, Y: y, DurationMS: 0},
				{Kind: "pointerDown"},
				{Kind: "pause", DurationMS: pauseMS},
				{Kind: "pointerUp"},
			},
		}, nil
	}

	// Swipe / drag: resample to 3..6 waypoints preserving exact start and end.
	waypoints := resampleWaypoints(points, SwipeMinWaypoints, SwipeMaxWaypoints)
	nSeg := len(waypoints) - 1
	totalMS := clampInt(int(dur.Milliseconds()), 60, MaxPauseMS)
	stepMS := clampInt(totalMS/nSeg, 20, MaxPauseMS)

	x0, y0 := ScalePixelToPoint(waypoints[0].X, waypoints[0].Y, screenW, screenH, win)
	steps := make([]PointerStep, 0, len(waypoints)+2)
	steps = append(steps,
		PointerStep{Kind: "pointerMove", X: x0, Y: y0, DurationMS: 0},
		PointerStep{Kind: "pointerDown"},
	)
	for _, wp := range waypoints[1:] {
		wx, wy := ScalePixelToPoint(wp.X, wp.Y, screenW, screenH, win)
		steps = append(steps, PointerStep{Kind: "pointerMove", X: wx, Y: wy, DurationMS: stepMS})
	}
	steps = append(steps, PointerStep{Kind: "pointerUp"})
	return CompiledGesture{
		Kind:  GestureSwipe,
		Steps: steps,
	}, nil
}

// resampleWaypoints produces between minPts and maxPts points preserving exact
// first and last samples.
func resampleWaypoints(points []Point, minPts, maxPts int) []Point {
	n := len(points)
	if n == 1 {
		return []Point{points[0], points[0], points[0]}
	}
	if n < minPts {
		// Interpolate evenly from points[0] to points[n-1] to reach minPts.
		first, last := points[0], points[n-1]
		out := make([]Point, minPts)
		for i := 0; i < minPts; i++ {
			t := float64(i) / float64(minPts-1)
			out[i] = Point{
				X: int32(math.Round(float64(first.X) + t*float64(last.X-first.X))),
				Y: int32(math.Round(float64(first.Y) + t*float64(last.Y-first.Y))),
			}
		}
		out[0] = first
		out[minPts-1] = last
		return out
	}
	if n <= maxPts {
		out := make([]Point, n)
		copy(out, points)
		return out
	}
	out := make([]Point, maxPts)
	for i := 0; i < maxPts; i++ {
		idx := int(math.Round(float64(i) * float64(n-1) / float64(maxPts-1)))
		if idx >= n {
			idx = n - 1
		}
		out[i] = points[idx]
	}
	out[0] = points[0]
	out[maxPts-1] = points[n-1]
	return out
}

// GestureTracker accumulates in-flight touch pointer events for one active
// pointer until pointer-up or cancel, producing a CompiledGesture on up.
type GestureTracker struct {
	mu      sync.Mutex
	active  bool
	ptrID   int64
	screenW uint32
	screenH uint32
	points  []Point
}

// Reset discards any in-progress touch sequence (e.g. on cancel, epoch change,
// or lane detach).
func (g *GestureTracker) Reset() {
	g.mu.Lock()
	g.active = false
	g.points = nil
	g.mu.Unlock()
}

// Active reports a touch sequence that has begun and not ended.
func (g *GestureTracker) Active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// OnDown begins a new touch sequence (replacing any orphaned previous sequence).
func (g *GestureTracker) OnDown(ptrID int64, x, y int32, screenW, screenH uint32, at time.Time) {
	g.mu.Lock()
	g.active = true
	g.ptrID = ptrID
	g.screenW = screenW
	g.screenH = screenH
	g.points = append(g.points[:0], Point{X: x, Y: y, At: at})
	g.mu.Unlock()
}

// OnMove records a move sample for the active pointer.
func (g *GestureTracker) OnMove(ptrID int64, x, y int32, at time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active || g.ptrID != ptrID {
		return false
	}
	if len(g.points) >= maxRecordedRawMoves {
		// Retain start + compressed history + latest sample so memory stays bounded.
		g.points[len(g.points)-1] = Point{X: x, Y: y, At: at}
		return true
	}
	g.points = append(g.points, Point{X: x, Y: y, At: at})
	return true
}

// OnUp completes the active touch sequence and compiles it into a W3C gesture.
func (g *GestureTracker) OnUp(ptrID int64, x, y int32, at time.Time, win WindowSize) (CompiledGesture, bool, error) {
	g.mu.Lock()
	if !g.active || g.ptrID != ptrID {
		g.mu.Unlock()
		return CompiledGesture{}, false, nil
	}
	pts := append([]Point(nil), g.points...)
	pts = append(pts, Point{X: x, Y: y, At: at})
	sw, sh := g.screenW, g.screenH
	g.active = false
	g.points = nil
	g.mu.Unlock()

	cg, err := CompilePointerGesture(pts, sw, sh, win)
	return cg, true, err
}

// InputQueue is a single-flight input execution queue decoupled from MJPEG
// streaming (spec §5). While one WDA action is in flight:
//   - a new pointer gesture overwrites any queued-but-unsent pointer gesture
//     (latest-gesture semantics; the superseded gesture's waiter receives
//     CodeSuperseded / coalesced notification so no caller ever deadlocks);
//   - discrete commands (pressButton, lock, unlock, keys) are queued in FIFO
//     order and never dropped by pointer gestures.
type InputQueue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	closed   bool
	closeErr error
	pending  *queuedWork   // single latest-gesture slot
	discrete []*queuedWork // bounded discrete FIFO
	done     chan struct{}
}

type queuedWork struct {
	ctx  context.Context
	fn   func(context.Context) error
	resp chan error
}

const maxDiscreteQueued = 32

// NewInputQueue starts the single-flight input worker goroutine bound to ctx.
func NewInputQueue(ctx context.Context) *InputQueue {
	q := &InputQueue{
		done: make(chan struct{}),
	}
	q.cond = sync.NewCond(&q.mu)
	go q.run(ctx)
	return q
}

func (q *InputQueue) run(ctx context.Context) {
	defer close(q.done)
	stopWatch := context.AfterFunc(ctx, func() {
		q.Close(envelope.New(envelope.CodePreempted, "WDA input queue closed"))
	})
	defer stopWatch()

	for {
		q.mu.Lock()
		for !q.closed && q.pending == nil && len(q.discrete) == 0 {
			q.cond.Wait()
		}
		if q.closed {
			err := q.closeErr
			if err == nil {
				err = envelope.New(envelope.CodePreempted, "WDA input queue closed")
			}
			pend := q.pending
			disc := q.discrete
			q.pending, q.discrete = nil, nil
			q.mu.Unlock()
			if pend != nil {
				pend.resp <- err
			}
			for _, d := range disc {
				d.resp <- err
			}
			return
		}
		var item *queuedWork
		if len(q.discrete) > 0 {
			item = q.discrete[0]
			q.discrete = q.discrete[1:]
		} else {
			item = q.pending
			q.pending = nil
		}
		q.mu.Unlock()

		if item.ctx != nil && item.ctx.Err() != nil {
			item.resp <- envelope.New(envelope.CodeSuperseded, "input attachment retired")
			continue
		}
		execCtx := ctx
		var cancel context.CancelFunc
		var stopQ func() bool
		if item.ctx != nil {
			execCtx, cancel = context.WithCancel(item.ctx)
			stopQ = context.AfterFunc(ctx, cancel)
		}
		err := item.fn(execCtx)
		if stopQ != nil {
			stopQ()
		}
		if cancel != nil {
			cancel()
		}
		item.resp <- err
	}
}

// SubmitGesture enqueues a pointer gesture into the latest-gesture slot.
// Any earlier queued-but-unsent pointer gesture is superseded immediately.
func (q *InputQueue) SubmitGesture(fn func(context.Context) error) <-chan error {
	return q.SubmitGestureCtx(nil, fn)
}

// SubmitGestureCtx enqueues a pointer gesture bound to workCtx. If workCtx is
// already canceled before execution starts, fn is never called; if canceled
// while fn is running, the context passed to fn is canceled immediately.
func (q *InputQueue) SubmitGestureCtx(workCtx context.Context, fn func(context.Context) error) <-chan error {
	ch := make(chan error, 1)
	if workCtx != nil && workCtx.Err() != nil {
		ch <- envelope.New(envelope.CodeSuperseded, "input attachment retired")
		return ch
	}
	q.mu.Lock()
	if q.closed {
		err := q.closeErr
		if err == nil {
			err = envelope.New(envelope.CodePreempted, "WDA input queue closed")
		}
		q.mu.Unlock()
		ch <- err
		return ch
	}
	var superseded *queuedWork
	if q.pending != nil {
		superseded = q.pending
	}
	q.pending = &queuedWork{ctx: workCtx, fn: fn, resp: ch}
	q.cond.Signal()
	q.mu.Unlock()

	if superseded != nil {
		superseded.resp <- envelope.New(envelope.CodeSuperseded, "gesture superseded by newer gesture")
	}
	return ch
}

// SubmitDiscrete enqueues a discrete non-pointer input (pressButton, lock,
// unlock, keys) in FIFO order.
func (q *InputQueue) SubmitDiscrete(fn func(context.Context) error) <-chan error {
	return q.SubmitDiscreteCtx(nil, fn)
}

// SubmitDiscreteCtx enqueues a discrete non-pointer input bound to workCtx.
func (q *InputQueue) SubmitDiscreteCtx(workCtx context.Context, fn func(context.Context) error) <-chan error {
	ch := make(chan error, 1)
	if workCtx != nil && workCtx.Err() != nil {
		ch <- envelope.New(envelope.CodeSuperseded, "input attachment retired")
		return ch
	}
	q.mu.Lock()
	if q.closed {
		err := q.closeErr
		if err == nil {
			err = envelope.New(envelope.CodePreempted, "WDA input queue closed")
		}
		q.mu.Unlock()
		ch <- err
		return ch
	}
	if len(q.discrete) >= maxDiscreteQueued {
		q.mu.Unlock()
		ch <- envelope.New(envelope.CodeResourceLocked, "WDA input queue full")
		return ch
	}
	q.discrete = append(q.discrete, &queuedWork{ctx: workCtx, fn: fn, resp: ch})
	q.cond.Signal()
	q.mu.Unlock()
	return ch
}

// DrainCancelled removes any queued-but-not-yet-started items whose workCtx has
// been canceled and resolves their response channels with CodeSuperseded so
// retired carrier attachments drop pending work immediately.
func (q *InputQueue) DrainCancelled() {
	if q == nil {
		return
	}
	var dropped []*queuedWork
	q.mu.Lock()
	if q.pending != nil && q.pending.ctx != nil && q.pending.ctx.Err() != nil {
		dropped = append(dropped, q.pending)
		q.pending = nil
	}
	if len(q.discrete) > 0 {
		kept := q.discrete[:0]
		for _, item := range q.discrete {
			if item.ctx != nil && item.ctx.Err() != nil {
				dropped = append(dropped, item)
			} else {
				kept = append(kept, item)
			}
		}
		for i := len(kept); i < len(q.discrete); i++ {
			q.discrete[i] = nil
		}
		q.discrete = kept
	}
	q.mu.Unlock()
	for _, item := range dropped {
		item.resp <- envelope.New(envelope.CodeSuperseded, "input attachment retired")
	}
}

// Close seals the queue, fails any queued items, and joins the worker goroutine.
func (q *InputQueue) Close(err error) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.closeErr = err
	}
	q.cond.Broadcast()
	q.mu.Unlock()
	<-q.done
}
