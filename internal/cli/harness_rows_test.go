package cli

// v0.9.0 §13 matrix rows L0, X1, X2, X3, and R1 on the hermetic harness.
//
// Short rows run under every `go test ./...`. Long runs (30 cold starts per
// row, >= 1000 R1 Stop runs) are opt-in:
//
//	DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_REPORT=/tmp/hx.md \
//	  go test -race -count=1 -timeout 240m -run 'TestHarness' ./internal/cli
//
// DEVICE_SLOT_HARNESS_RUNS overrides the run count, and
// DEVICE_SLOT_HARNESS_WINDOW (e.g. 600s) the streaming window of one run.
//
// Recorded figures (TTFF, p95, gaps) are reported, never tuned; gating
// asserts are limited to what this Goal's BOUNDARIES name.

import (
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/lend"
)

func hxLong() bool { return os.Getenv("DEVICE_SLOT_HARNESS_LONG") == "1" }

func hxRuns(short, long int) int {
	if v, err := strconv.Atoi(os.Getenv("DEVICE_SLOT_HARNESS_RUNS")); err == nil && v > 0 {
		return v
	}
	if hxLong() {
		return long
	}
	return short
}

func hxRowScenario(row string, seed int64) hxScenario {
	base := hxScenario{
		Name:          row,
		Broker:        hxProfileRelay,
		Rights:        lend.RightsInteract,
		Transport:     lend.TransportAuto,
		Seed:          seed,
		FrameInterval: 33 * time.Millisecond,
		Window:        1500 * time.Millisecond,
		TapEvery:      150 * time.Millisecond,
	}
	switch row {
	case "L0":
		base.UDP, base.LAN = hxProfileLAN, true
	case "X1":
		base.UDP = hxProfileDirectP2P
	case "X2":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropAllUDP
	case "X3a":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropC2HAfterServerFlight
	case "X3b":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropAllAfterICE
	default:
		panic("unknown row " + row)
	}
	if hxLong() {
		base.Window = 10 * time.Second
	}
	if d, err := time.ParseDuration(os.Getenv("DEVICE_SLOT_HARNESS_WINDOW")); err == nil && d > 0 {
		base.Window = d // seeded long runs, e.g. 600s
		base.TapEvery = time.Second
	}
	return base
}

func hxRowLine(r hxResult) string {
	return fmt.Sprintf("| %s | %t | %s | %s | %s | %s | %s | %d | %d | %s | %s | %d | %s | %s | %s |",
		r.Scenario, r.Committed, orDash(r.Path), orDash(r.FallbackReason), hxMS(r.TTFF),
		hxMS(hxPercentile(r.TapLatency, 50)), hxMS(hxPercentile(r.TapLatency, 95)), len(r.TapLatency), r.TapsSent,
		hxMS(hxPercentile(r.FrameGaps, 95)), hxMS(hxMax(r.FrameGaps)), r.Freezes1s,
		strconv.FormatInt(r.DataUpgrade, 10), hxAttr(r, "quic_ms"), hxAttr(r, "lane_auth_ms"))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

const hxRowHeader = "| row | committed | path | fallback | ttff_ms | tap_p50_ms | tap_p95_ms | taps_seen | taps_sent | gap_p95_ms | gap_max_ms | freezes>1s | data_ch | owner_quic_ms | owner_lane_auth_ms |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"

// TestHarnessMatrixRows runs rows L0, X1, X2, X3 and records every figure.
func TestHarnessMatrixRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Rows L0/X1/X2/X3 ("+time.Now().UTC().Format(time.RFC3339)+")\n\n"+hxRowHeader)
	for _, row := range []string{"L0", "X1", "X2", "X3a", "X3b"} {
		t.Run(row, func(t *testing.T) {
			n := hxRuns(1, 30)
			var ttffs []time.Duration
			for i := 0; i < n; i++ {
				r := runHX(t, hxRowScenario(row, hxSeed(i)))
				hxReport(t, hxRowLine(r))
				if r.Committed {
					ttffs = append(ttffs, r.TTFF)
				}
				hxCheckRow(t, row, r)
			}
			if n > 1 {
				hxReport(t, fmt.Sprintf("| %s summary | %d/%d committed | | | ttff p50 %s / p95 %s / max %s | | | | | | | | | | |",
					row, len(ttffs), n, hxMS(hxPercentile(ttffs, 50)), hxMS(hxPercentile(ttffs, 95)), hxMS(hxMax(ttffs))))
			}
		})
	}
}

