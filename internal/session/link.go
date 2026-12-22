package session

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// DefaultGrace bounds how long a lease waits for a replacement carrier after
// the first loss declaration: long enough to walk between networks, toggle a
// VPN or join a hotspot. The Owner can stop the lease at any time meanwhile.
const DefaultGrace = 2 * time.Minute

// Carrier is one authenticated carrier: a tunnel.Session bound to one attempt
// that commits exactly once.
type Carrier = *tunnel.Session

// Round describes one recovery attempt handed to a RecoverFunc.
type Round struct {
	// RGen counts confirmed recoveries (the rendezvous generation, §8).
	RGen uint64
	// Unconfirmed is true when this side's last recovery ack was never
	// confirmed by the peer: the ladder then dials RGen-1 and RGen.
	Unconfirmed bool
	// Attempt numbers the carriers of this lease (1 is the activation).
	Attempt uint32
	// Guard is the Host floor check: a RecoverFunc installs it on every
	// candidate carrier before that carrier reads ctl (nil on the Caller).
	Guard func(path tunnel.PathKind, base, epoch uint64) error
	// Candidate is the Caller's candidate sequence of a governed candidate
	// round (0 for recovery): its lanes are tunnel.CandidateNames.
	Candidate uint32
	// CommitWait is how long the Host keeps a paired candidate waiting for
	// the Caller's Commit (0: the recovery bound).
	CommitWait time.Duration
}

// RGens lists the rendezvous generations to dial this round (§8).
func (r Round) RGens() []uint64 {
	if r.Unconfirmed && r.RGen > 0 {
		return []uint64{r.RGen - 1, r.RGen}
	}
	return []uint64{r.RGen}
}

// RecoverFunc dials one replacement carrier (§8): an authenticated carrier
// that has not committed yet. It is called again after an error until the
// grace window ends, the lease ends, or Stop.
type RecoverFunc func(ctx context.Context, round Round) (Carrier, error)

// LinkConfig configures a Link.
type LinkConfig struct {
	// Caller is true on the borrowing side: it issues epochs and commits;
	// the Host follows and validates (spec §6.1).
	Caller bool
	// Recover, when nil, makes a lost carrier end the lease (the Goal 01
	// single-carrier behaviour).
	Recover RecoverFunc
	// Grace is the recovery window from the first loss declaration
	// (DefaultGrace when zero); it never extends past LeaseDeadline.
	Grace         time.Duration
	LeaseDeadline func() time.Time
	// Admit is the lease predicate (live lease, fence, no Stop) checked
	// under the link lock right before a replacement carrier is published.
	Admit func() error
	// CommitTimeout bounds one recovery Commit/Ack (default 3 s).
	CommitTimeout time.Duration
	Now           func() time.Time
	// OnCrossing runs once a replacement carrier was published, with the
	// new epoch (telemetry and tests).
	OnCrossing func(epoch uint64, path tunnel.PathKind)
	// Candidate dials a governed candidate on path (relay, or a direct
	// path class) while the current carrier serves (v0.9.0 spec §9,
	// make-before-break). Nil disables governed switches.
	Candidate func(ctx context.Context, round Round, path tunnel.PathKind) (Carrier, error)
	// WakePeer tells the peer that this side is recovering; AwaitWake
	// returns nil once the peer said so. Nil leaves each side to its own
	// loss detection.
	WakePeer, AwaitWake func(ctx context.Context, round Round) error
	// Network is a digest of the local addresses, "" while there is none.
	// Nil leaves local network changes to loss detection.
	// It lists one entry per address, joined by commas: the
	// tunnel.AddressToken, then optional detail after a dot.
	Network func() string
}

// HostCandidateBound bounds a Host candidate round: the longest trial (a
// requalification with its 60 s clean span) plus setup.
const HostCandidateBound = 90 * time.Second

const recoverRetryPause = 100 * time.Millisecond

type linkPhase int

const (
	linkActive linkPhase = iota
	linkRecovering
	linkEnded
)

// errReconnecting answers a new stream open while no carrier serves: it
// fails at once and is retryable, never queued (spec §11).
var errReconnecting = envelope.New(envelope.CodeSlotOffline, "carrier reconnecting").WithRetryable(true)

