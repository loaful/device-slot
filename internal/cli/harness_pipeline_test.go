package cli

// v0.9.0 §13 pipeline rows on the hermetic harness: the short forms of
// L0/X1/B1 p95, drift and freeze, and B2 (bottleneck, large IDR, stalled
// reader). Short rows run under every `go test ./...`, so `make gate` fails
// on a miss. The 600 s and 30-cold-start runs are opt-in:
//
//	DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_WINDOW=600s DEVICE_SLOT_HARNESS_REPORT=/tmp/hx.md \
//	  go test -count=1 -timeout 300m -run 'TestHarnessPipelineRows' ./internal/cli
//
// Tap-to-socket here is the Go harness measure (not glass): a tap written to
// screen.sock -> the first video record whose marker names that tap read
// back from screen.sock. It includes the Caller proxy, the carrier, the
// Host pump and the fake device, and no H.264 decode or present (the
// browser suite gates those). The fake device never claims device latency.

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// Spec §13 SLO tiers (est9-ratified v0.9.0 UI SLOs).
const (
	hxSLOTapLAN    = 120 * time.Millisecond
	hxSLOTapDirect = 250 * time.Millisecond
	hxSLOTapRelay  = 450 * time.Millisecond
	hxSLOGapLAN    = 100 * time.Millisecond
	hxSLOGapRelay  = 150 * time.Millisecond
	// hxSLODrift is "within one display refresh" (60 Hz).
	hxSLODrift = 16700 * time.Microsecond
)

// hxPipelineScenario is one pipeline row. Window and tap cadence give >= 300
// paired tap markers per run (spec §13 measurement rules).
func hxPipelineScenario(row string, seed int64) hxScenario {
	sc := hxScenario{
		Name:          row,
		Broker:        hxProfileRelay,
		Rights:        lend.RightsDebug,
		Transport:     lend.TransportAuto,
		Seed:          seed,
		FrameInterval: time.Second / 60,
		Window:        30 * time.Second,
		TapEvery:      100 * time.Millisecond,
	}
	switch row {
	case "L0p": // LAN clean, 60 fps
		sc.UDP, sc.LAN = hxProfileLAN, true
	case "X1p": // direct_p2p, 60 fps
		sc.UDP = hxProfileDirectP2P
	case "B1lan": // LAN 60 fps + concurrent 32 MiB upload
		sc.UDP, sc.LAN = hxProfileLAN, true
		sc.Upload = 32 << 20
	case "B1relay": // relay 20 fps + concurrent 32 MiB upload
		sc.UDP, sc.Transport = hxProfileRelay, lend.TransportRelay
		sc.FrameInterval = time.Second / 20
		sc.Upload = 32 << 20
	case "B2r1", "B2r4": // relay bottleneck 1 / 4 Mbps, 300 ms RTT, 200 KiB IDR every 4 s, reader stall
		mbps := 1.0
		if row == "B2r4" {
			mbps = 4
		}
		sc.Broker = hxPathProfile{Name: "relay_bottleneck", RTT: 300 * time.Millisecond, Jit: 8 * time.Millisecond, Mbps: mbps, Loss: 0}
		sc.UDP, sc.Transport = sc.Broker, lend.TransportRelay
		sc.FrameInterval = time.Second / 20
		sc.IDRBytes, sc.GOPFrames = 200<<10, 80
		sc.TapEvery = 250 * time.Millisecond
		sc.ReaderStall = &hxReaderStall{After: 10 * time.Second, For: 6 * time.Second}
	case "B2idle": // LAN 60 fps, no input: the credit issuer is not floored at 250 ms
		sc.UDP, sc.LAN = hxProfileLAN, true
		sc.TapEvery = 0
		sc.Window = 10 * time.Second
	default:
		panic("unknown pipeline row " + row)
	}
	if d, err := time.ParseDuration(os.Getenv("DEVICE_SLOT_HARNESS_WINDOW")); err == nil && d > 0 {
		sc.Window = d
	}
	return sc
}