// hxCheckRow holds the structural asserts that already hold on v0.8.2
// (commit, path classification, fallback class, zero broker data channels on
// direct). Latency bounds are recorded, and gated only in the Slice that
// BOUNDARIES names for them.
func hxCheckRow(t *testing.T, row string, r hxResult) {
	t.Helper()
	if !r.Committed {
		t.Errorf("%s: lease never became active (caller_err=%s)", row, orDash(r.CallerErr))
		return
	}
	if r.Frames == 0 {
		t.Errorf("%s: no video frame reached screen.sock", row)
	}
	switch row {
	case "L0":
		if r.Path != "direct_lan" || r.DataUpgrade != 0 {
			t.Errorf("L0: path=%q data_channels=%d, want direct_lan with 0 broker data channels", r.Path, r.DataUpgrade)
		}
	case "X1":
		if r.Path != "direct_p2p" || r.DataUpgrade != 0 {
			t.Errorf("X1: path=%q data_channels=%d, want direct_p2p with 0 broker data channels", r.Path, r.DataUpgrade)
		}
	case "X2", "X3a", "X3b":
		if r.Path != "relay" {
			t.Errorf("%s: path=%q, want relay", row, r.Path)
		}
		// Reachability fallback only: never a security/pin classification.
		switch r.FallbackReason {
		case "ice_timeout", "ice_failed", "quic_handshake_timeout", "lane_handshake_failed", "no_candidates", "direct_timeout":
		default:
			t.Errorf("%s: fallback_reason=%q, want a pure reachability reason", row, r.FallbackReason)
		}
	}
}

// TestHarnessR1OwnerStop drives Owner Stop through the per-lease control
// socket at offsets sampled around Commit (calibrated from a Stop-free run),
// during the handshake, and while active, at 0% and 100% loss, and counts
// post-barrier device writes, admissions, and deliveries at the sinks while
// the Caller keeps pushing for hxObserveAfterBarrier past the barrier.
func TestHarnessR1OwnerStop(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	n := hxRuns(6, 1000)
	base := func(i int) hxScenario {
		sc := hxRowScenario("L0", hxSeed(i))
		sc.Name = "R1"
		sc.Rights = lend.RightsDebug
		sc.Workload = true
		sc.TapEvery = 20 * time.Millisecond
		sc.Window = 2 * time.Second
		return sc
	}
	// Calibration: click -> first QUIC datagram and click -> hold active.
	cal := runHX(t, base(-1))
	if !cal.Committed || cal.HoldAfterClick <= 0 {
		t.Fatalf("R1 calibration run did not commit (caller_err=%s)", orDash(cal.CallerErr))
	}
	quicAt, holdAt := cal.QUICAfterClick, cal.HoldAfterClick
	hxReport(t, fmt.Sprintf("\n### Row R1 (%s)\n\ncalibration: click->first QUIC %s ms, click->hold active %s ms\n\n"+
		"| run | phase | hit | loss | stop_after_click_ms | click_to_access_ms | committed | pre(in/bytes/opens/frames/lines) | post_barrier | err |\n|---|---|---|---|---|---|---|---|---|---|",
		time.Now().UTC().Format(time.RFC3339), hxMS(quicAt), hxMS(holdAt)))

	rng := rand.New(rand.NewSource(42))
	var clickToDone []time.Duration
	post := 0
	hits := map[string]int{}
	for i := 0; i < n; i++ {
		sc := base(i)
		plan := &hxStopPlan{Blackhole: (i/3)%2 == 1}
		phase := [...]string{"handshake", "commit", "active"}[i%3]
		switch phase {
		case "handshake":
			lo, hi := quicAt, holdAt-20*time.Millisecond
			if hi <= lo {
				hi = lo + time.Millisecond
			}
			plan.AfterGrant = lo + time.Duration(rng.Int63n(int64(hi-lo)))
		case "commit":
			// Host-side Commit precedes the Caller's hold by about one
			// one-way delay plus Caller setup: sample [hold-15ms, hold+5ms].
			plan.AfterGrant = holdAt - 15*time.Millisecond + time.Duration(rng.Int63n(int64(20*time.Millisecond)))
		case "active":
			plan.AfterFirstFrame = time.Duration(100+rng.Intn(300)) * time.Millisecond
		}
		sc.Stop = plan
		t0 := time.Now()
		r := runHX(t, sc)
		loss := "0%"
		if plan.Blackhole {
			loss = "100%"
		}
		hits[phase+"->"+r.StopPhaseHit]++
		pre := r.PreBarrier
		hxReport(t, fmt.Sprintf("| %d | %s | %s | %s | %s | %s | %t | %d/%d/%d/%d/%d | %d | %s |", i, phase, orDash(r.StopPhaseHit), loss,
			hxMS(r.StopAfterClick), hxMS(r.StopClickToDone), r.Committed,
			pre.DeviceInputs, pre.DeviceStreamBytes, pre.DeviceOpens, pre.FramesDelivered, pre.LinesDelivered,
			r.PostBarrier.Total(), orDash(r.StopErr+r.CallerErr)))
		t.Logf("R1 run %d took %s (caller_exit=%d owner_exit=%d cause=%s setup_err=%q)", i, time.Since(t0).Round(time.Millisecond),
			r.CallerExitCode, r.OwnerExitCode, orDash(r.OwnerCause), r.SetupErr)
		if !r.StopIssued {
			t.Errorf("run %d: Owner Stop was never issued (%s)", i, r.StopErr)
			continue
		}
		clickToDone = append(clickToDone, r.StopClickToDone)
		post += r.PostBarrier.Total()
		hxCheckR1(t, i, phase, r)
	}
	hxReport(t, fmt.Sprintf("\nR1 summary: runs=%d click->access p50=%s p95=%s max=%s ms; post-barrier events=%d; phase->hit %v", len(clickToDone),
		hxMS(hxPercentile(clickToDone, 50)), hxMS(hxPercentile(clickToDone, 95)), hxMS(hxMax(clickToDone)), post, hits))
}

