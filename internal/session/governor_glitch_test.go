package session

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// sameTier is the relay-cap tier: a TURN <-> relay cut needs no sibling
// capture, so only the glitch budget can hold it (spec §12).
var sameTier = []tunnel.PathKind{tunnel.PathTurnUDP, tunnel.PathRelay}

var directTier = []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathRelay}

// livePicture is a 60 fps picture whose last frame is age old at every
// evaluation, and whose last keyframe serialized for keySerial.
func livePicture(age, keySerial func(s int) time.Duration) func(s int) (time.Time, time.Duration) {
	return func(s int) (time.Time, time.Duration) {
		return at(float64(s)).Add(-age(s)), keySerial(s)
	}
}

func constDur(d time.Duration) func(int) time.Duration { return func(int) time.Duration { return d } }

// Each term of last frame age + cut processing + candidate RTT + IDR
// serialization + present can push a cut past 250 ms on its own, and an
// unknown term defers rather than reading as zero.
func TestGlitchBudgetPrediction(t *testing.T) {
	now := at(100)
	cases := []struct {
		name      string
		age       time.Duration
		noFrame   bool
		keySerial time.Duration
		candRTT   time.Duration
		known     bool
	}{
		{"within", ms(10), false, ms(60), ms(40), true},
		{"frame age", ms(120), false, ms(60), ms(40), true},
		{"candidate rtt", ms(10), false, ms(60), ms(150), true},
		{"idr serialization 200 KiB at 1 Mbps", ms(10), false, ms(1600), ms(40), true},
		{"no keyframe observed", ms(10), false, 0, ms(40), false},
		{"no candidate rtt", ms(10), false, ms(60), 0, false},
		{"no frame", 0, true, ms(60), ms(40), false},
	}
	for _, c := range cases {
		g := NewGovernor(GovernorConfig{Active: tunnel.PathRelay, Paths: sameTier})
		lf := now.Add(-c.age)
		if c.noFrame {
			lf = time.Time{}
		}
		g.Picture(lf, c.keySerial)
		g.candRTT = c.candRTT
		got, known := g.PredictGlitch(now)
		want := time.Duration(0)
		if c.known {
			want = c.age + GlitchCutProcessing + c.candRTT + c.keySerial + GlitchPresent
		}
		if known != c.known || got != want {
			t.Errorf("%s: PredictGlitch = %v, %t; want %v, %t", c.name, got, known, want, c.known)
		}
		if c.known && (got <= GlitchBudget) != (c.name == "within") {
			t.Errorf("%s: %v against the %v budget", c.name, got, GlitchBudget)
		}
	}
}

// An upgrade waits only govUpgradeWait for a cut within the budget. A real
// phone sends one keyframe per capture and no frame of a still picture, so
// a term can stay unknown or over the budget for the whole lease.
func TestGlitchBudgetHoldsAnUpgradeOnlyBriefly(t *testing.T) {
	for name, picture := range map[string]func(int) (time.Time, time.Duration){
		"no keyframe observed": livePicture(constDur(ms(10)), constDur(0)),
		"still picture":        func(int) (time.Time, time.Duration) { return at(0), ms(60) },
		"slow keyframe":        livePicture(constDur(ms(10)), constDur(ms(1600))),
	} {
		t.Run(name, func(t *testing.T) {
			s := newGovSim(GovernorConfig{Active: tunnel.PathRelay, Paths: directTier}, map[tunnel.PathKind]pathProfile{
				tunnel.PathRelay:     steady(ms(400), 0),
				tunnel.PathDirectLAN: steady(ms(5), 0),
			})
			s.picture = picture
			s.apply(s.g.ICEReady(at(0)), 0)
			s.run(20)
			cm := s.commits()
			if len(cm) != 1 || cm[0].Switch != SwitchUpgrade {
				t.Fatalf("commits = %+v, want one upgrade", cm)
			}
			var deferred time.Time
			for _, a := range s.actions {
				if a.Kind == ActSuppressed && a.Reason == SuppressGlitchBudget {
					deferred = a.At
				}
			}
			if d := cm[0].At.Sub(deferred); deferred.IsZero() || d < govUpgradeWait || d > govUpgradeWait+time.Second {
				t.Fatalf("deferred at %v, committed at %v, want %v apart", deferred, cm[0].At, govUpgradeWait)
			}
		})
	}
}

