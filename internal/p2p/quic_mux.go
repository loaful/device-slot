package p2p

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	laneTagStream      byte = 0x03
	laneTagScreenVideo byte = 0x04
	laneTagScreenInput byte = 0x05
)

type pendingScreenAccept struct {
	video *tunnel.FenceGuard
	input *tunnel.FenceGuard
	ready chan struct{}
}

// quicDataMux implements tunnel.DataMux on the single-layer QUIC carrier
// (v0.9.0 spec §5): one native bidirectional QUIC stream per ADB stream and
// per screen direction, protected by the connection's mutually pinned TLS
// 1.3 and gated by a FenceGuard. A stream opens with a 1-byte tag (plus the
// screen generation for screen streams); the capability routing header
// follows inside it. Liveness comes from the ctl lane's watchdog on the same
// connection: a data-path blackhole is a connection blackhole.
type quicDataMux struct {
	qConn    *quic.Conn
	guardCfg tunnel.FenceGuardConfig
	isClient bool

	mu             sync.Mutex
	closed         bool
	live           map[*tunnel.FenceGuard]struct{}
	pendingScreen  map[uint32]*pendingScreenAccept
	closedTxBytes  uint64
	closedRxBytes  uint64
	closedTxFrames uint64
	closedRxFrames uint64

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	done      chan struct{}

	// Bulk pacing while screen input is active (spec §12): inputAt is the
	// last screen-input activity (UnixNano); while it is recent, ADB stream
	// writes go out in <= bulkChunk pieces and <= bulkBudget per smoothed
	// RTT, so a bulk transfer never fills the congestion window in front
	// of a tap and its frame.
	inputAt atomic.Int64
	bulkMu  sync.Mutex
	bulkLog []bulkWrite // bulk writes within the trailing bulkHistory
	srtt    func() time.Duration
	nowFn   func() time.Time
}

const (
	bulkInputActive = 500 * time.Millisecond
	bulkChunk       = 32 << 10
	bulkBudget      = 512 << 10
	bulkMinRTT      = 5 * time.Millisecond
	// bulkHistory is how long bulk writes are remembered, independent of
	// the RTT: an SRTT that grows still sees what was written within it
	// (codex-02 S9 round 2). The window is capped at it.
	bulkHistory = time.Second
)

// noteInput records screen-input activity on this connection.
func (m *quicDataMux) noteInput() { m.inputAt.Store(m.nowFn().UnixNano()) }

// inputActive reports screen-input activity within bulkInputActive.
func (m *quicDataMux) inputActive(now time.Time) bool {
	at := m.inputAt.Load()
	return at != 0 && now.Sub(time.Unix(0, at)) < bulkInputActive
}

// bulkWrite is one paced bulk write: when it was admitted and its size.
type bulkWrite struct {
	at time.Time
	n  int
}

// paceBulk waits until n more bulk bytes fit the budget while input is
// active (a no-op otherwise): at most bulkBudget bytes written within any
// trailing smoothed RTT (spec §12's "<= 512 KiB unacked" trial constant).
// quic-go exposes no per-stream acknowledgement state, so the bytes written
// within the last SRTT stand in for the bytes in flight; under loss a
// retransmitted byte stays unacked longer than this counts it. The bound
// is mux-wide, so it also holds per stream.
func (m *quicDataMux) paceBulk(n int) error {
	for {
		now := m.nowFn()
		if !m.inputActive(now) {
			return nil
		}
		m.bulkMu.Lock()
		wait := m.admitBulkLocked(now, max(m.srtt(), bulkMinRTT), n)
		m.bulkMu.Unlock()
		if wait <= 0 {
			return nil
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-m.done:
			t.Stop()
			return io.EOF
		}
	}
}

