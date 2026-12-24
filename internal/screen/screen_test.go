package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestEmbeddedJarPinnedSHA256AndNotice(t *testing.T) {
	jar, err := VerifyEmbeddedJar()
	if err != nil {
		t.Fatalf("VerifyEmbeddedJar failed: %v", err)
	}
	if len(jar) != PinnedJarSize {
		t.Fatalf("jar size = %d, want %d", len(jar), PinnedJarSize)
	}
	if onDisk, err := os.ReadFile("assets/scrcpy-server-v5.0.1"); err != nil {
		t.Fatalf("read assets/scrcpy-server-v5.0.1: %v", err)
	} else if !bytes.Equal(jar, onDisk) {
		t.Fatalf("decompressed embedded jar differs from assets/scrcpy-server-v5.0.1")
	}
	if !strings.Contains(EmbeddedNotice, "Apache License, Version 2.0") || !strings.Contains(EmbeddedNotice, PinnedJarSHA256) {
		t.Fatalf("EmbeddedNotice missing Apache-2.0 attribution or pinned SHA-256")
	}
	// Mutated byte must fail verification.
	bad := append([]byte(nil), jar...)
	bad[0] ^= 0xff
	if err := VerifyJarBytes(bad); err == nil {
		t.Fatalf("expected VerifyJarBytes to reject tampered jar")
	}
}

func TestCallerADBPolicyStillRefusesScrcpySockets(t *testing.T) {
	ctx := context.Background()
	policies := []adbproto.Policy{
		adbproto.FullPolicy(),
		adbproto.H5Policy(func(context.Context, int) (bool, error) { return true, nil }, true),
		adbproto.InfoPolicy(),
	}
	for _, p := range policies {
		for _, svc := range []string{"localabstract:scrcpy", "localabstract:scrcpy_12345678", "localabstract:scrcpy_00000001"} {
			if err := p.AuthorizeDeviceService(ctx, svc); err == nil {
				t.Fatalf("policy %q unexpectedly allowed caller service %q", p.Profile, svc)
			}
		}
	}
}

func TestEncoderOptionsClampingAndFixedArgs(t *testing.T) {
	// Caller trying to raise above direct defaults gets clamped to direct defaults.
	enc, err := ResolveEncoderOptions(PathDirect, tunnel.ScreenOpenRequest{MaxSize: 4096, MaxFPS: 120, VideoBitRate: 50_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if enc.MaxSize != 1920 || enc.MaxFPS != 60 || enc.VideoBitRate != 8_000_000 {
		t.Fatalf("direct clamp failed: got %+v", enc)
	}
	// Caller trying to raise above relay defaults gets clamped to relay defaults.
	enc, err = ResolveEncoderOptions(PathRelay, tunnel.ScreenOpenRequest{MaxSize: 1920, MaxFPS: 60, VideoBitRate: 8_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if enc.MaxSize != 1024 || enc.MaxFPS != 20 || enc.VideoBitRate != 1_000_000 {
		t.Fatalf("relay clamp failed: got %+v", enc)
	}
	// Caller lowering below defaults is honored.
	enc, err = ResolveEncoderOptions(PathRelay, tunnel.ScreenOpenRequest{MaxSize: 720, MaxFPS: 15, VideoBitRate: 500_000})
	if err != nil {
		t.Fatal(err)
	}
	if enc.MaxSize != 720 || enc.MaxFPS != 15 || enc.VideoBitRate != 500_000 {
		t.Fatalf("relay lower failed: got %+v", enc)
	}
	if _, err := ResolveEncoderOptions(PathDirect, tunnel.ScreenOpenRequest{MaxSize: -1}); err == nil {
		t.Fatalf("expected negative option error")
	}

	args := FormatFixedServerArgs("12345678", enc)
	for _, want := range []string{
		"5.0.1",
		"scid=12345678",
		"video_source=display",
		"audio=false",
		"control=true",
		"tunnel_forward=true",
		"cleanup=false",
		"power_on=false",
		"stay_awake=false",
		"show_touches=false",
		"power_off_on_close=false",
		"clipboard_autosync=false",
		"send_device_meta=true",
		"send_frame_meta=true",
		"send_dummy_byte=true",
		"send_stream_meta=true",
		"video_codec=h264",
		"video_codec_options=i-frame-interval:int=4",
		"max_size=720",
		"max_fps=15",
		"video_bit_rate=500000",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("fixed server args missing %q: %s", want, args)
		}
	}
}

func TestPushReadBackCorruptionAbortsBeforeLaunch(t *testing.T) {
	fake := startFakeUpstreamADB(t, "emulator-5554")
	fake.corruptReadBack = true
	stateDir := t.TempDir()
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-corrupt1", 1)
	defer bridge.Close()

	_, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: stateDir,
		Rights:   RightsInteract,
	})
	if err == nil || !strings.Contains(err.Error(), "read-back") {
		t.Fatalf("expected read-back verification error, got %v", err)
	}
	// Wrapper must NEVER have been launched.
	fake.mu.Lock()
	instCount := len(fake.instances)
	filesLeft := len(fake.files)
	fake.mu.Unlock()
	if instCount != 0 {
		t.Fatalf("scrcpy server was launched despite failed jar read-back (%d instances)", instCount)
	}
	if filesLeft != 0 {
		t.Fatalf("corrupted jar was not cleaned up on abort (%d files left)", filesLeft)
	}
}

func TestConnectOrderAndHeaderValidation(t *testing.T) {
	// 1. Happy path: fake withholds metadata until #2 is accepted, proving exact connect order.
	t.Run("happy_connect_order_and_third_refused", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		stateDir := t.TempDir()
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-ok1", 1)
		defer bridge.Close()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge:   bridge,
			StateDir: stateDir,
			Rights:   RightsInteract,
		})
		if err != nil {
			t.Fatalf("StartSession failed: %v", err)
		}
		info := sess.Info()
		if info.Width != 1080 || info.Height != 2400 || info.Codec != "h264" || info.DeviceName != "Fake_Pixel_8" {
			t.Fatalf("unexpected session info: %+v", info)
		}
		// Diagnostic: a 3rd connect to the same scid must be refused.
		if c3, err := bridge.OpenScrcpySocket(context.Background(), sess.scid); err == nil {
			_ = c3.Close()
			t.Fatalf("expected 3rd connect to scrcpy_%s to fail", sess.SCID())
		}
		// Caller-facing OpenService must still refuse this exact abstract socket!
		if cBad, err := bridge.OpenService(context.Background(), "localabstract:scrcpy_"+sess.SCID()); err == nil {
			_ = cBad.Close()
			t.Fatalf("caller OpenService unexpectedly allowed localabstract:scrcpy_%s", sess.SCID())
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("sess.Close failed: %v", err)
		}
	})

	// 2. Non-zero dummy byte aborts and cleans up server.
	t.Run("bad_dummy_byte_aborts", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		badDummy := byte(0x42)
		fake.dummyByteOverride = &badDummy
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-bad1", 2)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:         bridge,
			StateDir:       t.TempDir(),
			Rights:         RightsView,
			ConnectTimeout: 500 * time.Millisecond,
		})
		if err == nil || !strings.Contains(err.Error(), "dummy byte") {
			t.Fatalf("expected dummy byte error, got %v", err)
		}
		assertNoAliveScrcpyProcs(t, fake)
	})

	// 3. Second accept stolen/rejected aborts and kills server.
	t.Run("second_accept_failed_aborts", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		fake.rejectSecondAccept = true
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-bad2", 3)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:         bridge,
			StateDir:       t.TempDir(),
			Rights:         RightsView,
			ConnectTimeout: 500 * time.Millisecond,
		})
		if err == nil || !strings.Contains(err.Error(), "control socket #2") {
			t.Fatalf("expected socket #2 error, got %v", err)
		}
		assertNoAliveScrcpyProcs(t, fake)
	})

	// 4. Non-h264 codec ID aborts.
	t.Run("bad_codec_header_aborts", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		h265 := uint32(0x68323635)
		fake.codecIDOverride = &h265
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-bad3", 4)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:         bridge,
			StateDir:       t.TempDir(),
			Rights:         RightsView,
			ConnectTimeout: 500 * time.Millisecond,
		})
		if err == nil || !strings.Contains(err.Error(), "header validation") {
			t.Fatalf("expected header validation error, got %v", err)
		}
		assertNoAliveScrcpyProcs(t, fake)
	})

	// 5. Missing initial session meta aborts.
	t.Run("missing_initial_session_meta_aborts", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		fake.skipInitialSession = true
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-bad4", 5)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:         bridge,
			StateDir:       t.TempDir(),
			Rights:         RightsView,
			ConnectTimeout: 500 * time.Millisecond,
		})
		if err == nil || !strings.Contains(err.Error(), "header validation") {
			t.Fatalf("expected session meta validation error, got %v", err)
		}
		assertNoAliveScrcpyProcs(t, fake)
	})

	// 6. Metadata withheld after #2 times out cleanly within ConnectTimeout.
	t.Run("withheld_metadata_times_out", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		fake.withholdSecondMeta = true
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-bad5", 6)
		defer bridge.Close()

		start := time.Now()
		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:         bridge,
			StateDir:       t.TempDir(),
			Rights:         RightsView,
			ConnectTimeout: 250 * time.Millisecond,
		})
		if err == nil {
			t.Fatalf("expected metadata timeout error")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("connect timeout took too long: %v", time.Since(start))
		}
		assertNoAliveScrcpyProcs(t, fake)
	})
}

