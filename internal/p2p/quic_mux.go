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

	// defaultDataProbeInterval rate-limits 1-byte authenticated liveness probes
	// on the non-backpressured direct-data anchor stream whenever substreams
	// transmit data (spec §5.4 + §9 C1).
	defaultDataProbeInterval = 1 * time.Second
)

type pendingScreenAccept struct {
	video *tunnel.EncryptedConn
	input *tunnel.EncryptedConn
	ready chan struct{}
}

// quicDataMux implements tunnel.DataMux using one native bidirectional QUIC
// stream per ADB stream, each wrapped in its own grant-bound EncryptedConn
// derived from the handshaked direct-data lane (spec §9 C1).
//
// Liveness & flow-control separation (spec §5.4):
//   - Individual ADB substreams enforce QUIC stream flow control when a healthy
//     application pauses reading, so their records are not drained into
//     unbounded memory.
//   - The handshaked direct-data anchor stream (dataEnc) is NEVER backpressured:
//     drainDataAnchor continuously authenticates its 1-byte liveness probes
//     independent of application reads and reports its single strictly-monotonic
//     EncryptedConn counter to the Session watchdog. Substream TX activity
//     triggers rate-limited 1-byte probes on dataEnc, so a healthy paused reader
//     never trips liveness_lost while a real data-path blackhole still tears
//     down within DataAckTimeout (<=30 s).
type quicDataMux struct {
	qConn    *quic.Conn
	dataEnc  *tunnel.EncryptedConn
	isClient bool

	nextStreamID atomic.Uint32 // caller: even >=2; host: odd >=3

	probeInterval time.Duration
	lastProbeNS   atomic.Int64
	probeCh       chan struct{}

	mu             sync.Mutex
	closed         bool
	live           map[*tunnel.EncryptedConn]struct{}
	seenRemoteIDs  map[uint32]struct{}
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

func newQUICDataMux(qConn *quic.Conn, dataEnc *tunnel.EncryptedConn, isClient bool, dataAckTimeout time.Duration) *quicDataMux {
	ctx, cancel := context.WithCancel(context.Background())
	probeInt := defaultDataProbeInterval
	if dataAckTimeout > 0 && dataAckTimeout/4 < probeInt {
		probeInt = dataAckTimeout / 4
		if probeInt < 10*time.Millisecond {
			probeInt = 10 * time.Millisecond
		}
	}
	m := &quicDataMux{
		qConn:         qConn,
		dataEnc:       dataEnc,
		isClient:      isClient,
		probeInterval: probeInt,
		probeCh:       make(chan struct{}, 1),
		live:          map[*tunnel.EncryptedConn]struct{}{},
		seenRemoteIDs: map[uint32]struct{}{},
		pendingScreen: map[uint32]*pendingScreenAccept{},
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
	}
	if isClient {
		m.nextStreamID.Store(0) // first Add(2) yields 2 (even)
	} else {
		m.nextStreamID.Store(1) // first Add(2) yields 3 (odd)
	}
	go func() {
		select {
		case <-qConn.Context().Done():
			_ = m.Close()
		case <-m.done:
		}
	}()
	go drainQUICDataAnchor(m)
	go runQUICProbeLoop(m)
	return m
}

func (m *quicDataMux) Done() <-chan struct{} { return m.done }

// SetActivityHooks wires the Session watchdog directly to the single strictly-
// monotonic direct-data anchor EncryptedConn (no cross-stream count aliasing).
func (m *quicDataMux) SetActivityHooks(onTX func(seq uint64), onAuthRX func(seq uint64, payloadLen int)) {
	m.dataEnc.SetHooks(onTX, onAuthRX)
}

func drainQUICDataAnchor(m *quicDataMux) {
	for {
		if _, err := m.dataEnc.ReadRecord(64); err != nil {
			_ = m.Close()
			return
		}
	}
}

func runQUICProbeLoop(m *quicDataMux) {
	for {
		select {
		case <-m.probeCh:
			if err := m.dataEnc.WriteRecord([]byte{0x01}); err != nil {
				return
			}
		case <-m.done:
			return
		}
	}
}

func notifyQUICSubstreamTX(m *quicDataMux) {
	now := time.Now().UnixNano()
	interval := m.probeInterval.Nanoseconds()
	if interval <= 0 {
		interval = defaultDataProbeInterval.Nanoseconds()
	}
	for {
		prev := m.lastProbeNS.Load()
		if prev != 0 && now-prev < interval {
			return
		}
		if m.lastProbeNS.CompareAndSwap(prev, now) {
			break
		}
	}
	select {
	case m.probeCh <- struct{}{}:
	default:
	}
}

func (m *quicDataMux) Stats() (txBytes, rxBytes, txFrames, rxFrames uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	txBytes = m.closedTxBytes
	rxBytes = m.closedRxBytes
	txFrames = m.closedTxFrames
	rxFrames = m.closedRxFrames
	for ec := range m.live {
		txBytes += ec.TxBytes()
		rxBytes += ec.RxBytes()
		txFrames += ec.TxFrames()
		rxFrames += ec.RxFrames()
	}
	return txBytes, rxBytes, txFrames, rxFrames
}

func (m *quicDataMux) Close() error {
	m.closeOnce.Do(func() {
		m.cancel()
		m.mu.Lock()
		m.closed = true
		live := make([]*tunnel.EncryptedConn, 0, len(m.live))
		for ec := range m.live {
			live = append(live, ec)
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
		for _, ec := range live {
			_ = ec.Close()
		}
		close(m.done)
	})
	return nil
}

func registerQUICStream(m *quicDataMux, ec *tunnel.EncryptedConn) (tunnel.Stream, error) {
	ec.SetHooks(
		func(_ uint64) {
			notifyQUICSubstreamTX(m)
		},
		nil,
	)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = ec.Close()
		return nil, io.EOF
	}
	m.live[ec] = struct{}{}
	m.mu.Unlock()

	return &quicSubstream{
		EncryptedConn: ec,
		mux:           m,
	}, nil
}

func unregisterQUICStream(m *quicDataMux, ec *tunnel.EncryptedConn) {
	m.mu.Lock()
	if _, ok := m.live[ec]; ok {
		delete(m.live, ec)
		m.closedTxBytes += ec.TxBytes()
		m.closedRxBytes += ec.RxBytes()
		m.closedTxFrames += ec.TxFrames()
		m.closedRxFrames += ec.RxFrames()
	}
	m.mu.Unlock()
}

func openQUICStream(m *quicDataMux, ctx context.Context, tag byte, gen uint32, hasGen bool, domain string) (*tunnel.EncryptedConn, error) {
	select {
	case <-m.done:
		return nil, io.EOF
	default:
	}
	openCtx := ctx
	if m.ctx.Done() != nil {
		var cancel context.CancelFunc
		openCtx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(m.ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}

	st, err := m.qConn.OpenStreamSync(openCtx)
	if err != nil {
		return nil, sanitizeQUICError(err)
	}
	streamID := m.nextStreamID.Add(2)
	var hdr [9]byte
	hdr[0] = tag
	binary.BigEndian.PutUint32(hdr[1:5], streamID)
	hdrLen := 5
	if hasGen {
		binary.BigEndian.PutUint32(hdr[5:9], gen)
		hdrLen = 9
	}
	if dl, ok := openCtx.Deadline(); ok {
		_ = st.SetWriteDeadline(dl)
	}
	if _, err := st.Write(hdr[:hdrLen]); err != nil {
		st.CancelRead(0)
		_ = st.Close()
		return nil, sanitizeQUICError(err)
	}
	_ = st.SetWriteDeadline(time.Time{})

	raw := newQUICStreamConn(st, m.qConn)
	var ec *tunnel.EncryptedConn
	if domain == "" {
		ec, err = m.dataEnc.DeriveSubstream(raw, streamID)
	} else {
		ec, err = m.dataEnc.DeriveNamedSubstream(raw, streamID, domain)
	}
	if err != nil {
		st.CancelRead(0)
		_ = st.Close()
		return nil, err
	}
	ec.SetHooks(func(_ uint64) { notifyQUICSubstreamTX(m) }, nil)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = ec.Close()
		return nil, io.EOF
	}
	m.live[ec] = struct{}{}
	m.mu.Unlock()
	return ec, nil
}

func (m *quicDataMux) OpenStream(ctx context.Context) (tunnel.Stream, error) {
	ec, err := openQUICStream(m, ctx, laneTagStream, 0, false, "")
	if err != nil {
		return nil, err
	}
	return &quicSubstream{EncryptedConn: ec, mux: m}, nil
}

// OpenScreenStreams opens two dedicated typed native QUIC streams (video h2c;
// input c2h + acks h2c) with domain-separated HKDF EncryptedConn keys for gen.
func (m *quicDataMux) OpenScreenStreams(ctx context.Context, gen uint32) (video, input *tunnel.EncryptedConn, err error) {
	if gen == 0 {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "screen stream generation must be positive")
	}
	video, err = openQUICStream(m, ctx, laneTagScreenVideo, gen, true, "screen-video")
	if err != nil {
		return nil, nil, err
	}
	input, err = openQUICStream(m, ctx, laneTagScreenInput, gen, true, "screen-input")
	if err != nil {
		_ = video.Close()
		unregisterQUICStream(m, video)
		return nil, nil, err
	}
	return video, input, nil
}

