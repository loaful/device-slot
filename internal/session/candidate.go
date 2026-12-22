package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Governed candidates (v0.9.0 spec §9, make-before-break): the Caller asks
// the Host to prepare a candidate on a path over the serving carrier's ctl
// (prepare), both sides pair it on the candidate ladder (gv-/gd-/gs-), the
// Caller measures it with paired echoes, and a Switch commits it as the
// next epoch through the same Commit/Ack as a recovery. The Host resets
// and joins the replaced carrier's exclusive work before it acks the Commit;
// the streams still open on that carrier finish there (drain).

const maxCandidateSeq = 127

// PrepareCandidate dials a candidate on path while the current carrier
// serves. The candidate is authenticated and uncommitted; the caller of
// PrepareCandidate owns it until Switch or Close.
func (l *Link) PrepareCandidate(ctx context.Context, path tunnel.PathKind) (Carrier, error) {
	if !l.cfg.Caller || l.cfg.Candidate == nil {
		return nil, envelope.New(envelope.CodeServiceNotAllowed, "governed switches are not enabled")
	}
	l.mu.Lock()
	cur, phase := l.cur, l.phase
	l.candSeq = l.candSeq%maxCandidateSeq + 1
	l.candPath = path
	round := Round{RGen: l.rgen, Candidate: l.candSeq}
	l.mu.Unlock()
	if phase != linkActive || cur == nil {
		return nil, errReconnecting
	}
	if err := cur.SendPrepare(path, round.Candidate); err != nil {
		return nil, err
	}
	dctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	l.candDial, l.candDialSq, l.candEnded = cancel, round.Candidate, false
	l.mu.Unlock()
	c, err := l.cfg.Candidate(dctx, round, path)
	l.mu.Lock()
	ended := l.candEnded && l.candDialSq == round.Candidate
	if l.candDialSq == round.Candidate {
		l.candDial = nil
	}
	l.mu.Unlock()
	cancel()
	if err == nil && ended {
		_ = c.Close()
		c, err = nil, envelope.New(envelope.CodeSlotOffline, "the Host ended the candidate round").WithRetryable(true)
	}
	if err != nil && ended {
		// The Host's attempt failed (a reachability outcome on its side):
		// never fatal here; the governor prepares the next tier.
		return nil, envelope.New(envelope.CodeSlotOffline, "the Host ended the candidate round").WithRetryable(true)
	}
	if err != nil {
		// The Host's round for this candidate ends with the attempt.
		l.StopCandidate(path, round.Candidate)
		if IsFatal(err) {
			// A completed pin, binding, fence or policy failure on a
			// candidate path is the activation rule's abort (codex S2-11
			// class): the lease ends; no path may cure it.
			l.failFatal()
		}
		return nil, err
	}
	return c, nil
}

// StopCandidate tells the Host the Caller dropped candidate seq on path,
// so the Host's round ends (the candidate carrier is the caller's to close).
func (l *Link) StopCandidate(path tunnel.PathKind, seq uint32) {
	if c := l.Current(); c != nil && l.cfg.Caller {
		c.SendPrepareStop(path, seq)
	}
}

// DropCandidate ends the Host's round of the last prepared candidate
// unless c (that candidate) now serves; the caller still closes c.
func (l *Link) DropCandidate(c Carrier) {
	l.mu.Lock()
	serving := c != nil && l.cur == c
	path, seq := l.candPath, l.candSeq
	l.mu.Unlock()
	if !serving && seq != 0 {
		l.StopCandidate(path, seq)
	}
}

// Switch commits cand as the next epoch if from still serves (Caller). It
// is serialized with recovery: one Commit is in flight at a time. A
// candidate may replace a carrier that was just lost (the recovery stops).
func (l *Link) Switch(ctx context.Context, from, cand Carrier) error {
	return l.SwitchNotify(ctx, from, cand, nil)
}

// SwitchNotify is Switch with onPublish run at the publication instant,
// before the replaced carrier's teardown (the governor's ledger and the
// borrow_path event time the crossing there, codex S3-2).
func (l *Link) SwitchNotify(ctx context.Context, from, cand Carrier, onPublish func()) error {
	if !l.cfg.Caller {
		return envelope.New(envelope.CodeServiceNotAllowed, "only the Caller switches")
	}
	if !l.installNotify(ctx, cand, from, false, onPublish) {
		return envelope.New(envelope.CodeSlotOffline, "switch not committed").WithRetryable(true)
	}
	return nil
}