func TestConfigPrependGOPCacheJoinAndEpochReset(t *testing.T) {
	fake := startFakeUpstreamADB(t, "emulator-5554")
	fake.emitDeltasPerGOP = 2
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-gop1", 1)
	defer bridge.Close()

	baseNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var clockNano atomic.Int64
	clockNano.Store(baseNow.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, clockNano.Load()).UTC() }

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: t.TempDir(),
		Rights:   RightsInteract,
		Now:      nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Wait until the initial GOP (IDR + 2 deltas) is cached on the static screen.
	waitUntil(t, 2*time.Second, func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		_, _, _, frames, valid := sess.gop.Snapshot()
		return valid && len(frames) == 3
	})

	// Advance clock by 450ms while screen stays completely static (no new frames).
	clockNano.Store(baseNow.Add(450 * time.Millisecond).UnixNano())

	// Late joiner via screen.sock must immediately receive cached GOP starting
	// with SPS/PPS prepended to the IDR, with ZERO RESET_VIDEO!
	sockPath := filepath.Join(shortTempDir(t), "screen.sock")
	srv, err := StartSocketServer(SocketServerConfig{Session: sess, ExplicitSocketPath: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	cl, err := Dial(context.Background(), sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	shot, err := cl.Shot(context.Background(), false)
	if err != nil {
		t.Fatalf("cached Shot failed: %v", err)
	}
	cfgBytes := mustHex(t, testH264ConfigHex)
	idrBytes := mustHex(t, testH264IDRHex)
	if !bytes.HasPrefix(shot.AnnexB, append(append([]byte(nil), cfgBytes...), idrBytes...)) {
		t.Fatalf("cached shot did not prepend SPS/PPS to IDR")
	}
	if shot.FrameCount != 3 || shot.CaptureAgeMs < 400 {
		t.Fatalf("unexpected cached shot metadata: %+v", shot)
	}
	if sess.ResetVideoCount() != 0 {
		t.Fatalf("cached join triggered unexpected RESET_VIDEO (%d)", sess.ResetVideoCount())
	}

	// Now test --fresh shot: triggers RESET_VIDEO, advances epoch 1 -> 2, and returns new epoch IDR with SPS/PPS prepended.
	cl2, err := Dial(context.Background(), sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cl2.Close()

	// Update fake server dimensions before fresh reset to verify resize + epoch bump.
	fake.mu.Lock()
	fake.lastInst.mu.Lock()
	fake.lastInst.width = 2400
	fake.lastInst.height = 1080
	fake.lastInst.mu.Unlock()
	fake.mu.Unlock()

	freshShot, err := cl2.Shot(context.Background(), true)
	if err != nil {
		t.Fatalf("fresh Shot failed: %v", err)
	}
	if freshShot.Epoch != 2 || freshShot.Width != 2400 || freshShot.Height != 1080 {
		t.Fatalf("fresh shot did not advance epoch/dimensions: %+v", freshShot)
	}
	if !bytes.HasPrefix(freshShot.AnnexB, cfgBytes) {
		t.Fatalf("fresh shot missing prepended SPS/PPS")
	}
	if sess.ResetVideoCount() != 1 {
		t.Fatalf("expected 1 RESET_VIDEO, got %d", sess.ResetVideoCount())
	}

	// Verify stale epoch (epoch 1) touch input is refused with CodeSuperseded,
	// while current epoch (epoch 2) succeeds!
	cl3, err := Dial(context.Background(), sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cl3.Close()
	if _, err := cl3.SendInput(context.Background(), InputMessage{
		ID: 1, Epoch: 1, Op: "touch", Action: "down", PointerID: 1, X: 100, Y: 100,
	}); err == nil || envelope.As(err).Code != envelope.CodeSuperseded {
		t.Fatalf("expected superseded for stale epoch 1 touch, got %v", err)
	}
	if ack, err := cl3.SendInput(context.Background(), InputMessage{
		ID: 2, Epoch: 2, Op: "touch", Action: "down", PointerID: 1, X: 100, Y: 100,
	}); err != nil || !ack.OK {
		t.Fatalf("expected epoch 2 touch to succeed, got ack=%+v err=%v", ack, err)
	}
}

func TestGOPCacheOverflowInvalidatesAndNeverReplaysGappedDeltas(t *testing.T) {
	cfg := []byte{0, 0, 0, 1, 0x67, 1, 2, 3}
	idr := []byte{0, 0, 0, 1, 0x65, 9, 9, 9}
	bigDelta := make([]byte, 128)
	now := time.Now()

	g := NewGOPCache(1080, 2400, 100) // tiny 100-byte cap
	g.OnConfig(cfg)
	f1, ok := g.OnFrame(100, true, idr, now)
	if !ok || !bytes.HasPrefix(f1.AnnexB, cfg) {
		t.Fatalf("expected keyframe with prepended config")
	}
	if _, _, _, snap, valid := g.Snapshot(); !valid || len(snap) != 1 {
		t.Fatalf("expected valid 1-frame GOP cache before overflow")
	}
	// Overflowing delta must invalidate the GOP cache completely!
	if _, ok := g.OnFrame(200, false, bigDelta, now); !ok {
		t.Fatalf("expected delta frame to still be forwarded live")
	}
	if _, _, _, _, valid := g.Snapshot(); valid {
		t.Fatalf("GOP cache stayed valid after exceeding maxBytes")
	}
}

func TestCreditFlowControlWindowDropAndResetRecovery(t *testing.T) {
	// Verify RTT window sizing (v0.9.0 spec §12): 500 ms relay @ 20 fps
	// covers RTT + the 250 ms relay cadence, within the 1 s path budget.
	if win := ComputeCreditWindow(500*time.Millisecond, CreditCadenceRelay, 20); win < 17 || win > 20 {
		t.Fatalf("ComputeCreditWindow(500ms, relay, 20) = %d, want 17..20", win)
	}

	// Verify caller CreditPacer caps standalone credits to <= 4/s while
	// piggybacking works immediately.
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cur := base
	pacer := NewCreditPacer(func() time.Time { return cur })
	standaloneCount := 0
	for i := 1; i <= 20; i++ {
		pacer.NoteReceived(uint64(i))
		if _, ok := pacer.TakeStandalone(); ok {
			standaloneCount++
		}
		cur = cur.Add(50 * time.Millisecond) // 20 fps over 1.0 s
	}
	if standaloneCount > MaxStandaloneCreditsPerSecond {
		t.Fatalf("CreditPacer emitted %d standalone credits in 1s, max is %d", standaloneCount, MaxStandaloneCreditsPerSecond)
	}

	// End-to-end credit window enforcement on live Session:
	// Set small initial credit window = 2, flood frames without returning credits,
	// prove frames beyond window are dropped, RESET_VIDEO is rate-limited to <= 1/s,
	// and returning credits resumes at fresh epoch config+IDR!
	fake := startFakeUpstreamADB(t, "emulator-5554")
	fake.autoEmitFrames = false
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-flow1", 1)
	defer bridge.Close()

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:              bridge,
		StateDir:            t.TempDir(),
		Rights:              RightsView,
		InitialCreditWindow: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sub, err := sess.Subscribe(false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Unsubscribe(sub)

	// Drain initial hello.
	ev, ok := sub.NextEvent(context.Background())
	if !ok || ev.hello == nil {
		t.Fatalf("expected initial hello")
	}

	// Inject config + IDR + 1 delta and read them out so the 2-frame wire credit window fills up.
	fake.mu.Lock()
	vc := fake.lastInst.videoConn
	fake.mu.Unlock()
	cfgBytes := mustHex(t, testH264ConfigHex)
	idrBytes := mustHex(t, testH264IDRHex)
	deltaBytes := mustHex(t, testH264DeltaHex)

	_ = writeFakeScrcpyPacket(vc, true, false, 0, cfgBytes)
	_ = writeFakeScrcpyPacket(vc, false, true, 1000, idrBytes)
	_ = writeFakeScrcpyPacket(vc, false, false, 2000, deltaBytes)

	var lastSeq uint64
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	for got := 0; got < 2; {
		e, ok := sub.NextEvent(readCtx)
		if !ok {
			t.Fatalf("did not receive initial 2 frames filling wire credit window")
		}
		if e.video != nil {
			got++
			if e.video.Seq > lastSeq {
				lastSeq = e.video.Seq
			}
		}
	}
	readCancel()

	// Now wire credit window (2) is completely full with zero credits returned.
	// The IDR is on the wire uncredited, so the deltas behind it pass one
	// bounded keyframe serialization (v0.9.0 spec §12); flood past that
	// bound: the host must drop the queue, and emit a rate-limited RESET_VIDEO
	// once that IDR is credited.
	for i := 0; i < sub.credits.SerializationFrames()+2; i++ {
		_ = writeFakeScrcpyPacket(vc, false, false, uint64(3000+i*1000), deltaBytes)
	}

	waitUntil(t, 2*time.Second, func() bool { return sub.DroppedFrames() > 0 })
	if rc := sess.ResetVideoCount(); rc != 0 {
		t.Fatalf("%d RESET_VIDEO while the IDR on the wire is uncredited", rc)
	}

	// Return exact cumulative credits for the sent frames (clamping verified separately).
	sub.OnCredit(lastSeq)
	waitUntil(t, 2*time.Second, func() bool { return sess.ResetVideoCount() >= 1 })
	if rc := sess.ResetVideoCount(); rc > 2 {
		t.Fatalf("RESET_VIDEO not rate-limited: sent %d in <1s", rc)
	}

	// Fake emits new epoch after drop; subscriber must resume with config prepended to IDR!
	_ = writeFakeScrcpySessionMeta(vc, 1080, 2400, false)
	_ = writeFakeScrcpyPacket(vc, true, false, 0, cfgBytes)
	_ = writeFakeScrcpyPacket(vc, false, true, 50000, idrBytes)

	resumedCtx, resumedCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer resumedCancel()
	gotResumedIDR := false
	for !gotResumedIDR {
		e, ok := sub.NextEvent(resumedCtx)
		if !ok {
			t.Fatalf("did not receive resumed keyframe after crediting")
		}
		if e.video != nil && (e.video.Flags&FlagVideoKeyFrame) != 0 && e.video.Epoch >= 2 {
			if !bytes.HasPrefix(e.video.AnnexB, cfgBytes) {
				t.Fatalf("resumed keyframe after drop missing prepended SPS/PPS config")
			}
			gotResumedIDR = true
		}
	}
}

func TestOpcodeAllowlistAndRightsEnforcement(t *testing.T) {
	// 1. ValidateCallerScrcpyOpcode must allow ONLY 0..4 and refuse every 5..255!
	for op := 0; op <= 255; op++ {
		err := ValidateCallerScrcpyOpcode(uint8(op))
		if op <= 4 {
			if err != nil {
				t.Fatalf("allowlisted opcode %d was refused: %v", op, err)
			}
		} else {
			if err == nil || envelope.As(err).Code != envelope.CodeServiceNotAllowed {
				t.Fatalf("disallowed opcode %d was NOT refused with service_not_allowed: %v", op, err)
			}
		}
	}

	// 2. Live session under `view` refuses EVERY input op (even allowlisted ones) and writes ZERO bytes to control socket.
	t.Run("view_refuses_all_inputs", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-view1", 1)
		defer bridge.Close()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge:   bridge,
			StateDir: t.TempDir(),
			Rights:   RightsView,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		for i, msg := range []InputMessage{
			{ID: 1, Epoch: 1, Op: "touch", Action: "down", PointerID: 1, X: 10, Y: 10},
			{ID: 2, Epoch: 1, Op: "key", Action: "down", Keycode: 4},
			{ID: 3, Epoch: 1, Op: "text", Text: "hi"},
			{ID: 4, Epoch: 1, Op: "scroll", X: 10, Y: 10, VScroll: 1},
			{ID: 5, Epoch: 1, Op: "back_or_screen_on", Action: "down"},
		} {
			ack, _ := sess.HandleInput(1, uint64(i), msg)
			if ack.OK || ack.Code != envelope.CodeServiceNotAllowed {
				t.Fatalf("view rights accepted %s: %+v", msg.Op, ack)
			}
		}
		fake.mu.Lock()
		fake.lastInst.mu.Lock()
		nCtrl := len(fake.lastInst.ctrlMsgs)
		fake.lastInst.mu.Unlock()
		fake.mu.Unlock()
		if nCtrl != 0 {
			t.Fatalf("expected 0 control messages written under view, got %d", nCtrl)
		}
	})

	// 3. Live session under `interact` accepts all 5 allowlisted ops and refuses EVERY disallowed op (5..22).
	t.Run("interact_allows_5_and_refuses_every_disallowed_opcode", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-int1", 1)
		defer bridge.Close()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge:   bridge,
			StateDir: t.TempDir(),
			Rights:   RightsInteract,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		var lastID uint64
		// Every disallowed named op and every numeric opcode 5..22 must be refused.
		disallowedNames := []string{
			"expand_notification_panel",
			"expand_settings_panel",
			"collapse_panels",
			"get_clipboard",
			"set_clipboard",
			"set_display_power",
			"rotate_device",
			"uhid_create",
			"uhid_input",
			"uhid_destroy",
			"open_hard_keyboard_settings",
			"start_app",
			"reset_video",
			"camera_set_torch",
			"camera_zoom_in",
			"camera_zoom_out",
			"resize_display",
			"scan_file",
		}
		for _, opName := range disallowedNames {
			ack, nextID := sess.HandleInput(1, lastID, InputMessage{ID: lastID + 1, Epoch: 1, Op: opName})
			if ack.OK || ack.Code != envelope.CodeServiceNotAllowed {
				t.Fatalf("disallowed op %q was not refused: %+v", opName, ack)
			}
			lastID = nextID
		}
		for rawOp := uint8(5); rawOp <= ScrcpyMaxKnownOpcode; rawOp++ {
			opCopy := rawOp
			ack, nextID := sess.HandleInput(1, lastID, InputMessage{
				ID:           lastID + 1,
				Epoch:        1,
				Op:           "key",
				Action:       "down",
				Keycode:      4,
				ScrcpyOpcode: &opCopy,
			})
			if ack.OK || ack.Code != envelope.CodeServiceNotAllowed {
				t.Fatalf("disallowed scrcpy_opcode %d was not refused: %+v", rawOp, ack)
			}
			lastID = nextID
		}

		// Confirm ZERO bytes reached the control socket so far.
		fake.mu.Lock()
		fake.lastInst.mu.Lock()
		beforeCount := len(fake.lastInst.ctrlMsgs)
		fake.lastInst.mu.Unlock()
		fake.mu.Unlock()
		if beforeCount != 0 {
			t.Fatalf("disallowed opcodes leaked %d control writes", beforeCount)
		}

		// Now execute all 5 allowlisted ops and verify exact scrcpy wire opcodes received.
		allowed := []InputMessage{
			{ID: 10, Epoch: 1, Op: "key", Action: "down", Keycode: 4},
			{ID: 11, Epoch: 1, Op: "key", Action: "up", Keycode: 4},
			{ID: 12, Epoch: 1, Op: "text", Text: "hello"},
			{ID: 13, Epoch: 1, Op: "touch", Action: "down", PointerID: 1, X: 200, Y: 300},
			{ID: 14, Epoch: 1, Op: "touch", Action: "up", PointerID: 1, X: 200, Y: 300},
			{ID: 15, Epoch: 1, Op: "scroll", X: 200, Y: 300, VScroll: -2.0},
			{ID: 16, Epoch: 1, Op: "back_or_screen_on", Action: "down"},
		}
		for _, m := range allowed {
			ack, nextID := sess.HandleInput(1, lastID, m)
			if !ack.OK {
				t.Fatalf("allowlisted op %s failed: %+v", m.Op, ack)
			}
			lastID = nextID
		}
		// Non-monotonic id must be refused.
		if ack, _ := sess.HandleInput(1, lastID, InputMessage{ID: 16, Epoch: 1, Op: "text", Text: "dup"}); ack.OK || ack.Code != envelope.CodeInvalidInput {
			t.Fatalf("expected non-monotonic id refusal, got %+v", ack)
		}

		waitUntil(t, 2*time.Second, func() bool {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			fake.lastInst.mu.Lock()
			defer fake.lastInst.mu.Unlock()
			return len(fake.lastInst.ctrlMsgs) == len(allowed)
		})
	})
}

func TestMoveCoalescingAndPressedReleaseOnDisconnect(t *testing.T) {
	// 1. Unit-test MOVE coalescing inside ControlWriter with a gated writer.
	gate := make(chan struct{})
	var (
		mu      sync.Mutex
		written [][]byte
	)
	gatedWriter := writerFunc(func(p []byte) (int, error) {
		<-gate
		mu.Lock()
		written = append(written, append([]byte(nil), p...))
		mu.Unlock()
		return len(p), nil
	})
	cw := NewControlWriter(gatedWriter)
	defer cw.CloseBarrier(nil)

	var wg sync.WaitGroup
	// 1st write blocks on gate (DOWN)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = cw.EnqueueTouchReliable(1, 1, 1, EncodeScrcpyInjectTouch(AndroidActionDown, 1, 10, 10, 100, 100, 1, 0, 0))
	}()
	time.Sleep(20 * time.Millisecond)

	// Queue 3 MOVEs for client 1 pointer 1 epoch 1 while writer is busy: should coalesce into ONE MOVE with final x=30!
	for _, x := range []int32{15, 20, 30} {
		wg.Add(1)
		go func(cx int32) {
			defer wg.Done()
			_, _ = cw.EnqueueMove(1, 1, 1, EncodeScrcpyInjectTouch(AndroidActionMove, 1, cx, 10, 100, 100, 1, 0, 0))
		}(x)
		time.Sleep(5 * time.Millisecond)
	}
	// Follow with reliable UP
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = cw.EnqueueTouchReliable(1, 1, 1, EncodeScrcpyInjectTouch(AndroidActionUp, 1, 30, 10, 100, 100, 0, 0, 0))
	}()
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	mu.Lock()
	if len(written) != 3 {
		t.Fatalf("expected 3 written touch events (DOWN, coalesced MOVE, UP), got %d", len(written))
	}
	// Verify coalesced MOVE carries final X=30.
	moveX := int32(binary.BigEndian.Uint32(written[1][10:14]))
	if written[1][1] != AndroidActionMove || moveX != 30 {
		t.Fatalf("coalesced MOVE has action=%d x=%d, want move x=30", written[1][1], moveX)
	}
	mu.Unlock()

	// 2. End-to-end disconnect release: client presses pointer + key and disconnects
	// without sending UP; host must emit CANCEL + key UP while generation is still held!
	fake := startFakeUpstreamADB(t, "emulator-5554")
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-rel1", 1)
	defer bridge.Close()

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: t.TempDir(),
		Rights:   RightsInteract,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sockPath := filepath.Join(shortTempDir(t), "screen.sock")
	srv, err := StartSocketServer(SocketServerConfig{Session: sess, ExplicitSocketPath: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	cl, err := Dial(context.Background(), sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.SendInput(context.Background(), InputMessage{
		ID: 1, Epoch: 1, Op: "touch", Action: "down", PointerID: 7, X: 50, Y: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.SendInput(context.Background(), InputMessage{
		ID: 2, Epoch: 1, Op: "key", Action: "down", Keycode: 24,
	}); err != nil {
		t.Fatal(err)
	}
	// Abruptly disconnect client without releasing pointer 7 or key 24!
	_ = cl.Close()

	waitUntil(t, 2*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.lastInst.mu.Lock()
		defer fake.lastInst.mu.Unlock()
		sawCancel := false
		sawKeyUp := false
		for _, m := range fake.lastInst.ctrlMsgs {
			if m[0] == ScrcpyTypeInjectTouchEvent && m[1] == AndroidActionCancel {
				sawCancel = true
			}
			if m[0] == ScrcpyTypeInjectKeycode && m[1] == AndroidActionUp {
				sawKeyUp = true
			}
		}
		return sawCancel && sawKeyUp
	})
}

// lateWrites counts the writes that begin or end after the barrier. Each takes
// a while, so a barrier that does not wait for one is seen.
type lateWrites struct {
	io.Writer
	after *atomic.Bool
	n     *atomic.Int64
}

func (w lateWrites) Write(b []byte) (int, error) {
	early := !w.after.Load()
	time.Sleep(time.Millisecond)
	n, err := w.Writer.Write(b)
	if !early || w.after.Load() {
		w.n.Add(1)
	}
	return n, err
}

func TestRevokeDataBarrierZeroHostWritesAfterReturn(t *testing.T) {
	fake := startFakeUpstreamADB(t, "emulator-5554")
	var (
		afterBarrier atomic.Bool
		postWrites   atomic.Int64
	)
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-rev1", 1)
	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: t.TempDir(),
		Rights:   RightsInteract,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	// Counted where the host writes: the device may read a write from before
	// the barrier after it.
	sess.ctrlWriter.mu.Lock()
	sess.ctrlWriter.w = lateWrites{sess.ctrlWriter.w, &afterBarrier, &postWrites}
	sess.ctrlWriter.mu.Unlock()

	stopHammer := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(cid uint64) {
			defer wg.Done()
			var id uint64
			for {
				select {
				case <-stopHammer:
					return
				default:
					id++
					_, _ = sess.HandleInput(cid, id-1, InputMessage{
						ID: id, Epoch: 1, Op: "key", Action: "down", Keycode: 4,
					})
				}
			}
		}(uint64(g + 1))
	}

	time.Sleep(40 * time.Millisecond)

	// Invoke HostBridge.Revoke (which runs RevokeDataBarrier in Phase 1).
	if err := bridge.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("bridge.Revoke failed: %v", err)
	}
	// Mark barrier returned — ZERO writes to the control socket from here on!
	afterBarrier.Store(true)

	// Continue hammering after barrier returned.
	time.Sleep(80 * time.Millisecond)
	close(stopHammer)
	wg.Wait()

	if n := postWrites.Load(); n != 0 {
		t.Fatalf("observed %d host control writes AFTER RevokeDataBarrier returned", n)
	}
}

func TestTeardownAndJournalReconciliationScenarios(t *testing.T) {
	// Scenario 1: Crash during upload (journal written, partial jar on device, no server started).
	t.Run("crash_during_upload", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		stateDir := t.TempDir()
		rec := store.ScreenJournalRecord{
			LeaseID:   "sl-crash-up",
			Fence:     1,
			SCID:      "01020304",
			JarPath:   JarPathFor(1, "01020304"),
			StartedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if err := store.RecordScreenJournal(stateDir, fake.serial, rec); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.files[rec.JarPath] = []byte("partial-jar-bytes")
		fake.mu.Unlock()

		// Effective cleanup_pending must detect the unreconciled journal.
		eff, err := store.ReadEffectiveCleanupPending(stateDir, time.Now(), func(int) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if _, parked := eff[fake.serial]; !parked {
			t.Fatalf("expected slot parked in ReadEffectiveCleanupPending after crash during upload")
		}

		// Starting a new screen session must be refused until reconciled.
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-new1", 2)
		defer bridge.Close()
		if _, err := StartSession(context.Background(), SessionConfig{
			Bridge: bridge, StateDir: stateDir, Rights: RightsView,
		}); err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected CodeCleanupPending before reconciliation, got %v", err)
		}

		// Reconcile removes partial jar and clears journal.
		if err := ReconcileScreenJournals(context.Background(), fake.dialer(), stateDir, fake.serial); err != nil {
			t.Fatalf("ReconcileScreenJournals failed: %v", err)
		}
		fake.mu.Lock()
		_, jarStillThere := fake.files[rec.JarPath]
		fake.mu.Unlock()
		if jarStillThere {
			t.Fatalf("partial jar still present after reconciliation")
		}
		if recs, _ := store.ReadScreenJournalsForSerial(stateDir, fake.serial); len(recs) != 0 {
			t.Fatalf("journal not cleared after reconciliation: %+v", recs)
		}
	})

	// Scenario 2: Crash after launch before PID recorded (PID == 0 in journal, server running).
	t.Run("crash_after_launch_before_pid_recorded", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		stateDir := t.TempDir()
		rec := store.ScreenJournalRecord{
			LeaseID:   "sl-crash-pid0",
			Fence:     3,
			SCID:      "0a0b0c0d",
			JarPath:   JarPathFor(3, "0a0b0c0d"),
			StartedAt: time.Now().UTC().Format(time.RFC3339),
			PID:       0, // PID never recorded before crash!
		}
		if err := store.RecordScreenJournal(stateDir, fake.serial, rec); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.files[rec.JarPath] = []byte("jar")
		fake.procs[7777] = &fakeProc{
			pid:     7777,
			cmdline: "app_process / com.genymobile.scrcpy.Server 5.0.1 scid=0a0b0c0d video_source=display",
			scid:    "0a0b0c0d",
			jarPath: rec.JarPath,
			alive:   true,
		}
		fake.mu.Unlock()

		if err := ReconcileScreenJournals(context.Background(), fake.dialer(), stateDir, fake.serial); err != nil {
			t.Fatalf("ReconcileScreenJournals failed: %v", err)
		}
		fake.mu.Lock()
		alive := fake.procs[7777].alive
		_, jarExists := fake.files[rec.JarPath]
		fake.mu.Unlock()
		if alive || jarExists {
			t.Fatalf("reconcile failed to kill exact scid process (alive=%v) or remove jar (exists=%v)", alive, jarExists)
		}
	})

	// Scenario 3: Jar already unlinked by scrcpy CleanUp.
	t.Run("jar_already_unlinked", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		fake.unlinkJarOnLaunch = true
		stateDir := t.TempDir()
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-unlink1", 4)
		defer bridge.Close()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge: bridge, StateDir: stateDir, Rights: RightsView,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Jar is already gone on device; teardown must still succeed cleanly.
		if err := sess.Close(); err != nil {
			t.Fatalf("teardown failed when jar was already unlinked: %v", err)
		}
		if recs, _ := store.ReadScreenJournalsForSerial(stateDir, fake.serial); len(recs) != 0 {
			t.Fatalf("journal not cleared after clean teardown: %+v", recs)
		}
	})

	// Scenario 4: PID reuse — unrelated process reuses recorded server PID, must NEVER be killed!
	t.Run("pid_reuse_never_kills_unrelated_process", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		stateDir := t.TempDir()
		rec := store.ScreenJournalRecord{
			LeaseID:   "sl-pidreuse",
			Fence:     5,
			SCID:      "11223344",
			JarPath:   JarPathFor(5, "11223344"),
			StartedAt: time.Now().UTC().Format(time.RFC3339),
			PID:       4242, // Old server PID, now reused by unrelated app!
		}
		if err := store.RecordScreenJournal(stateDir, fake.serial, rec); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.procs[4242] = &fakeProc{
			pid:     4242,
			cmdline: "com.unrelated.banking.app",
			alive:   true,
		}
		fake.mu.Unlock()

		if err := ReconcileScreenJournals(context.Background(), fake.dialer(), stateDir, fake.serial); err != nil {
			t.Fatalf("ReconcileScreenJournals failed: %v", err)
		}
		fake.mu.Lock()
		unrelatedAlive := fake.procs[4242].alive
		fake.mu.Unlock()
		if !unrelatedAlive {
			t.Fatalf("PID reuse bug: unrelated process PID 4242 was killed!")
		}
	})

	// Scenario 5: Unobservable device -> parks cleanup_pending, keeps journal, refuses new session until reattach + reconcile.
	t.Run("unobservable_device_parks_cleanup_pending_and_recovers", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "emulator-5554")
		stateDir := t.TempDir()
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-off1", 6)
		defer bridge.Close()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge:          bridge,
			StateDir:        stateDir,
			Rights:          RightsView,
			TeardownTimeout: 250 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Device disappears before teardown!
		fake.mu.Lock()
		fake.offline = true
		fake.mu.Unlock()

		closeErr := sess.Close()
		if closeErr == nil || envelope.As(closeErr).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected CodeCleanupPending on unobservable teardown, got %v", closeErr)
		}
		// Journal AND cleanup_pending marker must both remain on disk!
		if recs, err := store.ReadScreenJournalsForSerial(stateDir, fake.serial); err != nil || len(recs) != 1 {
			t.Fatalf("expected 1 preserved journal on disk, got len=%d err=%v", len(recs), err)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); err != nil {
			t.Fatalf("expected cleanup_pending marker on disk: %v", err)
		}

		// Reattach device: new screen session is STILL refused until reconciled!
		fake.mu.Lock()
		fake.offline = false
		fake.mu.Unlock()

		bridge2 := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-off2", 7)
		defer bridge2.Close()
		if _, err := StartSession(context.Background(), SessionConfig{
			Bridge: bridge2, StateDir: stateDir, Rights: RightsView,
		}); err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected CodeCleanupPending before reconciliation, got %v", err)
		}

		// Reconcile on reattach clears journal and cleanup_pending, allowing new session!
		if err := ReconcileScreenJournals(context.Background(), fake.dialer(), stateDir, fake.serial); err != nil {
			t.Fatalf("ReconcileScreenJournals on reattach failed: %v", err)
		}
		sess2, err := StartSession(context.Background(), SessionConfig{
			Bridge: bridge2, StateDir: stateDir, Rights: RightsView,
		})
		if err != nil {
			t.Fatalf("StartSession after reconciliation failed: %v", err)
		}
		if err := sess2.Close(); err != nil {
			t.Fatalf("sess2.Close failed: %v", err)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func assertNoAliveScrcpyProcs(t *testing.T, fake *fakeUpstreamADB) {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for pid, p := range fake.procs {
		if p.alive && strings.Contains(p.cmdline, "com.genymobile.scrcpy.Server") {
			t.Fatalf("lingering scrcpy server pid=%d (%s) after abort", pid, p.cmdline)
		}
	}
	if len(fake.files) != 0 {
		t.Fatalf("lingering jar files after abort: %v", fake.files)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "ds-scr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func TestScreenSocketPermissions0600Inside0500Dir(t *testing.T) {
	fake := startFakeUpstreamADB(t, "emulator-5554")
	shortRoot := shortTempDir(t)

	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-perm1234", 1)
	defer bridge.Close()
	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge: bridge, StateDir: shortRoot, Rights: RightsInteract,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	srv, err := StartSocketServer(SocketServerConfig{
		Session:  sess,
		StateDir: shortRoot,
		LeaseID:  "sl-perm1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	dirFi, err := os.Stat(filepath.Dir(srv.SocketPath()))
	if err != nil {
		t.Fatal(err)
	}
	if dirFi.Mode().Perm() != 0o500 {
		t.Fatalf("lease socket dir perm = %04o, want 0500", dirFi.Mode().Perm())
	}
	sockFi, err := os.Stat(srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	if sockFi.Mode().Perm() != 0o600 {
		t.Fatalf("screen.sock perm = %04o, want 0600", sockFi.Mode().Perm())
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(srv.SocketPath())); !os.IsNotExist(err) {
		t.Fatalf("expected lease socket dir removed on Close, got err=%v", err)
	}
	_ = fmt.Sprint()
}

// --- Round 1 Audit Regression Tests ---

func TestCleanupShellScriptNoSelfMatchAndJarBinding(t *testing.T) {
	scid := "0a1b2c3d"
	jarPath := JarPathFor(9, scid)

	// 1. Verify generated script never contains contiguous literal needle in sh -c argv.
	cleanCmd, err := BuildCleanupAndVerifyCommand(jarPath, scid)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cleanCmd, "com.genymobile.scrcpy.Server") || strings.Contains(cleanCmd, "scid="+scid) {
		t.Fatalf("cleanup shell command contains contiguous literal needle (would self-match in /proc/$$/cmdline)")
	}
	verifyCmd, err := BuildVerifyOnlyCommand(jarPath, scid)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(verifyCmd, "kill ") || strings.Contains(verifyCmd, "rm -f") {
		t.Fatalf("BuildVerifyOnlyCommand must be strictly read-only, got: %s", verifyCmd)
	}

	// 2. Execute real /bin/sh against a fake /proc tree to prove exact matching:
	//    - sh's own cmdline does NOT match
	//    - app_process with wrong CLASSPATH jar does NOT match
	//    - app_process with exact scid + exact CLASSPATH jar DOES match
	//    - missing proc dir fails closed with DS_SCREEN_DIRTY=proc_unreadable
	fakeProc := t.TempDir()
	writeFakeProc := func(pid int, cmdline, environ string) {
		pdir := filepath.Join(fakeProc, fmt.Sprintf("%d", pid))
		if err := os.MkdirAll(pdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(cmdline), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "environ"), []byte(environ), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Unrelated shell running the cleanup script itself:
	writeFakeProc(1001, "/system/bin/sh\x00-c\x00com.genymobile.scrcpy.Server scid="+scid+"\x00", "PATH=/bin\x00")
	// app_process with matching scid but DIFFERENT jar path, OLD_CLASSPATH, or .jar.bak suffix:
	writeFakeProc(1002, "/system/bin/app_process64\x00/\x00com.genymobile.scrcpy.Server\x005.0.1\x00scid="+scid+"\x00", "CLASSPATH=/data/local/tmp/ds-screen-99-deadbeef.jar\x00")
	writeFakeProc(1004, "/system/bin/app_process64\x00/\x00com.genymobile.scrcpy.Server\x005.0.1\x00scid="+scid+"\x00", "OLD_CLASSPATH="+jarPath+"\x00")
	writeFakeProc(1005, "/system/bin/app_process64\x00/\x00com.genymobile.scrcpy.Server\x005.0.1\x00scid="+scid+"\x00", "CLASSPATH="+jarPath+".bak\x00")

	cmd, err := buildCleanupOrVerifyCommand(fakeProc, jarPath, scid, lookOnly)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput()
	if err != nil || !hasExactCleanSentinel(string(out)) {
		t.Fatalf("expected clean when only sh, mismatched-jar, OLD_CLASSPATH, and .jar.bak procs exist; err=%v out=%q", err, string(out))
	}

	// Matching app_process with UNREADABLE environ (simulates PTRACE_MODE_READ_FSCREDS EACCES)
	// must NOT be silently skipped as DS_SCREEN_CLEAN=1.
	writeFakeProc(1006, "/system/bin/app_process64\x00/\x00com.genymobile.scrcpy.Server\x005.0.1\x00scid="+scid+"\x00", "CLASSPATH="+jarPath+"\x00")
	env1006 := filepath.Join(fakeProc, "1006", "environ")
	if err := os.Chmod(env1006, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(env1006, 0o644) })
	outUnreadableEnv, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput()
	if err != nil || hasExactCleanSentinel(string(outUnreadableEnv)) || !strings.Contains(string(outUnreadableEnv), "1006") {
		t.Fatalf("unreadable environ must not report DS_SCREEN_CLEAN=1; err=%v out=%q", err, string(outUnreadableEnv))
	}
	_ = os.RemoveAll(filepath.Join(fakeProc, "1006"))

	// Now add the exact target app_process (matching scid AND exact CLASSPATH=jarPath):
	writeFakeProc(1003, "/system/bin/app_process64\x00/\x00com.genymobile.scrcpy.Server\x005.0.1\x00scid="+scid+"\x00", "CLASSPATH="+jarPath+"\x00")
	out2, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput()
	if err != nil || hasExactCleanSentinel(string(out2)) || !strings.Contains(string(out2), "1003") {
		t.Fatalf("expected DS_SCREEN_DIRTY matching exact target pid 1003; err=%v out=%q", err, string(out2))
	}

	// Unreadable/missing proc root must fail closed.
	missingProcCmd, err := buildCleanupOrVerifyCommand(filepath.Join(t.TempDir(), "no-proc"), jarPath, scid, lookOnly)
	if err != nil {
		t.Fatal(err)
	}
	out3, err := exec.Command("/bin/sh", "-c", missingProcCmd).CombinedOutput()
	if err != nil || hasExactCleanSentinel(string(out3)) || !strings.Contains(string(out3), "proc_unreadable") {
		t.Fatalf("expected fail-closed proc_unreadable, got err=%v out=%q", err, string(out3))
	}
}

func TestCreditClampingResetBeforeCreditRecoveryAndDeferredFreshShot(t *testing.T) {
	// 1. OnCredit above lastSentSeq must clamp to lastSentSeq and never pre-credit future frames.
	//    And ComputeCreditWindow is ceil((RTT + cadence + consumer slack) x
	//    FPS) + 2, capped at one second of video (v0.9.0 spec §12): 80 ms on
	//    QUIC, 250 ms on relay, never the old 16..120 frames.
	for _, c := range []struct {
		rtt, cadence time.Duration
		fps, want    int
	}{
		{8 * time.Millisecond, CreditCadenceDirect, 60, 11},  // LAN: (8+80+50) ms x 60 = 8.3 -> 9 + 2
		{70 * time.Millisecond, CreditCadenceDirect, 60, 14}, // direct_p2p: 200 ms x 60 = 12 + 2
		{110 * time.Millisecond, CreditCadenceRelay, 20, 11}, // relay: 410 ms x 20 = 8.2 -> 9 + 2
		{300 * time.Millisecond, CreditCadenceRelay, 20, 14}, // B2: 600 ms x 20 = 12 + 2
		{2 * time.Second, CreditCadenceRelay, 20, 20},        // capped at 1 s of video
		{0, CreditCadenceDirect, 60, 19},                     // pre-RTT: assumes 150 ms
		{1 * time.Millisecond, CreditCadenceDirect, 2, 4},    // floor
	} {
		if got := ComputeCreditWindow(c.rtt, c.cadence, c.fps); got != c.want {
			t.Fatalf("ComputeCreditWindow(%s, %s, %d) = %d, want %d", c.rtt, c.cadence, c.fps, got, c.want)
		}
	}
	cw := NewCreditWindow(2, 20)
	cw.OnSend(1)
	cw.OnSend(2)
	cw.OnCredit(999) // tries to pre-credit future frames!
	if cw.InFlight() != 0 {
		t.Fatalf("InFlight after crediting sent frames = %d, want 0", cw.InFlight())
	}
	cw.OnSend(3)
	cw.OnSend(4)
	if cw.InFlight() != 2 || cw.CanSend() {
		t.Fatalf("pre-credit bypass bug: after sending 3,4 InFlight=%d CanSend=%v (want 2, false)", cw.InFlight(), cw.CanSend())
	}

	// 2. Reset IDR arriving BEFORE credit returns must not hang a static screen once credit arrives;
	//    and back-to-back shot --fresh during 1s cooldown must recover via deferred reset timer.
	fake := startFakeUpstreamADB(t, "emulator-5554")
	fake.autoEmitFrames = false
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-r1flow", 1)
	defer bridge.Close()

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:              bridge,
		StateDir:            t.TempDir(),
		Rights:              RightsView,
		InitialCreditWindow: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sub, err := sess.Subscribe(false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Unsubscribe(sub)
	_, _ = sub.NextEvent(context.Background()) // drain hello

	fake.mu.Lock()
	vc := fake.lastInst.videoConn
	fake.mu.Unlock()
	cfgBytes := mustHex(t, testH264ConfigHex)
	idrBytes := mustHex(t, testH264IDRHex)
	deltaBytes := mustHex(t, testH264DeltaHex)

	// Send 1 IDR -> fills window=1 when popped.
	_ = writeFakeScrcpyPacket(vc, true, false, 0, cfgBytes)
	_ = writeFakeScrcpyPacket(vc, false, true, 1000, idrBytes)
	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	var firstSeq uint64
	for firstSeq == 0 {
		ev, ok := sub.NextEvent(ctx1)
		if !ok {
			t.Fatalf("did not receive first IDR")
		}
		if ev.video != nil {
			firstSeq = ev.video.Seq
		}
	}
	cancel1()

	// The window (1) is full: a delta and a reset IDR arriving before
	// credit returns are queued, never popped (credit is decoupled from
	// the host queue and charged on pop, v0.9.0 spec §12).
	_ = writeFakeScrcpyPacket(vc, false, false, 2000, deltaBytes)
	_ = writeFakeScrcpySessionMeta(vc, 1080, 2400, false)
	_ = writeFakeScrcpyPacket(vc, true, false, 0, cfgBytes)
	_ = writeFakeScrcpyPacket(vc, false, true, 3000, idrBytes)
	waitUntil(t, 2*time.Second, func() bool {
		sub.mu.Lock()
		defer sub.mu.Unlock()
		for _, ev := range sub.queue {
			if ev.video != nil && ev.video.Flags&FlagVideoKeyFrame != 0 {
				return true
			}
		}
		return false
	})
	blocked, cancelBlocked := context.WithTimeout(context.Background(), 150*time.Millisecond)
	for {
		ev, ok := sub.NextEvent(blocked)
		if !ok {
			break
		}
		if ev.video != nil {
			t.Fatalf("video seq %d popped with the credit window full", ev.video.Seq)
		}
	}
	cancelBlocked()

	// Credit returns on a static screen: the queued reset IDR is delivered.
	sub.OnCredit(firstSeq)

	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	recovered := false
	for !recovered {
		ev, ok := sub.NextEvent(ctx2)
		if !ok {
			t.Fatalf("static screen hung after credit returned")
		}
		if ev.video != nil && (ev.video.Flags&FlagVideoKeyFrame) != 0 && ev.video.Epoch >= 2 {
			recovered = true
		} else if ev.video != nil {
			sub.OnCredit(ev.video.Seq)
		}
	}

	// 3. Back-to-back shot --fresh during the 1 s RESET_VIDEO cooldown must not hang:
	//    the coalesced cooldown timer fires RESET_VIDEO once the 1 s window elapses.
	shotSub, err := sess.Subscribe(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Unsubscribe(shotSub)
	ctx3, cancel3 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel3()
	gotFreshShot := false
	for !gotFreshShot {
		ev, ok := shotSub.NextEvent(ctx3)
		if !ok {
			t.Fatalf("deferred fresh shot hung during 1s RESET_VIDEO cooldown")
		}
		if ev.video != nil && (ev.video.Flags&FlagVideoKeyFrame) != 0 {
			gotFreshShot = true
		}
	}
}

func TestRevokeDataBarrierStuckWriteAndConcurrentCallers(t *testing.T) {
	// Prove RevokeDataBarrier unblocks a stuck control-socket Write by closing
	// controlStream BEFORE waiting on ctrlWriter, and blocks a second concurrent
	// caller until the first barrier completes.
	writeStarted := make(chan struct{})
	unblockWrite := make(chan struct{})
	var closeOnce sync.Once
	stuckConn := &stuckTestStream{
		onWrite: func() {
			select {
			case <-writeStarted:
			default:
				close(writeStarted)
			}
			<-unblockWrite
		},
		onClose: func() {
			closeOnce.Do(func() { close(unblockWrite) })
		},
	}

	cw := NewControlWriter(stuckConn)
	sess := &Session{
		controlStream: stuckConn,
		ctrlWriter:    cw,
		subs:          map[uint64]*Subscriber{},
		done:          make(chan struct{}),
		barrierDone:   make(chan struct{}),
	}

	// Start a write that blocks inside stuckConn.Write.
	go func() { _ = cw.EnqueueReliable([]byte{0}) }()
	<-writeStarted

	var wg sync.WaitGroup
	wg.Add(2)
	done1 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer wg.Done()
		sess.RevokeDataBarrier(envelope.CodePreempted, "revoke-1")
		close(done1)
	}()
	go func() {
		defer wg.Done()
		sess.RevokeDataBarrier(envelope.CodePreempted, "revoke-2")
		close(done2)
	}()

	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatalf("RevokeDataBarrier stalled on stuck control write")
	}
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatalf("concurrent RevokeDataBarrier did not complete")
	}
	wg.Wait()
}

type stuckTestStream struct {
	onWrite func()
	onClose func()
}

func (s *stuckTestStream) Read([]byte) (int, error) { return 0, fmt.Errorf("closed") }
func (s *stuckTestStream) Write(p []byte) (int, error) {
	s.onWrite()
	return 0, fmt.Errorf("closed")
}
func (s *stuckTestStream) Close() error {
	s.onClose()
	return nil
}

func TestPerClientMoveCoalescingStrictEpochAndUploadCrashHook(t *testing.T) {
	// 1. Two clients both using pointerID=1 must NOT coalesce each other's MOVEs.
	gate := make(chan struct{})
	var (
		mu      sync.Mutex
		written [][]byte
	)
	cw := NewControlWriter(writerFunc(func(p []byte) (int, error) {
		<-gate
		mu.Lock()
		written = append(written, append([]byte(nil), p...))
		mu.Unlock()
		return len(p), nil
	}))
	defer cw.CloseBarrier(nil)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		_ = cw.EnqueueTouchReliable(1, 1, 1, EncodeScrcpyInjectTouch(AndroidActionDown, 1, 10, 10, 100, 100, 1, 0, 0))
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		defer wg.Done()
		_, _ = cw.EnqueueMove(1, 1, 1, EncodeScrcpyInjectTouch(AndroidActionMove, 1, 20, 10, 100, 100, 1, 0, 0))
	}()
	time.Sleep(5 * time.Millisecond)
	go func() {
		defer wg.Done()
		_, _ = cw.EnqueueMove(2, 1, 1, EncodeScrcpyInjectTouch(AndroidActionMove, 1, 80, 10, 100, 100, 1, 0, 0))
	}()
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	mu.Lock()
	if len(written) != 3 {
		t.Fatalf("clients 1 and 2 MOVEs with pointerID=1 must not coalesce together: got %d writes, want 3", len(written))
	}
	mu.Unlock()

	// 2. key/text/back_or_screen_on with epoch=0 must fail with CodeSuperseded.
	for _, msg := range []InputMessage{
		{ID: 1, Epoch: 0, Op: "key", Action: "down", Keycode: 4},
		{ID: 1, Epoch: 0, Op: "text", Text: "hi"},
		{ID: 1, Epoch: 0, Op: "back_or_screen_on", Action: "down"},
	} {
		if _, _, _, _, _, _, err := ValidateAndEncodeInput(msg, RightsInteract, 0, 1, 1080, 2400); err == nil || envelope.As(err).Code != envelope.CodeSuperseded {
			t.Fatalf("op %s with epoch=0 was not rejected with superseded: %v", msg.Op, err)
		}
	}

	// 3. Real StartSession crash right after write-ahead journal (OnAfterJournal):
	//    journal stays on disk and blocks new sessions until reconciled.
	fake := startFakeUpstreamADB(t, "emulator-5554")
	stateDir := t.TempDir()
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-hookcrash", 1)
	defer bridge.Close()
	_, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: stateDir,
		Rights:   RightsView,
		OnAfterJournal: func(rec store.ScreenJournalRecord) error {
			return fmt.Errorf("simulated SIGKILL during upload")
		},
	})
	if err == nil {
		t.Fatalf("expected StartSession to fail on simulated crash")
	}
	if recs, _ := store.ReadScreenJournalsForSerial(stateDir, fake.serial); len(recs) != 1 {
		t.Fatalf("expected persisted write-ahead journal after upload crash, got %+v", recs)
	}
	if err := ReconcileScreenJournals(context.Background(), fake.dialer(), stateDir, fake.serial); err != nil {
		t.Fatalf("reconcile after upload crash failed: %v", err)
	}
}

