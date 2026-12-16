package screen

import (
	"io"
	"math"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

type pressedPointer struct {
	x       int32
	y       int32
	width   uint16
	height  uint16
	epoch   uint32
	buttons int32
}

type inputWriteItem struct {
	payload     []byte
	isMove      bool
	clientID    uint64
	pointerID   int64
	epoch       uint32
	waiters     []chan error
	isHostReset bool
	// track applies this write's pressed-state change once the device
	// accepted it (nil: none), so the pressed state is what the device
	// received, never what was only queued.
	track func()
	// release, when set, makes this item a release: the writer takes the
	// pressed state when it dequeues the item (after every earlier queued
	// write was accepted or failed) and writes a CANCEL/UP for each entry.
	release *releaseSpec
}

// releaseSpec selects whose pressed inputs a release item frees.
type releaseSpec struct {
	clientID uint64
	all      bool
}

// ControlWriter serializes every write to the scrcpy control socket through a
// single writer goroutine (v0.5.0 spec §3.2 step 8):
//   - DOWN / UP / CANCEL / key / text / scroll / back_or_screen_on are ordered
//     and reliable (never dropped or coalesced).
//   - MOVE is coalesced ONLY within one (pointer_id, epoch) while pending ahead
//     of write and never across a DOWN/UP/CANCEL boundary.
//   - Tracks pressed pointers and keys per client so disconnect/teardown can
//     release stuck inputs while the lease generation is still held.
//   - Stops admitting any new writes synchronously on CloseBarrier().
type ControlWriter struct {
	w io.Writer

	mu       sync.Mutex
	cond     *sync.Cond
	closed   bool
	queue    []*inputWriteItem
	doneCh   chan struct{}
	writeErr error

	// cur is the item being written right now (nil between writes); curDone
	// closes when that write returns. retired holds client handles whose
	// attachment ended: their writes are refused from then on.
	cur     *inputWriteItem
	curDone chan struct{}
	retired map[uint64]struct{}

	// Pressed state tracked per client handle so disconnecting one client
	// releases only its pressed pointers/keys, and tearing down the session
	// releases all remaining pressed pointers/keys before barrier close.
	pressedMu   sync.Mutex
	pressedPtrs map[uint64]map[int64]pressedPointer
	pressedKeys map[uint64]map[int32]int32
}

// NewControlWriter starts the single control-socket writer goroutine.
func NewControlWriter(w io.Writer) *ControlWriter {
	cw := &ControlWriter{
		w:           w,
		doneCh:      make(chan struct{}),
		pressedPtrs: map[uint64]map[int64]pressedPointer{},
		pressedKeys: map[uint64]map[int32]int32{},
		retired:     map[uint64]struct{}{},
	}
	cw.cond = sync.NewCond(&cw.mu)
	go cw.run()
	return cw
}

func (cw *ControlWriter) run() {
	defer close(cw.doneCh)
	for {
		cw.mu.Lock()
		for len(cw.queue) == 0 && !cw.closed {
			cw.cond.Wait()
		}
		if cw.closed {
			pending := cw.queue
			cw.queue = nil
			err := cw.writeErr
			if err == nil {
				err = envelope.New(envelope.CodePreempted, "screen control lane closed")
			}
			cw.mu.Unlock()
			for _, it := range pending {
				for _, ch := range it.waiters {
					ch <- err
				}
			}
			return
		}
		item := cw.queue[0]
		cw.queue = cw.queue[1:]
		done := make(chan struct{})
		cw.cur, cw.curDone = item, done
		w := cw.w
		cw.mu.Unlock()

		var err error
		if item.release != nil {
			for _, payload := range cw.releasePayloads(item.release) {
				if w == nil {
					continue
				}
				if _, err = w.Write(payload); err != nil {
					break
				}
			}
		} else if w != nil && len(item.payload) > 0 {
			_, err = w.Write(item.payload)
		}
		if err == nil && item.track != nil {
			item.track()
		}
		cw.mu.Lock()
		cw.cur, cw.curDone = nil, nil
		cw.mu.Unlock()
		close(done)
		for _, ch := range item.waiters {
			ch <- err
		}
		if err != nil {
			cw.mu.Lock()
			cw.writeErr = err
			cw.closed = true
			pending := cw.queue
			cw.queue = nil
			cw.mu.Unlock()
			for _, it := range pending {
				for _, ch := range it.waiters {
					ch <- err
				}
			}
			return
		}
	}
}

func (cw *ControlWriter) closedErrLocked() error {
	if cw.writeErr != nil {
		return cw.writeErr
	}
	return envelope.New(envelope.CodePreempted, "screen control lane closed")
}

// SubmitReliable enqueues an ordered, reliable control message synchronously
// and returns a channel that receives the control-socket write result.
func (cw *ControlWriter) SubmitReliable(payload []byte) <-chan error {
	return cw.submitTouch(0, 0, 0, false, payload)
}

// noPointer tags a caller write that is not a touch: it belongs to its
// client's attachment (Retire drops it) but is no MOVE coalescing boundary.
const noPointer int64 = math.MinInt64

// SubmitClientReliable enqueues an ordered, reliable non-touch control
// message (key, text, scroll, back) owned by clientID's attachment.
func (cw *ControlWriter) SubmitClientReliable(clientID uint64, payload []byte) <-chan error {
	return cw.submitTouch(clientID, noPointer, 0, false, payload)
}

// EnqueueReliable submits an ordered, reliable control message and blocks until
// it has been written to the scrcpy control socket (or fails/closes).
func (cw *ControlWriter) EnqueueReliable(payload []byte) error {
	return <-cw.SubmitReliable(payload)
}

func (cw *ControlWriter) submitTouch(clientID uint64, pointerID int64, epoch uint32, isMove bool, payload []byte) <-chan error {
	_, ch := cw.submitItem(clientID, pointerID, epoch, isMove, payload, nil)
	return ch
}

func (cw *ControlWriter) submitItem(clientID uint64, pointerID int64, epoch uint32, isMove bool, payload []byte, track func()) (bool, <-chan error) {
	ch := make(chan error, 1)
	coalesced := false
	cw.mu.Lock()
	if cw.closed {
		err := cw.closedErrLocked()
		cw.mu.Unlock()
		ch <- err
		return false, ch
	}
	if _, gone := cw.retired[clientID]; gone && clientID != 0 {
		cw.mu.Unlock()
		ch <- errAttachmentRetired
		return false, ch
	}
	if isMove {
		for i := len(cw.queue) - 1; i >= 0; i-- {
			it := cw.queue[i]
			if it.isMove && it.clientID == clientID && it.pointerID == pointerID && it.epoch == epoch {
				it.payload = payload
				it.track = track
				it.waiters = append(it.waiters, ch)
				coalesced = true
				break
			}
			if it.release != nil || (!it.isMove && it.clientID == clientID && it.pointerID == pointerID) {
				break
			}
		}
	}
	if !coalesced {
		cw.queue = append(cw.queue, &inputWriteItem{
			payload:   payload,
			isMove:    isMove,
			clientID:  clientID,
			pointerID: pointerID,
			epoch:     epoch,
			waiters:   []chan error{ch},
			track:     track,
		})
	}
	cw.cond.Signal()
	cw.mu.Unlock()
	return coalesced, ch
}

// errAttachmentRetired answers a write of an attachment that has ended.
var errAttachmentRetired = envelope.New(envelope.CodeSuperseded, "screen attachment ended")

// Retire ends clientID's attachment at the device writer (v0.9.0 spec §11):
// its queued writes are dropped and answered errAttachmentRetired, later
// writes for it are refused, and a write of it in progress is joined for up
// to bound. settled is false when that write is still blocked after bound:
// the control socket is wedged and the capture must not be reattached.
// Client handle 0 (host-originated writes) is never retired.
func (cw *ControlWriter) Retire(clientID uint64, bound time.Duration) (settled bool) {
	if clientID == 0 {
		return true
	}
	cw.mu.Lock()
	cw.retired[clientID] = struct{}{}
	var dropped []chan error
	kept := cw.queue[:0]
	for _, it := range cw.queue {
		if it.clientID == clientID {
			dropped = append(dropped, it.waiters...)
			continue
		}
		kept = append(kept, it)
	}
	for i := len(kept); i < len(cw.queue); i++ {
		cw.queue[i] = nil
	}
	cw.queue = kept
	var inflight chan struct{}
	if cw.cur != nil && cw.cur.clientID == clientID {
		inflight = cw.curDone
	}
	cw.mu.Unlock()
	for _, ch := range dropped {
		ch <- errAttachmentRetired
	}
	if inflight == nil {
		return true
	}
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case <-inflight:
		return true
	case <-t.C:
		return false
	}
}

