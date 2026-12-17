package tunnel

import (
	"context"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// Governance primitives (v0.9.0 spec §9): paired echoes for per-path RTT
// and late-echo measurement on committed and candidate carriers, the
// Caller's prepare note that starts a candidate on the Host, the Host's
// screen_tx note that confirms sent video for the media-stall clock, and
// the carrier's transport stats.

// PathStats is a carrier transport snapshot: cumulative QUIC packets sent
// and lost plus the smoothed RTT. OK is false on relay carriers.
type PathStats struct {
	PacketsSent uint64
	PacketsLost uint64
	SmoothedRTT time.Duration
	OK          bool
	// PeerSent and PeerLost are the Host's last reported counters on the
	// Caller (path_stats); zero on the Host.
	PeerSent, PeerLost uint64
}

// Note is a governance or lifecycle note delivered to the note handler.
type Note struct {
	// Type is CtlTypePrepare, CtlTypeScreenTx, or CtlTypeBootPhase.
	Type string
	// Path and Seq of a prepare: the candidate path class and the
	// Caller's candidate sequence.
	Path PathKind
	Seq  uint32
	// Stop ends the Host's round of candidate Seq (the Caller dropped it).
	Stop bool
	// Gen and Sent of a screen_tx: the screen generation and the highest
	// video sequence the Host wrote to the lane.
	Gen  uint32
	Sent uint64
	// BootPhase of a boot_phase note: closed simulator boot phase enum.
	BootPhase string
}

type echoWaiters struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

// SetPathStats installs the carrier's transport stats source (direct QUIC).
func (s *Session) SetPathStats(fn func() PathStats) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	s.pathStats = fn
	s.handlerMu.Unlock()
	if !s.isClient && fn != nil {
		go s.reportPathStats(fn)
	}
}

// pathStatsInterval is the Host's path_stats cadence.
const pathStatsInterval = 250 * time.Millisecond

// reportPathStats sends the Host's cumulative QUIC counters to the Caller
// until the carrier ends.
func (s *Session) reportPathStats(fn func() PathStats) {
	t := time.NewTicker(pathStatsInterval)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if st := fn(); st.OK && st.PacketsSent > 0 {
				s.enqueueCtl(CtlMessage{Type: CtlTypePathStats, Bytes: st.PacketsSent, DataRXSeq: st.PacketsLost})
			}
		}
	}
}

// PathStats returns the carrier's transport stats (OK false on relay).
func (s *Session) PathStats() PathStats {
	if s == nil {
		return PathStats{}
	}
	s.handlerMu.RLock()
	fn := s.pathStats
	s.handlerMu.RUnlock()
	if fn == nil {
		return PathStats{}
	}
	st := fn()
	if s.isClient {
		// The other direction: the Host's last reported counters.
		st.PeerSent, st.PeerLost = s.peerSent.Load(), s.peerLost.Load()
	}
	return st
}

// CtlRTT is the carrier's smoothed ctl liveness-challenge round trip
// (zero until a challenge was answered): on relay, where PathStats has no
// transport RTT, it is the carrier RTT of the link telemetry.
func (s *Session) CtlRTT() time.Duration {
	if s == nil {
		return 0
	}
	return s.watchdog.RTT()
}

// SetNoteHandler installs the receiver of governance and lifecycle notes,
// flushing any buffered early boot_phase notes on the Caller side.
func (s *Session) SetNoteHandler(fn func(Note)) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	s.onNote = fn
	var pending []Note
	if fn != nil && len(s.pendingBootNotes) > 0 {
		pending = s.pendingBootNotes
		s.pendingBootNotes = nil
	}
	s.handlerMu.Unlock()
	for _, n := range pending {
		fn(n)
	}
}

const maxPendingBootNotes = 8

