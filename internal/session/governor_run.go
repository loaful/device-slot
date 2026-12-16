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
	// Stall returns the media-stall clock (zero: not stalled); nil when
	// the lease carries no screen.
	Stall func() time.Time
	// InputAck returns the median discrete input -> ack latency and the
	// input count since the last call; nil when unknown.
	InputAck func() (time.Duration, int)
	// UpgradeOnStart runs the first upgrade trial at once (late initial
	// ICE: epoch 1 committed below the best allowed path).
	UpgradeOnStart bool
	// Now is the clock (tests).
	Now func() time.Time
	// OnAction observes every governor action (telemetry and tests).
	OnAction func(Action)
}

// GovernorReport is the runner's zero-secret outcome.
type GovernorReport struct {
	Stats GovernorStats
	// Commits lists the non-outage commit times (the ledger).
	Commits []time.Time
	// MaxLedger is the highest ledger count seen in any 600 s window.
	MaxLedger int
}

// echoSampler collects one path's echoes for the current 1 s bin.
type echoSampler struct {
	mu     sync.Mutex
	rtts   []time.Duration
	misses int
	sent   int
	stats  tunnel.PathStats
	have   bool
}

func (e *echoSampler) record(rtt time.Duration, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent++
	if !ok || rtt > GovEchoMiss {
		e.misses++
		return
	}
	e.rtts = append(e.rtts, rtt)
}

// bin closes the current bin of c.
func (e *echoSampler) bin(at time.Time, c Carrier) Bin {
	e.mu.Lock()
	rtts, misses, sent := e.rtts, e.misses, e.sent
	e.rtts, e.misses, e.sent = nil, 0, 0
	e.mu.Unlock()
	b := Bin{At: at, Misses: misses}
	if len(rtts) > 0 {
		slices.Sort(rtts)
		b.MedianRTT = rtts[len(rtts)/2]
	} else if sent > 0 {
		b.MedianRTT = GovEchoMiss // every echo late: at least the miss bound
	}
	st := c.PathStats()
	switch {
	case st.OK:
		if e.have {
			b.Loss, b.LossValid = LossFraction(e.stats.PacketsLost, st.PacketsLost, e.stats.PacketsSent, st.PacketsSent)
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
	for {
		select {
		case <-ctx.Done():
			return r.report()
		case <-l.Done():
			return r.report()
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
		if cfg.Stall != nil {
			g.MediaStall(cfg.Stall())
		}
		n++
		if n%4 != 0 {
			r.apply(ctx, g.Tick(now))
			continue
		}
		ab := r.activeS.bin(now, r.active)
		if cfg.InputAck != nil {
			ab.InputAck, ab.Inputs = cfg.InputAck()
		}
		r.apply(ctx, g.ObserveActive(ab))
		if c := r.candidate(); c != nil {
			r.apply(ctx, g.ObserveCandidate(r.candS.bin(now, c), ab))
		}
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
	go func() {
		ectx, cancel := context.WithTimeout(ctx, 2*GovEchoMiss)
		defer cancel()
		rtt, err := c.Echo(ectx)
		s.record(rtt, err == nil)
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
			err := r.l.Switch(cctx, r.active, c)
			cancel()
			if err != nil {
				_ = c.Close()
				r.resync(ctx)
				continue
			}
			if a.Switch == SwitchDegrade || a.Switch == SwitchUpgrade {
				r.commits = append(r.commits, a.At)
			}
			r.active = c
			r.activeS = &echoSampler{}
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
