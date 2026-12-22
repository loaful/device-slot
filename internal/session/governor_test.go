package session

import (
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

var govT0 = time.Unix(1_000_000, 0)

func at(sec float64) time.Time { return govT0.Add(time.Duration(sec * float64(time.Second))) }

func ms(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }

// pathProfile yields one path's 1 s bin at second s.
type pathProfile func(s int) Bin

func steady(rtt time.Duration, loss float64) pathProfile {
	return func(s int) Bin { return Bin{MedianRTT: rtt, Loss: loss, LossValid: true} }
}

// govSim drives a Governor second by second with a profile per path. A
// prepared candidate comes up one second after it was started, like a
// carrier the ladder found.
type govSim struct {
	g         *Governor
	profiles  map[tunnel.PathKind]pathProfile
	stall     func(s int) time.Time // media-stall clock per second (zero: none)
	ready     int                   // second the current candidate becomes ready
	emptyCand bool                  // candidate bins resolve no echo
	picture   func(s int) (lastFrame time.Time, keySerial time.Duration)
	feed      func(s int) // replaces picture: the runner's own feed
	actions   []Action
	maxLedge  int
	sec       int
}

func newGovSim(cfg GovernorConfig, profiles map[tunnel.PathKind]pathProfile) *govSim {
	return &govSim{g: NewGovernor(cfg), profiles: profiles, ready: -1}
}

func (s *govSim) apply(acts []Action, sec int) {
	for _, a := range acts {
		s.actions = append(s.actions, a)
		if a.Kind == ActStartCandidate {
			s.ready = sec + 1
		}
		if a.Kind == ActCommit {
			// The wire exchange: acked at once on the proposed path.
			s.apply(s.g.SwitchDone(a.At, true, a.Path), sec)
		}
	}
}

// run advances the sim by n seconds from where it stopped.
func (s *govSim) run(n int) {
	for i := 0; i < n; i++ {
		s.sec++
		s.run1(s.sec)
	}
}

func (s *govSim) commits() []Action {
	var out []Action
	for _, a := range s.actions {
		if a.Kind == ActCommit {
			out = append(out, a)
		}
	}
	return out
}

func (s *govSim) count(kind ActionKind) int {
	n := 0
	for _, a := range s.actions {
		if a.Kind == kind {
			n++
		}
	}
	return n
}

func TestGovernorBadBinThresholds(t *testing.T) {
	g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN})
	cases := []struct {
		name string
		b    Bin
		bad  bool
	}{
		{"loss below 15%", Bin{Loss: 0.149, LossValid: true, MedianRTT: ms(20)}, false},
		{"loss at 15%", Bin{Loss: 0.15, LossValid: true, MedianRTT: ms(20)}, true},
		{"loss under 10 packets", Bin{Loss: 0.9, LossValid: false, MedianRTT: ms(20)}, false},
		{"rtt below 180 ms", Bin{MedianRTT: ms(179)}, false},
		{"rtt at 180 ms", Bin{MedianRTT: ms(180)}, true},
		{"2 slow inputs", Bin{MedianRTT: ms(20), Inputs: 2, InputAck: ms(400)}, false},
		{"3 inputs at 200 ms, ctl confirms", Bin{MedianRTT: ms(100), Inputs: 3, InputAck: ms(200)}, true},
		{"3 inputs at 200 ms, slow device", Bin{MedianRTT: ms(20), Inputs: 3, InputAck: ms(200)}, false},
	}
	for _, c := range cases {
		c.b.At = at(1)
		if got := g.bad(c.b); got != c.bad {
			t.Errorf("%s: bad = %v, want %v", c.name, got, c.bad)
		}
	}
	// The 2x baseline rule is floored at 100 ms.
	g.ObserveActive(Bin{At: at(1), MedianRTT: ms(40), Samples: 4})
	if g.bad(Bin{At: at(2), MedianRTT: ms(99)}) {
		t.Error("99 ms over a 40 ms baseline is bad; the rule is floored at 100 ms")
	}
	if !g.bad(Bin{At: at(2), MedianRTT: ms(100)}) {
		t.Error("100 ms over a 40 ms baseline is not bad")
	}
	g2 := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN})
	g2.ObserveActive(Bin{At: at(1), MedianRTT: ms(70), Samples: 4})
	if g2.bad(Bin{At: at(2), MedianRTT: ms(139)}) || !g2.bad(Bin{At: at(2), MedianRTT: ms(140)}) {
		t.Error("2x baseline over 70 ms is not 140 ms")
	}
	// The baseline only looks back 60 s.
	if g2.bad(Bin{At: at(62), MedianRTT: ms(140)}) {
		t.Error("a baseline older than 60 s still counts")
	}
	g3 := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN})
	g3.MediaStall(at(1))
	if g3.bad(Bin{At: at(2.7), MedianRTT: ms(20)}) || !g3.bad(Bin{At: at(2.8), MedianRTT: ms(20)}) {
		t.Error("a media stall is not bad from +1.8 s")
	}
}