// Link is the lease-scoped session over successive carriers (spec §6, §8,
// §11). Its Done closes only when the logical session ends: Stop, a
// terminal notice, Close, or a grace window that ran out. A lost carrier
// resets the streams it carried; new opens fail retryable until a
// replacement carrier committed the next epoch. A governed switch resets
// none: the replaced carrier drains.
type Link struct {
	cfg LinkConfig

	mu       sync.Mutex
	cur      Carrier
	attempt  uint32
	phase    linkPhase
	sealed   bool
	issued   uint64 // Caller: highest epoch issued (i)
	floor    uint64 // Host: highest epoch committed or burned (h)
	rgen     uint64
	unconf   bool
	changed  chan struct{}
	cause    tunnel.CloseCause
	causePh  tunnel.ClosePhase
	lossAt   time.Time
	recovers int
	// reconnects counts carriers a recovery published; switches the
	// governed crossings (link telemetry).
	reconnects, switches int
	work                 map[Carrier]*carrierWork // streams per carrier (GJoin)
	draining             []Carrier                // replaced carriers whose streams still run, oldest first
	accepted             chan tunnel.Stream       // inbound streams of every carrier that serves or drains
	lost                 []*carrierWork           // lost carriers' work not yet joined
	pubEpoch             uint64                   // epoch of the published carrier
	candSeq              uint32                   // Caller: last candidate sequence
	onNote               func(tunnel.Note)        // Caller: screen_tx / boot_phase receiver
	pendingBootNotes     []tunnel.Note            // Caller: early boot_phase notes buffered until SetNoteHandler
	// candCancel ends the Host's candidate round.
	candCancel context.CancelFunc
	candRound  uint32             // the Host's candidate round (its Caller sequence)
	candDial   context.CancelFunc // Caller: ends the candidate dial in flight
	candDialSq uint32             // Caller: that dial's sequence
	candEnded  bool               // Caller: the Host ended that dial's round
	candPath   tunnel.PathKind    // the Caller's last prepared candidate path
	// installMu serializes the Caller's Commit-and-publish: one epoch is
	// in flight at a time, so publish order is commit order.
	installMu sync.Mutex

	// handlers re-applied to every carrier
	onTerminal    func(tunnel.TerminalNotice)
	onCommit      func(tunnel.PathKind, uint64) error
	onProgress    func(tunnel.ClosePhase, uint64)
	onDataClosed  func()
	onTermSync    func(tunnel.TerminalNotice)
	screenStats   func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool)
	termNotice    *tunnel.TerminalNotice
	recoverCancel context.CancelFunc
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
	doneOnce      sync.Once
	wg            sync.WaitGroup
}

var _ tunnel.LeaseLink = (*Link)(nil)

