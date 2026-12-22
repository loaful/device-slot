package tunnel

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Rendezvous ladder (v0.9.0 spec §8): after a dead carrier both sides dial
// broker channels rv-<rgen>-<s> under the lease's data route, with no clock
// shared between them. The rule is the one docs/models/v090-epoch.md checks
// ("redial"):
//
//   - a side keeps a window {base, base+1, base+2}: it dials base at once,
//     adds base+1 after 600 ms unpaired and base+2 after 1200 ms, and keeps
//     every waiting socket open;
//   - only a broker refusal (WebSocket close 1008: the slot already holds
//     this role, a third socket, or a dead paired attempt) excludes a slot,
//     and a refused base advances base to the next slot not refused;
//   - any other end of a slot's socket (its own connect failed, the broker
//     closed a pairing whose peer was gone, the socket was lost) re-dials the
//     same slot, at 0, 100, 250 ms and then every 500 +/- 50 ms;
//   - a refusal on a slot where this side lost a socket without a close
//     frame within the broker's pending TTL may be this side's own ghost: it
//     is retried like a lost socket until that TTL has passed.
//
// The first pair to finish its mutually authenticated handshake is the
// recovery ctl. Each connect is bounded to 4 s (overridable via ConnectBound);
// the caller's ctx (Stop, the grace window) cancels everything.

// LadderChannel names slot s of rendezvous generation rgen.
func LadderChannel(rgen uint64, s int) string { return fmt.Sprintf("rv-%d-%d", rgen, s) }

// LadderDataChannel names the data lane that goes with ladder channel ch.
func LadderDataChannel(rgen uint64, s int) string { return fmt.Sprintf("rd-%d-%d", rgen, s) }

// LadderSignalChannel names the signaling ladder of a direct recovery: an
// authenticated ctl lane that carries only encrypted ICE signaling, never
// lease data (spec §7, §8).
func LadderSignalChannel(rgen uint64, s int) string { return fmt.Sprintf("rs-%d-%d", rgen, s) }

// WakeChannel names the lane on which one side tells the other that it lost
// the carrier of generation rgen. Each direction has its own lane, so two
// sides that only listen never pair: a pair is the peer's statement that it
// is already recovering.
func WakeChannel(rgen uint64, fromCaller bool) string {
	if fromCaller {
		return fmt.Sprintf("rw-%d-c", rgen)
	}
	return fmt.Sprintf("rw-%d-h", rgen)
}

// LadderNames names the ctl, data and signaling lanes of one ladder.
type LadderNames struct {
	Ctl, Data, Signal func(rgen uint64, s int) string
	// Candidate is the Caller's candidate sequence (0 for recovery).
	Candidate uint32
}

// RecoveryNames are the recovery ladder's lanes (rv-, rd-, rs-).
func RecoveryNames() LadderNames {
	return LadderNames{Ctl: LadderChannel, Data: LadderDataChannel, Signal: LadderSignalChannel}
}

// CandidateNames are the lanes of governed candidate seq (v0.9.0 spec §9):
// gv-/gd-/gs-<rgen>-<seq>-<s>, disjoint from the recovery ladder, so a
// candidate prepared while the carrier lives never pairs with a recovery
// socket and a re-tried candidate never pairs with a stale one.
func CandidateNames(seq uint32) LadderNames {
	return LadderNames{
		Ctl:       func(rgen uint64, s int) string { return fmt.Sprintf("gv-%d-%d-%d", rgen, seq, s) },
		Data:      func(rgen uint64, s int) string { return fmt.Sprintf("gd-%d-%d-%d", rgen, seq, s) },
		Signal:    func(rgen uint64, s int) string { return fmt.Sprintf("gs-%d-%d-%d", rgen, seq, s) },
		Candidate: seq,
	}
}

// LadderTry dials and authenticates one slot. connected reports whether the
// broker may hold this attempt's socket: it accepted the WebSocket, or the
// connect bound ran out with the upgrade possibly in flight (an immediate
// failure is this side's own connect failure and leaves nothing at the
// broker). A broker close before the handshake finished is visible through
// RelayCloseCode(err).
type LadderTry func(ctx context.Context, channel string) (conn *EncryptedConn, connected bool, err error)

// LadderConfig configures DialLadder.
type LadderConfig struct {
	// RGens lists the rendezvous generations to dial: {rgen} normally,
	// {rgen-1, rgen} after an unconfirmed recovery ack (§8).
	RGens []uint64
	Try   LadderTry
	// Widen are the unpaired delays that add base+1 and base+2 (default
	// 600 ms and 1200 ms).
	Widen []time.Duration
	// PendingTTL is how long a broker may keep a socket this side lost
	// without a close frame (default 20 s, both brokers' rendezvous timer).
	PendingTTL time.Duration
	// OnPaired, when set, receives every authenticated pair (Host side: the
	// Caller decides which one carries the Commit) and DialLadder keeps going
	// until ctx ends; when nil DialLadder returns the first pair.
	// It returns a channel closed when that pair failed before the Caller
	// committed on it; the slot is then dialed again (the Caller re-dials
	// a closed pairing on the same slot).
	OnPaired func(conn *EncryptedConn, rgen uint64, s int) <-chan struct{}
	// Now is the monotonic clock (tests).
	Now func() time.Time
	// Channel names slot s of generation rgen (default LadderChannel).
	Channel func(rgen uint64, s int) string
	// CommitWait is how long the Host keeps a paired carrier waiting for
	// the Caller's Commit (default 3 s; a governed candidate waits while
	// the Caller measures it).
	CommitWait time.Duration
	// ConnectBound overrides the per-attempt broker WebSocket dial bound
	// when used with RelayRecovery (default DefaultRecoveryConnectBound = 4 s).
	ConnectBound time.Duration
}