func TestGovernorLossFractionClampsAndNeedsTenPackets(t *testing.T) {
	if l, ok := LossFraction(10, 5, 0, 100); !ok || l != 0 {
		t.Fatalf("decreasing PacketsLost: loss=%v valid=%v, want 0 valid", l, ok)
	}
	if _, ok := LossFraction(0, 3, 0, 9); ok {
		t.Fatal("9 packets carried a loss value")
	}
	if l, ok := LossFraction(0, 3, 0, 10); !ok || math.Abs(l-0.3) > 1e-9 {
		t.Fatalf("3/10: loss=%v valid=%v", l, ok)
	}
}

func degradeProfiles(onset, until int, loss float64, rttAdd time.Duration) map[tunnel.PathKind]pathProfile {
	return map[tunnel.PathKind]pathProfile{
		tunnel.PathDirectLAN: func(s int) Bin {
			if s >= onset && s < until {
				return Bin{MedianRTT: ms(5) + rttAdd, Loss: loss, LossValid: true}
			}
			return Bin{MedianRTT: ms(5), LossValid: true}
		},
		tunnel.PathRelay: steady(ms(110), 0),
	}
}

var leasePaths = []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathRelay}

// D1 at the governor: a step to 15/25% loss or +250 ms RTT prepares the
// candidate after 2 bad bins and commits after the 4th, <= 5 s from onset;
// 14% never prepares one.
func TestGovernorD1DegradeTiming(t *testing.T) {
	cases := []struct {
		name    string
		loss    float64
		rtt     time.Duration
		commits int
	}{
		{"below 14%", 0.14, 0, 0},
		{"at 15%", 0.15, 0, 1},
		{"above 25%", 0.25, 0, 1},
		{"+250 ms", 0, ms(250), 1},
		// Over a 5 ms baseline the 2x rule is floored at 100 ms, so it fires
		// before the 180 ms absolute rule does.
		{"+90 ms (below the 100 ms floor)", 0, ms(90), 0},
		// 125 ms is bad by the 2x rule, but relay at 110 ms is not 25 ms
		// better: the candidate is prepared and the degrade never commits.
		{"+120 ms (2x baseline rule, no 25 ms gain)", 0, ms(120), 0},
		{"+150 ms (2x baseline rule, 45 ms gain)", 0, ms(150), 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths, SiblingCapture: true},
				degradeProfiles(10, 20, c.loss, c.rtt))
			s.run(40)
			cm := s.commits()
			if len(cm) != c.commits {
				t.Fatalf("commits = %d, want %d (%+v)", len(cm), c.commits, s.actions)
			}
			if c.commits == 0 {
				if n := s.count(ActStartCandidate); n != 0 && c.rtt < ms(95) {
					t.Fatalf("a below-threshold step prepared %d candidates", n)
				}
				return
			}
			// Onset falls at the start of bin 10 (the bin ending at s=10).
			onset := at(9)
			if d := cm[0].At.Sub(onset); d > 5*time.Second || cm[0].Switch != SwitchDegrade || cm[0].Path != tunnel.PathRelay {
				t.Fatalf("degrade %+v after %v, want a relay degrade <= 5 s", cm[0], d)
			}
		})
	}
}

// Without the sibling capture, a voluntary cross-tier degrade is refused
// and counted once per episode, the candidate stays warm, and a measured
// media stall still crosses (hard recovery under the target cap).
func TestGovernorCrossTierGateRefusesOnceAndStallStillCrosses(t *testing.T) {
	s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths},
		degradeProfiles(10, 60, 0.25, 0))
	s.stall = func(sec int) time.Time {
		if sec >= 30 {
			return at(29)
		}
		return time.Time{}
	}
	s.run(29)
	st := s.g.Stats()
	if st.Suppressed[SuppressCrossTier] != 1 || len(s.commits()) != 0 {
		t.Fatalf("gate closed: suppressed=%v commits=%d, want 1 refusal and 0 commits", st.Suppressed, len(s.commits()))
	}
	if s.count(ActStartCandidate) != 1 {
		t.Fatalf("the refused candidate was redialed: %d starts", s.count(ActStartCandidate))
	}
	if c, _ := s.g.Candidate(); c != tunnel.PathRelay {
		t.Fatalf("the refused candidate was not kept warm (candidate %q)", c)
	}
	s.run(4)
	if cm := s.commits(); len(cm) != 1 || cm[0].Switch != SwitchStall {
		t.Fatalf("stall at 29 s: commits = %+v, want one stall recovery", cm)
	}
	if s.g.Stats().Suppressed[SuppressCrossTier] != 1 {
		t.Fatal("the refusal was recounted")
	}
}