// NewLink wraps the activation carrier, which committed epoch 1.
func NewLink(first Carrier, cfg LinkConfig) *Link {
	if cfg.Grace <= 0 {
		cfg.Grace = DefaultGrace
	}
	if cfg.CommitTimeout <= 0 {
		cfg.CommitTimeout = 3 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Link{
		cfg:      cfg,
		cur:      first,
		attempt:  1,
		issued:   1,
		floor:    1,
		pubEpoch: 1,
		changed:  make(chan struct{}),
		work:     map[Carrier]*carrierWork{},
		accepted: make(chan tunnel.Stream),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	l.prepare(first)
	l.serve(first)
	if cfg.AwaitWake != nil {
		l.wg.Add(1)
		go l.listenForWake()
	}
	if cfg.Network != nil {
		l.wg.Add(1)
		go l.watchNetwork()
	}
	return l
}

// workFor returns the stream tracker of carrier c.
func (l *Link) workFor(c Carrier) *carrierWork {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.work[c]
	if w == nil {
		epoch := uint64(1)
		if _, e, ok := c.Committed(); ok {
			epoch = e
		}
		w = newCarrierWork(l.ctx, epoch)
		l.work[c] = w
	}
	return w
}

// retireWork resets the streams carrier c carried and queues them for the
// join before the next epoch (codex S2-4).
func (l *Link) retireWork(c Carrier) {
	l.mu.Lock()
	w := l.work[c]
	if w == nil {
		// No stream rode c yet: leave an ended tracker, so a stream that
		// still arrives from c is closed at once (never tracked anew).
		w = newCarrierWork(l.ctx, 0)
		l.work[c] = w
	} else {
		l.lost = append(l.lost, w)
	}
	// Ended before anyone can see it: a join never misses a late handler.
	w.end()
	l.mu.Unlock()
	w.reset()
}

// joinLost waits for every handler of a lost carrier to return.
func (l *Link) joinLost(ctx context.Context) error {
	l.mu.Lock()
	lost := append([]*carrierWork(nil), l.lost...)
	l.mu.Unlock()
	for _, w := range lost {
		if err := w.join(ctx); err != nil {
			return err
		}
	}
	// Remove exactly the works joined here, by identity: a candidate
	// guard and a recovery round may join concurrently, and a carrier may
	// be retired while this join ran (codex S3-1).
	joined := make(map[*carrierWork]bool, len(lost))
	for _, w := range lost {
		joined[w] = true
	}
	l.mu.Lock()
	keep := make([]*carrierWork, 0, len(l.lost))
	for _, w := range l.lost {
		if !joined[w] {
			keep = append(keep, w)
		}
	}
	l.lost = keep
	l.mu.Unlock()
	return nil
}

// prepare installs the lease-level handlers and the Host commit guard on c.
func (l *Link) prepare(c Carrier) {
	l.mu.Lock()
	onTerm, onCommit, onProg, onData := l.onTerminal, l.onCommit, l.onProgress, l.onDataClosed
	sync, stats := l.onTermSync, l.screenStats
	l.mu.Unlock()
	c.SetHandlers(l.terminalSeen(onTerm), onCommit, onProg, onData)
	if sync != nil {
		c.SetTerminalSyncHook(sync)
	}
	if stats != nil {
		c.SetScreenStats(stats)
	}
	if l.cfg.Caller {
		c.SetNoteHandler(l.callerNote())
	}
	if !l.cfg.Caller {
		c.SetCommitGuard(l.guardCommit)
		c.SetNoteHandler(func(n tunnel.Note) {
			if n.Type == tunnel.CtlTypePrepare {
				l.hostPrepare(c, n)
			}
		})
	}
}

// terminalSeen records a terminal notice at the lease level before the
// driver's handler runs: a carrier that closes after one ends the lease.
func (l *Link) terminalSeen(next func(tunnel.TerminalNotice)) func(tunnel.TerminalNotice) {
	return func(n tunnel.TerminalNotice) {
		l.mu.Lock()
		if l.termNotice == nil {
			cp := n
			l.termNotice = &cp
		}
		l.mu.Unlock()
		if next != nil {
			next(n)
		}
	}
}

// guardCommit is the Host floor check (spec §6.3): Commit(base, epoch) is
// accepted only for epoch = base+1 above the floor, with the floor in
// {base-1, base}; accepting advances the floor (burning base when the floor
// was base-1). It runs under the carrier's commit lock.
func (l *Link) guardCommit(_ tunnel.PathKind, base, epoch uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.phase == linkEnded || l.sealed {
		return errors.New("lease ended")
	}
	// Folded reconciliation (docs/models/v090-epoch.md): Commit(e) carries
	// base = e-1, the Caller's previous epoch, and is accepted only above
	// the floor; accepting it burns every epoch the Caller gave up. There is
	// no (i, h) window: the Caller never rolls i back, so after two lost
	// Commits the floor trails base by more than one (EpochRegistry
	// ER_window: Recoverable is violated with the window).
	if epoch != base+1 || epoch <= l.floor {
		return errors.New("commit at or below the recovery floor")
	}
	if l.cfg.Admit != nil {
		if err := l.cfg.Admit(); err != nil {
			return err
		}
	}
	l.floor = epoch
	return nil
}

// watch waits for carrier c to end and decides between recovery and the
// end of the lease.
func (l *Link) watch(c Carrier) {
	defer l.wg.Done()
	select {
	case <-c.Done():
	case <-l.ctx.Done():
		return
	}
	// A lost carrier resets the streams it carried (spec §11).
	l.retireWork(c)
	l.mu.Lock()
	if l.cur != c || l.phase == linkEnded {
		l.mu.Unlock()
		return
	}
	terminal := l.termNotice != nil
	if n, ok := c.TerminalNotice(); ok && !terminal {
		cp := n
		l.termNotice, terminal = &cp, true
	}
	// Only a reachability loss is recovered (spec §8); a deadline, fence,
	// binding or policy end of the carrier ends the lease with its cause.
	reachability := recoverableCause(c.CloseReport().Cause)
	admitErr := error(nil)
	if l.cfg.Admit != nil {
		admitErr = l.cfg.Admit()
	}
	if terminal || l.cfg.Recover == nil || l.sealed || !reachability || admitErr != nil {
		if admitErr != nil && l.cause == "" {
			if ae := envelope.As(admitErr); ae.Code == envelope.CodeLeaseExpired {
				l.cause, l.causePh = tunnel.CauseExpired, tunnel.PhaseActive
			}
		}
		l.mu.Unlock()
		l.end()
		return
	}
	if l.phase == linkActive {
		l.phase = linkRecovering
		// A Host carrier the Caller never confirmed did not end the
		// outage: its window still runs from the first declaration
		// (codex S2-7), so it cannot extend grace past loss + Grace.
		if !l.unconf || l.lossAt.IsZero() {
			l.lossAt = l.cfg.Now()
		}
	}
	lossAt := l.lossAt
	l.mu.Unlock()
	l.observe("loss", 0, c.CloseReport().Cause, "")
	l.recover(lossAt)
}

// failFatal ends the lease on a completed non-reachability failure of a
// recovery or candidate attempt (path_negotiation_lost).
func (l *Link) failFatal() {
	l.mu.Lock()
	if l.cause == "" {
		l.cause, l.causePh = tunnel.CausePathNegotiationLost, tunnel.PhaseActive
	}
	l.mu.Unlock()
	l.end()
}

// recoverableCause reports a carrier end that a replacement carrier can
// cure: lost liveness, a transport error, or a closed broker connection.
func recoverableCause(c tunnel.CloseCause) bool {
	switch c {
	case tunnel.CauseLivenessLost, tunnel.CauseTransportError, tunnel.CauseBrokerClosed, "":
		return true
	}
	return false
}

// graceEnd is the end of the recovery window that started at lossAt.
func (l *Link) graceEnd(lossAt time.Time) time.Time {
	end := lossAt.Add(l.cfg.Grace)
	if l.cfg.LeaseDeadline != nil {
		if dl := l.cfg.LeaseDeadline(); !dl.IsZero() && dl.Before(end) {
			end = dl
		}
	}
	return end
}

// recover dials replacement carriers until one commits the next epoch, the
// grace window ends, or the lease ends (spec §8).
func (l *Link) recover(lossAt time.Time) {
	ctx, cancel := context.WithDeadline(l.ctx, l.graceEnd(lossAt))
	l.mu.Lock()
	l.recoverCancel = cancel
	l.mu.Unlock()
	defer cancel()
	l.mu.Lock()
	from := l.cur
	l.mu.Unlock()
	var woken atomic.Bool // the peer knows of the loss
	for {
		if l.tookOver(from) {
			return // a governed candidate replaced the lost carrier
		}
		if ctx.Err() != nil {
			l.mu.Lock()
			if l.phase != linkEnded && l.cause == "" && l.ctx.Err() == nil {
				// The window ran out: the lease deadline when it capped
				// the window, the carrier's liveness otherwise.
				l.cause, l.causePh = tunnel.CauseLivenessLost, tunnel.PhaseActive
				if l.cfg.LeaseDeadline != nil {
					if dl := l.cfg.LeaseDeadline(); !dl.IsZero() && !l.cfg.Now().Before(dl) {
						l.cause = tunnel.CauseExpired
					}
				}
			}
			l.mu.Unlock()
			l.end()
			return
		}
		if !l.cfg.Caller {
			// The Host joins every handler of a lost carrier before it can
			// accept the next epoch (EpochRegistry GJoin, codex S2-4).
			if err := l.joinLost(ctx); err != nil {
				continue
			}
		}
		l.mu.Lock()
		l.attempt++
		round := Round{RGen: l.rgen, Unconfirmed: l.unconf, Attempt: l.attempt}
		if !l.cfg.Caller {
			round.Guard = l.guardCommit
		}
		l.mu.Unlock()
		wctx, endWake := context.WithCancel(ctx)
		if l.cfg.WakePeer != nil && !woken.Load() {
			l.wg.Add(1)
			go func() {
				defer l.wg.Done()
				if l.cfg.WakePeer(wctx, round) == nil {
					woken.Store(true)
				}
			}()
		}
		started := l.cfg.Now()
		c, err := l.cfg.Recover(ctx, round)
		endWake() // the peer is reached, or the next round wakes it
		if IsFatal(err) {
			// A pin, binding, fence or policy failure: no path may cure it.
			l.failFatal()
			return
		}
		if err != nil {
			// A round that failed at once (a refused handshake, a lease
			// predicate) is retried after a short pause, never spun.
			if l.cfg.Now().Sub(started) < recoverRetryPause {
				t := time.NewTimer(recoverRetryPause)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
				}
			}
			continue
		}
		if l.install(ctx, c, from, true) {
			return
		}
		_ = c.Close()
	}
}

// tookOver reports that a carrier other than from now serves.
func (l *Link) tookOver(from Carrier) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// The carrier alone: a candidate that replaced from and was lost in
	// turn leaves the phase recovering, and its own loss runs the next
	// recovery; this round's from is gone either way.
	return l.cur != from
}