// AppendBoundedBootNote appends a CtlTypeBootPhase note to a bounded buffer,
// coalescing consecutive duplicates and dropping oldest intermediate entries
// when full so the initial phase and latest/terminal state (ready/failed) are
// never lost.
func AppendBoundedBootNote(buf []Note, n Note) []Note {
	if len(buf) > 0 && buf[len(buf)-1].BootPhase == n.BootPhase {
		return buf
	}
	if len(buf) >= maxPendingBootNotes {
		copy(buf[1:], buf[2:])
		buf[len(buf)-1] = n
		return buf
	}
	return append(buf, n)
}

func (s *Session) deliverNote(n Note) {
	s.handlerMu.Lock()
	fn := s.onNote
	if fn == nil && s.isClient && n.Type == CtlTypeBootPhase {
		s.pendingBootNotes = AppendBoundedBootNote(s.pendingBootNotes, n)
	}
	s.handlerMu.Unlock()
	if fn != nil {
		fn(n)
	}
}

// Echo measures one ctl round trip on this carrier; it works before Commit
// so a candidate can be measured against the incumbent.
func (s *Session) Echo(ctx context.Context) (time.Duration, error) {
	if s == nil {
		return 0, envelope.New(envelope.CodeInvalidInput, "nil session")
	}
	nonce := randomCtlNonce()
	ch := make(chan struct{})
	s.echoes.mu.Lock()
	if s.echoes.m == nil {
		s.echoes.m = map[string]chan struct{}{}
	}
	if len(s.echoes.m) >= 16 {
		s.echoes.mu.Unlock()
		return 0, envelope.New(envelope.CodeSlotOffline, "too many echoes in flight").WithRetryable(true)
	}
	s.echoes.m[nonce] = ch
	s.echoes.mu.Unlock()
	defer func() {
		s.echoes.mu.Lock()
		delete(s.echoes.m, nonce)
		s.echoes.mu.Unlock()
	}()
	start := time.Now()
	s.enqueueCtl(CtlMessage{Type: CtlTypeEcho, Nonce: nonce})
	select {
	case <-ch:
		return time.Since(start), nil
	case <-s.done:
		return 0, envelope.New(envelope.CodeSlotOffline, "carrier closed").WithRetryable(true)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (s *Session) onEchoAck(nonce string) {
	s.echoes.mu.Lock()
	ch := s.echoes.m[nonce]
	delete(s.echoes.m, nonce)
	s.echoes.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// SendPrepare asks the Host to start candidate seq on path class path.
func (s *Session) SendPrepare(path PathKind, seq uint32) error {
	if s == nil || !path.Valid() || seq == 0 {
		return envelope.New(envelope.CodeInvalidInput, "invalid prepare")
	}
	s.enqueueCtl(CtlMessage{Type: CtlTypePrepare, Path: path, Attempt: seq})
	return nil
}

// CtlPhaseStop is the phase of a prepare that ends candidate Attempt's
// Host round.
const CtlPhaseStop = "stop"

// SendPrepareStop ends candidate seq's round on the peer: from the Caller,
// the Host stops re-dialing it; from the Host, the Caller's candidate dial
// ends at once (the Host's attempt failed, e.g. a TURN candidate without
// owner TURN), so the governor can prepare the next tier.
func (s *Session) SendPrepareStop(path PathKind, seq uint32) {
	if s == nil || !path.Valid() || seq == 0 {
		return
	}
	s.enqueueCtl(CtlMessage{Type: CtlTypePrepare, Path: path, Attempt: seq, Phase: CtlPhaseStop})
}

// SendScreenTx confirms the highest video sequence written for gen.
func (s *Session) SendScreenTx(gen uint32, sent uint64) {
	if s == nil || gen == 0 || sent == 0 {
		return
	}
	s.enqueueCtl(CtlMessage{Type: CtlTypeScreenTx, Gen: gen, Bytes: sent})
}

// SendBootPhase streams a closed-enum simulator boot phase from Host to Caller.
func (s *Session) SendBootPhase(phase string) {
	if s == nil || s.isClient || !ValidBootPhase(phase) {
		return
	}
	s.enqueueCtl(CtlMessage{Type: CtlTypeBootPhase, BootPhase: phase})
}