// admitBulkLocked admits n bytes at now when the writes within the trailing
// rtt (at most bulkHistory) leave room (a first write always fits), else
// returns how long until the oldest of them leaves the window. Writes are
// kept for bulkHistory whatever the rtt, so a window that widens with the
// SRTT counts every write inside it.
func (m *quicDataMux) admitBulkLocked(now time.Time, rtt time.Duration, n int) time.Duration {
	rtt = min(rtt, bulkHistory)
	drop := 0
	for drop < len(m.bulkLog) && now.Sub(m.bulkLog[drop].at) >= bulkHistory {
		drop++
	}
	m.bulkLog = append(m.bulkLog[:0], m.bulkLog[drop:]...)
	first, sum := -1, 0
	for i, w := range m.bulkLog {
		if now.Sub(w.at) < rtt {
			if first < 0 {
				first = i
			}
			sum += w.n
		}
	}
	if sum == 0 || sum+n <= bulkBudget {
		m.bulkLog = append(m.bulkLog, bulkWrite{at: now, n: n})
		return 0
	}
	return max(m.bulkLog[first].at.Add(rtt).Sub(now), time.Millisecond)
}

var (
	_ tunnel.DataMux         = (*quicDataMux)(nil)
	_ tunnel.ScreenStreamMux = (*quicDataMux)(nil)
)

// newQUICDataMux gates every stream with guardCfg (its HostPayload is set
// for the Host side).
func newQUICDataMux(qConn *quic.Conn, guardCfg tunnel.FenceGuardConfig, isClient bool) *quicDataMux {
	ctx, cancel := context.WithCancel(context.Background())
	guardCfg.HostPayload = !isClient
	m := &quicDataMux{
		qConn:         qConn,
		guardCfg:      guardCfg,
		isClient:      isClient,
		live:          map[*tunnel.FenceGuard]struct{}{},
		pendingScreen: map[uint32]*pendingScreenAccept{},
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		srtt:          func() time.Duration { return qConn.ConnectionStats().SmoothedRTT },
		nowFn:         time.Now,
	}
	go func() {
		select {
		case <-qConn.Context().Done():
			_ = m.Close()
		case <-m.done:
		}
	}()
	return m
}

func (m *quicDataMux) Done() <-chan struct{} { return m.done }

// SetActivityHooks is a no-op: no data record counter spans the streams.
func (m *quicDataMux) SetActivityHooks(func(seq uint64), func(seq uint64, payloadLen int)) {}

func (m *quicDataMux) Stats() (txBytes, rxBytes, txFrames, rxFrames uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	txBytes = m.closedTxBytes
	rxBytes = m.closedRxBytes
	txFrames = m.closedTxFrames
	rxFrames = m.closedRxFrames
	for g := range m.live {
		txBytes += g.TxBytes()
		rxBytes += g.RxBytes()
		txFrames += g.TxFrames()
		rxFrames += g.RxFrames()
	}
	return txBytes, rxBytes, txFrames, rxFrames
}

func (m *quicDataMux) Close() error {
	m.closeOnce.Do(func() {
		m.cancel()
		m.mu.Lock()
		m.closed = true
		live := make([]*tunnel.FenceGuard, 0, len(m.live))
		for g := range m.live {
			live = append(live, g)
		}
		for gen, slot := range m.pendingScreen {
			if slot.video != nil {
				_ = slot.video.Close()
			}
			if slot.input != nil {
				_ = slot.input.Close()
			}
			delete(m.pendingScreen, gen)
		}
		m.mu.Unlock()
		for _, g := range live {
			_ = g.Close()
		}
		close(m.done)
	})
	return nil
}

func (m *quicDataMux) guard(st *quic.Stream) *tunnel.FenceGuard {
	return tunnel.NewFenceGuard(newQUICStreamConn(st, m.qConn), m.guardCfg)
}

// register tracks g, or closes it when the mux already closed.
func (m *quicDataMux) register(g *tunnel.FenceGuard) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		_ = g.Close()
		return io.EOF
	}
	m.live[g] = struct{}{}
	return nil
}

func (m *quicDataMux) unregister(g *tunnel.FenceGuard) {
	m.mu.Lock()
	if _, ok := m.live[g]; ok {
		delete(m.live, g)
		m.closedTxBytes += g.TxBytes()
		m.closedRxBytes += g.RxBytes()
		m.closedTxFrames += g.TxFrames()
		m.closedRxFrames += g.RxFrames()
	}
	m.mu.Unlock()
}

