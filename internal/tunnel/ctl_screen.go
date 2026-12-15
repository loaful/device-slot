package tunnel

import (
	"encoding/base64"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// Relay screen input and acks ride the ctl lane c<a> as a closed expedited
// class (v0.9.0 spec §12): one CtlTypeScreen message per screen record,
// queued below terminal and liveness traffic and above data acks, so the
// video channel v<a>-<gen> carries video alone.
//
// The ctl lane outlives the data barrier and only checks the generation, so
// this class carries the data plane's own guards: the data lane's live
// deadline and fence checks run before a record is queued, before it is
// written, when it is received, and before its bytes are returned, and
// nothing moves once the data lane is closed.
const (
	// maxCtlScreenPayload bounds one screen record on ctl (input, acks and
	// their end records are small; video never rides ctl).
	maxCtlScreenPayload = 4 * 1024
	// ctlScreenQueue bounds the send queue (a full queue blocks the writer).
	ctlScreenQueue = 64
	// ctlScreenRxQueue bounds each receiver's buffer. The ctl read loop
	// never blocks on it, so it must hold a full pipelined window: the
	// screen proxy keeps up to 256 inputs in flight plus credits and acks.
	// A receiver that still overflows is closed.
	ctlScreenRxQueue = 1024
	// maxCtlScreenFrames caps the screen records one lease may move over
	// ctl (both directions), leaving the broker's 200,000-frame channel cap
	// room for liveness and terminal traffic for the whole lease.
	maxCtlScreenFrames = 120_000
	// ctlScreenFallbackOverhead is the per-record wire estimate when the
	// ctl lane cannot price a record itself.
	ctlScreenFallbackOverhead = 64
	// ctlScreenJoinTimeout bounds how long the data barrier waits for a
	// screen record already in the ctl writer; past it the ctl lane is
	// closed so the record cannot complete after the barrier.
	ctlScreenJoinTimeout = 100 * time.Millisecond
)

var errCtlScreenClosed = envelope.New(envelope.CodeSlotOffline, "screen input lane closed")

type ctlScreenOut struct {
	conn *ctlScreenConn
	msg  CtlMessage
}

// ctlScreenConn is one screen generation's input/ack lane on the ctl lane.
type ctlScreenConn struct {
	s     *Session
	gen   uint32
	guard func() error

	rx     chan []byte
	cur    []byte
	closed chan struct{}
	once   sync.Once

	txBytes, rxBytes, txFrames, rxFrames, rxWire atomic.Uint64
}

var _ ScreenConn = (*ctlScreenConn)(nil)

// OpenCtlScreenConn opens the relay input/ack lane of screen generation gen
// on this session's ctl lane. It needs the relay data lane, whose live
// checks it carries; a session without one refuses.
func (s *Session) OpenCtlScreenConn(gen uint32) (ScreenConn, error) {
	if s == nil || gen == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "screen input lane needs a session and a positive generation")
	}
	live, ok := s.dataEnc.(interface{ CheckLive() error })
	if !ok {
		return nil, envelope.New(envelope.CodeCapabilityUnsupported, "screen input on ctl needs the relay data lane")
	}
	c := &ctlScreenConn{s: s, gen: gen, guard: live.CheckLive, rx: make(chan []byte, ctlScreenRxQueue), closed: make(chan struct{})}
	if err := c.check(); err != nil {
		return nil, err
	}
	s.screenMu.Lock()
	defer s.screenMu.Unlock()
	if s.screenClosed {
		return nil, errCtlScreenClosed
	}
	if s.screenConns == nil {
		s.screenConns = map[uint32]*ctlScreenConn{}
	}
	if _, dup := s.screenConns[gen]; dup {
		return nil, envelope.New(envelope.CodeInvalidInput, "screen generation %d already has an input lane", gen)
	}
	s.screenConns[gen] = c
	return c, nil
}

// check is the data plane's gate for this class.
func (c *ctlScreenConn) check() error {
	if c.s.localDataClosed.Load() {
		return errCtlScreenClosed
	}
	select {
	case <-c.closed:
		return errCtlScreenClosed
	default:
	}
	return c.guard()
}

// CtlScreenFrames is the number of relay screen records this end moved
// over ctl, both directions (each lease's cap is maxCtlScreenFrames).
func (s *Session) CtlScreenFrames() uint64 {
	if s == nil {
		return 0
	}
	return min(s.screenFrames.Load(), maxCtlScreenFrames)
}

// chargeCtlScreenFrames counts n screen records against the lease's ctl cap.
func (s *Session) chargeCtlScreenFrames(n uint64) bool {
	return s.screenFrames.Add(n) <= maxCtlScreenFrames
}

// deliverCtlScreen hands one received screen record to its generation's
// lane. It never blocks the ctl read loop: a lane that fails the data
// plane's checks or overflows is closed and the record dropped.
func (s *Session) deliverCtlScreen(gen uint32, payload []byte, rawLen int) {
	s.screenMu.Lock()
	c := s.screenConns[gen]
	s.screenMu.Unlock()
	if c == nil || c.check() != nil {
		if c != nil {
			_ = c.Close()
		}
		return
	}
	if !s.chargeCtlScreenFrames(1) {
		_ = c.Close()
		return
	}
	select {
	case c.rx <- payload:
		_, wire := s.ctlRecordCost(rawLen)
		c.rxFrames.Add(1)
		c.rxBytes.Add(uint64(len(payload)))
		c.rxWire.Add(wire)
	default:
		_ = c.Close()
	}
}