func TestGovernorStallCommitsAtSevere(t *testing.T) {
	// D2 at the governor: the picture stalls at onset (last complete frame)
	// while bins look healthy; the candidate starts by +1.8 s and the stall
	// commit lands at +3.8 s even with the capture gate closed.
	g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths})
	onset := at(10)
	var started, committed time.Time
	for step := 0; step <= 60; step++ {
		now := onset.Add(time.Duration(step) * 100 * time.Millisecond)
		g.MediaStall(onset)
		acts := g.Tick(now)
		for _, a := range acts {
			switch a.Kind {
			case ActStartCandidate:
				started = now
				acts = append(acts, g.CandidateReady(now, a.Path)...)
			case ActCommit:
				if a.Switch != SwitchStall {
					t.Fatalf("commit kind %q, want stall", a.Switch)
				}
				committed = now
			case ActSuppressed:
				t.Fatalf("a stall recovery was suppressed: %+v", a)
			}
		}
		if !committed.IsZero() {
			break
		}
	}
	if started.IsZero() || started.Sub(onset) > 1850*time.Millisecond || started.Sub(onset) < 1750*time.Millisecond {
		t.Fatalf("candidate started at onset+%v, want +1.8 s", started.Sub(onset))
	}
	if committed.IsZero() || committed.Sub(onset) > 3850*time.Millisecond {
		t.Fatalf("stall commit at onset+%v, want +3.8 s", committed.Sub(onset))
	}
	if g.LedgerCount(committed) != 0 {
		t.Fatal("a stall commit entered the ledger")
	}
}

func TestGovernorSevereLossSkipsTheComparativeGate(t *testing.T) {
	profiles := degradeProfiles(10, 40, 0.6, 0)
	profiles[tunnel.PathRelay] = steady(ms(170), 0.55) // never "healthy" vs the incumbent's RTT
	s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths, SiblingCapture: true}, profiles)
	s.run(20)
	cm := s.commits()
	if len(cm) != 1 || cm[0].Switch != SwitchSevere {
		t.Fatalf("commits = %+v, want one severe", cm)
	}
	if s.maxLedge != 0 {
		t.Fatal("a severe commit entered the ledger")
	}
}

func TestGovernorLedgerAndCooldown(t *testing.T) {
	g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathTurnUDP, tunnel.PathRelay}, SiblingCapture: true})
	force := func(sec float64, kind SwitchKind, to tunnel.PathKind) []Action {
		g.cand, g.candKind, g.candReady = to, kind, true
		g.commit(at(sec), kind)
		out := g.flush()
		if len(out) > 0 && out[0].Kind == ActCommit {
			g.SwitchDone(at(sec), true, to)
		}
		return out
	}
	if a := force(10, SwitchDegrade, tunnel.PathTurnUDP); a[0].Kind != ActCommit {
		t.Fatalf("first: %+v", a)
	}
	if a := force(20, SwitchDegrade, tunnel.PathRelay); a[0].Kind != ActSuppressed || a[0].Reason != SuppressCooldown {
		t.Fatalf("within 20 s: %+v, want cooldown", a)
	}
	if a := force(31, SwitchDegrade, tunnel.PathRelay); a[0].Kind != ActCommit {
		t.Fatalf("second: %+v", a)
	}
	if a := force(100, SwitchUpgrade, tunnel.PathTurnUDP); a[0].Kind != ActSuppressed || a[0].Reason != SuppressLedger {
		t.Fatalf("third in 600 s: %+v, want ledger", a)
	}
	// Severe and stall commits are exempt.
	if a := force(101, SwitchStall, tunnel.PathTurnUDP); a[0].Kind != ActCommit {
		t.Fatalf("stall under a full ledger: %+v", a)
	}
	// (t-600, t]: the first commit at 10 leaves the window at 610.
	if n := g.LedgerCount(at(609.9)); n != 2 {
		t.Fatalf("ledger at 609.9 = %d, want 2", n)
	}
	if n := g.LedgerCount(at(610)); n != 1 {
		t.Fatalf("ledger at 610 = %d, want 1 (exact window)", n)
	}
	if a := force(611, SwitchDegrade, tunnel.PathRelay); a[0].Kind != ActCommit {
		t.Fatalf("after the window: %+v", a)
	}
}

func upgradeSim(relay, direct time.Duration, siblings bool) *govSim {
	return newGovSim(GovernorConfig{Active: tunnel.PathRelay, Paths: leasePaths, SiblingCapture: siblings},
		map[tunnel.PathKind]pathProfile{
			tunnel.PathRelay:     steady(relay, 0),
			tunnel.PathDirectLAN: steady(direct, 0),
		})
}