// hxCheckR1 holds R1's asserts that already hold on v0.8.2: the Stop returns
// its barrier without error, the active-phase positive control shows the
// Caller workload reached every sink before the barrier (so a zero after it
// is meaningful), and nothing reaches a sink after it. The <=500 ms bound is
// recorded here and gated by the Slice that adds the Stop barrier.
func hxCheckR1(t *testing.T, i int, phase string, r hxResult) {
	t.Helper()
	if r.StopErr != "" {
		t.Errorf("run %d: Owner Stop failed: %s", i, r.StopErr)
	}
	if phase == "active" {
		p := r.PreBarrier
		if p.DeviceInputs == 0 || p.DeviceStreamBytes == 0 || p.DeviceOpens == 0 || p.FramesDelivered == 0 || p.LinesDelivered == 0 {
			t.Errorf("run %d: positive control empty before the barrier: %+v", i, p)
		}
	}
	if r.PostBarrier.Total() != 0 {
		t.Errorf("run %d: post-barrier events at the sinks: %+v", i, r.PostBarrier)
	}
}

// hxProfileBench is the transport benchmark network: low RTT, no bandwidth
// cap, no loss, so the figure measures the transport stack, not the profile.
var hxProfileBench = hxPathProfile{Name: "bench", RTT: 2 * time.Millisecond}

// hxBulk opens one ADB service through the Caller's ADB_SERVER_SOCKET.
func hxBulk(t *testing.T, sockEnv, serial, service string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", strings.TrimPrefix(sockEnv, "localfilesystem:"))
	if err != nil {
		t.Fatal(err)
	}
	if err := adbproto.SendRequest(conn, "host:transport:"+serial); err != nil {
		t.Fatal(err)
	}
	if err := adbproto.SendRequest(conn, service); err != nil {
		t.Fatal(err)
	}
	return conn
}

// TestHarnessTransportBenchmark measures bulk ADB upload and download
// throughput end to end (Caller ADB socket -> transport -> Host bridge ->
// fake device) on direct and relay. Opt-in: DEVICE_SLOT_RUN_BENCH=1.
func TestHarnessTransportBenchmark(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_BENCH") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_BENCH=1 to run the harness transport benchmark")
	}
	const size = 32 << 20
	hxReport(t, "\n### Transport benchmark ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| path | rep | upload_MiBps | download_MiBps |\n|---|---|---|---|")
	for _, mode := range []lend.TransportMode{lend.TransportDirect, lend.TransportRelay} {
		var ups, downs []float64
		for rep := 0; rep < 3; rep++ {
			sc := hxScenario{
				Name: "bench", UDP: hxProfileBench, Broker: hxProfileBench, LAN: true,
				Rights: lend.RightsDebug, Transport: mode, Seed: hxSeed(rep),
			}
			var up, down float64
			sc.Exec = func(t *testing.T, hold borrowHoldInfo) {
				buf := make([]byte, 256*1024)
				c := hxBulk(t, hold.ADBServerSocket, hold.Serial, hxSinkService+strconv.Itoa(size))
				t0 := time.Now()
				for sent := 0; sent < size; sent += len(buf) {
					if _, err := c.Write(buf); err != nil {
						t.Fatalf("upload: %v", err)
					}
				}
				ack := make([]byte, 3)
				if _, err := io.ReadFull(c, ack); err != nil || string(ack) != "ok\n" {
					t.Fatalf("upload ack %q: %v", ack, err)
				}
				up = float64(size) / (1 << 20) / time.Since(t0).Seconds()
				_ = c.Close()

				c = hxBulk(t, hold.ADBServerSocket, hold.Serial, hxSourceService+strconv.Itoa(size))
				t0 = time.Now()
				n, err := io.Copy(io.Discard, c)
				if err != nil || n != size {
					t.Fatalf("download %d/%d: %v", n, size, err)
				}
				down = float64(size) / (1 << 20) / time.Since(t0).Seconds()
				_ = c.Close()
			}
			r := runHX(t, sc)
			if !r.Committed {
				t.Fatalf("%s rep %d: did not commit (%s)", mode, rep, r.CallerErr)
			}
			hxReport(t, fmt.Sprintf("| %s | %d | %.1f | %.1f |", r.Path, rep, up, down))
			ups, downs = append(ups, up), append(downs, down)
		}
		sort.Float64s(ups)
		sort.Float64s(downs)
		hxReport(t, fmt.Sprintf("| %s median | | %.1f | %.1f |", mode, ups[1], downs[1]))
	}
}
