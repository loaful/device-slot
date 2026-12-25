package screen

import (
	"context"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/wda"
)

// WDA is what an iOS screen needs of WebDriverAgent (implemented by
// *wda.Client): every input goes through it, whatever makes the picture.
type WDA interface {
	StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error
	ApplyMJPEGSettings(ctx context.Context, sid string, settings wda.MJPEGSettings) error
	WindowSize(ctx context.Context, sid string) (wda.WindowSize, error)
	PerformActions(ctx context.Context, sid string, steps []wda.PointerStep, win wda.WindowSize) error
	PressButton(ctx context.Context, sid string, btn wda.Button) error
	Lock(ctx context.Context, sid string) error
	Unlock(ctx context.Context, sid string) error
	Keys(ctx context.Context, sid string, text string) error
}

var _ WDA = (*wda.Client)(nil)

// wdaInput is the way of every input of a lease to the device. It outlives the
// captures: a gesture belongs to a client, and each input says in which picture
// its coordinates are.
type wdaInput struct {
	wda         WDA
	sid         string
	rights      Rights
	checkActive func() error
	nowFn       func() time.Time
	ctx         context.Context
	queue       *wda.InputQueue

	mu       sync.Mutex
	win      wda.WindowSize // in points
	gestures map[uint64]*wda.GestureTracker
}

// pictureSize is the picture that an input was made on.
type pictureSize struct{ epoch, w, h uint32 }

func newWDAInput(ctx context.Context, cfg IOSScreenConfig) *wdaInput {
	in := &wdaInput{
		wda: cfg.WDA, sid: cfg.SessionID, rights: cfg.Rights, checkActive: cfg.CheckActive, nowFn: cfg.Now,
		ctx: ctx, queue: wda.NewInputQueue(ctx), win: cfg.Window, gestures: map[uint64]*wda.GestureTracker{},
	}
	if in.win.Width <= 0 || in.win.Height <= 0 {
		in.refresh()
	}
	return in
}

// refresh reads the size of the window, which turns with the device.
func (in *wdaInput) refresh() {
	ctx, cancel := context.WithTimeout(in.ctx, 2*time.Second)
	defer cancel()
	win, err := in.wda.WindowSize(ctx, in.sid)
	if err == nil && win.Width > 0 && win.Height > 0 {
		in.mu.Lock()
		in.win = win
		in.mu.Unlock()
	}
}

func (in *wdaInput) gesture(client uint64) *wda.GestureTracker {
	in.mu.Lock()
	defer in.mu.Unlock()
	g := in.gestures[client]
	if g == nil {
		g = &wda.GestureTracker{}
		in.gestures[client] = g
	}
	return g
}

// release forgets the gesture that client has begun.
func (in *wdaInput) release(client uint64) {
	in.mu.Lock()
	g := in.gestures[client]
	delete(in.gestures, client)
	in.mu.Unlock()
	if g != nil {
		g.Reset()
	}
}

func (in *wdaInput) pressed() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, g := range in.gestures {
		if g.Active() {
			return true
		}
	}
	return false
}