// U1 at the governor: UDP opens at t=20 s; the first trial runs at once
// and qualifies after 3 paired bins; a 110 -> 90 ms gain does not qualify.
func TestGovernorU1UpgradeQualification(t *testing.T) {
	s := upgradeSim(ms(110), ms(40), true)
	s.run(19)
	s.apply(s.g.ICEReady(at(20)), 20)
	s.run(11)
	cm := s.commits()
	if len(cm) != 1 || cm[0].Switch != SwitchUpgrade || cm[0].Path != tunnel.PathDirectLAN {
		t.Fatalf("commits = %+v, want one upgrade to direct_lan", cm)
	}
	if d := cm[0].At.Sub(at(20)); d > 5*time.Second {
		t.Fatalf("upgrade %v after ICE, want 1 s setup + 3 bins", d)
	}

	weak := upgradeSim(ms(110), ms(90), true)
	weak.apply(weak.g.ICEReady(at(0)), 0)
	weak.run(200)
	if len(weak.commits()) != 0 {
		t.Fatalf("110 -> 90 ms qualified: %+v", weak.commits())
	}
	st := weak.g.Stats()
	// Trials at 1, then 15 s, 15 s, then 30 s, 30 s, then 120 s apart.
	if st.Trials < 4 || st.Trials > 6 || st.TrialFails != st.Trials-boolInt(weak.g.cand != "") {
		t.Fatalf("trial backoff: %+v", st)
	}

	// A relay slow enough to count as bad has no lower path to prepare: it
	// is the one that needs the upgrade most.
	slow := upgradeSim(ms(400), ms(40), false)
	slow.run(5)
	slow.apply(slow.g.ICEReady(at(5)), 5)
	slow.run(10)
	if cm := slow.commits(); len(cm) != 1 || cm[0].Switch != SwitchUpgrade {
		t.Fatalf("a 400 ms relay: commits = %+v, want the upgrade", cm)
	}

	// The capture gate holds degrades only.
	closed := upgradeSim(ms(110), ms(40), false)
	closed.apply(closed.g.ICEReady(at(0)), 0)
	closed.run(10)
	if cm := closed.commits(); len(cm) != 1 || cm[0].Path != tunnel.PathDirectLAN {
		t.Fatalf("gate closed: commits = %+v, want the upgrade", cm)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// run1 runs second sec the way the runner does: both bins of the second,
// then one evaluation (Governor.Observe).
func (s *govSim) run1(sec int) {
	s.sec = sec
	t := at(float64(sec))
	if s.stall != nil {
		s.g.MediaStall(s.stall(sec))
	}
	if s.feed != nil {
		s.feed(sec)
	} else if s.picture != nil {
		s.g.Picture(s.picture(sec))
	}
	active := s.profiles[s.g.Active()](sec)
	active.At = t
	if active.Samples == 0 {
		active.Samples = 4 // four resolved echoes per second
	}
	var cb *Bin
	if cand, _ := s.g.Candidate(); cand != "" {
		if sec >= s.ready && !s.g.candReady {
			s.apply(s.g.CandidateReady(t, cand), sec)
		}
		if cand, _ := s.g.Candidate(); cand != "" && s.g.candReady {
			c := s.profiles[cand](sec)
			c.At = t
			if c.Samples == 0 && !s.emptyCand {
				c.Samples = 4
			}
			cb = &c
		}
	}
	s.apply(s.g.Observe(active, cb), sec)
	if n := s.g.LedgerCount(t); n > s.maxLedge {
		s.maxLedge = n
	}
}

func TestGovernorUrbanFastLane(t *testing.T) {
	// 22 ms direct_p2p -> 1.5 ms direct_lan: 1.5/22 = 7% and 20.5 ms gain
	// fail the general 25 ms gate; the fast lane qualifies it (same tier).
	s := newGovSim(GovernorConfig{Active: tunnel.PathDirectP2P, Paths: []tunnel.PathKind{tunnel.PathDirectP2P, tunnel.PathDirectLAN, tunnel.PathRelay}},
		map[tunnel.PathKind]pathProfile{
			tunnel.PathDirectP2P: steady(ms(22), 0),
			tunnel.PathDirectLAN: steady(ms(1.5), 0),
		})
	s.apply(s.g.ICEReady(at(0)), 0)
	s.run(10)
	cm := s.commits()
	if len(cm) != 1 || cm[0].Path != tunnel.PathDirectLAN {
		t.Fatalf("urban: commits = %+v", cm)
	}
}

func TestGovernorPostDegradeRequalification(t *testing.T) {
	// Degrade at ~13 s; the direct path recovers at 20 s. No trial into the
	// direct tier before the 60 s penalty, and the trial needs a 60 s clean
	// span plus 3 qualifying bins before it commits.
	profiles := degradeProfiles(10, 20, 0.3, 0)
	s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths, SiblingCapture: true}, profiles)
	s.apply(s.g.ICEReady(at(0)), 0)
	s.run(300)
	cm := s.commits()
	if len(cm) != 2 || cm[0].Switch != SwitchDegrade || cm[1].Switch != SwitchUpgrade {
		t.Fatalf("commits = %+v, want degrade then upgrade", cm)
	}
	if d := cm[1].At.Sub(cm[0].At); d < 120*time.Second {
		t.Fatalf("re-upgrade %v after the degrade, want >= 60 s penalty + 60 s clean span", d)
	}
}

