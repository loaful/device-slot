package session

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// GovernorRun configures the Caller's governor runner.
type GovernorRun struct {
	// Paths are the paths the lease may govern between (its transport
	// mode); fewer than two disables the runner.
	Paths []tunnel.PathKind
	// SiblingCapture opens the cross-tier capture gate (see GovernorConfig).
	SiblingCapture bool
	// Media returns the time of the last complete frame and whether the
	// Host confirmed frames the Caller has not received (owed); nil when
	// the lease carries no screen. The stall clock starts at the last
	// complete frame when frames are owed, or when the carrier went quiet
	// (no echo answered for GovEchoMiss) while video was flowing: a
	// screen_tx lost with the frames cannot hide the stall.
	Media func() (lastFrame time.Time, owed bool)
	// KeySerial returns the observed serialization of the last keyframe
	// on the active path (its arrival minus the previous record's), the
	// glitch budget's IDR term (spec §12); zero when none was observed.
	// Used only with Media.
	KeySerial func() time.Duration
	// Viewing reports whether a local viewer is streaming the screen; the
	// glitch budget guards only a live picture, so a screen-capable lease
	// nobody watches is never held by it. nil: viewing whenever Media is set.
	Viewing func() bool
	// InputAck returns the median discrete input -> ack latency and the
	// input count since the last call; nil when unknown.
	InputAck func() (time.Duration, int)
	// UpgradeOnStart runs the first upgrade trial at once (late initial
	// ICE: epoch 1 committed below the best allowed path).
	UpgradeOnStart bool
	// Interfaces returns a digest of the local addresses a direct
	// candidate would gather from; a change resets the upgrade trial
	// backoff (spec §9). nil or "" when unknown. Polled every
	// GovInterfacePoll.
	Interfaces func() string
	// Now is the clock (tests).
	Now func() time.Time
	// OnAction observes every governor action (telemetry and tests).
	OnAction func(Action)
	// OnBin observes every 1 s bin of the active path and the candidate.
	OnBin func(candidate bool, path tunnel.PathKind, b Bin)
	// OnSwitch observes each governed crossing at its CommitAck, with the
	// published path.
	OnSwitch func(kind SwitchKind, path tunnel.PathKind, at time.Time)
}

// GovInterfacePoll is how often the runner reads the local interface
// digest.
const (
	GovInterfacePoll  = 2 * time.Second
	govInterfaceTicks = int(GovInterfacePoll / GovEchoInterval)
)

// GovernorReport is the runner's zero-secret outcome.
type GovernorReport struct {
	Stats GovernorStats
	// Commits lists the non-outage commit times (the ledger).
	Commits []time.Time
	// MaxLedger is the highest ledger count seen in any 600 s window.
	MaxLedger int
}

// echoSampler collects one path's echoes. Each echo counts exactly once,
// in the first bin that closes after it resolved: answered, or older than
// GovEchoMiss (a miss whatever its later answer). An echo still young at
// a bin's close waits for the next bin, so a bin never reads an
// unresolved echo as healthy (codex S3-3).
type echoSampler struct {
	mu     sync.Mutex
	lastOK time.Time // the last answered echo's send time
	probes []*echoProbe
	stats  tunnel.PathStats
	have   bool
}

type echoProbe struct {
	sent time.Time
	done bool
	ok   bool
	rtt  time.Duration
}

// start records an echo sent at sent.
func (e *echoSampler) start(sent time.Time) *echoProbe {
	p := &echoProbe{sent: sent}
	e.mu.Lock()
	e.probes = append(e.probes, p)
	e.mu.Unlock()
	return p
}

// finish records p's outcome.
func (e *echoSampler) finish(p *echoProbe, rtt time.Duration, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p.done, p.ok, p.rtt = true, ok, rtt
	if ok && rtt <= GovEchoMiss && p.sent.After(e.lastOK) {
		e.lastOK = p.sent
	}
}

func (e *echoSampler) answeredAt() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastOK
}

