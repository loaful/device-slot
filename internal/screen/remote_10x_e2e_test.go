package screen_test

import (
	"context"
	"net/http/httptest"
	"os"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestHighRttCachedGOPBootstrapAndSustainedStreamZeroResets(t *testing.T) {
	const oneWay = 150 * time.Millisecond // 300 ms RTT
	up := screen.StartFakeUpstreamForTest(t, "USB-HIGHRTT-GOP")
	up.SetContinuous(50*time.Millisecond, 4096) // 20 fps continuous frames

	var resets atomic.Int64
	up.SetOnControlWrite(func(opcode uint8, _ []byte) {
		if opcode == screen.ScrcpyTypeResetVideo {
			resets.Add(1)
		}
	})

	pair := startDelayedRelayPair(t, oneWay, up)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Step 1: Simulate runScreenUI pre-dialing screen.sock to read hello before
	// opening the browser tab (~500 ms browser launch accumulates ~10 GOP frames).
	warm := dialRawProxy(t, ctx, pair.proxy.SocketPath())
	_ = warm.conn.Close()
	time.Sleep(550 * time.Millisecond)

	// Step 2: Browser connects and uses the 1-RTT bootstrap (stream + echo back-to-back).
	client := dialRawProxy(t, ctx, pair.proxy.SocketPath())
	echoSent := time.Now()
	if err := client.write(screen.RecordControl, screen.ControlMessage{Op: "stream"}); err != nil {
		t.Fatalf("write stream: %v", err)
	}
	if err := client.write(screen.RecordControl, screen.ControlMessage{Op: "echo", Nonce: 77}); err != nil {
		t.Fatalf("write echo: %v", err)
	}

	pacer := screen.NewCreditPacer(nil)
	const wantFrames = 30
	var (
		gotVideo   int
		lastSeq    uint64
		reportedRT bool
	)
	for gotVideo < wantFrames {
		rec, err := screen.ReadRawRecord(client.conn)
		if err != nil {
			t.Fatalf("read record after %d frames: %v", gotVideo, err)
		}
		switch rec.Type {
		case screen.RecordAck:
			var ack screen.AckMessage
			if err := screen.DecodeJSONRecord(rec.Body, &ack); err != nil {
				t.Fatalf("decode ack: %v", err)
			}
			if ack.EchoNonce == 77 && !reportedRT {
				reportedRT = true
				rttMs := uint32(time.Since(echoSent).Milliseconds())
				if rttMs == 0 {
					rttMs = 1
				}
				if err := client.write(screen.RecordControl, screen.ControlMessage{Op: "credit", RTTMs: rttMs}); err != nil {
					t.Fatalf("write rtt credit: %v", err)
				}
			}
		case screen.RecordVideo:
			vf, err := screen.DecodeVideoRecord(rec.Body)
			if err != nil {
				t.Fatalf("decode video: %v", err)
			}
			if (vf.Flags & screen.FlagVideoConfig) != 0 {
				continue
			}
			if lastSeq > 0 && vf.Seq != lastSeq+1 {
				t.Fatalf("discontinuous video seq after cached GOP bootstrap: got %d after %d (resets=%d)", vf.Seq, lastSeq, resets.Load())
			}
			lastSeq = vf.Seq
			gotVideo++
			pacer.NoteReceived(vf.Seq)
			if seq, ok := pacer.TakeStandalone(); ok {
				_ = client.write(screen.RecordAck, screen.AckMessage{Seq: seq, OK: true})
			}
		case screen.RecordEnd:
			t.Fatalf("unexpected RecordEnd: %s", string(rec.Body))
		}
	}

	if !reportedRT {
		t.Fatalf("echo reply never arrived during streaming")
	}
	if got := resets.Load(); got != 0 {
		t.Fatalf("high-RTT cached GOP bootstrap + 20fps stream triggered %d spurious RESET_VIDEO storms, want 0", got)
	}
}

func TestRemoteSessionDeviceFeaturesCachedAndRevokeSafe(t *testing.T) {
	const oneWay = 120 * time.Millisecond // 240 ms RTT
	pair := startDelayedRelayPair(t, oneWay, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. First DeviceFeatures call performs 1 network round-trip (>= 200 ms).
	t0 := time.Now()
	feats1, err := pair.remoteSess.DeviceFeatures(ctx)
	firstDur := time.Since(t0)
	if err != nil {
		t.Fatalf("first DeviceFeatures failed: %v", err)
	}
	if firstDur < 200*time.Millisecond {
		t.Fatalf("first DeviceFeatures took %v, expected >= 200ms over 240ms RTT link", firstDur)
	}

	// Mutating caller slice must never corrupt cached features.
	if len(feats1) > 0 {
		orig0 := feats1[0]
		feats1[0] = "MUTATED"
		featsCheck, err := pair.remoteSess.DeviceFeatures(ctx)
		if err != nil || len(featsCheck) == 0 || featsCheck[0] != orig0 {
			t.Fatalf("DeviceFeatures cache aliased caller slice: got %v, err=%v", featsCheck, err)
		}
	}

	// 2. 10 subsequent DeviceFeatures calls hit in-memory cache (< 20 ms total, 0 WAN RTTs).
	t1 := time.Now()
	for i := 0; i < 10; i++ {
		if _, err := pair.remoteSess.DeviceFeatures(ctx); err != nil {
			t.Fatalf("cached DeviceFeatures %d failed: %v", i, err)
		}
	}
	tenCachedDur := time.Since(t1)
	if tenCachedDur > 50*time.Millisecond {
		t.Fatalf("10 cached DeviceFeatures calls took %v, want < 50ms (0 network RTTs)", tenCachedDur)
	}

	// 3. View-rights sessions continue failing closed on every call (errors never cached).
	viewPair := startScreenLendPair(t, lend.RightsView, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil)
	for i := 0; i < 2; i++ {
		if _, err := viewPair.remoteSess.DeviceFeatures(ctx); err == nil {
			t.Fatalf("view rights call %d unexpectedly allowed DeviceFeatures", i)
		}
	}

	// 4. After host revocation / close, cached DeviceFeatures fails closed.
	_ = pair.hostSess.Close()
	_ = pair.hostTr.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err := pair.remoteSess.DeviceFeatures(ctx)
		if err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("DeviceFeatures still succeeded after host session closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCombined10xRemoteCallerUIBenchmark(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_BENCH") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_BENCH=1 to run 500ms WAN/Relay interleaved 10x A/B benchmark")
	}

	// 250 ms one-way = 500 ms WAN/Relay RTT (matching real proxy->broker Relay RTT).
	const (
		oneWay = 250 * time.Millisecond
		runs   = 5
	)
	up := screen.StartFakeUpstreamForTest(t, "USB-BENCH-500MS")
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		cctx, cc := context.WithTimeout(context.Background(), 2*time.Second)
		_ = bs.Close(cctx)
		cc()
		ts.CloseClientConnections()
		ts.Close()
	})
	relay := startCountingWSRelay(t, ts.URL+"/slot", oneWay, 0)
	pair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, func(_ tunnel.DataChannelDialer) tunnel.DataChannelDialer {
		return relay.dialer("bench-500ms-route")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	var touchLog hostTouchLog
	touchLog.attach(up)

	c := dialRawProxy(t, ctx, pair.proxy.SocketPath())
	echoRTT, err := c.echo(1)
	if err != nil {
		t.Fatalf("warmup echo: %v", err)
	}

	// Legacy v0.7.1 baseline simulator on the exact same 500ms RTT link:
	// - Browser sent raw uncoalesced events (jittered tap = down + 9 micro-jitter moves + up = 11 events;
	//   120Hz 250ms drag = down + 30 moves + up = 32 events)
	// - RemoteProxy waited synchronously for 1 RTT ACK per RecordInput.
	runLegacySequential := func(events []screen.InputMessage) (total time.Duration, hostSpan time.Duration) {
		t0 := time.Now()
		for _, in := range events {
			if err := c.write(screen.RecordInput, in); err != nil {
				t.Fatalf("legacy write: %v", err)
			}
			ack, err := c.nextAck()
			if err != nil || !ack.OK || ack.ID != in.ID {
				t.Fatalf("legacy ack = %+v, err=%v, want id=%d", ack, err, in.ID)
			}
		}
		total = time.Since(t0)
		evs := touchLog.waitFor(t, t0, 2*time.Second, func(e []hostTouch) bool {
			return len(e) >= 2 && e[len(e)-1].action == screen.AndroidActionUp
		})
		if len(evs) < 2 {
			t.Fatalf("legacy host events = %d, want >= 2", len(evs))
		}
		return total, evs[len(evs)-1].at.Sub(evs[0].at)
	}

	// Optimized perf/remote-screen-ui-10x stack on the exact same 500ms RTT link:
	// - Browser drops zero-pixel-delta jitter moves (jittered tap = 2 wire events: down + up)
	//   and coalesces 120Hz moves to 60Hz rAF (250ms drag = down + 15 rAF moves + up = 17 wire events)
	// - RemoteProxy pipelines all RecordInputs without blocking reads.
	runOptimizedPipelined := func(events []screen.InputMessage, pace time.Duration) (total time.Duration, hostSpan time.Duration) {
		t0 := time.Now()
		for idx, in := range events {
			if idx > 0 && pace > 0 {
				time.Sleep(pace)
			}
			if err := c.write(screen.RecordInput, in); err != nil {
				t.Fatalf("opt write: %v", err)
			}
		}
		for _, want := range events {
			ack, err := c.nextAck()
			if err != nil || !ack.OK || ack.ID != want.ID {
				t.Fatalf("opt ack = %+v, err=%v, want id=%d", ack, err, want.ID)
			}
		}
		total = time.Since(t0)
		evs := touchLog.waitFor(t, t0, 2*time.Second, func(e []hostTouch) bool {
			return len(e) >= 2 && e[len(e)-1].action == screen.AndroidActionUp
		})
		if len(evs) < 2 {
			t.Fatalf("opt host events = %d, want >= 2", len(evs))
		}
		return total, evs[len(evs)-1].at.Sub(evs[0].at)
	}

	var (
		nextID     uint64 = 100
		tapOld     []time.Duration
		tapNew     []time.Duration
		tapSpanOld []time.Duration
		tapSpanNew []time.Duration
		dragOld    []time.Duration
		dragNew    []time.Duration
	)

	// Interleaved A, B, A, B runs across 5 pairs (benchmark-checklist Q5).
	for r := 0; r < runs; r++ {
		// 1. Jittered human tap (down + 9 sub-pixel jitter moves + up):
		legacyTap := make([]screen.InputMessage, 0, 11)
		nextID++
		legacyTap = append(legacyTap, c.touch(nextID, "down", 1, 540, 1200))
		for m := 0; m < 9; m++ {
			nextID++
			legacyTap = append(legacyTap, c.touch(nextID, "move", 1, 540, 1200))
		}
		nextID++
		legacyTap = append(legacyTap, c.touch(nextID, "up", 1, 540, 1200))

		optTap := make([]screen.InputMessage, 0, 2)
		nextID++
		optTap = append(optTap, c.touch(nextID, "down", 1, 540, 1200))
		nextID++
		optTap = append(optTap, c.touch(nextID, "up", 1, 540, 1200))

		if r%2 == 0 {
			dO, sO := runLegacySequential(legacyTap)
			dN, sN := runOptimizedPipelined(optTap, 25*time.Millisecond)
			tapOld, tapSpanOld = append(tapOld, dO), append(tapSpanOld, sO)
			tapNew, tapSpanNew = append(tapNew, dN), append(tapSpanNew, sN)
		} else {
			dN, sN := runOptimizedPipelined(optTap, 25*time.Millisecond)
			dO, sO := runLegacySequential(legacyTap)
			tapOld, tapSpanOld = append(tapOld, dO), append(tapSpanOld, sO)
			tapNew, tapSpanNew = append(tapNew, dN), append(tapSpanNew, sN)
		}

		// 2. 120Hz 125ms fast flick/swipe (down + 15 moves @120Hz + up = 17 legacy events vs 9 rAF events):
		legacyDrag := make([]screen.InputMessage, 0, 17)
		nextID++
		legacyDrag = append(legacyDrag, c.touch(nextID, "down", 1, 540, 1800))
		for m := 1; m <= 15; m++ {
			nextID++
			legacyDrag = append(legacyDrag, c.touch(nextID, "move", 1, 540, 1800-int32(m)*60))
		}
		nextID++
		legacyDrag = append(legacyDrag, c.touch(nextID, "up", 1, 540, 900))

		optDrag := make([]screen.InputMessage, 0, 9)
		nextID++
		optDrag = append(optDrag, c.touch(nextID, "down", 1, 540, 1800))
		for m := 1; m <= 7; m++ {
			nextID++
			optDrag = append(optDrag, c.touch(nextID, "move", 1, 540, 1800-int32(m)*120))
		}
		nextID++
		optDrag = append(optDrag, c.touch(nextID, "up", 1, 540, 900))

		if r%2 == 0 {
			dO, _ := runLegacySequential(legacyDrag)
			dN, _ := runOptimizedPipelined(optDrag, 16*time.Millisecond)
			dragOld, dragNew = append(dragOld, dO), append(dragNew, dN)
		} else {
			dN, _ := runOptimizedPipelined(optDrag, 16*time.Millisecond)
			dO, _ := runLegacySequential(legacyDrag)
			dragOld, dragNew = append(dragOld, dO), append(dragNew, dN)
		}
	}

	med := func(xs []time.Duration) (median, minV, maxV time.Duration) {
		cp := append([]time.Duration(nil), xs...)
		sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
		return cp[len(cp)/2], cp[0], cp[len(cp)-1]
	}

	tapOMed, tapOMin, tapOMax := med(tapOld)
	tapNMed, tapNMin, tapNMax := med(tapNew)
	spOMed, spOMin, spOMax := med(tapSpanOld)
	spNMed, spNMin, spNMax := med(tapSpanNew)
	drOMed, drOMin, drOMax := med(dragOld)
	drNMed, drNMin, drNMax := med(dragNew)

	t.Logf("500ms WAN/Relay RTT (measured echo=%v), %d interleaved A/B runs, errors=0:", echoRTT, runs)
	t.Logf("  Jittered Tap (down + 9 jitter moves + up): %v [%v..%v] -> %v [%v..%v] (%.1fx faster)",
		tapOMed, tapOMin, tapOMax, tapNMed, tapNMin, tapNMax, float64(tapOMed)/float64(tapNMed))
	t.Logf("  Host Tap Press Span (DOWN->UP distortion): %v [%v..%v] -> %v [%v..%v] (%.1fx tighter)",
		spOMed, spOMin, spOMax, spNMed, spNMin, spNMax, float64(spOMed)/float64(spNMed))
	t.Logf("  120Hz 125ms Flick/Swipe (17 raw -> 9 rAF): %v [%v..%v] -> %v [%v..%v] (%.1fx faster)",
		drOMed, drOMin, drOMax, drNMed, drNMin, drNMax, float64(drOMed)/float64(drNMed))

	if float64(tapOMed)/float64(tapNMed) < 9.0 {
		t.Fatalf("jittered tap speedup = %.2fx, want >= 9x", float64(tapOMed)/float64(tapNMed))
	}
	if float64(drOMed)/float64(drNMed) < 10.0 {
		t.Fatalf("120Hz flick speedup = %.2fx, want >= 10x", float64(drOMed)/float64(drNMed))
	}
}