// P1a: sine jitter 38-95 ms + 2% loss for 600 s never switches.
func TestGovernorP1aJitterNeverSwitches(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	s := newGovSim(GovernorConfig{Active: tunnel.PathDirectP2P, Paths: []tunnel.PathKind{tunnel.PathDirectP2P, tunnel.PathRelay}, SiblingCapture: true},
		map[tunnel.PathKind]pathProfile{
			tunnel.PathDirectP2P: func(sec int) Bin {
				rtt := 66.5 + 28.5*math.Sin(2*math.Pi*float64(sec)/20)
				loss := 0.02 + (rng.Float64()-0.5)*0.02
				return Bin{MedianRTT: ms(rtt), Loss: loss, LossValid: true}
			},
			tunnel.PathRelay: steady(ms(110), 0),
		})
	s.run(600)
	if len(s.commits()) != 0 || s.count(ActStartCandidate) != 0 {
		t.Fatalf("P1a: %d commits, %d candidates", len(s.commits()), s.count(ActStartCandidate))
	}
}

// P1b: 40 s clean / 8 s 20% loss, and 0/30% loss every 5 s, for 600 s:
// <= 2 non-outage commits in any 600 s window, with exact counts.
func TestGovernorP1bFlappingStaysInTheLedger(t *testing.T) {
	cases := []struct {
		name              string
		lossy             func(sec int) bool
		loss              float64
		commits, suppress int
		siblings          bool
		// noOps counts degrade candidates dropped because the path
		// recovered: with the gate closed each 8 s episode is refused
		// once and its candidate dropped when the loss ends.
		noOps int
	}{
		{"40/8 gate open", func(s int) bool { return s%48 >= 40 }, 0.20, 1, 0, true, 0},
		{"0/30 every 5 s gate open", func(s int) bool { return (s/5)%2 == 1 }, 0.30, 1, 0, true, 0},
		{"40/8 gate closed", func(s int) bool { return s%48 >= 40 }, 0.20, 0, 12, false, 12},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths, SiblingCapture: c.siblings},
				map[tunnel.PathKind]pathProfile{
					tunnel.PathDirectLAN: func(sec int) Bin {
						if c.lossy(sec) {
							return Bin{MedianRTT: ms(5), Loss: c.loss, LossValid: true}
						}
						return Bin{MedianRTT: ms(5), LossValid: true}
					},
					tunnel.PathRelay: steady(ms(110), 0),
				})
			s.apply(s.g.ICEReady(at(0)), 0)
			s.run(600)
			st := s.g.Stats()
			t.Logf("%s: commits=%v suppressed=%v trials=%d fails=%d noops=%d maxLedger=%d",
				c.name, st.Commits, st.Suppressed, st.Trials, st.TrialFails, st.NoOps, s.maxLedge)
			if s.maxLedge > 2 {
				t.Fatalf("ledger reached %d in a 600 s window", s.maxLedge)
			}
			if len(s.commits()) != c.commits || st.Suppressed[SuppressCrossTier] != c.suppress {
				t.Fatalf("commits=%d suppressed=%v, want %d and %d cross-tier", len(s.commits()), st.Suppressed, c.commits, c.suppress)
			}
			if st.NoOps != c.noOps {
				t.Fatalf("no-ops = %d, want %d", st.NoOps, c.noOps)
			}
		})
	}
}

// The stall clock starts at the last complete frame when frames are owed,
// or when the carrier went quiet while video flowed (screen_tx lost with
// the frames); an idle screen with live echoes is not a stall.
func TestStallSince(t *testing.T) {
	t0 := time.Unix(1000, 0)
	frame := t0
	cases := []struct {
		name     string
		now      time.Time
		owed     bool
		lastEcho time.Time
		want     time.Time
	}{
		{"owed", t0.Add(2 * time.Second), true, t0.Add(2 * time.Second), frame},
		{"idle screen, echoes live", t0.Add(5 * time.Second), false, t0.Add(5 * time.Second), time.Time{}},
		{"quiet carrier while video flowed", t0.Add(2 * time.Second), false, t0.Add(200 * time.Millisecond), frame},
		{"quiet only briefly", t0.Add(500 * time.Millisecond), false, t0.Add(100 * time.Millisecond), time.Time{}},
		{"quiet long after the screen idled", t0.Add(10 * time.Second), false, t0.Add(5 * time.Second), time.Time{}},
	}
	for _, c := range cases {
		if got := stallSince(c.now, frame, c.owed, c.lastEcho); !got.Equal(c.want) {
			t.Errorf("%s: stall since %v, want %v", c.name, got, c.want)
		}
	}
	if got := stallSince(t0, time.Time{}, true, t0); !got.IsZero() {
		t.Errorf("no frame yet: %v, want zero", got)
	}
}