// install commits the next epoch on c (Caller) or waits for the Caller's
// Commit on it (Host), then publishes c as the serving carrier. from is the
// carrier c replaces: the Caller commits only while from still serves (one
// Commit in flight at a time), and the Host publishes only an epoch above
// the published one (the Caller decides; the Host follows).
func (l *Link) install(ctx context.Context, c Carrier, from Carrier, viaRecovery bool) bool {
	return l.installNotify(ctx, c, from, viaRecovery, nil)
}

// installNotify is install with onPublish run once the carrier is
// published, before the replaced carrier closes (its teardown can wait on
// goroutines): the crossing's own instant.
func (l *Link) installNotify(ctx context.Context, c Carrier, from Carrier, viaRecovery bool, onPublish func()) bool {
	if l.cfg.Caller {
		l.installMu.Lock()
		defer l.installMu.Unlock()
		l.mu.Lock()
		stale := l.cur != from || l.phase == linkEnded
		l.mu.Unlock()
		if stale {
			return false
		}
	}
	l.prepare(c)
	cctx, cancel := context.WithTimeout(ctx, l.cfg.CommitTimeout)
	defer cancel()
	if l.cfg.Caller {
		l.mu.Lock()
		base := l.issued
		l.issued++ // issued before sending: never rolls back (§6.3)
		epoch := l.issued
		l.mu.Unlock()
		if err := c.SendCommitFrom(cctx, c.Path(), base, epoch); err != nil {
			return false
		}
	} else if _, _, err := c.WaitCommit(cctx); err != nil {
		return false
	}
	_, epoch, ok := c.Committed()
	if !ok {
		return false
	}
	l.mu.Lock()
	// A carrier that committed after the window or the lease ran out is
	// not published (codex S2-7).
	if l.phase == linkEnded || l.sealed || ctx.Err() != nil || epoch <= l.pubEpoch {
		l.mu.Unlock()
		return false
	}
	if l.cfg.Admit != nil {
		if err := l.cfg.Admit(); err != nil {
			l.mu.Unlock()
			return false
		}
	}
	old := l.cur
	l.cur = c
	l.pubEpoch = epoch
	wasRecovering := l.phase == linkRecovering
	l.phase = linkActive
	// Registered with the publication, under one lock: a Stop that sealed
	// the link first publishes nothing, and one that comes later finds it.
	drains := !viaRecovery && !wasRecovering && old != nil && old != c
	var evicted []Carrier
	if drains {
		evicted = l.addDrainingLocked(old)
		l.wg.Add(1)
	}
	recoverCancel := l.recoverCancel
	var candCancel context.CancelFunc
	if viaRecovery {
		// A recovered carrier ends the Host's candidate round: its
		// candidate was prepared against a carrier that no longer serves.
		candCancel, l.candCancel = l.candCancel, nil
	}
	// The next generation follows the one this pair was found on (spec §8,
	// RecoveryGen.tla hR = r + 1): a Host whose acks were lost twice stays
	// within one generation of the Caller instead of drifting away.
	if r, ok := c.PairedRGen(); ok {
		l.rgen = r + 1
	} else {
		l.rgen++
	}
	// The Host's ack stays unconfirmed until the Caller's commit_confirm.
	l.unconf = !l.cfg.Caller
	l.recovers++
	// Classified by the install's origin, not the phase: a governed
	// candidate may replace an incumbent that was lost a moment before it
	// committed, and it is still a switch.
	if viaRecovery {
		l.reconnects++
	} else {
		l.switches++
	}
	if !l.cfg.Caller {
		// The window still binds a carrier the Caller has not confirmed:
		// unconfirmed at the window's end, it did not end the outage and
		// is lost (lossAt stays, so the lease ends; codex S2-7 round 3).
		// The window is loss + grace whichever path ended the outage (a
		// recovery round or a candidate that replaced the lost carrier).
		var expire <-chan time.Time
		var stop func() bool
		if wasRecovering && !l.lossAt.IsZero() {
			t := time.NewTimer(l.graceEnd(l.lossAt).Sub(l.cfg.Now()))
			expire, stop = t.C, t.Stop
		}
		l.wg.Add(1)
		go func(rgen uint64) {
			defer l.wg.Done()
			if stop != nil {
				defer stop()
			}
			select {
			case <-c.CommitConfirmed():
				l.mu.Lock()
				if l.rgen == rgen {
					l.unconf = false
				}
				l.mu.Unlock()
			case <-expire:
				select {
				case <-c.CommitConfirmed():
					l.mu.Lock()
					if l.rgen == rgen {
						l.unconf = false
					}
					l.mu.Unlock()
				default:
					c.DeclareLivenessLost()
				}
			case <-c.Done():
			case <-l.ctx.Done():
			}
		}(l.rgen)
	}
	ch := l.changed
	l.changed = make(chan struct{})
	l.mu.Unlock()
	close(ch)
	if onPublish != nil {
		onPublish()
	}
	if candCancel != nil {
		candCancel()
	}
	if wasRecovering && !viaRecovery && recoverCancel != nil {
		// A carrier other than the recovery's own replaced the lost one:
		// the recovery round stops (it never ends the lease for this).
		recoverCancel()
	}
	for _, e := range evicted {
		_ = e.Close()
	}
	if drains {
		go l.drain(old, c)
	} else if old != nil && old != c {
		_ = old.Close()
	}
	l.serve(c)
	l.observe("crossing", epoch, "", c.Path())
	if l.cfg.OnCrossing != nil {
		l.cfg.OnCrossing(epoch, c.Path())
	}
	return true
}