// hxAge is a frame's age at screen.sock: arrival - device emit.
func hxFrameAges(r hxResult, from, to float64) []time.Duration {
	var out []time.Duration
	n := len(r.FrameArrNS)
	for i := int(float64(n) * from); i < int(float64(n)*to) && i < n; i++ {
		if e := r.FrameEmitNS[i]; e != 0 {
			out = append(out, time.Duration(r.FrameArrNS[i]-e))
		}
	}
	return out
}

// hxThirds splits the tap latencies of a run into its first and last thirds.
// hxFreshAges are the ages of the frames the device emitted after a stalled
// reader resumed (all frames without a stall). The backlog read on resume
// is bounded by the proxy queue and measured as stall resume -> fresh.
func hxFreshAges(r hxResult) []time.Duration {
	var out []time.Duration
	for i, a := range r.FrameArrNS {
		if e := r.FrameEmitNS[i]; e != 0 && e > r.StallResumeNS {
			out = append(out, time.Duration(a-e))
		}
	}
	return out
}

func hxThirds(v []time.Duration) (first, last []time.Duration) {
	k := len(v) / 3
	return v[:k], v[len(v)-k:]
}

// hxGatedTaps is the series the tap gates read: every judged tap in send
// order, a timed-out one as hxTapTimeout in its own time bin (spec §13:
// timeouts count as failures; censored taps are left out).
func hxGatedTaps(r hxResult) []time.Duration { return r.TapSeries }

func hxPipelineLine(r hxResult) string {
	lat := hxGatedTaps(r)
	first, last := hxThirds(lat)
	return fmt.Sprintf("| %s | %s | %s | %s / %s / %s | %d/%d (%d timed out, %d censored) | %s / %s | %s / %s | %d | %s / %s | %s | %s | %d |",
		r.Scenario, orDash(r.Path), hxMS(r.TTFF),
		hxMS(hxPercentile(lat, 50)), hxMS(hxPercentile(lat, 95)), hxMS(hxMax(lat)),
		len(r.TapLatency), r.TapsSent, r.TapTimeouts, r.TapsCensored,
		hxMS(hxPercentile(first, 95)), hxMS(hxPercentile(last, 95)),
		hxMS(hxPercentile(r.FrameGaps, 95)), hxMS(hxMax(r.FrameGaps)), r.Freezes1s,
		hxMS(hxPercentile(hxFrameAges(r, 0, 1), 95)), hxMS(hxMax(hxFreshAges(r))),
		hxMS(r.UploadTook), hxMS(r.StallResumeFresh), r.Crossings)
}

const hxPipelineHeader = "| row | path | ttff_ms | tap p50 / p95 / max ms | taps seen/sent | p95 first/last third ms | gap p95 / max ms | freezes>1s | frame age p95 / max (after resume) ms | upload_ms | stall resume -> fresh ms | crossings |\n|---|---|---|---|---|---|---|---|---|---|---|---|"

// TestHarnessPipelineRows runs the short pipeline rows and gates them.
func TestHarnessPipelineRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Pipeline rows ("+time.Now().UTC().Format(time.RFC3339)+")\n\n"+hxPipelineHeader)
	for _, row := range []string{"L0p", "X1p", "B1lan", "B1relay", "B2r1", "B2r4", "B2idle"} {
		t.Run(row, func(t *testing.T) {
			for i := 0; i < hxRuns(1, 3); i++ {
				r := runHX(t, hxPipelineScenario(row, hxSeed(i)))
				hxReport(t, hxPipelineLine(r))
				for _, p := range hxPipelineProblems(row, r) {
					t.Error(p)
				}
			}
		})
	}
}

