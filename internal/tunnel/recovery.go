package tunnel

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
)

// RelayRecovery builds replacement relay carriers for one side of a lease
// (v0.9.0 spec §8): it pairs on the rendezvous ladder, keeps the paired
// rv-<rgen>-<s> lane as the new ctl lane, dials the data lane rd-<rgen>-<s>,
// and returns an uncommitted carrier. Every lane runs a fresh mutually
// authenticated handshake bound to its channel name.
type RelayRecovery struct {
	Ticket *Ticket
	// Exactly one of Caller or Host is set.
	Caller *CallerAuth
	Host   *HostAuth
	Mux    MuxConfig
	// Guard is installed on every candidate carrier before it reads ctl
	// (the Host floor check, §6.3).
	Guard func(path PathKind, base, epoch uint64) error
	// ConnectBound overrides the per-attempt broker WebSocket dial bound
	// (default DefaultRecoveryConnectBound = 4 s; falls back to
	// Ladder.ConnectBound when unset).
	ConnectBound time.Duration
	// DataRetryWindow overrides the bounded window for retrying the paired
	// data lane rd-<rgen>-<s> while keeping ctl open (default 5 s).
	DataRetryWindow time.Duration
	// Ladder overrides ladder timings (tests) and carries CommitWait.
	Ladder LadderConfig
	// Names names the lanes (RecoveryNames when zero).
	Names LadderNames
}

func (r RelayRecovery) names() LadderNames {
	if r.Names.Ctl == nil {
		return RecoveryNames()
	}
	return r.Names
}

// DefaultRecoveryConnectBound bounds one broker WebSocket dial (TCP SYN + TLS
// + HTTP 101 upgrade) so a single lost packet across the OS 1.0 s initial TCP
// SYN RTO still completes instead of leaving a 20 s ghost socket at the broker.
const DefaultRecoveryConnectBound = 4 * time.Second

// defaultRecoveryDataWindow bounds retrying rd-<rgen>-<s> while keeping an
// already-paired rv-<rgen>-<s> ctl connection open.
const defaultRecoveryDataWindow = 5 * time.Second

var recoveryDataRetry = []time.Duration{
	0,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
}

func (r RelayRecovery) connectBound() time.Duration {
	if r.ConnectBound > 0 {
		return r.ConnectBound
	}
	if r.Ladder.ConnectBound > 0 {
		return r.Ladder.ConnectBound
	}
	return DefaultRecoveryConnectBound
}

func (r RelayRecovery) dataRetryWindow() time.Duration {
	if r.DataRetryWindow > 0 {
		return r.DataRetryWindow
	}
	return defaultRecoveryDataWindow
}

// recoveryCommitBound is how long the Host waits on a paired carrier for
// the Caller's Commit before it re-dials the slot.
const recoveryCommitBound = 3 * time.Second

// recoveryHandshakeBound ends a ladder socket whose handshake has not
// finished (a peer that never arrived, or frames lost after pairing): the
// slot is then re-dialed (redial rule), so a stalled pairing never holds a
// slot for the whole grace window.
const recoveryHandshakeBound = 2500 * time.Millisecond

// recoveryBound is the bound of attempt try (0 first) on one lane: 1x, 1.5x,
// then 2x base. A bound that cut off a slow but working network would cut
// off every retry of the same length too.
func recoveryBound(base time.Duration, try int) time.Duration {
	return base + base*time.Duration(min(try, 2))/2
}