// stallSince is the media-stall clock (zero: not stalled).
func stallSince(now, lastFrame time.Time, owed bool, lastEcho time.Time) time.Time {
	if lastFrame.IsZero() {
		return time.Time{}
	}
	if owed {
		return lastFrame
	}
	// Quiet carrier: video flowed within a second of the last answered
	// echo, and nothing has answered since.
	if !lastEcho.IsZero() && now.Sub(lastEcho) >= GovEchoMiss && !lastFrame.Before(lastEcho.Add(-time.Second)) {
		return lastFrame
	}
	return time.Time{}
}

// bin closes the current bin of c.
func (e *echoSampler) bin(at time.Time, st tunnel.PathStats) Bin {
	var rtts, late []time.Duration
	misses, pending := 0, 0
	e.mu.Lock()
	keep := e.probes[:0]
	for _, p := range e.probes {
		switch {
		case p.done && p.ok && p.rtt <= GovEchoMiss:
			rtts = append(rtts, p.rtt)
		case p.done || at.Sub(p.sent) > GovEchoMiss:
			misses++ // failed, late, or unanswered past the miss bound
			// Its delay: the late answer's RTT, else its age (a bound).
			d := at.Sub(p.sent)
			if p.done && p.ok {
				d = p.rtt
			}
			late = append(late, max(GovEchoMiss, d))
		default:
			keep = append(keep, p) // still young: the next bin
			if p.sent.Before(at) {
				pending++
			}
		}
	}
	clear(e.probes[len(keep):])
	e.probes = keep
	e.mu.Unlock()
	sent := len(rtts) + misses
	b := Bin{At: at, Misses: misses, Samples: sent, Pending: pending}
	if len(rtts) > 0 {
		slices.Sort(rtts)
		b.MedianRTT = rtts[len(rtts)/2]
	} else if sent > 0 {
		// Every echo late: their median delay, so a path whose echoes all
		// take over 1 s can meet the severe RTT (codex S3-6).
		slices.Sort(late)
		b.MedianRTT = late[len(late)/2]
	}
	switch {
	case st.OK:
		b.SRTT = st.SmoothedRTT
		if e.have {
			// Per direction, the worse one: the Caller sends mostly
			// ack-only packets, which QUIC never declares lost, so its own
			// fraction understates loss; the Host's video packets carry it.
			l1, ok1 := LossFraction(e.stats.PacketsLost, st.PacketsLost, e.stats.PacketsSent, st.PacketsSent)
			l2, ok2 := LossFraction(e.stats.PeerLost, st.PeerLost, e.stats.PeerSent, st.PeerSent)
			switch {
			case ok1 && ok2:
				b.Loss, b.LossValid = max(l1, l2), true
			case ok1:
				b.Loss, b.LossValid = l1, true
			case ok2:
				b.Loss, b.LossValid = l2, true
			}
		}
		e.stats, e.have = st, true
	case sent >= 3:
		// Relay: the late-echo ratio, never loss inferred from reliable
		// delivery.
		b.Loss, b.LossValid = float64(misses)/float64(sent), true
	}
	return b
}