// SubmitMove synchronously enqueues a touch MOVE event for
// (clientID, pointerID, epoch), coalescing with the latest queued MOVE for the
// exact same (clientID, pointerID, epoch) if no reliable event for that
// client+pointer intervenes. Returns (coalesced, resultCh).
func (cw *ControlWriter) SubmitMove(clientID uint64, pointerID int64, epoch uint32, payload []byte) (bool, <-chan error) {
	return cw.submitItem(clientID, pointerID, epoch, true, payload, nil)
}

// submitPointer enqueues a caller touch whose pressed state is recorded
// when the device accepted it.
func (cw *ControlWriter) submitPointer(clientID uint64, pointerID int64, epoch uint32, isMove bool, payload []byte, action uint8, st pressedPointer) (bool, <-chan error) {
	return cw.submitItem(clientID, pointerID, epoch, isMove, payload, func() { cw.TrackPointer(clientID, action, pointerID, st) })
}

// submitKey enqueues a caller key event whose pressed state is recorded when
// the device accepted it.
func (cw *ControlWriter) submitKey(clientID uint64, payload []byte, action uint8, keycode, meta int32) <-chan error {
	_, ch := cw.submitItem(clientID, noPointer, 0, false, payload, func() { cw.TrackKey(clientID, action, keycode, meta) })
	return ch
}