// handshake dials and authenticates one lane; try counts the attempts
// already made on it.
func (r RelayRecovery) handshake(ctx context.Context, channel string, ctl bool, try int) (*EncryptedConn, bool, error) {
	cctx, cancel := context.WithTimeout(ctx, recoveryBound(r.connectBound(), try))
	role := "host"
	if r.Caller != nil {
		role = "caller"
	}
	ws, local, err := dialLane(cctx, r.Mux.DialData, r.Ticket.LeaseID, channel, role)
	bound := cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	cancel()
	if err != nil {
		// A connect bound that ran out may have left the upgrade in
		// flight: the broker can still park this socket as this side's
		// own ghost, so the ladder treats it like a socket lost without
		// a close (a later 1008 there is retried, not trusted). Only an
		// immediate failure is this side's own connect failure.
		return nil, bound, err
	}
	lane := uint32(0)
	if ctl {
		lane = 1
	}
	hctx, hcancel := context.WithTimeout(ctx, recoveryBound(recoveryHandshakeBound, try))
	defer hcancel()
	ctx = hctx
	var enc *EncryptedConn
	if r.Caller != nil {
		auth := *r.Caller
		if ctl && auth.CtlCheckDeadline != nil {
			auth.CheckDeadline = auth.CtlCheckDeadline
		}
		enc, err = HandshakeCaller(ctx, ws, r.Ticket, auth, channel, lane, r.Mux.now())
	} else {
		auth := *r.Host
		if ctl {
			if auth.CtlCheckFence != nil {
				auth.CheckFence = auth.CtlCheckFence
			} else {
				auth.CheckFence = defaultGenerationFenceCheck(auth.Ticket.LeaseID, auth.Ticket.Fence)
			}
			if auth.CtlCheckDeadline != nil {
				auth.CheckDeadline = auth.CtlCheckDeadline
			}
		}
		enc, err = HandshakeHost(ctx, ws, auth, channel, lane)
	}
	if err != nil {
		_ = ws.CloseNow()
		return nil, true, err
	}
	enc.localAddr = local
	return enc, true, nil
}

// dialData dials the data lane until dctx (its retry window, a child of ctx)
// ends.
func (r RelayRecovery) dialData(ctx, dctx context.Context, channel string) (*EncryptedConn, error) {
	pendingTTL := r.Ladder.PendingTTL
	if pendingTTL <= 0 {
		pendingTTL = 20 * time.Second
	}
	nowFn := r.Ladder.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var (
		lastErr   error
		ghostLost bool
		ghostAt   time.Time
	)
	for n := 0; ; n++ {
		delay := recoveryDataRetry[len(recoveryDataRetry)-1]
		if n < len(recoveryDataRetry) {
			delay = recoveryDataRetry[n]
		}
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-dctx.Done():
				t.Stop()
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, dctx.Err()
			}
		}
		data, connected, err := r.handshake(dctx, channel, false, n)
		if err == nil {
			if ctx.Err() != nil {
				_ = data.Close()
				return nil, ctx.Err()
			}
			return data, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if dctx.Err() != nil {
			return nil, lastErr
		}
		code := RelayCloseCode(err)
		if code == int(websocket.StatusPolicyViolation) {
			if ghostLost && nowFn().Sub(ghostAt) < pendingTTL {
				continue
			}
			return nil, err
		}
		var envErr *envelope.Error
		if errors.As(err, &envErr) && envErr.Code != envelope.CodeBrokerUnreachable {
			return nil, err
		}
		if connected && code == -1 {
			ghostLost = true
			ghostAt = nowFn()
		}
	}
}

// carrier dials the data lane that goes with a paired ladder ctl and
// starts the uncommitted carrier.
func (r RelayRecovery) carrier(ctx context.Context, ctl *EncryptedConn, rgen uint64, slot int) (*Session, error) {
	dctx, cancel := context.WithTimeout(ctx, r.dataRetryWindow())
	defer cancel()
	data, err := r.dialData(ctx, dctx, r.names().Data(rgen, slot))
	if err != nil {
		_ = ctl.Close()
		return nil, err
	}
	return r.join(ctl, data, rgen)
}

// join starts the uncommitted carrier on its two authenticated lanes.
func (r RelayRecovery) join(ctl, data *EncryptedConn, rgen uint64) (*Session, error) {
	sess, err := NewSession(&LanePair{
		Data:     data,
		Ctl:      ctl,
		Path:     PathRelay,
		IsClient: r.Caller != nil,
	}, SessionConfig{
		SMux:        r.Mux.SMux,
		Watchdog:    r.Mux.Watchdog,
		Now:         r.Mux.Now,
		NowMono:     r.Mux.NowMono,
		CommitGuard: r.Guard,
	})
	if err != nil {
		return nil, err
	}
	sess.SetPairedRGen(rgen)
	return sess, nil
}

func (r RelayRecovery) ladder(rgens []uint64) LadderConfig {
	return r.CtlLadder(rgens, r.names().Ctl)
}