func TestWatchEndFlushAndUnexpectedEOF(t *testing.T) {
	// 1. Session revoke flushes RecordEnd to watching clients before closing socket.
	fake := startFakeUpstreamADB(t, "emulator-5554")
	shortRoot := shortTempDir(t)
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-endflush", 1)
	defer bridge.Close()

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge: bridge, StateDir: shortRoot, Rights: RightsView,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := StartSocketServer(SocketServerConfig{
		Session:  sess,
		StateDir: shortRoot,
		LeaseID:  "sl-endflush",
	})
	if err != nil {
		_ = sess.Close()
		t.Fatal(err)
	}
	defer srv.Close()

	cl, err := Dial(context.Background(), srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	watchErrCh := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		_, werr := cl.Watch(context.Background(), &buf, false, 0)
		watchErrCh <- werr
	}()

	time.Sleep(80 * time.Millisecond)
	_ = sess.CloseWithReason(envelope.CodePreempted)

	select {
	case werr := <-watchErrCh:
		if werr == nil || envelope.As(werr).Code != envelope.CodePreempted {
			t.Fatalf("expected CodePreempted from RecordEnd flush, got %v", werr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Watch did not receive flushed RecordEnd")
	}

	// 2. Unexpected raw socket EOF (no RecordEnd) must return CodeSlotOffline, never nil.
	c1, c2 := net.Pipe()
	defer c1.Close()
	go func() {
		_ = WriteJSONRecord(c2, RecordHello, HelloMessage{
			Protocol: WireProtocol, Codec: CodecH264, Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
			Input: AndroidInputOps(), Epoch: 1, Width: 1080, Height: 2400, Rights: RightsView,
		})
		// Reply to echo RTT probe, then consume stream subscribe + credit and close abruptly.
		for range 3 {
			r, rerr := ReadRawRecord(c2)
			if rerr != nil {
				break
			}
			var ctl ControlMessage
			if DecodeJSONRecord(r.Body, &ctl) == nil && ctl.Op == "echo" {
				_ = WriteJSONRecord(c2, RecordAck, AckMessage{EchoNonce: ctl.Nonce})
			}
		}
		_ = c2.Close() // abrupt EOF without RecordEnd
	}()
	rec, err := ReadRawRecord(c1)
	if err != nil || rec.Type != RecordHello {
		t.Fatalf("read hello: %v", err)
	}
	rawCl := &Client{conn: c1, hello: HelloMessage{Protocol: WireProtocol, Codec: CodecH264, Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical, Epoch: 1, Width: 1080, Height: 2400}, pacer: NewCreditPacer(time.Now)}
	var out bytes.Buffer
	if _, err := rawCl.Watch(context.Background(), &out, true, 0); err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("expected CodeSlotOffline on unexpected EOF, got %v", err)
	}

	// 3. Input draining rejects new external inputs before ReleaseAllInputs runs.
	drainSess := &Session{
		subs:          map[uint64]*Subscriber{},
		gop:           NewGOPCache(1080, 2400, 2*1024*1024),
		rights:        RightsInteract,
		inputDraining: true,
	}
	ackCh, _ := drainSess.SubmitInput(1, 0, InputMessage{ID: 1, Epoch: 1, Op: "key", Action: "down", Keycode: 4})
	if ack := <-ackCh; ack.OK || ack.Code != envelope.CodePreempted {
		t.Fatalf("expected draining session to reject new input with CodePreempted, got %+v", ack)
	}
}

func TestStartSessionPreMutationOfflineDoesNotParkCleanupPending(t *testing.T) {
	t.Run("tport_device_offline", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "192.0.2.10:5555")
		fake.mu.Lock()
		fake.tportFailMsg = "device offline"
		fake.mu.Unlock()

		stateDir := t.TempDir()
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-preoff-tport", 1)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			TeardownTimeout:    250 * time.Millisecond,
			DeferDeviceCleanup: true,
		})
		bridge.WaitCleanup()

		if err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
			t.Fatalf("StartSession with offline tport = %v, want CodeSlotOffline", err)
		}
		if bridge.CleanupPending() {
			t.Fatalf("bridge falsely parked as cleanup_pending on pre-mutation device offline")
		}
		if _, statErr := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); !os.IsNotExist(statErr) {
			t.Fatalf("unexpected cleanup_pending marker on disk: %v", statErr)
		}
		if recs, jerr := store.ReadScreenJournalsForSerial(stateDir, fake.serial); jerr != nil || len(recs) != 0 {
			t.Fatalf("expected zero leftover screen journals after pre-mutation failure, got len=%d err=%v", len(recs), jerr)
		}

		// Recovery: once device comes back online, StartSession succeeds on the same bridge.
		fake.mu.Lock()
		fake.tportFailMsg = ""
		fake.mu.Unlock()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			DeferDeviceCleanup: true,
		})
		if err != nil {
			t.Fatalf("StartSession after device came back online failed: %v", err)
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("sess.Close: %v", err)
		}
	})

	t.Run("sync_service_device_offline", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "192.0.2.11:5555")
		fake.mu.Lock()
		fake.syncFailMsg = "device offline"
		fake.mu.Unlock()

		stateDir := t.TempDir()
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-preoff-sync", 1)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			TeardownTimeout:    250 * time.Millisecond,
			DeferDeviceCleanup: true,
		})
		bridge.WaitCleanup()

		if err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
			t.Fatalf("StartSession with offline sync: = %v, want CodeSlotOffline", err)
		}
		if bridge.CleanupPending() {
			t.Fatalf("bridge falsely parked as cleanup_pending when sync: failed before SEND")
		}
		if _, statErr := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); !os.IsNotExist(statErr) {
			t.Fatalf("unexpected cleanup_pending marker on disk: %v", statErr)
		}
		if recs, jerr := store.ReadScreenJournalsForSerial(stateDir, fake.serial); jerr != nil || len(recs) != 0 {
			t.Fatalf("expected zero leftover screen journals, got len=%d err=%v", len(recs), jerr)
		}
	})

	t.Run("transport_id_mismatch_pre_mutation", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "192.0.2.12:5555")
		stateDir := t.TempDir()
		bridge, err := adbbridge.New(adbbridge.Config{
			Meta: adbbridge.LeaseMeta{
				LeaseID:   "sl-preoff-tid",
				Slot:      fake.serial,
				Serial:    fake.serial,
				Fence:     1,
				Profile:   adbproto.ProfileFull,
				ExpiresAt: time.Now().Add(time.Hour),
			},
			Policy:                      adbproto.FullPolicy(),
			DialUpstream:                fake.dialer(),
			ExpectedUpstreamTransportID: 99, // upstream reports 11
		})
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()

		_, err = StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			TeardownTimeout:    250 * time.Millisecond,
			DeferDeviceCleanup: true,
		})
		bridge.WaitCleanup()

		if err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
			t.Fatalf("StartSession with transport_id mismatch = %v, want CodeSlotOffline", err)
		}
		if bridge.CleanupPending() {
			t.Fatalf("bridge falsely parked as cleanup_pending on pre-mutation transport_id mismatch")
		}
		if _, statErr := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); !os.IsNotExist(statErr) {
			t.Fatalf("unexpected cleanup_pending marker on disk: %v", statErr)
		}
		if recs, jerr := store.ReadScreenJournalsForSerial(stateDir, fake.serial); jerr != nil || len(recs) != 0 {
			t.Fatalf("expected zero leftover screen journals, got len=%d err=%v", len(recs), jerr)
		}
	})

	t.Run("post_mutation_sync_drop_still_parks_cleanup_pending", func(t *testing.T) {
		fake := startFakeUpstreamADB(t, "192.0.2.13:5555")
		fake.mu.Lock()
		fake.dropMidSyncAndGoOffline = true
		fake.mu.Unlock()

		stateDir := t.TempDir()
		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-postmut-drop", 1)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			TeardownTimeout:    250 * time.Millisecond,
			DeferDeviceCleanup: true,
		})
		bridge.WaitCleanup()

		if err == nil {
			t.Fatalf("expected StartSession to fail on mid-sync drop")
		}
		if !bridge.CleanupPending() {
			t.Fatalf("expected bridge to park cleanup_pending when device dropped mid-upload")
		}
		if _, statErr := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); statErr != nil {
			t.Fatalf("expected cleanup_pending marker on disk after mid-upload drop: %v", statErr)
		}
		if recs, jerr := store.ReadScreenJournalsForSerial(stateDir, fake.serial); jerr != nil || len(recs) != 1 {
			t.Fatalf("expected 1 preserved screen journal after mid-upload drop, got len=%d err=%v", len(recs), jerr)
		}
	})

	t.Run("pre_mutation_journal_remove_failure_durably_parks_cleanup_pending", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0500 does not restrict root")
		}
		fake := startFakeUpstreamADB(t, "192.0.2.14:5555")
		fake.mu.Lock()
		fake.tportFailMsg = "device offline"
		fake.mu.Unlock()

		stateDir := t.TempDir()
		jDir := store.ScreenJournalsDir(stateDir)
		t.Cleanup(func() { _ = os.Chmod(jDir, 0o700) })

		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-preoff-jrm", 1)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			DeferDeviceCleanup: true,
			OnAfterJournal: func(rec store.ScreenJournalRecord) error {
				// Make screen_journals/ read-only so RemoveScreenJournalEntry fails.
				return os.Chmod(jDir, 0o500)
			},
		})
		_ = os.Chmod(jDir, 0o700)

		if err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("StartSession with failed journal removal = %v, want CodeCleanupPending", err)
		}
		if !bridge.CleanupPending() {
			t.Fatalf("expected bridge.CleanupPending() == true when journal removal fails")
		}
		if _, statErr := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); statErr != nil {
			t.Fatalf("expected durable cleanup_pending marker on disk when journal removal fails: %v", statErr)
		}
	})

	t.Run("teardown_journal_remove_failure_durably_parks_cleanup_pending", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0500 does not restrict root")
		}
		fake := startFakeUpstreamADB(t, "192.0.2.15:5555")
		stateDir := t.TempDir()
		jDir := store.ScreenJournalsDir(stateDir)
		t.Cleanup(func() { _ = os.Chmod(jDir, 0o700) })

		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-tear-jrm", 1)
		defer bridge.Close()

		sess, err := StartSession(context.Background(), SessionConfig{
			Bridge:   bridge,
			StateDir: stateDir,
			Rights:   RightsView,
		})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		if err := os.Chmod(jDir, 0o500); err != nil {
			t.Fatal(err)
		}
		closeErr := sess.Close()
		_ = os.Chmod(jDir, 0o700)

		if closeErr == nil || envelope.As(closeErr).Code != envelope.CodeCleanupPending {
			t.Fatalf("Close with failed journal removal = %v, want CodeCleanupPending", closeErr)
		}
		if !bridge.CleanupPending() {
			t.Fatalf("expected bridge.CleanupPending() == true when teardown journal removal fails")
		}
		if _, statErr := os.Stat(store.CleanupPendingFile(stateDir, fake.serial)); statErr != nil {
			t.Fatalf("expected durable cleanup_pending marker on disk when teardown journal removal fails: %v", statErr)
		}
	})

	t.Run("journal_remove_and_cleanup_persist_failure_surfaces_both", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0500 does not restrict root")
		}
		fake := startFakeUpstreamADB(t, "192.0.2.16:5555")
		fake.mu.Lock()
		fake.tportFailMsg = "device offline"
		fake.mu.Unlock()

		stateDir := t.TempDir()
		jDir := store.ScreenJournalsDir(stateDir)
		cpDir := store.CleanupPendingDir(stateDir)
		if err := os.MkdirAll(cpDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(jDir, 0o700)
			_ = os.Chmod(cpDir, 0o700)
		})

		bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-preoff-jrm-persist", 1)
		defer bridge.Close()

		_, err := StartSession(context.Background(), SessionConfig{
			Bridge:             bridge,
			StateDir:           stateDir,
			Rights:             RightsDebug,
			DeferDeviceCleanup: true,
			OnAfterJournal: func(rec store.ScreenJournalRecord) error {
				if err := os.Chmod(jDir, 0o500); err != nil {
					return err
				}
				return os.Chmod(cpDir, 0o500)
			},
		})
		_ = os.Chmod(jDir, 0o700)
		_ = os.Chmod(cpDir, 0o700)

		if err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("StartSession = %v, want CodeCleanupPending", err)
		}
		if !strings.Contains(err.Error(), "persist cleanup_pending") {
			t.Fatalf("expected persistence failure surfaced in error, got %v", err)
		}
		if !bridge.CleanupPending() {
			t.Fatalf("expected bridge.CleanupPending() == true even when disk persistence fails")
		}
	})
}