// A same-tier relay -> TURN upgrade whose IDR serializes for 1.6 s (B2: a
// 200 KiB IDR at 1 Mbps) is deferred, counted once while the candidate
// stays warm, and commits once the budget is met.
func TestGlitchBudgetDefersAnUpgradeUntilMet(t *testing.T) {
	s := newGovSim(GovernorConfig{Active: tunnel.PathRelay, Paths: sameTier}, map[tunnel.PathKind]pathProfile{
		tunnel.PathRelay:   steady(ms(110), 0),
		tunnel.PathTurnUDP: steady(ms(40), 0),
	})
	const fast = 6 // the bottleneck clears at second 6, within the wait
	s.picture = livePicture(constDur(ms(10)), func(sec int) time.Duration {
		if sec < fast {
			return ms(1600)
		}
		return ms(60)
	})
	s.apply(s.g.ICEReady(at(0)), 0)
	s.run(fast - 1)
	if n := len(s.commits()); n != 0 {
		t.Fatalf("committed %d cuts over a 1.6 s IDR serialization", n)
	}
	st := s.g.Stats()
	if st.Suppressed[SuppressGlitchBudget] != 1 {
		t.Fatalf("glitch deferrals = %d, want 1 (counted once per candidate)", st.Suppressed[SuppressGlitchBudget])
	}
	if cand, kind := s.g.Candidate(); cand != tunnel.PathTurnUDP || kind != SwitchUpgrade {
		t.Fatalf("candidate %q %q, want the TURN upgrade kept warm", cand, kind)
	}
	var def Action
	for _, a := range s.actions {
		if a.Kind == ActSuppressed {
			def = a
		}
	}
	if want := ms(10) + GlitchCutProcessing + ms(40) + ms(1600) + GlitchPresent; def.Reason != SuppressGlitchBudget || def.Glitch != want {
		t.Fatalf("deferral = %+v, want glitch_budget predicting %v", def, want)
	}
	s.run(2)
	cm := s.commits()
	if len(cm) != 1 || cm[0].Switch != SwitchUpgrade || cm[0].Path != tunnel.PathTurnUDP {
		t.Fatalf("commits = %+v, want the deferred upgrade once the budget is met", cm)
	}
	if cm[0].Glitch <= 0 || cm[0].Glitch > GlitchBudget {
		t.Fatalf("committed with a predicted glitch of %v", cm[0].Glitch)
	}
	if st := s.g.Stats(); st.Suppressed[SuppressGlitchBudget] != 1 || s.g.LedgerCount(cm[0].At) != 1 {
		t.Fatalf("after the commit: deferrals %d, ledger %d; want 1 and 1 (a deferral charges nothing)",
			st.Suppressed[SuppressGlitchBudget], s.g.LedgerCount(cm[0].At))
	}
}