// CtlLadder is the ladder that pairs authenticated ctl lanes named by
// channel (LadderChannel for a relay carrier, LadderSignalChannel for the
// signaling lane of a direct recovery). Each lane runs the same mutually
// authenticated handshake, bound to its channel name.
func (r RelayRecovery) CtlLadder(rgens []uint64, channel func(rgen uint64, s int) string) LadderConfig {
	cfg := r.Ladder
	cfg.RGens = rgens
	cfg.Channel = channel
	var mu sync.Mutex
	tries := map[string]int{}
	cfg.Try = func(ctx context.Context, ch string) (*EncryptedConn, bool, error) {
		mu.Lock()
		try := tries[ch]
		tries[ch]++
		mu.Unlock()
		conn, connected, err := r.handshake(ctx, ch, true, try)
		if err == nil {
			mu.Lock()
			tries[ch] = 0
			mu.Unlock()
		}
		return conn, connected, err
	}
	return cfg
}

// Dial returns the next replacement carrier. The Caller takes the first
// authenticated pair; the Host keeps every pair it finds and returns the
// first carrier the Caller committed on (the Caller decides).
func (r RelayRecovery) Dial(ctx context.Context, rgens []uint64) (*Session, error) {
	if r.Caller != nil {
		res, err := DialLadder(ctx, r.ladder(rgens))
		if err != nil {
			return nil, err
		}
		return r.carrier(ctx, res.Conn, res.RGen, res.Slot)
	}
	return DialHostCarrier(ctx, r.ladder(rgens), r.carrier)
}

// DialPaired dials the relay carrier for a pair found on another ladder
// family: auto recovery pairs once on the windowed signaling ladder, and
// the relay lanes go by name from that pair's rgen and slot, so a side
// never holds two windowed ladders per rgen (spec §8 socket bound, codex
// S2-13). Both names are known, so both lanes are dialed together; the data
// lane's retry window starts once ctl paired. The Host keeps its named
// sockets waiting until the Caller starts relay or ctx ends; the Caller
// dials ctl once.
func (r RelayRecovery) DialPaired(ctx context.Context, rgen uint64, slot int) (*Session, error) {
	dctx, cancelData := context.WithCancel(ctx)
	defer cancelData()
	type lane struct {
		conn *EncryptedConn
		err  error
	}
	dataCh := make(chan lane, 1)
	go func() {
		conn, err := r.dialData(ctx, dctx, r.names().Data(rgen, slot))
		dataCh <- lane{conn, err}
	}()
	dropData := func() {
		cancelData()
		go func() {
			if d := <-dataCh; d.conn != nil {
				_ = d.conn.Close()
			}
		}()
	}
	for try := 0; ; try++ {
		ctl, _, err := r.handshake(ctx, r.names().Ctl(rgen, slot), true, try)
		if err == nil {
			window := time.AfterFunc(r.dataRetryWindow(), cancelData)
			defer window.Stop()
			d := <-dataCh
			if d.err != nil {
				_ = ctl.Close()
				return nil, d.err
			}
			return r.join(ctl, d.conn, rgen)
		}
		if r.Caller != nil || ctx.Err() != nil {
			dropData()
			return nil, err
		}
		t := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			dropData()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// DialHostCarrier runs the Host side of a recovery ladder: build turns each
// authenticated ctl pair into an uncommitted carrier, and the first carrier
// the Caller commits on is returned (the Caller decides, §6.3). A pair whose
// carrier fails, or that sees no Commit within the commit bound, is closed
// and its slot dialed again.
func DialHostCarrier(ctx context.Context, cfg LadderConfig, build func(ctx context.Context, ctl *EncryptedConn, rgen uint64, slot int) (*Session, error)) (*Session, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	won := make(chan *Session, 1)
	cfg.OnPaired = func(ctl *EncryptedConn, rgen uint64, slot int) <-chan struct{} {
		failed := make(chan struct{})
		go func() {
			c, err := build(ctx, ctl, rgen, slot)
			if err != nil {
				close(failed)
				return
			}
			wait := cfg.CommitWait
			if wait <= 0 {
				wait = recoveryCommitBound
			}
			cctx, ccancel := context.WithTimeout(ctx, wait)
			_, _, err = c.WaitCommit(cctx)
			ccancel()
			if err != nil {
				_ = c.Close()
				close(failed)
				return
			}
			select {
			case won <- c:
			default:
				_ = c.Close()
			}
		}()
		return failed
	}
	ladderDone := make(chan error, 1)
	go func() {
		_, err := DialLadder(ctx, cfg)
		ladderDone <- err
	}()
	select {
	case c := <-won:
		cancel()
		<-ladderDone
		return c, nil
	case <-ctx.Done():
		<-ladderDone
		return nil, ctx.Err()
	}
}
