package screen_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestEagerWarmStartRelayIFrameIntervalAndCarrierRTTSeedingE2E verifies:
//  1. Eager background proxy.EnsureReady(ctx) (matching Android borrow --ui)
//     pre-opens v1-1 and launches scrcpy-server before any local screen.sock
//     viewer dials, with video_codec_options=i-frame-interval:int=60 on Relay
//     (and i-frame-interval:int=4 on Direct).
//  2. Negative control + positive proof: with CarrierRTT == 0 on 20 fps relay,
//     a viewer locked at credit seq 1 receives at most 1 + 11 (unseeded 150 ms
//     window) + replay frames before the 1 s stall eviction timer; with
//     CarrierRTT = 450 ms (window 17) and 500 ms on stream_gen=2 reattach
//     (window 18), the Host delivers >= 16 live frames within 800 ms (< 1 s
//     local stall eviction bound) without waiting for any browser echo RTT.
func TestEagerWarmStartRelayIFrameIntervalAndCarrierRTTSeedingE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// 1. Direct path keeps i-frame-interval:int=4.
	directPair := startScreenLendPair(t, lend.RightsInteract, lend.TransportDirect, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil)
	if err := directPair.proxy.EnsureReady(ctx); err != nil {
		t.Fatalf("direct EnsureReady: %v", err)
	}
	_, _, directArgs, ok := directPair.upstream.LastInstanceInfo()
	if !ok || !strings.Contains(strings.Join(directArgs, " "), "video_codec_options=i-frame-interval:int=4") {
		t.Fatalf("direct scrcpy args = %v, want video_codec_options=i-frame-interval:int=4", directArgs)
	}

	// 2. Negative control: unseeded Relay proxy (CarrierRTT = 0) stops at the
	//    11-frame 150 ms CreditWindow after fresh stream subscribe.
	ctrlUp := screen.StartFakeUpstreamForTest(t, "USB-SCR-CTRL")
	ctrlUp.SetContinuous(15*time.Millisecond, 64)
	ctrlPair := startScreenLendPair(t, lend.RightsInteract, lend.TransportRelay, ctrlUp, 0, 0, tunnel.ScreenOpenRequest{}, nil)
	ctrlConn := dialLocalScreen(t, ctrlPair.proxy.SocketPath())
	ctrlConn.waitFor(3*time.Second, "control gen 1 hello", func(r []screen.RawRecord) bool {
		return len(helloGens(r)) >= 1
	})
	// fresh: true skips cached GOP replay so every frame charges the live CreditWindow.
	ctrlConn.send(screen.RecordControl, screen.ControlMessage{Op: "stream", Fresh: true, StreamGen: "1"})
	ctrlRecs := ctrlConn.waitFor(3*time.Second, "first control live frame", func(r []screen.RawRecord) bool {
		return len(videoAfter(r, lastHelloIndex(r, "1"))) >= 1
	})
	ctrlFirstSeq := videoAfter(ctrlRecs, lastHelloIndex(ctrlRecs, "1"))[0].Seq
	ctrlConn.send(screen.RecordAck, screen.AckMessage{Seq: ctrlFirstSeq, OK: true, StreamGen: "1"})
	time.Sleep(450 * time.Millisecond) // ~30 frames emitted, strictly < 1s stall eviction
	ctrlSnap, _ := ctrlConn.snapshot()
	ctrlFrames := len(videoAfter(ctrlSnap, lastHelloIndex(ctrlSnap, "1")))
	// Seq 1 credited + 11 unseeded relay credits + at most 1 standalone config record = <= 13 records.
	if ctrlFrames > 14 {
		t.Fatalf("unseeded CarrierRTT=0 delivered %d frames in 450 ms without credits, expected <= 14 (11-frame window)", ctrlFrames)
	}

	// 3. Relay path: eager EnsureReady warm-start + i-frame-interval:int=60 + CarrierRTT seeding.
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-OPT")
	up.SetContinuous(15*time.Millisecond, 64)
	var killer laneKiller
	hp := screen.NewHostParking(30 * time.Second)
	t.Cleanup(func() { hp.Close("") })
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: hp})

	_ = pair.proxy.Close()
	var carrierRTTNs atomic.Int64
	carrierRTTNs.Store(int64(450 * time.Millisecond)) // ComputeCreditWindow(450ms, 250ms, 20) = 17
	proxy, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{
		Session:    pair.remoteSess,
		StateDir:   screen.ShortTmpDirForTest(t),
		LeaseID:    pair.ticket.LeaseID,
		CarrierRTT: func() time.Duration { return time.Duration(carrierRTTNs.Load()) },
	})
	if err != nil {
		t.Fatalf("StartRemoteProxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	// Eager warm-start before any local viewer connects (Android borrow --ui path).
	if err := proxy.EnsureReady(ctx); err != nil {
		t.Fatalf("relay EnsureReady warm-start: %v", err)
	}
	if up.InstanceCountForTest() != 1 {
		t.Fatalf("scrcpy instances after EnsureReady = %d, want 1 pre-warmed before local dial", up.InstanceCountForTest())
	}
	_, _, relayArgs, ok := up.LastInstanceInfo()
	if !ok || !strings.Contains(strings.Join(relayArgs, " "), "video_codec_options=i-frame-interval:int=60") {
		t.Fatalf("relay scrcpy args = %v, want video_codec_options=i-frame-interval:int=60", relayArgs)
	}
	if _, dialed := pair.dialedChs.Load("v1-1:caller"); !dialed {
		t.Fatal("expected v1-1 relay screen lane dialed during EnsureReady warm-start")
	}

	c := dialLocalScreen(t, proxy.SocketPath())
	c.waitFor(3*time.Second, "gen 1 hello", func(r []screen.RawRecord) bool {
		return len(helloGens(r)) >= 1 && helloGens(r)[0] == "1"
	})
	// fresh: true skips cached GOP replay so all frames are charged to the live CreditWindow.
	c.send(screen.RecordControl, screen.ControlMessage{Op: "stream", Fresh: true, StreamGen: "1"})
	recs1 := c.waitFor(3*time.Second, "first gen 1 live frame", func(r []screen.RawRecord) bool {
		return len(videoAfter(r, lastHelloIndex(r, "1"))) >= 1
	})
	firstGen1Seq := videoAfter(recs1, lastHelloIndex(recs1, "1"))[0].Seq
	c.send(screen.RecordAck, screen.AckMessage{Seq: firstGen1Seq, OK: true, StreamGen: "1"})
	c.waitFor(800*time.Millisecond, ">= 16 gen 1 live frames under 450 ms CarrierRTT window (< 1s stall timer)", func(r []screen.RawRecord) bool {
		return len(videoAfter(r, lastHelloIndex(r, "1"))) >= 16
	})

	// Update CarrierRTT to 500 ms (window = 18 > unseeded 11) and drop v1-1 to force stream_gen=2 reattach.
	carrierRTTNs.Store(int64(500 * time.Millisecond))
	killer.killLast(t)
	recs2 := c.waitFor(5*time.Second, "gen 2 hello + first frame", func(r []screen.RawRecord) bool {
		idx := lastHelloIndex(r, "2")
		return idx >= 0 && len(videoAfter(r, idx)) >= 1
	})
	firstGen2Seq := videoAfter(recs2, lastHelloIndex(recs2, "2"))[0].Seq
	c.send(screen.RecordAck, screen.AckMessage{Seq: firstGen2Seq, OK: true, StreamGen: "2"})
	c.waitFor(800*time.Millisecond, ">= 16 gen 2 live frames under reattached 500 ms CarrierRTT window (< 1s stall timer)", func(r []screen.RawRecord) bool {
		return len(videoAfter(r, lastHelloIndex(r, "2"))) >= 16
	})
}