// The ledger charges a switch only at its CommitAck (codex S3-2): a
// refused Commit costs no ledger entry, cooldown or commit count, and an
// Ack delayed across the window edge is charged at the crossing, so no
// trailing 600 s window ever holds three actual crossings.
func TestGovernorLedgerChargesOnlyAcknowledgedCrossings(t *testing.T) {
	newG := func() *Governor {
		return NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathTurnUDP, tunnel.PathRelay}, SiblingCapture: true})
	}
	decide := func(g *Governor, sec float64, kind SwitchKind, to tunnel.PathKind) Action {
		g.cand, g.candKind, g.candReady = to, kind, true
		g.commit(at(sec), kind)
		out := g.flush()
		if len(out) == 0 {
			t.Fatalf("no decision at %v", sec)
		}
		return out[0]
	}
	g := newG()
	if a := decide(g, 10, SwitchDegrade, tunnel.PathTurnUDP); a.Kind != ActCommit {
		t.Fatalf("first: %+v", a)
	}
	if !g.SwitchPending() {
		t.Fatal("a decided commit is not pending")
	}
	g.SwitchDone(at(11), false, "")
	if n := g.LedgerCount(at(11)); n != 0 || g.Stats().Commits[SwitchDegrade] != 0 || g.Active() != tunnel.PathDirectLAN {
		t.Fatalf("a refused Commit was charged: ledger %d, commits %d, active %s", n, g.Stats().Commits[SwitchDegrade], g.Active())
	}
	if a := decide(g, 12, SwitchDegrade, tunnel.PathTurnUDP); a.Kind != ActCommit {
		t.Fatalf("after a refused Commit: %+v, want commit (no cooldown)", a)
	}

	g = newG()
	for _, c := range []struct {
		decide, ack float64
		to          tunnel.PathKind
		kind        SwitchKind
	}{{0, 2, tunnel.PathTurnUDP, SwitchDegrade}, {200, 201, tunnel.PathDirectLAN, SwitchUpgrade}} {
		if a := decide(g, c.decide, c.kind, c.to); a.Kind != ActCommit {
			t.Fatalf("decision at %v: %+v", c.decide, a)
		}
		g.SwitchDone(at(c.ack), true, c.to)
	}
	// At 600 the crossing at 2 is still inside (0, 600]: a third commit
	// would put three crossings in (1, 601].
	if a := decide(g, 600, SwitchDegrade, tunnel.PathTurnUDP); a.Kind != ActSuppressed || a.Reason != SuppressLedger {
		t.Fatalf("decision at 600 with acks at 2 and 201: %+v, want ledger", a)
	}
	if n := g.LedgerCount(at(601)); n != 2 {
		t.Fatalf("ledger at 601 = %d, want 2", n)
	}
}

// A candidate whose bins resolved no echo never qualifies an upgrade: an
// empty bin is not a 0 ms bin (codex S3-3).
func TestGovernorEmptyCandidateBinsNeverQualify(t *testing.T) {
	s := upgradeSim(ms(110), ms(10), true)
	s.emptyCand = true
	s.apply(s.g.ICEReady(at(0)), 0)
	s.run(40)
	if n := len(s.commits()); n != 0 {
		t.Fatalf("%d commits on empty candidate bins: %+v", n, s.commits())
	}
	if s.count(ActStartCandidate) == 0 {
		t.Fatal("no upgrade trial ran")
	}
}

// The commit is decided on the candidate's bin of the same second: a
// candidate that worsens in the commit second is not committed. A media
// stall warms the candidate before the 4th bad bin and clears, so the
// earlier order (active bin, decision, then candidate bin) committed on
// the previous second's comparison.
func TestGovernorDegradeDecidesOnTheSameSecondCandidateBin(t *testing.T) {
	g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathRelay}, SiblingCapture: true})
	bad := func(sec float64) Bin {
		return Bin{At: at(sec), MedianRTT: ms(5), Loss: 0.3, LossValid: true, Samples: 4}
	}
	good := func(sec float64) *Bin { return &Bin{At: at(sec), MedianRTT: ms(40), Samples: 4} }
	var acts []Action
	acts = append(acts, g.Observe(bad(1), nil)...)
	g.MediaStall(at(0))
	acts = append(acts, g.Tick(at(1.9))...) // stall warn: the candidate starts
	if c, _ := g.Candidate(); c == "" {
		t.Fatal("no candidate on the stall warning")
	}
	acts = append(acts, g.CandidateReady(at(1.95), tunnel.PathRelay)...)
	acts = append(acts, g.Observe(bad(2), good(2))...)
	acts = append(acts, g.Observe(bad(3), good(3))...)
	g.MediaStall(time.Time{}) // frames resume at 3.5 s
	worse := &Bin{At: at(4), MedianRTT: ms(400), Misses: 2, Samples: 4}
	acts = append(acts, g.Observe(bad(4), worse)...) // the 4th bad bin
	for _, a := range acts {
		if a.Kind == ActCommit {
			t.Fatalf("committed at %v on the previous second's candidate bin", a.At.Sub(govT0))
		}
	}
}