func openQUICStream(m *quicDataMux, ctx context.Context, tag byte, gen uint32, hasGen bool) (*tunnel.FenceGuard, error) {
	select {
	case <-m.done:
		return nil, io.EOF
	default:
	}
	openCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	st, err := m.qConn.OpenStreamSync(openCtx)
	if err != nil {
		return nil, sanitizeQUICError(err)
	}
	g := m.guard(st)
	var hdr [5]byte
	hdr[0] = tag
	hdrLen := 1
	if hasGen {
		binary.BigEndian.PutUint32(hdr[1:5], gen)
		hdrLen = 5
	}
	if dl, ok := openCtx.Deadline(); ok {
		_ = st.SetWriteDeadline(dl)
	}
	if _, err := g.Write(hdr[:hdrLen]); err != nil {
		_ = g.Close()
		return nil, sanitizeQUICError(err)
	}
	_ = st.SetWriteDeadline(time.Time{})
	if err := m.register(g); err != nil {
		return nil, err
	}
	return g, nil
}

func (m *quicDataMux) OpenStream(ctx context.Context) (tunnel.Stream, error) {
	g, err := openQUICStream(m, ctx, laneTagStream, 0, false)
	if err != nil {
		return nil, err
	}
	return &quicSubstream{FenceGuard: g, mux: m, kind: laneTagStream}, nil
}

// OpenScreenStreams opens the two typed screen streams for gen (video h2c;
// input c2h + acks h2c).
func (m *quicDataMux) OpenScreenStreams(ctx context.Context, gen uint32) (video, input tunnel.ScreenConn, err error) {
	if gen == 0 {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "screen stream generation must be positive")
	}
	v, err := openQUICStream(m, ctx, laneTagScreenVideo, gen, true)
	if err != nil {
		return nil, nil, err
	}
	in, err := openQUICStream(m, ctx, laneTagScreenInput, gen, true)
	if err != nil {
		_ = v.Close()
		m.unregister(v)
		return nil, nil, err
	}
	return &quicSubstream{FenceGuard: v, mux: m, kind: laneTagScreenVideo}, &quicSubstream{FenceGuard: in, mux: m, kind: laneTagScreenInput}, nil
}

// PrepareScreenAccept registers a pending screen generation so AcceptStream
// admits exactly one screen-video and one screen-input stream for gen.
func (m *quicDataMux) PrepareScreenAccept(gen uint32) (wait func(ctx context.Context) (video, input tunnel.ScreenConn, err error), cancel func()) {
	slot := &pendingScreenAccept{ready: make(chan struct{})}
	m.mu.Lock()
	closed := m.closed
	if !closed {
		m.pendingScreen[gen] = slot
	}
	m.mu.Unlock()

	var cleanupOnce sync.Once
	cancel = func() {
		cleanupOnce.Do(func() {
			m.mu.Lock()
			cur, ok := m.pendingScreen[gen]
			if ok && cur == slot {
				delete(m.pendingScreen, gen)
				if cur.video != nil {
					_ = cur.video.Close()
					delete(m.live, cur.video)
				}
				if cur.input != nil {
					_ = cur.input.Close()
					delete(m.live, cur.input)
				}
			}
			m.mu.Unlock()
		})
	}

	wait = func(ctx context.Context) (tunnel.ScreenConn, tunnel.ScreenConn, error) {
		if closed {
			return nil, nil, io.EOF
		}
		select {
		case <-slot.ready:
			m.mu.Lock()
			v, in := slot.video, slot.input
			delete(m.pendingScreen, gen)
			m.mu.Unlock()
			if v == nil || in == nil {
				return nil, nil, io.EOF
			}
			// Closing a screen generation unregisters its streams (review S3-6).
			return &quicSubstream{FenceGuard: v, mux: m, kind: laneTagScreenVideo}, &quicSubstream{FenceGuard: in, mux: m, kind: laneTagScreenInput}, nil
		case <-m.done:
			cancel()
			return nil, nil, io.EOF
		case <-ctx.Done():
			cancel()
			return nil, nil, ctx.Err()
		}
	}
	return wait, cancel
}