// PrepareScreenAccept registers a pending screen generation so AcceptStream
// admits exactly one screen-video and one screen-input stream for gen.
func (m *quicDataMux) PrepareScreenAccept(gen uint32) (wait func(ctx context.Context) (video, input *tunnel.EncryptedConn, err error), cancel func()) {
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

	wait = func(ctx context.Context) (*tunnel.EncryptedConn, *tunnel.EncryptedConn, error) {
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
			return v, in, nil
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
	accCtx := ctx
	if m.ctx.Done() != nil {
		var cancel context.CancelFunc
		accCtx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(m.ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}

	for {
		st, err := m.qConn.AcceptStream(accCtx)
		if err != nil {
			return nil, sanitizeQUICError(err)
		}
		var hdr [5]byte
		_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(st, hdr[:]); err != nil {
			abortQUICStream(st)
			if accCtx.Err() != nil {
				return nil, accCtx.Err()
			}
			continue
		}
		tag := hdr[0]
		streamID := binary.BigEndian.Uint32(hdr[1:5])

		// Enforce strict opener parity (caller opens even >=2, host opens odd >=3)
		// so a remote peer can NEVER collide with locally opened substream IDs or
		// induce AES-GCM key/nonce reuse (G3-A1).
		if streamID < 2 || (streamID%2 == 1) != m.isClient {
			abortQUICStream(st)
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid direct QUIC substream id parity")
		}

		isScreen := tag == laneTagScreenVideo || tag == laneTagScreenInput
		if tag != laneTagStream && !isScreen {
			abortQUICStream(st)
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected direct QUIC stream tag")
		}

		var gen uint32
		if isScreen {
			var genBuf [4]byte
			if _, err := io.ReadFull(st, genBuf[:]); err != nil {
				abortQUICStream(st)
				continue
			}
			gen = binary.BigEndian.Uint32(genBuf[:])
		}
		_ = st.SetReadDeadline(time.Time{})

		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			abortQUICStream(st)
			return nil, io.EOF
		}
		if _, dup := m.seenRemoteIDs[streamID]; dup {
			m.mu.Unlock()
			abortQUICStream(st)
			return nil, envelope.New(envelope.CodeTicketInvalid, "duplicate direct QUIC substream id")
		}
		if isScreen {
			slot, ok := m.pendingScreen[gen]
			if !ok || (tag == laneTagScreenVideo && slot.video != nil) || (tag == laneTagScreenInput && slot.input != nil) {
				m.mu.Unlock()
				abortQUICStream(st)
				continue
			}
		}
		m.seenRemoteIDs[streamID] = struct{}{}
		m.mu.Unlock()

		raw := newQUICStreamConn(st, m.qConn)
		if !isScreen {
			ec, err := m.dataEnc.DeriveSubstream(raw, streamID)
			if err != nil {
				abortQUICStream(st)
				return nil, err
			}
			return registerQUICStream(m, ec)
		}

		domain := "screen-video"
		if tag == laneTagScreenInput {
			domain = "screen-input"
		}
		ec, err := m.dataEnc.DeriveNamedSubstream(raw, streamID, domain)
		if err != nil {
			abortQUICStream(st)
			continue
		}
		ec.SetHooks(func(_ uint64) { notifyQUICSubstreamTX(m) }, nil)

		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			_ = ec.Close()
			return nil, io.EOF
		}
		slot, ok := m.pendingScreen[gen]
		if !ok {
			m.mu.Unlock()
			_ = ec.Close()
			continue
		}
		m.live[ec] = struct{}{}
		if tag == laneTagScreenVideo {
			slot.video = ec
		} else {
			slot.input = ec
		}
		if slot.video != nil && slot.input != nil {
			close(slot.ready)
		}
		m.mu.Unlock()
	}
}

type quicSubstream struct {
	*tunnel.EncryptedConn
	mux       *quicDataMux
	closeOnce sync.Once
}

func (s *quicSubstream) Close() error {
	err := s.EncryptedConn.Close()
	s.closeOnce.Do(func() {
		unregisterQUICStream(s.mux, s.EncryptedConn)
	})
	return err
}