// end ends the logical session once.
func (l *Link) end() {
	l.doneOnce.Do(func() {
		l.mu.Lock()
		l.phase = linkEnded
		cur := l.cur
		draining := slices.Clone(l.draining)
		cause := l.cause
		if l.recoverCancel != nil {
			l.recoverCancel()
		}
		ch := l.changed
		l.changed = make(chan struct{})
		l.mu.Unlock()
		l.cancel()
		close(ch)
		for _, c := range draining {
			_ = c.Close()
		}
		if cur != nil {
			_ = cur.Close()
		}
		close(l.done)
		l.observe("end", 0, cause, "")
	})
}

// current returns the serving carrier and whether it serves now.
func (l *Link) current() (Carrier, bool, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur, l.phase == linkActive, l.changed
}

// Epoch is the committed epoch of the serving carrier.
func (l *Link) Epoch() uint64 {
	c, _, _ := l.current()
	_, e, _ := c.Committed()
	return e
}

// CarrierChanged closes when a replacement carrier is published or the
// lease ends (screen.CarrierNotifier).
func (l *Link) CarrierChanged() <-chan struct{} {
	_, _, ch := l.current()
	return ch
}

// Recoveries counts published replacement carriers.
func (l *Link) Recoveries() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recovers
}

// OpenStream opens a data stream on the serving carrier; while none serves
// it fails at once, retryable.
func (l *Link) OpenStream(ctx context.Context) (tunnel.Stream, error) {
	var c Carrier
	var w *carrierWork
	for {
		var live bool
		c, live, _ = l.current()
		if !live {
			select {
			case <-l.done:
				return nil, envelope.New(envelope.CodeLeaseExpired, "lease ended")
			default:
			}
			return nil, errReconnecting
		}
		if w = l.workFor(c); w.enter() {
			break
		}
		if l.Current() == c {
			return nil, errReconnecting // lost, or its replacement is being published
		}
	}
	defer w.leave()
	st, err := c.OpenStream(ctx)
	if err == nil {
		// An opened stream is reset with its carrier; it runs no handler
		// on this side, so the Host join does not wait for it.
		return w.wrap(st, false), nil
	}
	if l.cfg.Recover != nil && ctx.Err() == nil {
		// A transport failure (not a typed refusal such as the stream cap)
		// means the carrier died under this open before watch saw it: the
		// open fails promptly and retryable while the lease recovers (§11).
		var ee *envelope.Error
		l.mu.Lock()
		sealed := l.sealed
		l.mu.Unlock()
		if !errors.As(err, &ee) && !sealed {
			select {
			case <-l.done:
			default:
				return nil, errReconnecting
			}
		}
	}
	return st, err
}