// LadderResult is the pair DialLadder returned.
type LadderResult struct {
	Conn *EncryptedConn
	RGen uint64
	Slot int
}

const ladderWindow = 3

var ladderRetry = []time.Duration{0, 100 * time.Millisecond, 250 * time.Millisecond}

func ladderBackoff(n int) time.Duration {
	if n < len(ladderRetry) {
		return ladderRetry[n]
	}
	return 450*time.Millisecond + time.Duration(rand.IntN(101))*time.Millisecond
}

type ladderEvent struct {
	rgen    uint64
	slot    int
	conn    *EncryptedConn
	refused bool
}

// DialLadder runs the rendezvous ladder until one slot pairs (or, with
// OnPaired, until ctx ends).
func DialLadder(ctx context.Context, cfg LadderConfig) (LadderResult, error) {
	if len(cfg.Widen) == 0 {
		cfg.Widen = []time.Duration{600 * time.Millisecond, 1200 * time.Millisecond}
	}
	if cfg.PendingTTL <= 0 {
		cfg.PendingTTL = 20 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	channel := cfg.Channel
	if channel == nil {
		channel = LadderChannel
	}
	ctx, cancel := context.WithCancel(ctx)
	events := make(chan ladderEvent, 16)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		for {
			select {
			case ev := <-events:
				if ev.conn != nil {
					_ = ev.conn.Close()
				}
			default:
				return
			}
		}
	}()

	type rung struct {
		base    int
		opened  int
		refused map[int]bool
		running map[int]bool
	}
	rungs := map[uint64]*rung{}
	var lostMu sync.Mutex
	lost := map[string]time.Time{} // channel -> last lost-without-close

	startSlot := func(rgen uint64, s int) {
		ch := channel(rgen, s)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				if d := ladderBackoff(n); d > 0 {
					t := time.NewTimer(d)
					select {
					case <-t.C:
					case <-ctx.Done():
						t.Stop()
						return
					}
				}
				conn, connected, err := cfg.Try(ctx, ch)
				if ctx.Err() != nil {
					if conn != nil {
						_ = conn.Close()
					}
					return
				}
				if err == nil {
					if cfg.OnPaired != nil {
						failed := cfg.OnPaired(conn, rgen, s)
						select {
						case <-failed:
							n = -1 // re-dial this slot at once
							continue
						case <-ctx.Done():
							return
						}
					}
					select {
					case events <- ladderEvent{rgen: rgen, slot: s, conn: conn}:
					case <-ctx.Done():
						_ = conn.Close()
					}
					return
				}
				code := RelayCloseCode(err)
				if code == int(websocket.StatusPolicyViolation) {
					lostMu.Lock()
					at, suspect := lost[ch]
					lostMu.Unlock()
					if suspect && cfg.Now().Sub(at) < cfg.PendingTTL {
						continue // possibly this side's own ghost: retry
					}
					select {
					case events <- ladderEvent{rgen: rgen, slot: s, refused: true}:
					case <-ctx.Done():
					}
					return
				}
				if connected && code == -1 {
					// Lost without a close frame: the broker may still hold
					// this socket until its pending TTL.
					lostMu.Lock()
					lost[ch] = cfg.Now()
					lostMu.Unlock()
				}
			}
		}()
	}
	// fill runs the window: the opened+1 lowest slots from s_base that no
	// 1008 excluded. An excluded slot gives its place to the next one, so
	// a slot kept by an ambiguous refusal (this side's own possible ghost,
	// retried until the pending TTL) never keeps the window from reaching
	// a slot that can pair (codex S3-10; Rendezvous.tla Skip).
	fill := func(rgen uint64) {
		r := rungs[rgen]
		for s, n := r.base, 0; n <= r.opened; s++ {
			if r.refused[s] {
				continue
			}
			n++
			if !r.running[s] {
				r.running[s] = true
				startSlot(rgen, s)
			}
		}
	}
	for _, g := range cfg.RGens {
		if rungs[g] != nil {
			continue
		}
		rungs[g] = &rung{refused: map[int]bool{}, running: map[int]bool{}}
		fill(g)
	}

	widen := make([]*time.Timer, 0, len(cfg.Widen))
	widenC := make(chan struct{}, len(cfg.Widen))
	for _, d := range cfg.Widen {
		widen = append(widen, time.AfterFunc(d, func() { widenC <- struct{}{} }))
	}
	defer func() {
		for _, t := range widen {
			t.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return LadderResult{}, ctx.Err()
		case <-widenC:
			for g, r := range rungs {
				if r.opened < ladderWindow-1 {
					r.opened++
					fill(g)
				}
			}
		case ev := <-events:
			r := rungs[ev.rgen]
			if ev.refused {
				r.refused[ev.slot] = true
				delete(r.running, ev.slot)
				if ev.slot == r.base {
					for r.refused[r.base] {
						r.base++
					}
				}
				fill(ev.rgen)
				continue
			}
			return LadderResult{Conn: ev.conn, RGen: ev.rgen, Slot: ev.slot}, nil
		}
	}
}