// Degrade order direct -> TURN -> relay (spec §9, codex S3-4): the first
// degrade candidate below direct is TURN; a TURN candidate that fails
// (no owner TURN) or never qualifies hands over to relay at once, and the
// skipped tier returns in the next episode.
func TestGovernorDegradeStepsThroughTURNToRelay(t *testing.T) {
	paths := []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathTurnUDP, tunnel.PathRelay}
	bad := func(sec float64) Bin {
		return Bin{At: at(sec), MedianRTT: ms(5), Loss: 0.3, LossValid: true, Samples: 4}
	}
	starts := func(acts []Action) []tunnel.PathKind {
		var out []tunnel.PathKind
		for _, a := range acts {
			if a.Kind == ActStartCandidate {
				out = append(out, a.Path)
			}
		}
		return out
	}
	t.Run("failed", func(t *testing.T) {
		g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: paths, SiblingCapture: true})
		var acts []Action
		for sec := 1; sec <= 2; sec++ {
			acts = append(acts, g.Observe(bad(float64(sec)), nil)...)
		}
		if s := starts(acts); len(s) != 1 || s[0] != tunnel.PathTurnUDP {
			t.Fatalf("first degrade candidates = %v, want [turn_udp]", s)
		}
		next := g.CandidateFailed(at(2.2), tunnel.PathTurnUDP)
		if s := starts(next); len(s) != 1 || s[0] != tunnel.PathRelay {
			t.Fatalf("after the TURN candidate failed: %v, want [relay] at once", s)
		}
		// The episode ends (a clean bin), and the next one tries TURN again.
		g.CandidateReady(at(2.5), tunnel.PathRelay)
		g.Observe(Bin{At: at(3), MedianRTT: ms(5), LossValid: true, Samples: 4}, nil)
		var again []Action
		for sec := 4; sec <= 5; sec++ {
			again = append(again, g.Observe(bad(float64(sec)), nil)...)
		}
		if s := starts(again); len(s) != 1 || s[0] != tunnel.PathTurnUDP {
			t.Fatalf("next episode candidates = %v, want [turn_udp]", s)
		}
	})
	// Both lower tiers fail: no degrade candidate is left, so only a
	// healthy incumbent can end the episode, and the next episode must try
	// both again (codex S3-4).
	t.Run("both-failed", func(t *testing.T) {
		g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: paths, SiblingCapture: true})
		for sec := 1; sec <= 2; sec++ {
			g.Observe(bad(float64(sec)), nil)
		}
		g.CandidateFailed(at(2.2), tunnel.PathTurnUDP)
		if s := starts(g.CandidateFailed(at(2.4), tunnel.PathRelay)); len(s) != 0 {
			t.Fatalf("after both tiers failed: %v, want none left", s)
		}
		g.Observe(Bin{At: at(3), MedianRTT: ms(5), LossValid: true, Samples: 4}, nil)
		var again []Action
		for sec := 4; sec <= 5; sec++ {
			again = append(again, g.Observe(bad(float64(sec)), nil)...)
		}
		if s := starts(again); len(s) != 1 || s[0] != tunnel.PathTurnUDP {
			t.Fatalf("next episode candidates = %v, want [turn_udp]", s)
		}
	})
	t.Run("unqualified", func(t *testing.T) {
		g := NewGovernor(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: paths, SiblingCapture: true})
		var acts []Action
		for sec := 1; sec <= 2; sec++ {
			acts = append(acts, g.Observe(bad(float64(sec)), nil)...)
		}
		acts = append(acts, g.CandidateReady(at(2.5), tunnel.PathTurnUDP)...)
		lossy := func(sec float64) *Bin {
			return &Bin{At: at(sec), MedianRTT: ms(5), Loss: 0.3, LossValid: true, Samples: 4}
		}
		for sec := 3; sec <= 5; sec++ {
			acts = append(acts, g.Observe(bad(float64(sec)), lossy(float64(sec)))...)
		}
		if s := starts(acts); len(s) != 2 || s[0] != tunnel.PathTurnUDP || s[1] != tunnel.PathRelay {
			t.Fatalf("candidates = %v, want [turn_udp relay] (TURN shares the lossy path)", s)
		}
		for _, a := range acts {
			if a.Kind == ActCommit {
				t.Fatalf("committed the unqualified candidate: %+v", a)
			}
		}
	})
}