// hxPipelineProblems holds the gating asserts of the pipeline rows.
func hxPipelineProblems(row string, r hxResult) []string {
	var out []string
	errf := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	if !r.Committed || r.Frames == 0 {
		errf("%s: committed=%t frames=%d (caller_err=%s)", row, r.Committed, r.Frames, orDash(r.CallerErr))
		return out
	}
	if r.ErrAcks != 0 || r.ScreenEndNS != 0 {
		errf("%s: %d error acks, screen end at %d", row, r.ErrAcks, r.ScreenEndNS)
	}
	if r.Crossings != 0 || len(r.Losses) != 0 {
		var gov []string
		for _, a := range r.Gov {
			gov = append(gov, fmt.Sprintf("%s@%s:%v/%v/%v/%v", hxMS(time.Duration(a.At)), a.Path, a.Kind, a.Switch, a.Reason, a.Path))
		}
		errf("%s: %d carrier crossings, losses %v, governor %v, want none", row, r.Crossings, r.Losses, gov)
	}
	tap, gap, ttff := hxSLOTapLAN, hxSLOGapLAN, 1500*time.Millisecond
	switch row {
	case "X1p":
		tap, ttff = hxSLOTapDirect, 3500*time.Millisecond
	case "B1relay", "B2r1", "B2r4":
		tap, gap, ttff = hxSLOTapRelay, hxSLOGapRelay, 4500*time.Millisecond
	}
	wantPath := map[string]string{"L0p": "direct_lan", "X1p": "direct_p2p", "B1lan": "direct_lan", "B1relay": "relay", "B2r1": "relay", "B2r4": "relay", "B2idle": "direct_lan"}[row]
	if r.Path != wantPath {
		errf("%s: path %q, want %s", row, r.Path, wantPath)
	}
	if strings.HasPrefix(row, "B2r") {
		// Bottleneck rows: no unbounded queue. The age of every frame the
		// device emitted after the stalled reader resumed stays bounded by
		// one IDR serialization plus the RTT and the reset limiter, and the
		// stalled reader recovers to a fresh frame without any crossing.
		limit := 4 * time.Second
		if row == "B2r4" {
			limit = 2500 * time.Millisecond
		}
		if a := hxMax(hxFreshAges(r)); a > limit {
			errf("%s: frame age %s after the resume > %s (unbounded queue)", row, hxMS(a), hxMS(limit))
		}
		if r.StallResumeFresh <= 0 || r.StallResumeFresh > limit {
			errf("%s: stall resume -> fresh frame %s, want (0, %s]", row, hxMS(r.StallResumeFresh), hxMS(limit))
		}
		return out
	}
	if r.TTFF <= 0 || r.TTFF > ttff {
		errf("%s: TTFF %s > %s", row, hxMS(r.TTFF), hxMS(ttff))
	}
	if row == "B2idle" {
		// Idle input at 60 fps: frames arrive at the device cadence with
		// no 250 ms credit floor.
		if a := hxPercentile(hxFrameAges(r, 0.2, 1), 95); a > 100*time.Millisecond {
			errf("B2idle: frame age p95 %s > 100 ms (credit floor)", hxMS(a))
		}
		if g := hxPercentile(r.FrameGaps, 95); g > gap {
			errf("B2idle: gap p95 %s > %s", hxMS(g), hxMS(gap))
		}
		return out
	}
	if len(r.TapLatency) < 270 {
		errf("%s: %d paired tap markers, want >= 270 of %d", row, len(r.TapLatency), r.TapsSent)
	}
	// Timeouts count as failures (spec §13): a tap never seen on a frame
	// within hxTapObserve counts as an unbounded latency where it was sent.
	// A tap sent within hxTapObserve of the window's end and not yet seen
	// is censored, not a timeout.
	lat := hxGatedTaps(r)
	if p := hxPercentile(lat, 95); p > tap {
		errf("%s: tap-to-socket p95 %s > %s (%d of %d taps timed out)", row, hxMS(p), hxMS(tap), r.TapTimeouts, r.TapsSent)
	}
	first, last := hxThirds(lat)
	if d := hxPercentile(last, 95) - hxPercentile(first, 95); d > hxSLODrift {
		errf("%s: p95 drift %s (first third %s, last third %s) > %s", row, hxMS(d), hxMS(hxPercentile(first, 95)), hxMS(hxPercentile(last, 95)), hxMS(hxSLODrift))
	}
	if g := hxPercentile(r.FrameGaps, 95); g > gap {
		errf("%s: inter-frame gap p95 %s > %s", row, hxMS(g), hxMS(gap))
	}
	if r.WindowShort > 0 {
		errf("%s: the screen reader ended %s before the window did", row, hxMS(r.WindowShort))
	}
	if r.Freezes1s != 0 || r.TailGap > time.Second {
		errf("%s: %d freezes over 1 s, %s from the last frame to the window's end", row, r.Freezes1s, hxMS(r.TailGap))
	}
	if strings.HasPrefix(row, "B1") && r.UploadTook <= 0 {
		errf("%s: the concurrent upload did not finish", row)
	}
	return out
}