func abortQUICStream(st *quic.Stream) {
	_ = st.SetReadDeadline(time.Time{})
	st.CancelRead(0)
	_ = st.Close()
}

func (m *quicDataMux) AcceptStream(ctx context.Context) (tunnel.Stream, error) {
	accCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	for {
		st, err := m.qConn.AcceptStream(accCtx)
		if err != nil {
			return nil, sanitizeQUICError(err)
		}
		g := m.guard(st)
		var tag [1]byte
		_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(g, tag[:]); err != nil {
			abortQUICStream(st)
			if accCtx.Err() != nil {
				return nil, accCtx.Err()
			}
			if isGuardRefusal(err) {
				return nil, err
			}
			continue
		}
		isScreen := tag[0] == laneTagScreenVideo || tag[0] == laneTagScreenInput
		if tag[0] != laneTagStream && !isScreen {
			abortQUICStream(st)
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected direct QUIC stream tag")
		}
		if !isScreen {
			_ = st.SetReadDeadline(time.Time{})
			if err := m.register(g); err != nil {
				return nil, err
			}
			return &quicSubstream{FenceGuard: g, mux: m, kind: laneTagStream}, nil
		}

		var genBuf [4]byte
		if _, err := io.ReadFull(g, genBuf[:]); err != nil {
			abortQUICStream(st)
			continue
		}
		_ = st.SetReadDeadline(time.Time{})
		gen := binary.BigEndian.Uint32(genBuf[:])

		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			abortQUICStream(st)
			return nil, io.EOF
		}
		slot, ok := m.pendingScreen[gen]
		if !ok || (tag[0] == laneTagScreenVideo && slot.video != nil) || (tag[0] == laneTagScreenInput && slot.input != nil) {
			m.mu.Unlock()
			abortQUICStream(st)
			continue
		}
		m.live[g] = struct{}{}
		if tag[0] == laneTagScreenVideo {
			slot.video = g
		} else {
			slot.input = g
		}
		if slot.video != nil && slot.input != nil {
			close(slot.ready)
		}
		m.mu.Unlock()
	}
}

// isGuardRefusal reports a FenceGuard check failure (fence or deadline),
// which ends the mux rather than skipping one stream.
func isGuardRefusal(err error) bool {
	switch envelope.As(err).Code {
	case envelope.CodeFenceMismatch, envelope.CodeLeaseExpired, envelope.CodeSuperseded, envelope.CodePreempted:
		return true
	}
	return false
}

type quicSubstream struct {
	*tunnel.FenceGuard
	mux       *quicDataMux
	closeOnce sync.Once
	// kind is laneTagStream (ADB bulk, paced while input is active) or a
	// screen tag (laneTagScreenInput carries the input activity marks).
	kind byte
}

func (s *quicSubstream) Write(p []byte) (int, error) {
	if s.kind == laneTagStream && s.mux.inputActive(s.mux.nowFn()) {
		return s.writePaced(p)
	}
	return s.FenceGuard.Write(p)
}

// NoteInputActivity marks screen-input activity on this connection. The
// screen layer calls it for input records only: credits, echoes and stream
// control on the same stream never count (tunnel.NoteInputActivity).
func (s *quicSubstream) NoteInputActivity() {
	if s.kind == laneTagScreenInput {
		s.mux.noteInput()
	}
}

func (s *quicSubstream) writePaced(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		chunk := min(len(p)-written, bulkChunk)
		if err := s.mux.paceBulk(chunk); err != nil {
			return written, err
		}
		n, err := s.FenceGuard.Write(p[written : written+chunk])
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (s *quicSubstream) Close() error {
	err := s.FenceGuard.Close()
	s.closeOnce.Do(func() {
		s.mux.unregister(s.FenceGuard)
	})
	return err
}
