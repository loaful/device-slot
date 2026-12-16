package session

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// Each echo counts once, in the first bin after it resolved; an echo still
// young at a bin's close waits for the next bin, and one unanswered past
// the miss bound is a miss there (codex S3-3).
func TestEchoSamplerCountsEachEchoOnceAcrossBins(t *testing.T) {
	t0 := time.Unix(1000, 0)
	e := &echoSampler{}
	answered := e.start(t0)
	e.finish(answered, 20*time.Millisecond, true)
	young := e.start(t0.Add(900 * time.Millisecond))
	lost := e.start(t0.Add(100 * time.Millisecond))
	b := e.bin(t0.Add(time.Second), tunnel.PathStats{})
	if b.Samples != 2 || b.Misses != 1 || b.MedianRTT != 20*time.Millisecond {
		t.Fatalf("bin 1 = %+v, want the answered echo and the lost one (young waits)", b)
	}
	e.finish(lost, 0, false) // a late outcome of an echo already counted
	e.finish(young, 30*time.Millisecond, true)
	b = e.bin(t0.Add(2*time.Second), tunnel.PathStats{})
	if b.Samples != 1 || b.Misses != 0 || b.MedianRTT != 30*time.Millisecond {
		t.Fatalf("bin 2 = %+v, want only the echo that was young", b)
	}
	e.start(t0.Add(2900 * time.Millisecond))
	if b := e.bin(t0.Add(3*time.Second), tunnel.PathStats{}); b.Valid() {
		t.Fatalf("bin 3 = %+v, want invalid (only a young echo)", b)
	}
}

// A bin whose echoes are all late carries their median delay (not the
// 500 ms miss bound), and a QUIC carrier's bin carries its smoothed RTT
// (codex S3-6).
func TestEchoSamplerCarriesLateDelayAndSmoothedRTT(t *testing.T) {
	t0 := time.Unix(1000, 0)
	e := &echoSampler{}
	for i := 0; i < 3; i++ {
		p := e.start(t0.Add(time.Duration(i) * 10 * time.Millisecond))
		e.finish(p, 1200*time.Millisecond, true)
	}
	e.start(t0) // unanswered, 1.5 s old at the close
	b := e.bin(t0.Add(1500*time.Millisecond), tunnel.PathStats{OK: true, SmoothedRTT: 1100 * time.Millisecond})
	if b.Misses != 4 || b.MedianRTT < 1200*time.Millisecond {
		t.Fatalf("bin = %+v, want 4 late echoes with a median delay >= 1.2 s", b)
	}
	if b.SRTT != 1100*time.Millisecond {
		t.Fatalf("bin SRTT = %v, want the carrier's smoothed RTT", b.SRTT)
	}
}

// codex S3-3 follow-up: the fourth candidate echo of the third qualifying
// second is still unresolved when that second's bin closes, and later
// misses. The incomplete second must not complete the qualification: no
// upgrade Commit on it, and the miss resets the count in the next bin.
func TestGovernorIncompleteCandidateSecondNeverQualifies(t *testing.T) {
	g := NewGovernor(GovernorConfig{Active: tunnel.PathRelay, Paths: []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathRelay}, SiblingCapture: true})
	var acts []Action
	acts = append(acts, g.ICEReady(at(0))...)
	acts = append(acts, g.Tick(at(0.1))...)
	acts = append(acts, g.CandidateReady(at(0.2), tunnel.PathDirectLAN)...)
	cand, inc := &echoSampler{}, &echoSampler{}
	var held *echoProbe
	for sec := 1; sec <= 4; sec++ {
		end := at(float64(sec))
		for i := 0; i < 4; i++ {
			sent := end.Add(-time.Second + time.Duration(i)*250*time.Millisecond)
			inc.finish(inc.start(sent), 100*time.Millisecond, true)
			p := cand.start(sent)
			if sec == 3 && i == 3 {
				held = p // the fourth echo of the third second: still in flight
				continue
			}
			cand.finish(p, 2*time.Millisecond, true)
		}
		cb := cand.bin(end, tunnel.PathStats{})
		ib := inc.bin(end, tunnel.PathStats{})
		if sec == 3 && cb.Pending != 1 {
			t.Fatalf("second 3 candidate bin = %+v, want one pending echo", cb)
		}
		step := g.Observe(ib, &cb)
		for _, tk := range []float64{0.25, 0.5, 0.75} {
			step = append(step, g.Tick(end.Add(time.Duration(tk*float64(time.Second))))...)
		}
		for _, a := range step {
			if a.Kind == ActCommit {
				t.Fatalf("second %d: committed %+v on an incomplete qualification (held echo outcome unknown)", sec, a)
			}
		}
		acts = append(acts, step...)
		if sec == 3 {
			cand.finish(held, 0, false) // it misses
		}
	}
	_ = acts
}