// hxTapTimeout stands for a tap that never appeared on a frame: it fails
// any latency gate it reaches. hxTapObserve is how long a tap may go unseen
// before it timed out: over every tier's p95 bound (450 ms).
const (
	hxTapTimeout = time.Hour
	hxTapObserve = time.Second
)

// The pipeline gate counts a tap never seen on a frame as a timeout, and a
// stream that goes dark before the window ends as a freeze (spec §13:
// timeouts count as failures; codex-02 S10).
func TestHarnessPipelineGateCountsTimeoutsAndATrailingFreeze(t *testing.T) {
	has := func(p []string, sub string) bool {
		return slices.ContainsFunc(p, func(s string) bool { return strings.Contains(s, sub) })
	}
	good := hxResult{Committed: true, Frames: 3000, Path: "direct_lan", TTFF: time.Second, TapsSent: 300}
	for range 300 {
		good.TapLatency = append(good.TapLatency, 20*time.Millisecond)
		good.FrameGaps = append(good.FrameGaps, 16*time.Millisecond)
	}
	good.TapSeries = slices.Clone(good.TapLatency)
	if p := hxPipelineProblems("L0p", good); len(p) != 0 {
		t.Fatalf("a clean run fails the gate: %v", p)
	}
	missing := good
	missing.TapLatency, missing.TapTimeouts = good.TapLatency[:280], 20 // 20 of 300 taps never seen
	missing.TapSeries = append(slices.Clone(good.TapLatency[:280]), slices.Repeat([]time.Duration{hxTapTimeout}, 20)...)
	if p := hxPipelineProblems("L0p", missing); !has(p, "timed out") {
		t.Fatalf("20 timed-out taps of 300 pass the p95 gate: %v", p)
	}
	// Timeouts sit in the time bin they happened (codex-02 S10 round 2):
	// ten in the first third are no drift, ten in the last third are.
	early, late := good, good
	early.TapSeries, late.TapSeries = slices.Clone(good.TapSeries), slices.Clone(good.TapSeries)
	early.TapTimeouts, late.TapTimeouts = 10, 10
	for i := range 10 {
		early.TapSeries[i], late.TapSeries[299-i] = hxTapTimeout, hxTapTimeout
	}
	if p := hxPipelineProblems("L0p", early); has(p, "drift") {
		t.Fatalf("timeouts in the first third read as drift: %v", p)
	}
	if p := hxPipelineProblems("L0p", late); !has(p, "drift") {
		t.Fatalf("timeouts in the last third pass the drift gate: %v", p)
	}
	// The window ending right after a tap judges nothing: a censored tap
	// is not a timeout.
	censored := good
	censored.TapLatency, censored.TapsCensored = good.TapLatency[:298], 2
	censored.TapSeries = good.TapSeries[:298]
	if p := hxPipelineProblems("L0p", censored); len(p) != 0 {
		t.Fatalf("two taps sent as the window closed fail the gate: %v", p)
	}
	dark := good
	dark.TailGap = 3 * time.Second
	if p := hxPipelineProblems("L0p", dark); !has(p, "window's end") {
		t.Fatalf("a stream dark for its last 3 s passes the freeze gate: %v", p)
	}
	short := good
	short.WindowShort = 20 * time.Second
	if p := hxPipelineProblems("L0p", short); !has(p, "ended") {
		t.Fatalf("a screen reader that hit EOF 20 s early passes the gate: %v", p)
	}
}