// EnqueueMove submits a touch MOVE event and waits for its write result.
func (cw *ControlWriter) EnqueueMove(clientID uint64, pointerID int64, epoch uint32, payload []byte) (bool, error) {
	coalesced, ch := cw.SubmitMove(clientID, pointerID, epoch, payload)
	return coalesced, <-ch
}

// SubmitTouchReliable synchronously enqueues a reliable DOWN/UP/CANCEL touch
// event tagged with (clientID, pointerID) so subsequent MOVEs never coalesce across it.
func (cw *ControlWriter) SubmitTouchReliable(clientID uint64, pointerID int64, epoch uint32, payload []byte) <-chan error {
	return cw.submitTouch(clientID, pointerID, epoch, false, payload)
}

// EnqueueTouchReliable submits a reliable touch event and waits for its write result.
func (cw *ControlWriter) EnqueueTouchReliable(clientID uint64, pointerID int64, epoch uint32, payload []byte) error {
	return <-cw.SubmitTouchReliable(clientID, pointerID, epoch, payload)
}

// EnqueueHostResetVideo enqueues a host-originated RESET_VIDEO without blocking
// the caller on write completion if the queue is closing.
func (cw *ControlWriter) EnqueueHostResetVideo() error {
	return cw.EnqueueReliable(EncodeScrcpyResetVideo())
}

// TrackPointer records pressed pointer state for clientID.
func (cw *ControlWriter) TrackPointer(clientID uint64, action uint8, pointerID int64, p pressedPointer) {
	cw.pressedMu.Lock()
	defer cw.pressedMu.Unlock()
	switch action {
	case AndroidActionDown, AndroidActionMove:
		m := cw.pressedPtrs[clientID]
		if m == nil {
			m = map[int64]pressedPointer{}
			cw.pressedPtrs[clientID] = m
		}
		m[pointerID] = p
	case AndroidActionUp, AndroidActionCancel:
		if m := cw.pressedPtrs[clientID]; m != nil {
			delete(m, pointerID)
			if len(m) == 0 {
				delete(cw.pressedPtrs, clientID)
			}
		}
	}
}