// RunGovernor runs the Caller's health governance on l until ctx ends or
// the lease ends (v0.9.0 spec §9). It is a no-op returning an empty report
// when the lease has a single allowed path.
func RunGovernor(ctx context.Context, l *Link, cfg GovernorRun) GovernorReport {
	if len(cfg.Paths) < 2 || l.cfg.Candidate == nil || !l.cfg.Caller {
		return GovernorReport{}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cur := l.Current()
	if cur == nil {
		return GovernorReport{}
	}
	g := NewGovernor(GovernorConfig{Active: cur.Path(), Paths: cfg.Paths, SiblingCapture: cfg.SiblingCapture})
	r := &govRunner{l: l, cfg: cfg, g: g, active: cur, activeS: &echoSampler{}, candS: &echoSampler{}}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer r.dropCandidate()
	if cfg.UpgradeOnStart {
		r.apply(ctx, g.ICEReady(cfg.Now()))
	}
	tick := time.NewTicker(GovEchoInterval)
	defer tick.Stop()
	n := 0
	ifaces := ""
	if cfg.Interfaces != nil {
		ifaces = cfg.Interfaces()
	}
	// The stall marks (+1.8 s warning, +3.8 s severe) fire on their own
	// timer: on the 250 ms tick alone they land up to a tick late.
	stallT := time.NewTimer(time.Hour)
	stallT.Stop()
	defer stallT.Stop()
	media := func(now time.Time) {
		if cfg.Media == nil {
			return
		}
		lf, owed := cfg.Media()
		feedPicture(g, cfg, lf)
		since := stallSince(now, lf, owed, r.activeS.answeredAt())
		g.MediaStall(since)
		if since.IsZero() {
			return
		}
		for _, mark := range []time.Duration{govStallWarn, govStallSevere} {
			if d := since.Add(mark).Sub(now); d > 0 && d < GovEchoInterval {
				stallT.Reset(d)
				break
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return r.report()
		case <-l.Done():
			return r.report()
		case <-stallT.C:
			now := cfg.Now()
			media(now)
			r.apply(ctx, g.Tick(now))
			continue
		case <-tick.C:
		}
		now := cfg.Now()
		r.mu.Lock()
		pending := r.pending
		r.pending = nil
		r.mu.Unlock()
		for _, fn := range pending {
			r.apply(ctx, fn())
		}
		if c := l.Current(); c != r.active {
			// A crossing the governor did not make: an outage recovery.
			r.dropCandidate()
			r.activeS = &echoSampler{}
			if c == nil {
				continue
			}
			r.active = c
			r.apply(ctx, g.Outage(now, c.Path()))
		}
		r.probe(ctx, r.active, r.activeS)
		if c := r.candidate(); c != nil {
			r.probe(ctx, c, r.candS)
		}
		media(now)
		n++
		if cfg.Interfaces != nil && n%govInterfaceTicks == 0 {
			if cur := cfg.Interfaces(); cur != "" && cur != ifaces {
				if ifaces != "" {
					r.apply(ctx, g.InterfaceChange(now))
				}
				ifaces = cur
			}
		}
		if n%4 != 0 {
			r.apply(ctx, g.Tick(now))
			continue
		}
		ab := r.activeS.bin(now, r.active.PathStats())
		if cfg.InputAck != nil {
			ab.InputAck, ab.Inputs = cfg.InputAck()
		}
		if cfg.OnBin != nil {
			cfg.OnBin(false, r.active.Path(), ab)
		}
		var cb *Bin
		if c := r.candidate(); c != nil {
			b := r.candS.bin(now, c.PathStats())
			if cfg.OnBin != nil {
				cfg.OnBin(true, c.Path(), b)
			}
			cb = &b
		}
		// Both bins of the second are consumed before any decision.
		r.apply(ctx, g.Observe(ab, cb))
		if m := g.LedgerCount(now); m > r.maxLedger {
			r.maxLedger = m
		}
	}
}

type govRunner struct {
	l   *Link
	cfg GovernorRun
	g   *Governor

	active  Carrier
	activeS *echoSampler

	mu      sync.Mutex
	cand    Carrier
	candCtx context.CancelFunc
	candS   *echoSampler
	pending []func() []Action

	commits   []time.Time
	maxLedger int
}

func (r *govRunner) candidate() Carrier {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cand
}

// probe sends one echo on c without blocking the tick.
func (r *govRunner) probe(ctx context.Context, c Carrier, s *echoSampler) {
	sent := r.cfg.Now()
	p := s.start(sent)
	go func() {
		ectx, cancel := context.WithTimeout(ctx, 2*GovEchoMiss)
		defer cancel()
		rtt, err := c.Echo(ectx)
		s.finish(p, rtt, err == nil)
	}()
}

func (r *govRunner) dropCandidate() {
	r.mu.Lock()
	c, cancel := r.cand, r.candCtx
	r.cand, r.candCtx = nil, nil
	r.candS = &echoSampler{}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c != nil || cancel != nil {
		r.l.DropCandidate(c)
	}
	if c != nil {
		_ = c.Close()
	}
}

func (r *govRunner) apply(ctx context.Context, acts []Action) {
	for len(acts) > 0 {
		a := acts[0]
		acts = acts[1:]
		if r.cfg.OnAction != nil {
			r.cfg.OnAction(a)
		}
		switch a.Kind {
		case ActStartCandidate:
			r.dropCandidate()
			cctx, cancel := context.WithCancel(ctx)
			r.mu.Lock()
			r.candCtx = cancel
			r.mu.Unlock()
			go func(path tunnel.PathKind) {
				c, err := r.l.PrepareCandidate(cctx, path)
				now := r.cfg.Now()
				r.mu.Lock()
				live := r.candCtx != nil && cctx.Err() == nil
				if live && err == nil {
					r.cand = c
				}
				r.mu.Unlock()
				if !live {
					if c != nil {
						_ = c.Close()
					}
					return
				}
				r.later(func() []Action {
					if err != nil {
						return r.g.CandidateFailed(now, path)
					}
					return r.g.CandidateReady(now, c.Path())
				})
			}(a.Path)
		case ActStopCandidate:
			r.dropCandidate()
		case ActCommit:
			c := r.candidate()
			if c == nil {
				r.resync(ctx)
				continue
			}
			r.mu.Lock()
			r.cand, r.candCtx = nil, nil
			r.candS = &echoSampler{}
			r.mu.Unlock()
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var pubAt time.Time
			err := r.l.SwitchNotify(cctx, r.active, c, func() { pubAt = r.cfg.Now() })
			cancel()
			now := r.cfg.Now()
			if err == nil && !pubAt.IsZero() {
				now = pubAt // the crossing, not the old carrier's teardown
			}
			if err != nil {
				r.l.DropCandidate(c)
				_ = c.Close()
				acts = append(acts, r.g.SwitchDone(now, false, "")...)
				if cur := r.l.Current(); cur != nil && cur != r.active {
					r.resync(ctx) // the carrier changed under the Switch
				}
				continue
			}
			if a.Switch == SwitchDegrade || a.Switch == SwitchUpgrade {
				r.commits = append(r.commits, now)
			}
			r.active = c
			r.activeS = &echoSampler{}
			if r.cfg.OnSwitch != nil {
				r.cfg.OnSwitch(a.Switch, c.Path(), now)
			}
			acts = append(acts, r.g.SwitchDone(now, true, c.Path())...)
		}
	}
}

// resync reconciles the governor with the serving carrier after a commit
// that did not happen (no candidate, or a refused Switch).
func (r *govRunner) resync(ctx context.Context) {
	c := r.l.Current()
	if c == nil {
		return
	}
	r.active = c
	r.activeS = &echoSampler{}
	r.apply(ctx, r.g.Outage(r.cfg.Now(), c.Path()))
}

// later queues a candidate event for the next tick: the governor is
// driven from the runner loop only.
func (r *govRunner) later(fn func() []Action) {
	r.mu.Lock()
	r.pending = append(r.pending, fn)
	r.mu.Unlock()
}

func (r *govRunner) report() GovernorReport {
	return GovernorReport{Stats: r.g.Stats(), Commits: append([]time.Time(nil), r.commits...), MaxLedger: r.maxLedger}
}

// feedPicture gives g the glitch budget's picture terms (spec §12): the
// last frame and keyframe serialization while a local viewer streams, and
// no picture otherwise. A missing frame or keyframe while viewing stays
// an unknown term (the stream is bootstrapping), which defers.
func feedPicture(g *Governor, cfg GovernorRun, lastFrame time.Time) {
	if cfg.Viewing != nil && !cfg.Viewing() {
		g.NoPicture()
		return
	}
	var ks time.Duration
	if cfg.KeySerial != nil {
		ks = cfg.KeySerial()
	}
	g.Picture(lastFrame, ks)
}
