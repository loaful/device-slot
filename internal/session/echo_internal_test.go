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