// TrackKey records pressed key state for clientID.
func (cw *ControlWriter) TrackKey(clientID uint64, action uint8, keycode, metaState int32) {
	cw.pressedMu.Lock()
	defer cw.pressedMu.Unlock()
	switch action {
	case AndroidActionDown:
		m := cw.pressedKeys[clientID]
		if m == nil {
			m = map[int32]int32{}
			cw.pressedKeys[clientID] = m
		}
		m[keycode] = metaState
	case AndroidActionUp:
		if m := cw.pressedKeys[clientID]; m != nil {
			delete(m, keycode)
			if len(m) == 0 {
				delete(cw.pressedKeys, clientID)
			}
		}
	}
}

// ReleaseClientInputs emits CANCEL for every still-pressed pointer and UP for
// every still-pressed key held by clientID while the lease generation is still
// active (v0.5.0 spec §3.2 step 8).
func (cw *ControlWriter) ReleaseClientInputs(clientID uint64) {
	<-cw.submitRelease(&releaseSpec{clientID: clientID})
}

// submitRelease queues a release item behind every write already queued, so
// the pressed state it frees includes inputs accepted until it runs.
func (cw *ControlWriter) submitRelease(spec *releaseSpec) <-chan error {
	ch := make(chan error, 1)
	cw.mu.Lock()
	if cw.closed {
		err := cw.closedErrLocked()
		cw.mu.Unlock()
		ch <- err
		return ch
	}
	cw.queue = append(cw.queue, &inputWriteItem{release: spec, pointerID: noPointer, waiters: []chan error{ch}})
	cw.cond.Signal()
	cw.mu.Unlock()
	return ch
}

// releasePayloads takes the pressed state spec selects and encodes one
// CANCEL per pointer and one UP per key. Only the writer goroutine calls it.
func (cw *ControlWriter) releasePayloads(spec *releaseSpec) [][]byte {
	var ptrSets []map[int64]pressedPointer
	var keySets []map[int32]int32
	if spec.all {
		cw.pressedMu.Lock()
		for _, m := range cw.pressedPtrs {
			ptrSets = append(ptrSets, m)
		}
		for _, m := range cw.pressedKeys {
			keySets = append(keySets, m)
		}
		cw.pressedPtrs = map[uint64]map[int64]pressedPointer{}
		cw.pressedKeys = map[uint64]map[int32]int32{}
		cw.pressedMu.Unlock()
	} else {
		ptrs, keys := cw.takePressed(spec.clientID)
		ptrSets, keySets = []map[int64]pressedPointer{ptrs}, []map[int32]int32{keys}
	}
	var out [][]byte
	for _, ptrs := range ptrSets {
		for pid, p := range ptrs {
			out = append(out, EncodeScrcpyInjectTouch(AndroidActionCancel, pid, p.x, p.y, p.width, p.height, 0, 0, 0))
		}
	}
	for _, keys := range keySets {
		for kc, meta := range keys {
			out = append(out, EncodeScrcpyInjectKeycode(AndroidActionUp, kc, 0, meta))
		}
	}
	return out
}

// takePressed removes and returns clientID's pressed pointers and keys. After
// Retire settled, nothing of clientID's can still change them, so the
// snapshot is exactly what the device holds for that attachment.
func (cw *ControlWriter) takePressed(clientID uint64) (map[int64]pressedPointer, map[int32]int32) {
	cw.pressedMu.Lock()
	defer cw.pressedMu.Unlock()
	ptrs := cw.pressedPtrs[clientID]
	delete(cw.pressedPtrs, clientID)
	keys := cw.pressedKeys[clientID]
	delete(cw.pressedKeys, clientID)
	return ptrs, keys
}

// ReleaseRetired releases what the device holds for a retired attachment
// within bound. released is false when the release writes did not finish
// in time (the control socket is wedged): the capture must not be reused.
func (cw *ControlWriter) ReleaseRetired(clientID uint64, bound time.Duration) (released bool) {
	done := cw.submitRelease(&releaseSpec{clientID: clientID})
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case err := <-done:
		// A release the writer could not write (a closed or failed control
		// socket) did not release the device either (codex S2-5).
		return err == nil
	case <-t.C:
		return false
	}
}