// ctlRecordCost prices one ctl record of plainLen bytes on the wire.
func (s *Session) ctlRecordCost(plainLen int) (frames, wireBytes uint64) {
	if p, ok := s.ctlEnc.(interface {
		WireCostForPayload(int) (uint64, uint64)
	}); ok {
		return p.WireCostForPayload(plainLen)
	}
	return 1, uint64(plainLen + ctlScreenFallbackOverhead)
}

// ctlScreenPlainLen is the JSON length of one CtlTypeScreen message.
func ctlScreenPlainLen(gen uint32, payloadLen int) int {
	return len(`{"type":"screen","gen":`) + len(strconv.FormatUint(uint64(gen), 10)) +
		len(`,"screen":"`) + base64.StdEncoding.EncodedLen(payloadLen) + len(`"}`)
}

// writable reports whether a queued screen record may still be
// written (ctlWriteLoop calls it right before the write).
func (o ctlScreenOut) writable() bool {
	return o.conn.check() == nil
}

// writeCtlScreen writes one queued screen record if it may still move. The
// check and the write happen under screenWriteMu, which closeCtlScreens
// takes after the data lane is marked closed, so no screen record is
// written after the barrier returns. It reports false when the ctl lane
// failed.
func (s *Session) writeCtlScreen(out ctlScreenOut) bool {
	s.screenWriteMu.Lock()
	defer s.screenWriteMu.Unlock()
	if !out.writable() {
		return true
	}
	if err := s.writeOneCtl(out.msg); err != nil {
		if c := s.ctlEnc.WSCloseCode(); c > 0 {
			s.recordWSCloseCode(c)
		}
		return false
	}
	return true
}

// joinCtlScreenWriter waits for a screen record already in the ctl writer.
// A writer stuck past ctlScreenJoinTimeout (a stalled peer) gets the ctl
// lane closed under it: the record fails rather than completes after the
// barrier, and the session ends on liveness or its other lanes.
func (s *Session) joinCtlScreenWriter() {
	joined := make(chan struct{})
	go func() {
		s.screenWriteMu.Lock()
		s.screenWriteMu.Unlock()
		close(joined)
	}()
	t := time.NewTimer(ctlScreenJoinTimeout)
	defer t.Stop()
	select {
	case <-joined:
	case <-t.C:
		_ = s.ctlEnc.Close()
		<-joined
	}
}

// closeCtlScreens closes every screen input lane (data barrier, teardown)
// and joins any screen record the ctl writer already took.
func (s *Session) closeCtlScreens() {
	defer s.joinCtlScreenWriter()
	s.screenMu.Lock()
	s.screenClosed = true
	conns := make([]*ctlScreenConn, 0, len(s.screenConns))
	for _, c := range s.screenConns {
		conns = append(conns, c)
	}
	s.screenMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (c *ctlScreenConn) Read(p []byte) (int, error) {
	for len(c.cur) == 0 {
		select {
		case b := <-c.rx:
			c.cur = b
		case <-c.closed:
			c.cur = nil
			return 0, io.EOF
		}
	}
	// Pre-delivery check: nothing received before a barrier is returned
	// after it.
	if err := c.check(); err != nil {
		c.cur = nil
		return 0, c.readErr(err)
	}
	n := copy(p, c.cur)
	c.cur = c.cur[n:]
	return n, nil
}

func (c *ctlScreenConn) readErr(err error) error {
	if err == errCtlScreenClosed {
		return io.EOF
	}
	_ = c.Close()
	return err
}

// Write sends p as screen records of at most maxCtlScreenPayload bytes.
func (c *ctlScreenConn) Write(p []byte) (int, error) {
	sent := 0
	for sent < len(p) {
		if err := c.check(); err != nil {
			return sent, err
		}
		if !c.s.chargeCtlScreenFrames(1) {
			_ = c.Close()
			return sent, envelope.New(envelope.CodeScreenBudgetExhausted, "screen input budget exhausted")
		}
		end := min(len(p), sent+maxCtlScreenPayload)
		chunk := append([]byte(nil), p[sent:end]...)
		select {
		case c.s.screenSendCh <- ctlScreenOut{conn: c, msg: CtlMessage{Type: CtlTypeScreen, Gen: c.gen, Screen: chunk}}:
		case <-c.closed:
			return sent, errCtlScreenClosed
		case <-c.s.closeCh:
			return sent, errCtlScreenClosed
		}
		c.txFrames.Add(1)
		c.txBytes.Add(uint64(len(chunk)))
		sent = end
	}
	return sent, nil
}

func (c *ctlScreenConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		c.s.screenMu.Lock()
		if c.s.screenConns[c.gen] == c {
			delete(c.s.screenConns, c.gen)
		}
		c.s.screenMu.Unlock()
	})
	return nil
}

func (c *ctlScreenConn) TxBytes() uint64     { return c.txBytes.Load() }
func (c *ctlScreenConn) RxBytes() uint64     { return c.rxBytes.Load() }
func (c *ctlScreenConn) TxFrames() uint64    { return c.txFrames.Load() }
func (c *ctlScreenConn) RxFrames() uint64    { return c.rxFrames.Load() }
func (c *ctlScreenConn) RxWireBytes() uint64 { return c.rxWire.Load() }

// WireCostForPayload is the ctl records Write(payload) sends and their wire
// bytes.
func (c *ctlScreenConn) WireCostForPayload(payloadLen int) (frames, wireBytes uint64) {
	if payloadLen <= 0 {
		return c.s.ctlRecordCost(ctlScreenPlainLen(c.gen, 0))
	}
	for off := 0; off < payloadLen; off += maxCtlScreenPayload {
		_, wb := c.s.ctlRecordCost(ctlScreenPlainLen(c.gen, min(maxCtlScreenPayload, payloadLen-off)))
		frames++
		wireBytes += wb
	}
	return frames, wireBytes
}