// SendScreenTx forwards the Host's sent-video confirmation on the serving
// carrier.
func (l *Link) SendScreenTx(gen uint32, seq uint64) {
	if c := l.Current(); c != nil {
		c.SendScreenTx(gen, seq)
	}
}

// SendBootPhase forwards a Host simulator boot-phase transition on the serving
// carrier.
func (l *Link) SendBootPhase(phase string) {
	if l == nil || l.cfg.Caller || !tunnel.ValidBootPhase(phase) {
		return
	}
	if c := l.Current(); c != nil {
		c.SendBootPhase(phase)
	}
}

// SetNoteHandler installs the lease-level receiver of the Host's notes
// (screen_tx, boot_phase) on every carrier (Caller), flushing any buffered
// early boot_phase notes in arrival order.
func (l *Link) SetNoteHandler(fn func(tunnel.Note)) {
	l.mu.Lock()
	l.onNote = fn
	cur := l.cur
	var pending []tunnel.Note
	if fn != nil && len(l.pendingBootNotes) > 0 {
		pending = l.pendingBootNotes
		l.pendingBootNotes = nil
	}
	l.mu.Unlock()
	if cur != nil && l.cfg.Caller {
		cur.SetNoteHandler(l.callerNote())
	}
	for _, n := range pending {
		fn(n)
	}
}

// callerNote routes the Host's notes on the Caller: a prepare stop ends
// the candidate dial it names; every other note goes to the installed handler
// (buffering early boot_phase notes until a handler is installed).
func (l *Link) callerNote() func(tunnel.Note) {
	return func(n tunnel.Note) {
		if n.Type == tunnel.CtlTypePrepare {
			if n.Stop {
				l.hostEndedCandidate(n.Seq)
			}
			return
		}
		l.mu.Lock()
		fn := l.onNote
		if fn == nil && n.Type == tunnel.CtlTypeBootPhase {
			l.pendingBootNotes = tunnel.AppendBoundedBootNote(l.pendingBootNotes, n)
		}
		l.mu.Unlock()
		if fn != nil {
			fn(n)
		}
	}
}

func (l *Link) hostEndedCandidate(seq uint32) {
	l.mu.Lock()
	cancel := l.candDial
	if l.candDialSq != seq || cancel == nil {
		l.mu.Unlock()
		return
	}
	l.candEnded = true
	l.mu.Unlock()
	cancel()
}

// Current returns the serving carrier (nil while none serves).
func (l *Link) Current() Carrier {
	c, ok, _ := l.current()
	if !ok {
		return nil
	}
	return c
}

// hostPrepare starts the Host side of candidate n.Seq announced on from.
// One candidate round runs at a time; a newer prepare replaces it.
func (l *Link) hostPrepare(from Carrier, n tunnel.Note) {
	if n.Stop {
		l.mu.Lock()
		cancel := l.candCancel
		if l.candRound != n.Seq {
			cancel = nil
		} else {
			l.candCancel = nil
		}
		l.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	l.mu.Lock()
	if l.cfg.Candidate == nil || l.cur != from || l.phase != linkActive || l.sealed {
		l.mu.Unlock()
		return
	}
	if l.candCancel != nil {
		l.candCancel()
	}
	ctx, cancel := context.WithTimeout(l.ctx, HostCandidateBound)
	l.candCancel, l.candRound = cancel, n.Seq
	round := Round{
		RGen:        l.rgen,
		Unconfirmed: l.unconf,
		Candidate:   n.Seq,
		CommitWait:  HostCandidateBound,
	}
	turn := &hostRound{l: l, from: from}
	round.Guard = turn.guard
	l.mu.Unlock()
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer cancel()
		c, err := l.cfg.Candidate(ctx, round, n.Path)
		if err == nil && l.install(ctx, c, from, false) {
			return
		}
		if c != nil {
			_ = c.Close()
		}
		turn.abandon()
		// The round ended without a Commit: tell the Caller, whose dial
		// would otherwise wait out its own budget (a TURN candidate on an
		// owner without TURN fails here at once).
		if l.Current() == from {
			from.SendPrepareStop(n.Path, n.Seq)
		}
	}()
}