// ReleaseAllInputs releases every pressed pointer and key across all clients
// while the lease generation is still held (called on orderly disconnect/revoke
// before the data barrier closes the control socket).
func (cw *ControlWriter) ReleaseAllInputs() {
	<-cw.submitRelease(&releaseSpec{all: true})
}

// StopAccepting synchronously prevents any new control writes from being
// admitted and wakes the writer loop without waiting for an in-flight Write
// (so the caller can close the underlying stream first to unblock stuck I/O).
func (cw *ControlWriter) StopAccepting(reason error) {
	cw.mu.Lock()
	if !cw.closed {
		cw.closed = true
		if cw.writeErr == nil {
			cw.writeErr = reason
		}
		cw.cond.Broadcast()
	}
	cw.mu.Unlock()
}

// WaitDone blocks until the single control writer goroutine has exited.
func (cw *ControlWriter) WaitDone() {
	<-cw.doneCh
}

// CloseBarrier stops admitting any new control writes and waits for the single
// writer goroutine to exit. After CloseBarrier returns, zero further writes to
// the scrcpy control socket can occur.
func (cw *ControlWriter) CloseBarrier(reason error) {
	cw.StopAccepting(reason)
	cw.WaitDone()
}

// ValidateAndEncodeInput validates one caller InputMessage against rights,
// monotonic id, active geometry epoch/dimensions, and the closed host opcode
// allowlist (v0.5.0 spec §3.2 step 8, §3.3).
func ValidateAndEncodeInput(
	msg InputMessage,
	rights Rights,
	lastID uint64,
	curEpoch uint32,
	curW, curH uint32,
) (opcode uint8, payload []byte, isMove bool, touchAction uint8, ptrState pressedPointer, keyAction uint8, err error) {
	if !rights.AllowsInput() {
		return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
			envelope.CodeServiceNotAllowed,
			"screen rights %q do not allow input injection",
			rights,
		).WithDetails(map[string]any{"rights": rights, "op": msg.Op})
	}
	if msg.ID == 0 || msg.ID <= lastID {
		return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
			envelope.CodeInvalidInput,
			"input event id %d must be strictly greater than previous id %d",
			msg.ID, lastID,
		)
	}
	if msg.ScrcpyOpcode != nil {
		if err := ValidateCallerScrcpyOpcode(*msg.ScrcpyOpcode); err != nil {
			return 0, nil, false, 0, pressedPointer{}, 0, err
		}
	}

	switch msg.Op {
	case "touch":
		if msg.Epoch == 0 || msg.Epoch != curEpoch {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeSuperseded,
				"touch input epoch %d does not match active geometry epoch %d",
				msg.Epoch, curEpoch,
			)
		}
		act, aerr := parseTouchAction(msg.Action)
		if aerr != nil {
			return 0, nil, false, 0, pressedPointer{}, 0, aerr
		}
		w := msg.Width
		h := msg.Height
		if w == 0 {
			w = uint16(curW)
		}
		if h == 0 {
			h = uint16(curH)
		}
		if w == 0 || h == 0 {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(envelope.CodeInvalidInput, "touch geometry dimensions must be positive")
		}
		if msg.X < 0 || msg.Y < 0 || int(msg.X) > int(w) || int(msg.Y) > int(h) {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeInvalidInput,
				"touch coordinates (%d,%d) out of bounds for %dx%d",
				msg.X, msg.Y, w, h,
			)
		}
		pressure := msg.Pressure
		if pressure == 0 && (act == AndroidActionDown || act == AndroidActionMove) {
			pressure = 1.0
		}
		if act == AndroidActionUp || act == AndroidActionCancel {
			pressure = 0
		}
		encoded := EncodeScrcpyInjectTouch(act, msg.PointerID, msg.X, msg.Y, w, h, pressure, msg.ActionButton, msg.Buttons)
		return ScrcpyTypeInjectTouchEvent, encoded, act == AndroidActionMove, act, pressedPointer{
			x: msg.X, y: msg.Y, width: w, height: h, epoch: msg.Epoch, buttons: msg.Buttons,
		}, 0, nil

	case "scroll":
		if msg.Epoch == 0 || msg.Epoch != curEpoch {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeSuperseded,
				"scroll input epoch %d does not match active geometry epoch %d",
				msg.Epoch, curEpoch,
			)
		}
		w := msg.Width
		h := msg.Height
		if w == 0 {
			w = uint16(curW)
		}
		if h == 0 {
			h = uint16(curH)
		}
		if w == 0 || h == 0 {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(envelope.CodeInvalidInput, "scroll geometry dimensions must be positive")
		}
		if msg.X < 0 || msg.Y < 0 || int(msg.X) > int(w) || int(msg.Y) > int(h) {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeInvalidInput,
				"scroll coordinates (%d,%d) out of bounds for %dx%d",
				msg.X, msg.Y, w, h,
			)
		}
		encoded := EncodeScrcpyInjectScroll(msg.X, msg.Y, w, h, msg.HScroll, msg.VScroll, msg.Buttons)
		return ScrcpyTypeInjectScrollEvent, encoded, false, 0, pressedPointer{}, 0, nil

	case "key":
		if msg.Epoch == 0 || msg.Epoch != curEpoch {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeSuperseded,
				"key input epoch %d does not match active geometry epoch %d",
				msg.Epoch, curEpoch,
			)
		}
		act, aerr := parseKeyAction(msg.Action)
		if aerr != nil {
			return 0, nil, false, 0, pressedPointer{}, 0, aerr
		}
		if msg.Keycode < 0 || msg.Keycode > 10000 {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(envelope.CodeInvalidInput, "keycode %d out of range", msg.Keycode)
		}
		encoded := EncodeScrcpyInjectKeycode(act, msg.Keycode, msg.Repeat, msg.MetaState)
		return ScrcpyTypeInjectKeycode, encoded, false, 0, pressedPointer{}, act, nil

	case "text":
		if msg.Epoch == 0 || msg.Epoch != curEpoch {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeSuperseded,
				"text input epoch %d does not match active geometry epoch %d",
				msg.Epoch, curEpoch,
			)
		}
		encoded, terr := EncodeScrcpyInjectText(msg.Text)
		if terr != nil {
			return 0, nil, false, 0, pressedPointer{}, 0, terr
		}
		return ScrcpyTypeInjectText, encoded, false, 0, pressedPointer{}, 0, nil

	case "back_or_screen_on":
		if msg.Epoch == 0 || msg.Epoch != curEpoch {
			return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
				envelope.CodeSuperseded,
				"back_or_screen_on epoch %d does not match active geometry epoch %d",
				msg.Epoch, curEpoch,
			)
		}
		act, aerr := parseKeyAction(msg.Action)
		if aerr != nil {
			return 0, nil, false, 0, pressedPointer{}, 0, aerr
		}
		return ScrcpyTypeBackOrScreenOn, EncodeScrcpyBackOrScreenOn(act), false, 0, pressedPointer{}, 0, nil

	default:
		return 0, nil, false, 0, pressedPointer{}, 0, envelope.New(
			envelope.CodeServiceNotAllowed,
			"screen input op %q is refused by host policy",
			msg.Op,
		).WithDetails(map[string]any{"op": msg.Op})
	}
}

func parseTouchAction(action string) (uint8, error) {
	switch action {
	case "down":
		return AndroidActionDown, nil
	case "up":
		return AndroidActionUp, nil
	case "move":
		return AndroidActionMove, nil
	case "cancel":
		return AndroidActionCancel, nil
	default:
		return 0, envelope.New(envelope.CodeInvalidInput, "invalid touch action %q (want down, up, move, or cancel)", action)
	}
}

func parseKeyAction(action string) (uint8, error) {
	switch action {
	case "down":
		return AndroidActionDown, nil
	case "up":
		return AndroidActionUp, nil
	default:
		return 0, envelope.New(envelope.CodeInvalidInput, "invalid key action %q (want down or up)", action)
	}
}