// A same-tier TURN -> relay degrade with a stale picture is deferred and
// counted once across the episode; a measured media stall is exempt and
// crosses as SwitchStall; with no screen no budget applies.
func TestGlitchBudgetDegradeDeferredAndStallExempt(t *testing.T) {
	profiles := func() map[tunnel.PathKind]pathProfile {
		return map[tunnel.PathKind]pathProfile{
			tunnel.PathTurnUDP: func(sec int) Bin {
				if sec >= 10 {
					return Bin{MedianRTT: ms(60), Loss: 0.3, LossValid: true}
				}
				return Bin{MedianRTT: ms(60), LossValid: true}
			},
			tunnel.PathRelay: steady(ms(110), 0),
		}
	}
	slow := newGovSim(GovernorConfig{Active: tunnel.PathTurnUDP, Paths: sameTier}, profiles())
	slow.picture = livePicture(constDur(ms(20)), constDur(ms(400)))
	slow.run(30)
	if n := len(slow.commits()); n != 0 {
		t.Fatalf("degrade committed %d times past the budget", n)
	}
	if st := slow.g.Stats(); st.Suppressed[SuppressGlitchBudget] != 1 {
		t.Fatalf("degrade deferrals = %d over 20 bad seconds, want 1", st.Suppressed[SuppressGlitchBudget])
	}

	none := newGovSim(GovernorConfig{Active: tunnel.PathTurnUDP, Paths: sameTier}, profiles())
	none.run(30)
	if cm := none.commits(); len(cm) != 1 || cm[0].Switch != SwitchDegrade || cm[0].Glitch != 0 {
		t.Fatalf("no screen: commits = %+v, want one unbudgeted degrade", cm)
	}

	// The picture stalls at onset: the stall commit crosses whatever the
	// prediction says.
	g := NewGovernor(GovernorConfig{Active: tunnel.PathTurnUDP, Paths: sameTier})
	onset := at(10)
	var stall *Action
	for step := 0; step <= 60 && stall == nil; step++ {
		now := onset.Add(time.Duration(step) * 100 * time.Millisecond)
		g.MediaStall(onset)
		g.Picture(onset, ms(1600))
		acts := g.Tick(now)
		for i := 0; i < len(acts); i++ {
			a := acts[i]
			switch a.Kind {
			case ActStartCandidate:
				acts = append(acts, g.CandidateReady(now, a.Path)...)
			case ActSuppressed:
				t.Fatalf("a stall recovery was deferred: %+v", a)
			case ActCommit:
				stall = &a
			}
		}
	}
	if stall == nil || stall.Switch != SwitchStall || stall.Glitch != 0 {
		t.Fatalf("stall commit = %+v, want an exempt SwitchStall", stall)
	}

	// A dead carrier recovers without the budget.
	g.SwitchDone(stall.At, true, tunnel.PathRelay)
	if g.Outage(at(30), tunnel.PathTurnUDP); g.Active() != tunnel.PathTurnUDP {
		t.Fatalf("outage recovery left %q active", g.Active())
	}
}

// A screen-capable lease nobody watches is never held by the glitch budget:
// the proxy's Media has no frame then, which while viewing is an unknown
// term that defers, so the runner feeds no picture at all (codex-02 S6).
func TestGlitchBudgetIgnoresAScreenNobodyWatches(t *testing.T) {
	for _, viewing := range []bool{false, true} {
		s := newGovSim(GovernorConfig{Active: tunnel.PathRelay, Paths: sameTier}, map[tunnel.PathKind]pathProfile{
			tunnel.PathRelay:   steady(ms(110), 0),
			tunnel.PathTurnUDP: steady(ms(40), 0),
		})
		cfg := GovernorRun{
			Media:     func() (time.Time, bool) { return time.Time{}, false },
			KeySerial: func() time.Duration { return 0 },
			Viewing:   func() bool { return viewing },
		}
		s.feed = func(int) { feedPicture(s.g, cfg, time.Time{}) }
		s.apply(s.g.ICEReady(at(0)), 0)
		s.run(5) // qualified at 4 s; a deferral lasts at least govUpgradeWait
		n, deferred := len(s.commits()), s.g.Stats().Suppressed[SuppressGlitchBudget]
		if !viewing && (n != 1 || deferred != 0) {
			t.Fatalf("no viewer: %d commits, %d glitch deferrals; want the upgrade unbudgeted", n, deferred)
		}
		if viewing && (n != 0 || deferred != 1) {
			t.Fatalf("a viewer with no frame yet: %d commits, %d deferrals; want it deferred (unknown term)", n, deferred)
		}
	}
}

// A lossy incumbent widens the prediction by GlitchLossMargin: its frames
// arrive in retransmission bursts and the Host's join of its work runs
// long, so the lossless terms understate the cut.
func TestGlitchBudgetPredictionWidensOnALossyIncumbent(t *testing.T) {
	now := at(100)
	g := NewGovernor(GovernorConfig{Active: tunnel.PathTurnUDP, Paths: sameTier})
	g.Picture(now.Add(-ms(10)), ms(40))
	g.candRTT = ms(40)
	clean, _ := g.PredictGlitch(now)
	g.observeActive(Bin{At: now, Samples: 4, MedianRTT: ms(40), Loss: 0.2, LossValid: true})
	lossy, known := g.PredictGlitch(now)
	if !known || lossy-clean != GlitchLossMargin {
		t.Fatalf("lossy prediction %v vs clean %v, want +%v", lossy, clean, GlitchLossMargin)
	}
}