// hostRound is one Host candidate round against the carrier from. Its guard
// ends from's exclusive work, which cannot be undone, before the candidate is
// published. A round that then publishes nothing gives from up, so the lease
// recovers: it never serves on a carrier that refuses screens.
type hostRound struct {
	l    *Link
	from Carrier

	mu            sync.Mutex
	over, retired bool
}

// guard is the Host's Commit guard on a candidate: the floor check, then the
// replaced carrier's exclusive work, and all work of lost carriers, is reset
// and joined before the Commit is acked (EpochRegistry GJoin). The replaced
// carrier's other streams drain.
func (r *hostRound) guard(path tunnel.PathKind, base, epoch uint64) error {
	l := r.l
	if err := l.guardCommit(path, base, epoch); err != nil {
		return err
	}
	r.mu.Lock()
	if r.over {
		r.mu.Unlock()
		return errors.New("candidate round is over")
	}
	r.retired = true
	r.mu.Unlock()
	jctx, cancel := context.WithTimeout(l.ctx, candidateJoinBound)
	defer cancel()
	err := l.workFor(r.from).drain(jctx)
	if err == nil {
		err = l.joinLost(jctx)
	}
	if err != nil {
		l.declareLost(r.from)
	}
	return err
}

// abandon ends a round that published nothing: a Commit that comes later is
// refused, and one that already retired from's exclusive work makes from lost.
func (r *hostRound) abandon() {
	r.mu.Lock()
	r.over = true
	retired := r.retired
	r.mu.Unlock()
	if retired {
		r.l.declareLost(r.from)
	}
}

// maxDraining bounds the replaced carriers one lease keeps for their open
// streams; the oldest is closed for a newer one.
const maxDraining = 2

// addDrainingLocked registers c as draining and returns the oldest carriers
// over the bound, for the caller to close. They stay registered until drain
// closed them, so a Stop in between still finds them.
func (l *Link) addDrainingLocked(c Carrier) (evicted []Carrier) {
	l.draining = append(l.draining, c)
	return slices.Clone(l.draining[:max(0, len(l.draining)-maxDraining)])
}

// drainIdleGrace is how long the Host keeps a drained carrier without a
// stream, for opens the Caller sent right before it switched. The Caller
// knows its own opens and closes at once.
const drainIdleGrace = 10 * time.Second

// drain keeps c, which a governed switch replaced by next, until its streams
// ended, it is lost, or the lease ends. A Caller that never confirmed next
// still serves on c: the Host closes it then, so both sides recover.
func (l *Link) drain(c, next Carrier) {
	defer l.wg.Done()
	w := l.workFor(c)
	confirmed := true
	if l.cfg.Caller {
		_ = w.drain(l.ctx)
	} else {
		confirmed = l.confirmed(next)
	}
	if confirmed && l.awaitDrained(c, w) {
		l.observe("drained", w.epoch, "", c.Path())
	}
	_ = c.Close()
	l.mu.Lock()
	l.draining = slices.DeleteFunc(l.draining, func(d Carrier) bool { return d == c })
	l.mu.Unlock()
}

// confirmed waits for the Caller's confirmation of c, up to CommitTimeout.
func (l *Link) confirmed(c Carrier) bool {
	t := time.NewTimer(l.cfg.CommitTimeout)
	defer t.Stop()
	select {
	case <-c.CommitConfirmed():
		return true
	case <-t.C:
	case <-c.Done():
	case <-l.ctx.Done():
	}
	return false
}

// awaitDrained reports whether c ended with no stream left on it.
func (l *Link) awaitDrained(c Carrier, w *carrierWork) bool {
	ctx, cancel := context.WithCancel(l.ctx)
	defer cancel()
	go func() {
		select {
		case <-c.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	quiet := drainIdleGrace
	if l.cfg.Caller {
		quiet = 0
	}
	return w.awaitIdle(ctx, quiet) == nil
}

// candidateJoinBound bounds the join of a replaced carrier's handlers: a
// handler that does not return after its stream was reset fails the
// Commit, which the Caller then retries or recovers.
const candidateJoinBound = 2 * time.Second
