package p2p

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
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
	return &quicSubstream{FenceGuard: g, mux: m}, nil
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
	return &quicSubstream{FenceGuard: v, mux: m}, &quicSubstream{FenceGuard: in, mux: m}, nil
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
			return &quicSubstream{FenceGuard: v, mux: m}, &quicSubstream{FenceGuard: in, mux: m}, nil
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
			return &quicSubstream{FenceGuard: g, mux: m}, nil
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
}

func (s *quicSubstream) Close() error {
	err := s.FenceGuard.Close()
	s.closeOnce.Do(func() {
		s.mux.unregister(s.FenceGuard)
	})
	return err
}
