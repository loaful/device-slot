package session

import (
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// Governor thresholds (v0.9.0 spec §9, exact trial values).
const (
	govBadLoss        = 0.15
	govBadRTT         = 180 * time.Millisecond
	govBaselineFloor  = 100 * time.Millisecond
	govBaselineWindow = 60 * time.Second
	govBadInputAck    = 200 * time.Millisecond
	govBadInputMin    = 3
	govPrepareBad     = 2
	govSwitchBad      = 4
	govCandHealthy    = 2
	govCandMaxRTT     = 180 * time.Millisecond
	// govCandUnqualified fails a degrade candidate after this many
	// consecutive resolved unhealthy bins, so the next lower tier is tried
	// (direct -> TURN -> relay).
	govCandUnqualified = 3
	govDegradeRTTGain  = 25 * time.Millisecond
	govDegradeLossGain = 0.10
	govSevereLoss      = 0.50
	govSevereRTT       = time.Second
	govSevereRTTBins   = 2
	govStallWarn       = 1800 * time.Millisecond
	govStallSevere     = 3800 * time.Millisecond
	govTrialEvery      = 15 * time.Second
	// govUpgradeWait is how long a qualified upgrade waits for a cut within
	// the glitch budget. After it the upgrade is worth one longer gap.
	govUpgradeWait     = 3 * time.Second
	govTrialAfter2Fail = 30 * time.Second
	govTrialAfter4Fail = 120 * time.Second
	govQualifyBins     = 3
	govQualifyMaxLoss  = 0.03
	govQualifyRatio    = 0.65 // candidate <= 65% of the incumbent: >= 35% lower
	govQualifyRTTGain  = 25 * time.Millisecond
	govLANCandMax      = 5 * time.Millisecond
	govLANActiveMin    = 15 * time.Millisecond
	govLANRatio        = 0.35
	govCooldown        = 20 * time.Second
	govLedgerWindow    = 600 * time.Second
	govLedgerMax       = 2
	govPenaltyBase     = 60 * time.Second
	govPenaltyMax      = 240 * time.Second
	govPenaltyReset    = 10 * time.Minute
	govRequalifyClean  = 60 * time.Second
	// GlitchBudget bounds the predicted picture gap of a voluntary cut
	// from a live picture (spec §12): last frame age + cut processing +
	// candidate RTT + IDR serialization + present.
	GlitchBudget = 250 * time.Millisecond
	// GlitchCutProcessing is the cut's own processing beyond one candidate
	// RTT: the Host joining the replaced carrier's work before its
	// CommitAck, the screen reattach on the new carrier, and the encoder's
	// reset to an IDR. Calibrated on the hermetic harness (TestHarness-
	// GovernorRows *open rows, 2026-12-16): commit -> CommitAck took one
	// candidate RTT + 86-104 ms, CommitAck -> fresh frame 90-150 ms.
	GlitchCutProcessing = 100 * time.Millisecond
	// GlitchPresent is one 60 Hz display refresh: decode and present.
	GlitchPresent = 17 * time.Millisecond
	// GlitchLossMargin is added while the incumbent's last bin is lossy
	// (>= govBadLoss): frames then arrive in retransmission bursts, so the
	// last frame age and the IDR term are noisy, and the Host's join of the
	// lossy carrier's work before its CommitAck runs long. Calibrated on
	// the hermetic harness (TestHarnessGovernorRows/D1loss25open x10,
	// 2026-12-17): measured minus predicted gap reached +56 ms under 25%
	// loss, against <= +20 ms on the lossless rows; at 60 ms a cut predicted
	// at 245.2 ms measured 252.5 ms under make gate's load (+67.3 ms before
	// the margin), so the margin keeps ~13 ms above that.
	GlitchLossMargin = 80 * time.Millisecond

	// GovTrialBound ends an upgrade trial that did not qualify (a trial
	// into a tier the session degraded from adds the 60 s clean span).
	GovTrialBound = 10 * time.Second
	// GovEchoInterval is the paired echo cadence on both paths (4 Hz).
	GovEchoInterval = 250 * time.Millisecond
	// GovEchoMiss is the late-echo bound of one echo.
	GovEchoMiss = 500 * time.Millisecond
)

// Tier is the screen encoder tier of a path: direct paths run the direct
// cap, TURN and relay the relay cap (spec §11). A switch between tiers is
// cross-tier and needs a sibling capture.
type Tier int

const (
	TierDirect Tier = iota
	TierRelayCap
)

// PathTier reports the encoder tier of p.
func PathTier(p tunnel.PathKind) Tier {
	switch p {
	case tunnel.PathDirectLAN, tunnel.PathDirectP2P:
		return TierDirect
	}
	return TierRelayCap
}

// pathRank orders paths for degrade (spec §9: direct -> TURN -> WS).
func pathRank(p tunnel.PathKind) int {
	switch p {
	case tunnel.PathDirectLAN, tunnel.PathDirectP2P:
		return 0
	case tunnel.PathTurnUDP:
		return 1
	}
	return 2
}

// Bin is one 1 s measurement of a path (spec §9). Loss is the clamped QUIC
// loss fraction or, on relay, the late-echo ratio; it counts only when
// LossValid (>= 10 QUIC packets, or >= 3 echoes on relay). Misses counts
// echoes later than 500 ms.
type Bin struct {
	At        time.Time
	Loss      float64
	LossValid bool
	MedianRTT time.Duration
	Misses    int
	// Samples is the number of echoes the bin resolved (answered plus
	// missed); a bin with none says nothing about the path.
	Samples int
	// InputAck is the median discrete input -> executed ack latency over
	// Inputs discrete inputs in the bin.
	InputAck time.Duration
	Inputs   int
	// SRTT is the carrier's QUIC smoothed RTT at the bin's close (zero on
	// relay, whose severe RTT is the ctl echo median).
	SRTT time.Duration
	// Pending counts this second's echoes, sent before At, that were still
	// unresolved at the close: they resolve into a later bin, so the
	// second is incomplete (codex S3-3).
	Pending int
}

// LossFraction derives one bin's QUIC loss from two stats snapshots:
// quic-go v0.66 can decrease PacketsLost, so the delta is signed and
// clamped at zero, and a bin under 10 sent packets carries no loss.
func LossFraction(prevLost, curLost, prevSent, curSent uint64) (loss float64, valid bool) {
	lost := max(0, int64(curLost)-int64(prevLost))
	sent := max(0, int64(curSent)-int64(prevSent))
	if sent < 10 {
		return 0, false
	}
	return min(1, float64(lost)/float64(sent)), true
}

// SwitchKind names a governed carrier change.
type SwitchKind string

const (
	SwitchDegrade SwitchKind = "degrade"
	SwitchUpgrade SwitchKind = "upgrade"
	// SwitchSevere is a degrade that skipped the comparative gate (loss or
	// RTT): the picture may still be live, so it is a voluntary cut.
	SwitchSevere SwitchKind = "severe"
	// SwitchStall is a severe degrade out of a measured media stall: a
	// recovery from an already-stalled picture, measured as MTTR.
	SwitchStall SwitchKind = "stall"
)

// Voluntary reports a cut from a live picture: the cross-tier gate applies
// (and, except for severe, the ledger and the cooldown).
func (k SwitchKind) Voluntary() bool { return k != SwitchStall }

// Suppression names why a qualified switch was not committed.
type Suppression string

const (
	SuppressLedger    Suppression = "ledger"
	SuppressCrossTier Suppression = "cross_tier"
	SuppressCooldown  Suppression = "cooldown"
	// SuppressGlitchBudget defers a voluntary cut whose predicted picture
	// gap exceeds GlitchBudget (spec §12): the candidate stays warm and
	// the cut commits once the budget is met. Counted once per candidate.
	SuppressGlitchBudget Suppression = "glitch_budget"
)

// ActionKind is what the governor asks its runner to do.
type ActionKind string

const (
	ActStartCandidate ActionKind = "start_candidate"
	ActStopCandidate  ActionKind = "stop_candidate"
	ActCommit         ActionKind = "commit"
	ActSuppressed     ActionKind = "suppressed"
)

// Action is one governor decision.
type Action struct {
	Kind   ActionKind
	At     time.Time
	Path   tunnel.PathKind
	Switch SwitchKind
	Reason Suppression
	// Glitch is the predicted picture gap of a voluntary commit or a
	// glitch-budget deferral (zero: not predicted, such as a stall).
	Glitch time.Duration
}

// GovernorConfig configures a Governor.
type GovernorConfig struct {
	// Active is the committed path at start.
	Active tunnel.PathKind
	// Paths lists the paths this lease may use (its transport mode); a
	// degrade takes the best-ranked one below the active path, an upgrade
	// the best one above it.
	Paths []tunnel.PathKind
	// SiblingCapture reports that a sibling capture can carry a cross-tier
	// degrade without a gap. While false such a degrade is refused,
	// reported and counted, and only a stall or an outage leaves the
	// better tier. An upgrade needs none: it restarts the capture once
	// and pays that short gap back with a path many times faster.
	SiblingCapture bool
}

// GovernorStats are the governor's counters.
type GovernorStats struct {
	Commits    map[SwitchKind]int
	Suppressed map[Suppression]int
	Trials     int // upgrade trials started
	TrialFails int // trials that ended without qualifying
	NoOps      int // degrade candidates stopped because the path recovered
}

// Governor is the Caller's health governance (spec §9): bad bins, degrade,
// severe, the media-stall clock, upgrade trials and qualification, the
// cooldown, post-degrade requalification, the exact switch ledger, and the
// cross-tier capture gate. It takes explicit times and never reads a clock.
type Governor struct {
	cfg    GovernorConfig
	active tunnel.PathKind

	healthy  []Bin // the active path's healthy bins in the baseline window
	last     Bin
	haveLast bool
	badRun   int
	severeRT int

	cand        tunnel.PathKind
	candKind    SwitchKind
	candReady   bool
	candSince   time.Time
	candHealthy int
	candQual    int
	candClean   time.Time // first clean candidate bin of the current run
	// suppressed marks a degrade episode already refused and counted: the
	// candidate stays warm for a stall or an outage, and is not recounted.
	suppressed bool

	stallSince time.Time
	// The picture, for the glitch budget (spec §12): the last complete
	// frame and the observed serialization of the last keyframe; picture
	// false when the lease carries no screen (no budget applies).
	picture    bool
	lastFrame  time.Time
	keySerial  time.Duration
	candRTT    time.Duration // the candidate's last resolved median RTT
	deferredAt time.Time     // this candidate's first deferral, counted once

	lastCommit    time.Time
	upgradedOnce  bool
	ledger        []time.Time
	pending       *govPending              // a commit the runner has not reported
	downSkip      map[tunnel.PathKind]bool // degrade targets failed this episode
	candUnhealthy int
	candUndecided bool // the last candidate bin was an incomplete second
	iceReady      bool
	iceSignaled   bool // ICEReady ran: its first trial was due at once
	nextTrial     time.Time
	trialFails    int
	degradedAt    map[Tier]time.Time // tier -> last degrade out of it
	penalty       time.Duration

	stats GovernorStats
	out   []Action
}

// NewGovernor starts governing cfg.Active.
func NewGovernor(cfg GovernorConfig) *Governor {
	return &Governor{
		cfg:    cfg,
		active: cfg.Active,
		// A lease that activated on a direct or TURN path proved ICE
		// reachable: its trials run on the periodic schedule from the
		// start; a relay activation waits for ICEReady (codex S3-5).
		iceReady:   cfg.Active != tunnel.PathRelay,
		degradedAt: map[Tier]time.Time{},
		penalty:    govPenaltyBase,
		stats:      GovernorStats{Commits: map[SwitchKind]int{}, Suppressed: map[Suppression]int{}},
	}
}

// Active is the governed path.
func (g *Governor) Active() tunnel.PathKind { return g.active }

// Candidate is the prepared candidate path and its kind ("" when none).
func (g *Governor) Candidate() (tunnel.PathKind, SwitchKind) { return g.cand, g.candKind }

// Stats returns a copy of the counters.
func (g *Governor) Stats() GovernorStats {
	s := g.stats
	s.Commits, s.Suppressed = map[SwitchKind]int{}, map[Suppression]int{}
	for k, v := range g.stats.Commits {
		s.Commits[k] = v
	}
	for k, v := range g.stats.Suppressed {
		s.Suppressed[k] = v
	}
	return s
}

// LedgerCount is the number of voluntary commits in (t-600 s, t].
func (g *Governor) LedgerCount(t time.Time) int {
	n := 0
	for _, c := range g.ledger {
		if c.After(t.Add(-govLedgerWindow)) && !c.After(t) {
			n++
		}
	}
	return n
}

// Outage records a dead carrier recovered onto path: an outage commit is
// exempt from the ledger and the cooldown, and resets the active history.
func (g *Governor) Outage(at time.Time, path tunnel.PathKind) []Action {
	g.pending = nil
	g.stopCandidate(at)
	g.active = path
	g.resetActive()
	return g.flush()
}

// ICEReady records that a direct candidate became reachable (late initial
// ICE readiness): the first upgrade trial runs at once, without cooldown.
func (g *Governor) ICEReady(at time.Time) []Action {
	if !g.iceSignaled {
		g.iceReady, g.iceSignaled = true, true
		g.nextTrial = at
	}
	return g.Tick(at)
}

// InterfaceChange resets the upgrade trial backoff.
func (g *Governor) InterfaceChange(at time.Time) []Action {
	g.trialFails = 0
	g.nextTrial = at
	return g.Tick(at)
}

// MediaStall sets the media-stall clock: since is the last complete frame
// received while the Host confirmed sent frames and ctl is alive (zero:
// not stalled).
func (g *Governor) MediaStall(since time.Time) { g.stallSince = since }

// Picture feeds the glitch budget (spec §12): the last complete frame and
// the observed serialization of the last keyframe on the active path, the
// IDR's cost after a cut on a shared bottleneck (zero: not observed yet).
func (g *Governor) Picture(lastFrame time.Time, keySerial time.Duration) {
	g.picture, g.lastFrame, g.keySerial = true, lastFrame, keySerial
}

// NoPicture reports that no local viewer is streaming: no glitch budget
// applies to a cut.
func (g *Governor) NoPicture() {
	g.picture, g.lastFrame, g.keySerial = false, time.Time{}, 0
}

// PredictGlitch is the predicted picture gap of a cut at t; ok is false
// when a term is unknown (no frame, no keyframe, no candidate RTT), and
// an unknown term never reads as zero.
func (g *Governor) PredictGlitch(t time.Time) (time.Duration, bool) {
	if g.lastFrame.IsZero() || g.keySerial <= 0 || g.candRTT <= 0 {
		return 0, false
	}
	age := max(t.Sub(g.lastFrame), 0)
	est := age + GlitchCutProcessing + g.candRTT + g.keySerial + GlitchPresent
	if g.haveLast && g.last.LossValid && g.last.Loss >= govBadLoss {
		est += GlitchLossMargin
	}
	return est, true
}

// CandidateReady reports that the prepared candidate carrier is up on
// path. A direct-class candidate may land on another direct path than the
// one asked for; one that does not move in the candidate's direction (a
// degrade that landed back on the active tier rank) failed.
func (g *Governor) CandidateReady(at time.Time, path tunnel.PathKind) []Action {
	if g.cand == "" {
		return g.flush()
	}
	ar, r := pathRank(g.active), pathRank(path)
	ok := path != g.active && (g.candKind == SwitchDegrade && r > ar || g.candKind == SwitchUpgrade && (r < ar ||
		r == ar && g.active == tunnel.PathDirectP2P && path == tunnel.PathDirectLAN))
	if !ok {
		return g.CandidateFailed(at, g.cand)
	}
	g.cand, g.candReady = path, true
	return g.Tick(at)
}

// CandidateFailed reports that the candidate could not be set up or died.
func (g *Governor) CandidateFailed(at time.Time, path tunnel.PathKind) []Action {
	if path == g.cand && g.cand != "" {
		g.failCandidate(at)
		return g.Tick(at) // a degrade episode prepares the next tier at once
	}
	return g.flush()
}

// failCandidate ends the candidate as failed: an upgrade trial backs off;
// a degrade target is skipped for the rest of the episode.
func (g *Governor) failCandidate(at time.Time) {
	if g.candKind == SwitchDegrade {
		if g.downSkip == nil {
			g.downSkip = map[tunnel.PathKind]bool{}
		}
		g.downSkip[g.cand] = true
	}
	g.failTrial(at)
	g.stopCandidate(at)
}

// baseline is the minimum healthy 1 s median over the prior 60 s.
func (g *Governor) baseline(at time.Time) time.Duration {
	var b time.Duration
	for _, h := range g.healthy {
		if h.At.After(at.Add(-govBaselineWindow)) && h.At.Before(at) && (b == 0 || h.MedianRTT < b) {
			b = h.MedianRTT
		}
	}
	return b
}

func (g *Governor) stalledFor(t time.Time) time.Duration {
	if g.stallSince.IsZero() {
		return 0
	}
	return t.Sub(g.stallSince)
}

// bad classifies one active-path bin (spec §9 bad bin).
func (g *Governor) bad(b Bin) bool {
	base := g.baseline(b.At)
	switch {
	case b.LossValid && b.Loss >= govBadLoss:
		return true
	case b.MedianRTT >= govBadRTT:
		return true
	case base > 0 && b.MedianRTT >= max(govBaselineFloor, 2*base):
		return true
	case b.Inputs >= govBadInputMin && b.InputAck >= govBadInputAck && 2*b.MedianRTT >= b.InputAck:
		// Slow discrete inputs count only while the same second's ctl
		// echoes confirm the network carries at least half the delay: a
		// slow device on a healthy path is never a bad bin (codex S3-6).
		return true
	case g.stalledFor(b.At) >= govStallWarn:
		return true
	}
	return false
}

// severeRTT is the bin's RTT for the severe predicate (spec §9: srtt >=
// 1 s for 2 s): QUIC's smoothed RTT on a direct or TURN carrier, the ctl
// echo median on relay.
func (b Bin) severeRTT() time.Duration {
	if b.SRTT > 0 {
		return b.SRTT
	}
	return b.MedianRTT
}

// Valid reports a bin that resolved at least one echo.
func (b Bin) Valid() bool { return b.Samples > 0 }

// Observe feeds the active bin and, with a candidate, the candidate's bin
// of the same second, then evaluates once: a commit is never decided on
// the previous second's candidate comparison (codex S3-3).
func (g *Governor) Observe(active Bin, cand *Bin) []Action {
	g.observeActive(active)
	if cand != nil {
		g.observeCandidate(*cand, active)
	}
	return g.Tick(active.At)
}

// ObserveActive feeds one active-path bin.
func (g *Governor) ObserveActive(b Bin) []Action {
	g.observeActive(b)
	return g.Tick(b.At)
}

func (g *Governor) observeActive(b Bin) {
	if !b.Valid() {
		return // nothing resolved: neither bad nor a healthy baseline sample
	}
	if g.bad(b) {
		g.badRun++
	} else {
		g.badRun = 0
		g.healthy = append(g.healthy, b)
		cut := 0
		for cut < len(g.healthy) && !g.healthy[cut].At.After(b.At.Add(-govBaselineWindow)) {
			cut++
		}
		g.healthy = g.healthy[cut:]
	}
	if b.severeRTT() >= govSevereRTT {
		g.severeRT++
	} else {
		g.severeRT = 0
	}
	g.last, g.haveLast = b, true
}

// ObserveCandidate feeds the candidate's bin with the incumbent's bin of
// the same second (both sampled by the paired 4 Hz echoes).
func (g *Governor) ObserveCandidate(c, inc Bin) []Action {
	if g.cand == "" || !g.candReady {
		return g.flush()
	}
	g.observeCandidate(c, inc)
	return g.Tick(c.At)
}

func (g *Governor) observeCandidate(c, inc Bin) {
	if g.cand == "" || !g.candReady {
		return
	}
	if !c.Valid() || !inc.Valid() {
		// No comparison this second: a candidate qualifies only on
		// resolved echoes of both paths.
		g.candHealthy, g.candQual, g.candClean = 0, 0, time.Time{}
		return
	}
	if c.Pending > 0 {
		// An incomplete second: an echo sent in it may still miss, and
		// that miss lands in a later bin. It neither qualifies nor resets,
		// and no voluntary Commit is decided on it (codex S3-3).
		g.candUndecided = true
		return
	}
	g.candUndecided = false
	if c.MedianRTT > 0 {
		g.candRTT = c.MedianRTT
	}
	clean := c.Misses == 0 && !(c.LossValid && c.Loss >= govBadLoss) && c.MedianRTT < govBadRTT
	if !clean {
		g.candClean = time.Time{}
	} else if g.candClean.IsZero() {
		g.candClean = c.At
	}
	switch g.candKind {
	case SwitchDegrade:
		gain := inc.MedianRTT-c.MedianRTT >= govDegradeRTTGain ||
			(inc.LossValid && inc.Loss-lossOf(c) >= govDegradeLossGain)
		if c.MedianRTT <= govCandMaxRTT && c.Misses == 0 && gain {
			g.candHealthy++
			g.candUnhealthy = 0
		} else {
			g.candHealthy = 0
			g.candUnhealthy++
		}
	case SwitchUpgrade:
		if g.qualifies(c, inc) {
			g.candQual++
		} else {
			g.candQual = 0
		}
	}
}

func lossOf(b Bin) float64 {
	if b.LossValid {
		return b.Loss
	}
	return 0
}

// qualifies is one upgrade qualification bin (spec §9) with the urban
// direct_lan fast lane.
func (g *Governor) qualifies(c, inc Bin) bool {
	if c.Misses != 0 || (c.LossValid && c.Loss >= govQualifyMaxLoss) {
		return false
	}
	if g.cand == tunnel.PathDirectLAN && c.MedianRTT <= govLANCandMax && inc.MedianRTT >= govLANActiveMin &&
		float64(c.MedianRTT) <= govLANRatio*float64(inc.MedianRTT) {
		return true
	}
	return float64(c.MedianRTT) <= govQualifyRatio*float64(inc.MedianRTT) && inc.MedianRTT-c.MedianRTT >= govQualifyRTTGain
}

// severe reports a severe condition and whether it is a media stall.
func (g *Governor) severe(t time.Time) (sev, stall bool) {
	if g.stalledFor(t) >= govStallSevere {
		return true, true
	}
	if g.haveLast && g.last.LossValid && g.last.Loss >= govSevereLoss {
		return true, false
	}
	return g.severeRT >= govSevereRTTBins, false
}

// target is the best-ranked allowed path below (degrade) or above
// (upgrade) the active one. Within the direct tier, direct_lan is an
// upgrade over direct_p2p (the urban fast lane).
func (g *Governor) target(down bool) tunnel.PathKind {
	ar := pathRank(g.active)
	best, bestRank := tunnel.PathKind(""), -1
	for _, p := range g.cfg.Paths {
		if p == g.active {
			continue
		}
		r := pathRank(p)
		if down && g.downSkip[p] {
			continue // failed this episode: the next lower tier
		}
		switch {
		case down && r > ar && (bestRank < 0 || r < bestRank):
			best, bestRank = p, r
		case !down && r < ar && (bestRank < 0 || r < bestRank):
			best, bestRank = p, r
		case !down && r == ar && g.active == tunnel.PathDirectP2P && p == tunnel.PathDirectLAN && bestRank < 0:
			best, bestRank = p, r
		}
	}
	return best
}

// Tick evaluates the timers at t.
func (g *Governor) Tick(t time.Time) []Action {
	if g.pending != nil {
		return g.flush() // one switch at a time
	}
	stalled := g.stalledFor(t) >= govStallWarn
	if g.badRun == 0 && !stalled {
		// The incumbent is healthy: the degrade episode ended, whether or
		// not a candidate is left to stop (codex S3-4).
		g.downSkip = nil
	}
	if (g.badRun >= govPrepareBad || stalled) && g.candKind != SwitchDegrade {
		if target := g.target(true); target != "" {
			if g.cand != "" {
				g.failTrial(t)
				g.stopCandidate(t)
			}
			g.startCandidate(t, target, SwitchDegrade)
		}
	}
	if g.candKind == SwitchDegrade {
		g.tickDegrade(t, stalled)
	} else {
		g.tickUpgrade(t)
	}
	return g.flush()
}

func (g *Governor) tickDegrade(t time.Time, stalled bool) {
	if g.badRun == 0 && !stalled {
		// The active path recovered: the prepared candidate was a no-op.
		g.stats.NoOps++
		g.stopCandidate(t)
		g.downSkip = nil // the episode ended
		return
	}
	if !g.candReady {
		return
	}
	if g.candUnhealthy >= govCandUnqualified {
		// Never qualified: the next lower tier (an outage-grade stall or
		// severe loss still crosses on whatever is ready, below).
		if sev, _ := g.severe(t); !sev {
			g.failCandidate(t)
			if target := g.target(true); target != "" {
				g.startCandidate(t, target, SwitchDegrade)
			}
			return
		}
	}
	sev, stall := g.severe(t)
	var kind SwitchKind
	switch {
	case sev && stall:
		kind = SwitchStall
	case sev:
		kind = SwitchSevere
	case g.badRun >= govSwitchBad && g.candHealthy >= govCandHealthy && !g.candUndecided:
		kind = SwitchDegrade
	}
	if kind == "" || (g.suppressed && kind.Voluntary()) {
		return
	}
	g.commit(t, kind)
}

func (g *Governor) tickUpgrade(t time.Time) {
	if g.cand == "" {
		up := g.target(false)
		if up == "" || !g.iceReady {
			return
		}
		if g.badRun != 0 && g.target(true) != "" {
			return // a degrade is being prepared; the lowest path has none
		}
		if g.nextTrial.IsZero() {
			g.nextTrial = t.Add(govTrialEvery) // the periodic schedule starts
		}
		if t.Before(g.nextTrial) {
			return
		}
		if at, ok := g.degradedAt[PathTier(up)]; ok && t.Sub(at) < g.penalty {
			return // post-degrade penalty
		}
		g.stats.Trials++
		g.startCandidate(t, up, SwitchUpgrade)
		return
	}
	bound := GovTrialBound
	_, requal := g.degradedAt[PathTier(g.cand)]
	if requal {
		bound += govRequalifyClean
	}
	if !g.deferredAt.IsZero() {
		bound += govUpgradeWait
	}
	clean := !requal || (!g.candClean.IsZero() && t.Sub(g.candClean) >= govRequalifyClean)
	if g.candQual >= govQualifyBins && clean && !g.candUndecided {
		g.commit(t, SwitchUpgrade)
		return
	}
	if t.Sub(g.candSince) >= bound {
		g.failTrial(t)
		g.stopCandidate(t)
	}
}

func (g *Governor) startCandidate(t time.Time, p tunnel.PathKind, kind SwitchKind) {
	g.candRTT, g.deferredAt = 0, time.Time{}
	g.cand, g.candKind, g.candReady, g.candSince, g.candUndecided = p, kind, false, t, false
	g.candHealthy, g.candQual, g.candClean, g.suppressed = 0, 0, time.Time{}, false
	g.candUnhealthy = 0
	g.out = append(g.out, Action{Kind: ActStartCandidate, At: t, Path: p, Switch: kind})
}

func (g *Governor) stopCandidate(t time.Time) {
	if g.cand == "" {
		return
	}
	g.out = append(g.out, Action{Kind: ActStopCandidate, At: t, Path: g.cand, Switch: g.candKind})
	g.clearCandidate()
}

func (g *Governor) clearCandidate() {
	g.candRTT, g.deferredAt = 0, time.Time{}
	g.cand, g.candKind, g.candReady, g.candUndecided = "", "", false, false
	g.candHealthy, g.candQual, g.candClean, g.suppressed = 0, 0, time.Time{}, false
	g.candUnhealthy = 0
}

func (g *Governor) failTrial(t time.Time) {
	if g.candKind != SwitchUpgrade {
		return
	}
	g.trialFails++
	g.stats.TrialFails++
	every := govTrialEvery
	switch {
	case g.trialFails >= 4:
		every = govTrialAfter4Fail
	case g.trialFails >= 2:
		every = govTrialAfter2Fail
	}
	g.nextTrial = t.Add(every)
}

func (g *Governor) suppress(t time.Time, kind SwitchKind, r Suppression) {
	g.stats.Suppressed[r]++
	g.out = append(g.out, Action{Kind: ActSuppressed, At: t, Path: g.cand, Switch: kind, Reason: r})
	if g.candKind == SwitchDegrade {
		// Counted once per episode; the candidate stays warm in case the
		// picture stalls or the carrier dies.
		g.suppressed = true
		return
	}
	// A refused upgrade is not a failed trial.
	g.nextTrial = t.Add(govTrialEvery)
	g.stopCandidate(t)
}

// commit applies the cross-tier gate, the cooldown and the ledger, then
// asks the runner to commit the candidate. Nothing is charged here: the
// switch is a reservation until SwitchDone reports the wire exchange
// (codex S3-2), so a refused Commit costs no ledger entry, cooldown or
// penalty, and the ledger holds actual crossing times.
func (g *Governor) commit(t time.Time, kind SwitchKind) {
	target := g.cand
	if kind.Voluntary() && kind != SwitchUpgrade && PathTier(target) != PathTier(g.active) && !g.cfg.SiblingCapture {
		g.suppress(t, kind, SuppressCrossTier)
		return
	}
	if kind == SwitchDegrade || kind == SwitchUpgrade {
		firstUpgrade := kind == SwitchUpgrade && !g.upgradedOnce
		if !g.lastCommit.IsZero() && t.Sub(g.lastCommit) < govCooldown && !firstUpgrade {
			g.suppress(t, kind, SuppressCooldown)
			return
		}
		if g.LedgerCount(t) >= govLedgerMax {
			g.suppress(t, kind, SuppressLedger)
			return
		}
	}
	var glitch time.Duration
	if kind.Voluntary() && g.picture {
		// Spec §12: a voluntary cut from a live picture commits only
		// within the glitch budget; otherwise it is deferred and counted,
		// with the candidate kept warm and re-evaluated every tick. Only
		// a measured media stall (SwitchStall) or a dead carrier (Outage)
		// is exempt. An upgrade waits at most govUpgradeWait: a phone sends
		// one keyframe per capture and no frame of a still picture, so the
		// prediction can stay unknown or over the budget for the whole
		// lease, and the better path outlasts one gap.
		est, known := g.PredictGlitch(t)
		waited := kind == SwitchUpgrade && !g.deferredAt.IsZero() && t.Sub(g.deferredAt) >= govUpgradeWait
		if (!known || est > GlitchBudget) && !waited {
			if g.deferredAt.IsZero() {
				g.deferredAt = t
				g.stats.Suppressed[SuppressGlitchBudget]++
				g.out = append(g.out, Action{Kind: ActSuppressed, At: t, Path: target, Switch: kind, Reason: SuppressGlitchBudget, Glitch: est})
			}
			return
		}
		glitch = est
	}
	g.pending = &govPending{kind: kind, from: g.active, target: target}
	g.out = append(g.out, Action{Kind: ActCommit, At: t, Path: target, Switch: kind, Glitch: glitch})
	g.clearCandidate()
}

// SwitchPending reports a commit the runner has not reported yet.
func (g *Governor) SwitchPending() bool { return g.pending != nil }

// SwitchDone reports the outcome of the pending commit at t: on success t
// is the crossing (the CommitAck), and the ledger, cooldown, penalty and
// active path move; on failure the reservation is released and nothing
// is charged (an upgrade waits one trial interval).
func (g *Governor) SwitchDone(t time.Time, ok bool, path tunnel.PathKind) []Action {
	p := g.pending
	g.pending = nil
	if p == nil {
		return g.flush()
	}
	if !ok {
		if p.kind == SwitchUpgrade {
			g.nextTrial = t.Add(govTrialEvery)
		}
		return g.flush()
	}
	kind, from, target := p.kind, p.from, p.target
	if path != "" {
		target = path // the published path
	}
	if kind == SwitchDegrade || kind == SwitchUpgrade {
		g.ledger = append(g.ledger, t)
		cut := 0
		for cut < len(g.ledger) && !g.ledger[cut].After(t.Add(-govLedgerWindow)) {
			cut++
		}
		g.ledger = g.ledger[cut:]
	}
	g.stats.Commits[kind]++
	if kind == SwitchUpgrade {
		g.upgradedOnce = true
		g.trialFails = 0
		if _, ok := g.degradedAt[PathTier(target)]; ok {
			// Re-entering a tier the session degraded from doubles the
			// next penalty (60/120/240 s).
			g.penalty = min(2*g.penalty, govPenaltyMax)
		}
	} else {
		if at, ok := g.degradedAt[PathTier(from)]; ok && t.Sub(at) >= govPenaltyReset {
			g.penalty = govPenaltyBase // 10 min stable resets the penalty
		}
		g.degradedAt[PathTier(from)] = t
	}
	g.nextTrial = t.Add(govTrialEvery)
	g.lastCommit = t
	g.active = target
	g.resetActive()
	return g.flush()
}

type govPending struct {
	kind         SwitchKind
	from, target tunnel.PathKind
}

func (g *Governor) resetActive() {
	g.downSkip = nil
	g.healthy, g.badRun, g.severeRT, g.haveLast = nil, 0, 0, false
	g.stallSince = time.Time{}
}

func (g *Governor) flush() []Action {
	out := g.out
	g.out = nil
	return out
}