// serve starts the watch and the accept loop of a published carrier.
func (l *Link) serve(c Carrier) {
	l.wg.Add(2)
	go l.watch(c)
	go l.acceptFrom(c)
}

// acceptFrom hands c's inbound streams to AcceptStream until c ends: a
// carrier that drains still delivers the opens its peer sent before the
// switch.
func (l *Link) acceptFrom(c Carrier) {
	defer l.wg.Done()
	w := l.workFor(c)
	for {
		st, err := c.AcceptStream(l.ctx)
		if err != nil {
			return
		}
		es := w.wrap(st, true)
		select {
		case l.accepted <- es:
		case <-w.ctx.Done(): // lost or ended before anyone took it
			_ = es.Close()
			return
		}
	}
}

// AcceptStream accepts the next inbound data stream of any carrier of the
// lease; it fails only when the lease or ctx ends.
func (l *Link) AcceptStream(ctx context.Context) (tunnel.Stream, error) {
	select {
	case st := <-l.accepted:
		return st, nil
	case <-l.done:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Done closes when the logical session ended.
func (l *Link) Done() <-chan struct{} { return l.done }

// DeclareCarrierLost ends the serving carrier as lost (a busy direction
// outside the data mux stalled, spec §9); the lease recovers.
func (l *Link) DeclareCarrierLost() {
	c, live, _ := l.current()
	if !live {
		return
	}
	c.DeclareLivenessLost()
}

// DeclareCarrierLostAt is DeclareCarrierLost for the carrier that
// committed epoch: a late report from the work of an older carrier (a
// lost screen lane's stall watcher) never ends its replacement (codex
// S2-12).
func (l *Link) DeclareCarrierLostAt(epoch uint64) {
	c, live, _ := l.current()
	if !live {
		return
	}
	if _, e, ok := c.Committed(); !ok || e != epoch {
		return
	}
	c.DeclareLivenessLost()
}

// Close ends the lease and closes the serving carrier.
func (l *Link) Close() error {
	l.end()
	l.wg.Wait()
	return nil
}

// Seal stops every future carrier publication (Owner Stop, revoke): a
// recovery in flight can no longer install a carrier.
func (l *Link) Seal() {
	l.mu.Lock()
	l.sealed = true
	cancel := l.recoverCancel
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (l *Link) Path() tunnel.PathKind {
	c, _, _ := l.current()
	return c.Path()
}

func (l *Link) Committed() (tunnel.PathKind, uint64, bool) {
	c, _, _ := l.current()
	return c.Committed()
}

func (l *Link) ScreenMux() tunnel.ScreenStreamMux {
	c, live, _ := l.current()
	if !live {
		return nil
	}
	return c.ScreenMux()
}

func (l *Link) OpenCtlScreenConn(gen uint32) (tunnel.ScreenConn, error) {
	c, live, _ := l.current()
	if !live {
		return nil, errReconnecting
	}
	return c.OpenCtlScreenConn(gen)
}

// CloseDataLane aborts the data streams of every carrier, serving or
// draining, and seals the link: it is the data-plane barrier (Owner Stop,
// revoke, teardown).
func (l *Link) CloseDataLane() error {
	l.Seal() // no carrier starts to serve or drain after this
	l.mu.Lock()
	cs := append(slices.Clone(l.draining), l.cur)
	l.mu.Unlock()
	errs := make([]error, len(cs))
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = c.CloseDataLane()
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (l *Link) SetHandlers(onTerminal func(tunnel.TerminalNotice), onCommit func(tunnel.PathKind, uint64) error, onProgress func(tunnel.ClosePhase, uint64), onDataLaneClosed func()) {
	l.mu.Lock()
	if onTerminal != nil {
		l.onTerminal = onTerminal
	}
	if onCommit != nil {
		l.onCommit = onCommit
	}
	if onProgress != nil {
		l.onProgress = onProgress
	}
	if onDataLaneClosed != nil {
		l.onDataClosed = onDataLaneClosed
	}
	onTerm := l.onTerminal
	c := l.cur
	l.mu.Unlock()
	c.SetHandlers(l.terminalSeen(onTerm), onCommit, onProgress, onDataLaneClosed)
}

func (l *Link) SetTerminalSyncHook(fn func(tunnel.TerminalNotice)) {
	l.mu.Lock()
	l.onTermSync = fn
	c := l.cur
	l.mu.Unlock()
	c.SetTerminalSyncHook(fn)
}

func (l *Link) SetScreenStats(fn func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool)) {
	l.mu.Lock()
	l.screenStats = fn
	c := l.cur
	l.mu.Unlock()
	c.SetScreenStats(fn)
}

func (l *Link) TerminalNotice() (tunnel.TerminalNotice, bool) {
	l.mu.Lock()
	n := l.termNotice
	c := l.cur
	l.mu.Unlock()
	if n != nil {
		return *n, true
	}
	return c.TerminalNotice()
}

// SendTerminal sends a terminal RPC on the serving carrier; during a
// recovery it waits for the replacement carrier within ctx.
func (l *Link) SendTerminal(ctx context.Context, op string, cause tunnel.CloseCause) error {
	for {
		c, live, changed := l.current()
		if live {
			return c.SendTerminal(ctx, op, cause)
		}
		select {
		case <-changed:
		case <-l.done:
			return envelope.New(envelope.CodeLeaseExpired, "lease ended")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (l *Link) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	l.mu.Lock()
	if l.cause == "" {
		l.cause, l.causePh = cause, phase
	}
	c := l.cur
	l.mu.Unlock()
	c.RecordCause(cause, phase)
}

// CloseReport is the serving (or last) carrier's report, with the cause the
// lease recorded (a grace window that ran out is liveness_lost).
func (l *Link) CloseReport() tunnel.CloseReport {
	l.mu.Lock()
	c, cause, ph := l.cur, l.cause, l.causePh
	l.mu.Unlock()
	rep := c.CloseReport()
	if cause != "" {
		rep.Cause, rep.Phase = cause, ph
	}
	return rep
}

func (l *Link) LocalAttribution() *tunnel.PathAttribution {
	c, _, _ := l.current()
	return c.LocalAttribution()
}

// Link states of the telemetry.
const (
	LinkStateLive         = "live"
	LinkStateReconnecting = "reconnecting"
	LinkStateEnded        = "ended"
)

// LinkTelemetry is the lease's zero-secret link status (v0.9.0 spec §11):
// closed enums and counters only, never an address, URL, candidate, key
// or peer text.
type LinkTelemetry struct {
	State string // live | reconnecting | ended
	Path  tunnel.PathKind
	Epoch uint64
	// RTT is the serving carrier's smoothed RTT while live: QUIC's on a
	// direct or TURN carrier, the ctl liveness challenges' on relay (zero:
	// unknown, reconnecting or ended).
	RTT        time.Duration
	Reconnects int // carriers a recovery published after a loss
	Switches   int // governed crossings
}

// Telemetry reads the link's current zero-secret status.
func (l *Link) Telemetry() LinkTelemetry {
	l.mu.Lock()
	c, phase := l.cur, l.phase
	t := LinkTelemetry{Reconnects: l.reconnects, Switches: l.switches}
	l.mu.Unlock()
	switch phase {
	case linkActive:
		t.State = LinkStateLive
	case linkEnded:
		t.State = LinkStateEnded
	default:
		t.State = LinkStateReconnecting
	}
	t.Path = c.Path()
	_, t.Epoch, _ = c.Committed()
	if t.State != LinkStateLive {
		return t // a lost or ended carrier's RTT is no longer the link's
	}
	if st := c.PathStats(); st.OK && st.SmoothedRTT > 0 {
		t.RTT = st.SmoothedRTT
	} else {
		t.RTT = c.CtlRTT()
	}
	return t
}

// LinkEvent is one observable step of a Link (test seam; zero secrets).
type LinkEvent struct {
	Caller bool
	// Kind is "loss" (a carrier loss entered recovery), "crossing" (a
	// replacement carrier published Epoch), "drained" (the replaced carrier
	// of Epoch has no stream left), or "end".
	Kind  string
	Epoch uint64
	Cause tunnel.CloseCause
	// Path is the replacement carrier's path (crossing only).
	Path tunnel.PathKind
	At   time.Time
}

var linkObserver atomic.Pointer[func(LinkEvent)]

// ObserveLinkEvents installs fn for every Link's events and returns a func
// that removes it. It is a test seam for the failover matrix; nothing in
// the shipped binary installs an observer.
func ObserveLinkEvents(fn func(LinkEvent)) (restore func()) {
	linkObserver.Store(&fn)
	return func() { linkObserver.CompareAndSwap(&fn, nil) }
}

func (l *Link) observe(kind string, epoch uint64, cause tunnel.CloseCause, path tunnel.PathKind) {
	if fn := linkObserver.Load(); fn != nil {
		(*fn)(LinkEvent{Caller: l.cfg.Caller, Kind: kind, Epoch: epoch, Cause: cause, Path: path, At: time.Now()})
	}
}