// Upgrade trials run on every improvable tier (codex S3-5): a lease that
// activated on TURN trials direct on the periodic schedule without any
// ICEReady, and a lease that degraded from direct to relay trials direct
// again once the post-degrade penalty passed.
func TestGovernorTrialsRunOnEveryImprovableTier(t *testing.T) {
	firstTrial := func(s *govSim, after int) (int, tunnel.PathKind) {
		for _, a := range s.actions {
			if a.Kind == ActStartCandidate && a.Switch == SwitchUpgrade && !a.At.Before(at(float64(after))) {
				return int(a.At.Sub(govT0) / time.Second), a.Path
			}
		}
		return -1, ""
	}
	t.Run("initial-turn", func(t *testing.T) {
		s := newGovSim(GovernorConfig{Active: tunnel.PathTurnUDP, Paths: []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathTurnUDP, tunnel.PathRelay}, SiblingCapture: true},
			map[tunnel.PathKind]pathProfile{tunnel.PathTurnUDP: steady(ms(60), 0), tunnel.PathDirectLAN: steady(ms(60), 0)})
		s.run(40)
		if sec, p := firstTrial(s, 0); sec < 0 || sec > 17 || p != tunnel.PathDirectLAN {
			t.Fatalf("first trial from TURN at %ds to %q, want direct_lan within the 15 s schedule", sec, p)
		}
	})
	t.Run("after-degrade", func(t *testing.T) {
		healthy := steady(ms(10), 0)
		s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathRelay}, SiblingCapture: true},
			map[tunnel.PathKind]pathProfile{
				tunnel.PathDirectLAN: func(sec int) Bin {
					if sec <= 10 {
						return Bin{MedianRTT: ms(10), Loss: 0.3, LossValid: true}
					}
					return healthy(sec)
				},
				tunnel.PathRelay: steady(ms(80), 0),
			})
		s.run(150)
		if c := s.commits(); len(c) == 0 || c[0].Path != tunnel.PathRelay {
			t.Fatalf("commits = %+v, want a degrade to relay first", c)
		}
		if sec, p := firstTrial(s, 0); sec < 0 || p != tunnel.PathDirectLAN {
			t.Fatalf("no direct trial after the degrade (first %ds %q)", sec, p)
		}
	})
}

// The severe RTT reads QUIC's smoothed RTT (spec §9: srtt >= 1 s for
// 2 s): echoes the ctl lane answers under the miss bound cannot hide a
// sustained 1 s path RTT (codex S3-6).
func TestGovernorSevereRTTReadsTheSmoothedRTT(t *testing.T) {
	slow := func(sec int) Bin {
		if sec < 10 {
			return Bin{MedianRTT: ms(10), LossValid: true}
		}
		return Bin{MedianRTT: ms(300), SRTT: ms(1100), LossValid: true}
	}
	s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths, SiblingCapture: true},
		map[tunnel.PathKind]pathProfile{tunnel.PathDirectLAN: slow, tunnel.PathRelay: steady(ms(250), 0)})
	s.run(16)
	cm := s.commits()
	if len(cm) != 1 || cm[0].Switch != SwitchSevere {
		t.Fatalf("commits = %+v, want one severe (srtt 1.1 s; relay is no comparative gain)", cm)
	}
}

// The input arm (spec §9): >= 3 discrete inputs with a >= 200 ms median
// executed ack make a bad bin only while the ctl echoes confirm the
// network carries the delay; a slow device on a healthy path never
// degrades (codex S3-6).
func TestGovernorInputArmNeedsCtlCorroboration(t *testing.T) {
	run := func(echo time.Duration) *govSim {
		p := func(sec int) Bin {
			if sec < 10 {
				return Bin{MedianRTT: ms(80), LossValid: true}
			}
			return Bin{MedianRTT: echo, LossValid: true, InputAck: ms(260), Inputs: 5}
		}
		s := newGovSim(GovernorConfig{Active: tunnel.PathDirectLAN, Paths: leasePaths, SiblingCapture: true},
			map[tunnel.PathKind]pathProfile{tunnel.PathDirectLAN: p, tunnel.PathRelay: steady(ms(40), 0)})
		s.run(20)
		return s
	}
	if s := run(ms(85)); s.count(ActStartCandidate) != 0 {
		t.Fatalf("slow device on a healthy path: %d candidates, want 0", s.count(ActStartCandidate))
	}
	// 140 ms echoes on an 80 ms baseline: under every RTT arm (180 ms,
	// 2x baseline), so only the corroborated input arm makes the bins bad.
	if s := run(ms(140)); s.count(ActStartCandidate) == 0 {
		t.Fatal("network-delayed inputs: no degrade candidate")
	}
}