// submit runs one input of client, whose attachment ctx bounds: once that is
// over, what is queued never reaches WebDriverAgent and what runs is cancelled.
// onDone runs when WebDriverAgent is through with it.
func (in *wdaInput) submit(ctx context.Context, client, lastID uint64, msg InputMessage, at pictureSize, onDone func()) (<-chan AckMessage, uint64) {
	ch := make(chan AckMessage, 1)
	reply := func(ack AckMessage) (<-chan AckMessage, uint64) {
		if onDone != nil {
			onDone()
		}
		ch <- ack
		return ch, lastID
	}
	if ctx != nil && ctx.Err() != nil {
		return reply(AckMessage{ID: msg.ID, OK: false, Interrupted: true})
	}
	if !in.rights.AllowsInput() {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeServiceNotAllowed, Message: "screen rights do not allow input injection"})
	}
	if msg.ID == 0 || msg.ID <= lastID {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeInvalidInput, Message: "input id must strictly increase"})
	}
	lastID = msg.ID
	if in.checkActive != nil {
		if err := in.checkActive(); err != nil {
			ae := envelope.As(err)
			return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
		}
	}

	in.mu.Lock()
	win := in.win
	in.mu.Unlock()
	if msg.Epoch == 0 || msg.Epoch != at.epoch {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeSuperseded, Message: "input epoch does not match current geometry epoch"})
	}
	if win.Width <= 0 || win.Height <= 0 {
		win = wda.WindowSize{Width: int(at.w), Height: int(at.h)}
	}
	if (win.Width-win.Height)*(int(at.w)-int(at.h)) < 0 {
		// The device was turned, and WebDriverAgent has not told the new size yet.
		win.Width, win.Height = win.Height, win.Width
	}
	if win.Width <= 0 || win.Height <= 0 {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeSlotOffline, Message: "WDA window dimensions unavailable"})
	}

	imgW := uint32(msg.Width)
	imgH := uint32(msg.Height)
	if imgW == 0 {
		imgW = at.w
	}
	if imgH == 0 {
		imgH = at.h
	}
	if imgW == 0 {
		imgW = uint32(win.Width)
	}
	if imgH == 0 {
		imgH = uint32(win.Height)
	}

	dispatchGesture := func(fn func(context.Context) error) (<-chan AckMessage, uint64) {
		resCh := in.queue.SubmitGestureCtx(ctx, fn)
		go forwardWDAInputAck(msg.ID, resCh, ch, onDone)
		return ch, lastID
	}
	dispatchDiscrete := func(fn func(context.Context) error) (<-chan AckMessage, uint64) {
		resCh := in.queue.SubmitDiscreteCtx(ctx, fn)
		go forwardWDAInputAck(msg.ID, resCh, ch, onDone)
		return ch, lastID
	}

	switch msg.Op {
	case "touch":
		now := in.nowFn()
		gt := in.gesture(client)
		switch msg.Action {
		case "down":
			gt.OnDown(msg.PointerID, msg.X, msg.Y, imgW, imgH, now)
			return reply(AckMessage{ID: msg.ID, OK: true})
		case "move":
			gt.OnMove(msg.PointerID, msg.X, msg.Y, now)
			return reply(AckMessage{ID: msg.ID, OK: true})
		case "cancel":
			gt.Reset()
			return reply(AckMessage{ID: msg.ID, OK: true})
		case "up":
			cg, ok, err := gt.OnUp(msg.PointerID, msg.X, msg.Y, now, win)
			if err != nil {
				ae := envelope.As(err)
				return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
			}
			if !ok {
				// Orphan up without down: treat as a single tap at (x, y).
				cg, err = wda.CompilePointerGesture([]wda.Point{
					{X: msg.X, Y: msg.Y, At: now},
					{X: msg.X, Y: msg.Y, At: now.Add(20 * time.Millisecond)},
				}, imgW, imgH, win)
				if err != nil {
					ae := envelope.As(err)
					return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
				}
			}
			return dispatchGesture(func(ctx context.Context) error {
				return in.wda.PerformActions(ctx, in.sid, cg.Steps, win)
			})
		default:
			return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeInvalidInput, Message: "unknown touch action"})
		}

	case "tap":
		now := in.nowFn()
		cg, err := wda.CompilePointerGesture([]wda.Point{
			{X: msg.X, Y: msg.Y, At: now},
			{X: msg.X, Y: msg.Y, At: now.Add(30 * time.Millisecond)},
		}, imgW, imgH, win)
		if err != nil {
			ae := envelope.As(err)
			return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
		}
		return dispatchGesture(func(ctx context.Context) error {
			return in.wda.PerformActions(ctx, in.sid, cg.Steps, win)
		})

	case "long_press":
		now := in.nowFn()
		cg, err := wda.CompilePointerGesture([]wda.Point{
			{X: msg.X, Y: msg.Y, At: now},
			{X: msg.X, Y: msg.Y, At: now.Add(500 * time.Millisecond)},
		}, imgW, imgH, win)
		if err != nil {
			ae := envelope.As(err)
			return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
		}
		return dispatchGesture(func(ctx context.Context) error {
			return in.wda.PerformActions(ctx, in.sid, cg.Steps, win)
		})

	case "text":
		text := msg.Text
		return dispatchDiscrete(func(ctx context.Context) error {
			return in.wda.Keys(ctx, in.sid, text)
		})

	case "home":
		return dispatchDiscrete(func(ctx context.Context) error {
			return in.wda.PressButton(ctx, in.sid, wda.ButtonHome)
		})

	case "volume_up":
		return dispatchDiscrete(func(ctx context.Context) error {
			return in.wda.PressButton(ctx, in.sid, wda.ButtonVolumeUp)
		})

	case "volume_down":
		return dispatchDiscrete(func(ctx context.Context) error {
			return in.wda.PressButton(ctx, in.sid, wda.ButtonVolumeDown)
		})

	case "lock":
		return dispatchDiscrete(func(ctx context.Context) error {
			return in.wda.Lock(ctx, in.sid)
		})

	case "key":
		// Support `device-slot screen key HOME|VOLUME_UP|VOLUME_DOWN|POWER|SLEEP|WAKEUP`
		// over iOS screens: ack "down" immediately and execute
		// once on "up" (or empty action) so down+up pairs trigger a single press.
		if msg.Action == "down" {
			return reply(AckMessage{ID: msg.ID, OK: true})
		}
		var fn func(context.Context) error
		switch msg.Keycode {
		case 3: // HOME
			fn = func(ctx context.Context) error { return in.wda.PressButton(ctx, in.sid, wda.ButtonHome) }
		case 24: // VOLUME_UP
			fn = func(ctx context.Context) error {
				return in.wda.PressButton(ctx, in.sid, wda.ButtonVolumeUp)
			}
		case 25: // VOLUME_DOWN
			fn = func(ctx context.Context) error {
				return in.wda.PressButton(ctx, in.sid, wda.ButtonVolumeDown)
			}
		case 26, 223: // POWER / SLEEP
			fn = func(ctx context.Context) error { return in.wda.Lock(ctx, in.sid) }
		case 224: // WAKEUP
			fn = func(ctx context.Context) error { return in.wda.Unlock(ctx, in.sid) }
		default:
			return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeCapabilityUnsupported, Message: "keycode unsupported on iOS WDA screen"})
		}
		return dispatchDiscrete(fn)

	default:
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeCapabilityUnsupported, Message: "input op unsupported on iOS WDA screen"})
	}
}

func forwardWDAInputAck(id uint64, resCh <-chan error, ackCh chan<- AckMessage, onDone func()) {
	err := <-resCh
	if onDone != nil {
		onDone()
	}
	if err != nil {
		ae := envelope.As(err)
		ackCh <- AckMessage{ID: id, OK: false, Code: ae.Code, Message: ae.Message}
		return
	}
	ackCh <- AckMessage{ID: id, OK: true}
}
