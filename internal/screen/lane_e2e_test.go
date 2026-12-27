package screen_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

func assertZeroSecretCloseReport(t *testing.T, rep tunnel.CloseReport, forbidden ...string) {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, bad := range forbidden {
		if bad != "" && strings.Contains(s, bad) {
			t.Fatalf("CloseReport leaked forbidden token %q: %s", bad, s)
		}
	}
}

// The screen over a direct route: the direct encoder defaults as a ceiling,
// screen.sock 0600 in a 0500 directory, reports without secrets, and an Owner
// Stop barrier after which nothing reaches the device while owner_revoked
// still does reach the Caller.
func TestScreenLaneDirectEndToEndAndBarrier(t *testing.T) {
	// Request values ABOVE direct defaults to prove host clamps down to 1920/60/8M.
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, ask: tunnel.ScreenOpenRequest{
		MaxSize:      4096,
		MaxFPS:       120,
		VideoBitRate: 20_000_000,
	}})

	if pair.caller.Path() != tunnel.PathDirectLAN {
		t.Fatalf("expected direct_lan path, got %q", pair.caller.Path())
	}

	// Check 0600 screen.sock inside 0500 lease directory.
	sockPath := pair.proxy.SocketPath()
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat screen.sock: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("screen.sock mode = %04o, want 0600", fi.Mode().Perm())
	}
	dirFI, err := os.Stat(filepath.Dir(sockPath))
	if err != nil {
		t.Fatalf("stat lease dir: %v", err)
	}
	if dirFI.Mode().Perm() != 0o500 {
		t.Fatalf("lease dir mode = %04o, want 0500", dirFI.Mode().Perm())
	}

	// No bound of the product: it ends a test that would wait for ever.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("screen.Dial over direct QUIC: %v", err)
	}
	defer cl.Close()

	if cl.Hello().Rights != screen.RightsInteract {
		t.Fatalf("hello rights = %q, want interact", cl.Hello().Rights)
	}

	// Verify direct encoder clamping (never raised above 1920/60/8M).
	instSCID, instJar, instArgs, ok := pair.upstream.LastInstanceInfo()
	if !ok {
		t.Fatal("expected fake scrcpy-server instance to be launched")
	}
	argsJoined := strings.Join(instArgs, " ")
	for _, want := range []string{"max_size=1920", "max_fps=60", "video_bit_rate=8000000"} {
		if !strings.Contains(argsJoined, want) {
			t.Fatalf("direct scrcpy args %q missing clamped default %q", argsJoined, want)
		}
	}

	// 1. Shot works over direct QUIC video stream.
	shot, err := cl.Shot(ctx, false)
	if err != nil {
		t.Fatalf("direct Shot: %v", err)
	}
	if len(shot.AnnexB) == 0 || shot.FrameCount == 0 {
		t.Fatalf("direct Shot returned empty video: %+v", shot)
	}

	// 2. Typed input (touch + text) works over dedicated direct QUIC input stream.
	secretText := "top-secret-password-xyz"
	ack, err := cl.SendInput(ctx, screen.InputMessage{
		Op: "text", Epoch: cl.Hello().Epoch, Text: secretText,
	})
	if err != nil || !ack.OK {
		t.Fatalf("direct SendInput text: ack=%+v err=%v", ack, err)
	}

	// 3. Watch receives framed video over direct QUIC.
	var watchBuf bytes.Buffer
	wcl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("Dial watch client: %v", err)
	}
	defer wcl.Close()
	wstats, err := wcl.Watch(ctx, &watchBuf, false, 2)
	if err != nil {
		t.Fatalf("direct Watch: %v", err)
	}
	if wstats.Frames < 2 || watchBuf.Len() == 0 {
		t.Fatalf("direct Watch stats=%+v buf=%d", wstats, watchBuf.Len())
	}

	// 4. RevokeDataBarrier: after barrier returns, zero newly admitted host
	//    control writes can occur, scrcpy-server & jar are cleaned up, AND
	//    owner_revoked still delivers over independent ctl lane.
	var barrierReturned atomic.Bool
	var postBarrierWrites atomic.Int64
	pair.upstream.SetOnControlWrite(func(_ uint8, _ []byte) {
		if barrierReturned.Load() {
			postBarrierWrites.Add(1)
		}
	})

	if err := pair.hostSess.RevokeDataBarrier(envelope.CodePreempted); err != nil {
		t.Fatalf("RevokeDataBarrier: %v", err)
	}
	barrierReturned.Store(true)

	// Attempt post-barrier input injection: must fail and produce zero host writes.
	_, _ = cl.SendInput(ctx, screen.InputMessage{Op: "key", Epoch: cl.Hello().Epoch, Action: "down", Keycode: 4})
	if postBarrierWrites.Load() != 0 {
		t.Fatalf("detected %d host control writes after RevokeDataBarrier", postBarrierWrites.Load())
	}

	// Independent ctl lane is STILL alive after RevokeDataBarrier for owner_revoked.
	if err := pair.host.SendTerminal(ctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked); err != nil {
		t.Fatalf("owner_revoked after RevokeDataBarrier: %v", err)
	}
	if _, ok := pair.remoteSess.TerminalNotice(); !ok {
		t.Fatalf("caller did not receive owner_revoked notice over ctl")
	}

	// Verify device cleanup (no alive scrcpy process and no jar left), once joined as the lease owner
	// does before it frees the slot.
	pair.bridge.WaitCleanup()
	if pair.upstream.HasAliveScrcpy(instSCID) {
		t.Fatalf("scrcpy-server %s still alive after RevokeDataBarrier", instSCID)
	}
	if pair.upstream.HasFile(instJar) {
		t.Fatalf("scrcpy jar %s still on device after RevokeDataBarrier", instJar)
	}

	if n := pair.relay.Caller.Dials.Load() + pair.relay.Host.Dials.Load(); n != 0 {
		t.Fatalf("%d connections to the broker while the direct route served", n)
	}

	// Verify CloseReport screen telemetry and zero secrets/IPs/input contents.
	_ = pair.hostSess.Close()
	hRep := pair.host.CloseReport()
	cRep := pair.remoteSess.CloseReport()
	if hRep.ScreenSessions != 1 || hRep.ScreenTxFrames == 0 || hRep.ScreenTxBytes == 0 {
		t.Fatalf("host CloseReport missing screen stats: %+v", hRep)
	}
	if cRep.ScreenSessions != 1 || cRep.ScreenRxFrames == 0 || cRep.ScreenRxBytes == 0 {
		t.Fatalf("caller CloseReport missing screen stats: %+v", cRep)
	}
	assertZeroSecretCloseReport(t, hRep, secretText, "127.0.0.1", "stun:", "USB-SCR-LANE")
	assertZeroSecretCloseReport(t, cRep, secretText, "127.0.0.1", "stun:", "USB-SCR-LANE")
}

// The capability matrix of info, view, interact and debug over the relay, with
// the relay's encoder defaults (1024/20/1M) as a ceiling.
func TestScreenLaneRelayCapabilityMatrix(t *testing.T) {
	// 1. info: fixed props allowed, shell refused, open_screen refused.
	t.Run("info", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsInfo})
		info, err := pair.remoteSess.DeviceInfo(ctx)
		if err != nil || info.State != "device" {
			t.Fatalf("info DeviceInfo = (%+v, %v), want state=device", info, err)
		}
		if _, err := pair.remoteSess.OpenService(ctx, "shell:id"); err == nil {
			t.Fatalf("info unexpectedly allowed shell:id")
		}
		if _, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil {
			t.Fatalf("info unexpectedly allowed open_screen")
		} else if _, ok := adbproto.IsServiceNotAllowed(err); !ok {
			t.Fatalf("info open_screen err = %v, want service_not_allowed", err)
		}
	})

	// 2. view: screen video + host-only RESET_VIDEO allowed; input, fixed props,
	//    state, features, and ADB shell ALL refused; Ticket.DeviceProps empty.
	t.Run("view", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsView, ask: tunnel.ScreenOpenRequest{
			MaxSize:      1920, // above relay default 1024 -> must clamp to 1024
			MaxFPS:       60,   // above relay default 20 -> must clamp to 20
			VideoBitRate: 8_000_000,
		}})
		if len(pair.ticket.DeviceProps) != 0 {
			t.Fatalf("view ticket unexpectedly carries DeviceProps: %+v", pair.ticket.DeviceProps)
		}
		// Fixed props, state, features, and shell must fail closed.
		if _, err := pair.remoteSess.DeviceInfo(ctx); err == nil {
			t.Fatalf("view unexpectedly allowed DeviceInfo")
		}
		if _, err := pair.remoteSess.DeviceFeatures(ctx); err == nil {
			t.Fatalf("view unexpectedly allowed DeviceFeatures")
		}
		for _, svc := range []string{"shell:id", "shell:getprop ro.product.model", "sync:", "localabstract:scrcpy_12345678"} {
			if _, err := pair.remoteSess.OpenService(ctx, svc); err == nil {
				t.Fatalf("view unexpectedly allowed ADB service %q", svc)
			}
		}

		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("view screen.Dial: %v", err)
		}
		defer cl.Close()

		// Verify relay defaults clamped to 1024/20/1M.
		_, _, instArgs, _ := pair.upstream.LastInstanceInfo()
		argsJoined := strings.Join(instArgs, " ")
		for _, want := range []string{"max_size=1024", "max_fps=20", "video_bit_rate=1000000"} {
			if !strings.Contains(argsJoined, want) {
				t.Fatalf("relay scrcpy args %q missing clamped default %q", argsJoined, want)
			}
		}

		// Shot + --fresh (host-only RESET_VIDEO) succeed.
		if _, err := cl.Shot(ctx, false); err != nil {
			t.Fatalf("view Shot: %v", err)
		}
		if _, err := cl.Shot(ctx, true); err != nil {
			t.Fatalf("view Shot --fresh: %v", err)
		}

		// Input MUST be refused under view.
		if _, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "touch", Epoch: cl.Hello().Epoch, Action: "down", X: 100, Y: 100,
		}); err == nil || envelope.As(err).Code != envelope.CodeServiceNotAllowed {
			t.Fatalf("view input err = %v, want service_not_allowed", err)
		}
	})

	// 3. interact: video + allowlisted input allowed; disallowed opcodes refused;
	//    fixed props, state, and ADB shell refused; caller lowering works.
	t.Run("interact", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsInteract, ask: tunnel.ScreenOpenRequest{
			MaxSize:      720,
			MaxFPS:       15,
			VideoBitRate: 500_000,
		}})
		if _, err := pair.remoteSess.DeviceInfo(ctx); err == nil {
			t.Fatalf("interact unexpectedly allowed DeviceInfo")
		}
		if _, err := pair.remoteSess.OpenService(ctx, "shell:id"); err == nil {
			t.Fatalf("interact unexpectedly allowed shell:id")
		}
		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("interact screen.Dial: %v", err)
		}
		defer cl.Close()

		// Verify caller lowering was honored.
		_, _, instArgs, _ := pair.upstream.LastInstanceInfo()
		argsJoined := strings.Join(instArgs, " ")
		for _, want := range []string{"max_size=720", "max_fps=15", "video_bit_rate=500000"} {
			if !strings.Contains(argsJoined, want) {
				t.Fatalf("relay lowered args %q missing %q", argsJoined, want)
			}
		}

		// Allowlisted input succeeds.
		if ack, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "key", Epoch: cl.Hello().Epoch, Action: "down", Keycode: 4,
		}); err != nil || !ack.OK {
			t.Fatalf("interact allowlisted key: ack=%+v err=%v", ack, err)
		}
		// Disallowed opcode (SET_CLIPBOARD = 9) refused.
		badOp := uint8(9)
		if _, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "key", Epoch: cl.Hello().Epoch, ScrcpyOpcode: &badOp, Action: "down", Keycode: 4,
		}); err == nil || envelope.As(err).Code != envelope.CodeServiceNotAllowed {
			t.Fatalf("interact disallowed opcode err = %v, want service_not_allowed", err)
		}
	})

	// 4. debug: both ADB shell/props AND screen video+input succeed, while
	//    forward/reverse/DevTools/localabstract:scrcpy* stay refused.
	t.Run("debug", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsDebug})
		info, err := pair.remoteSess.DeviceInfo(ctx)
		if err != nil || info.State != "device" {
			t.Fatalf("debug DeviceInfo = (%+v, %v)", info, err)
		}
		st, err := pair.remoteSess.OpenService(ctx, "shell:id")
		if err != nil {
			t.Fatalf("debug shell:id: %v", err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()
		for _, bad := range []string{"localabstract:chrome_devtools_remote", "localabstract:scrcpy_12345678"} {
			if _, err := pair.remoteSess.OpenService(ctx, bad); err == nil {
				t.Fatalf("debug unexpectedly allowed %q", bad)
			}
		}
		if err := pair.remoteSess.OpenReverse(ctx, 8080, func(io.ReadWriteCloser) {}); err == nil {
			t.Fatalf("debug unexpectedly allowed reverse")
		}
		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("debug screen.Dial: %v", err)
		}
		defer cl.Close()
		if _, err := cl.Shot(ctx, false); err != nil {
			t.Fatalf("debug Shot: %v", err)
		}
		var ack screen.AckMessage
		for {
			ack, err = cl.SendInput(ctx, screen.InputMessage{Op: "text", Epoch: cl.Hello().Epoch, Text: "hi"})
			if err == nil || envelope.As(err).Code != envelope.CodeSuperseded {
				break
			}
			// The keyframe that the shot asked for came after it was served, with
			// a new epoch. A Caller that watches nothing hears of that with its
			// next picture.
			if _, serr := cl.Shot(ctx, false); serr != nil {
				t.Fatalf("debug Shot of the new epoch: %v", serr)
			}
		}
		if err != nil || !ack.OK {
			t.Fatalf("debug SendInput: ack=%+v err=%v", ack, err)
		}
	})
}

// An Owner Stop over the relay releases what the Caller holds down before the
// barrier returns, and nothing is written afterwards.
func TestScreenLaneRelayRevokeDataBarrier(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-REL-REV")
	pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsInteract, up: up})

	cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cl.Close()

	// Press and HOLD a key (and a touch pointer) without releasing before Owner Stop!
	if ack, err := cl.SendInput(ctx, screen.InputMessage{Op: "key", Epoch: cl.Hello().Epoch, Action: "down", Keycode: 4}); err != nil || !ack.OK {
		t.Fatalf("pre-revoke key down: ack=%+v err=%v", ack, err)
	}
	if ack, err := cl.SendInput(ctx, screen.InputMessage{
		Op: "touch", Epoch: cl.Hello().Epoch, Action: "down", PointerID: 1,
		X: 100, Y: 200, Width: 1080, Height: 2400, Pressure: 1.0,
	}); err != nil || !ack.OK {
		t.Fatalf("pre-revoke touch down: ack=%+v err=%v", ack, err)
	}
	instSCID, instJar, _, _ := up.LastInstanceInfo()

	var barrierDone atomic.Bool
	var preBarrierKeyUp atomic.Int64
	var preBarrierTouchUp atomic.Int64
	var postWrites atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if barrierDone.Load() {
			postWrites.Add(1)
			return
		}
		// scrcpy INJECT_KEYCODE=0 with action UP=1 at raw[1];
		// scrcpy INJECT_TOUCH_EVENT=2 with action UP=1 or CANCEL=3 at raw[1].
		if op == 0 && len(raw) >= 2 && raw[1] == 1 {
			preBarrierKeyUp.Add(1)
		}
		if op == 2 && len(raw) >= 2 && (raw[1] == 1 || raw[1] == 3) {
			preBarrierTouchUp.Add(1)
		}
	})

	if err := pair.hostSess.RevokeDataBarrier(envelope.CodePreempted); err != nil {
		t.Fatalf("RevokeDataBarrier: %v", err)
	}
	// The barrier closed the control socket, so whatever the device reads
	// from now on was written before it returned; give its reader the time.
	for deadline := time.Now().Add(time.Second); (preBarrierKeyUp.Load() == 0 || preBarrierTouchUp.Load() == 0) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	barrierDone.Store(true)

	if preBarrierKeyUp.Load() == 0 || preBarrierTouchUp.Load() == 0 {
		t.Fatalf("expected synthetic UP/CANCEL before RevokeDataBarrier returned, got keyUp=%d touchUp=%d",
			preBarrierKeyUp.Load(), preBarrierTouchUp.Load())
	}

	_, _ = cl.SendInput(ctx, screen.InputMessage{Op: "key", Epoch: cl.Hello().Epoch, Action: "up", Keycode: 4})
	if postWrites.Load() != 0 {
		t.Fatalf("detected %d post-barrier host control writes", postWrites.Load())
	}

	nctx, ncancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ncancel()
	if err := pair.host.SendTerminal(nctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked); err != nil {
		t.Fatalf("owner_revoked after relay barrier: %v", err)
	}
	pair.bridge.WaitCleanup() // as the lease owner does before it frees the slot
	if up.HasAliveScrcpy(instSCID) || up.HasFile(instJar) {
		t.Fatalf("scrcpy cleanup incomplete after relay RevokeDataBarrier")
	}
}

// Input is answered promptly over a relay of 1.2 Mbps and 30 ms round trip that
// a 1 Mbps picture and a bulk transfer keep busy.
func TestScreenLaneRelaySaturationInputLatency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-REL-SAT2")
	up.SetContinuous(50*time.Millisecond, 6250) // 20 fps, 1 Mbps
	satPair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsDebug, up: up, relayDelay: 15 * time.Millisecond})
	for _, l := range satPair.relay.Links() {
		l.Rate.Store(150_000) // 1.2 Mbps each way
	}

	// 1. Measure baseline echo RTT before video starts.
	inClient, err := screen.Dial(ctx, satPair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial input client: %v", err)
	}
	defer inClient.Close()

	baseRTT, err := inClient.Echo(ctx, 100)
	if err != nil {
		t.Fatalf("baseline Echo: %v", err)
	}

	// 2. Start continuous 20 fps video watch client.
	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	wClient, err := screen.Dial(ctx, satPair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial watch client: %v", err)
	}
	defer wClient.Close()
	watchDone := make(chan struct{})
	var watchFrames atomic.Int64
	go func() {
		defer close(watchDone)
		st, _ := wClient.Watch(watchCtx, io.Discard, false, 0)
		watchFrames.Store(int64(st.Frames))
	}()

	// 3. Concurrently push continuous bulk ADB over channel=data for the ENTIRE
	//    duration of the input timing window so video + bulk genuinely overlap.
	bulkCtx, bulkCancel := context.WithCancel(ctx)
	defer bulkCancel()
	bulkDone := make(chan struct{})
	var bulkBytesTotal atomic.Int64
	var bulkBytesDuringInputs atomic.Int64
	var inInputWindow atomic.Bool
	go func() {
		defer close(bulkDone)
		st, err := satPair.remoteSess.OpenService(bulkCtx, "shell:bulk_sink")
		if err != nil {
			return
		}
		defer st.Close()
		chunk := bytes.Repeat([]byte("A"), 8*1024)
		for bulkCtx.Err() == nil {
			n, werr := st.Write(chunk)
			if n > 0 {
				bulkBytesTotal.Add(int64(n))
				if inInputWindow.Load() {
					bulkBytesDuringInputs.Add(int64(n))
				}
			}
			if werr != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()

	// Wait briefly for video stream to reach steady-state 20 fps saturation,
	// then refresh inClient's Hello epoch via Echo before timing inputs.
	time.Sleep(350 * time.Millisecond)
	if _, err := inClient.Echo(ctx, 101); err != nil {
		t.Fatalf("post-stream Echo: %v", err)
	}

	// 4. Measure 25 typed input -> ack round trips under active video + bulk ADB.
	const samples = 25
	latencies := make([]time.Duration, 0, samples)
	inInputWindow.Store(true)
	for i := 0; i < samples; i++ {
		var (
			t0  time.Time
			ack screen.AckMessage
			err error
		)
		for attempt := 0; attempt < 4; attempt++ {
			t0 = time.Now()
			ack, err = inClient.SendInput(ctx, screen.InputMessage{
				Op: "key", Epoch: inClient.Hello().Epoch, Action: "down", Keycode: 4,
			})
			if err != nil && envelope.As(err).Code == envelope.CodeSuperseded {
				// Epoch rotated due to host RESET_VIDEO under shared-link saturation;
				// inClient.Hello() is already synced from the preceding RecordHello.
				continue
			}
			break
		}
		if err != nil || !ack.OK {
			t.Fatalf("saturated SendInput %d failed: ack=%+v err=%v", i, ack, err)
		}
		latencies = append(latencies, time.Since(t0))
		time.Sleep(30 * time.Millisecond)
	}
	inInputWindow.Store(false)

	bulkCancel()
	watchCancel()
	<-watchDone
	<-bulkDone

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	maxLat := latencies[len(latencies)-1]

	t.Logf("RELAY SATURATION: baseline_echo_rtt=%v input_ack_p50=%v p95=%v max=%v video_frames=%d bulk_overlap_bytes=%d",
		baseRTT, p50, p95, maxLat, watchFrames.Load(), bulkBytesDuringInputs.Load())

	if watchFrames.Load() < 15 {
		t.Fatalf("expected >= 15 saturated video frames during test, got %d", watchFrames.Load())
	}
	if bulkBytesDuringInputs.Load() < 64*1024 {
		t.Fatalf("expected >= 64 KiB concurrent bulk ADB during input window, got %d bytes", bulkBytesDuringInputs.Load())
	}
	// Spec §3.4: input/ack latency must NOT suffer behind video (stay well within
	// baseRTT + 150 ms under race detector & 1.2 Mbps saturation).
	limit := baseRTT + 150*time.Millisecond
	if p95 > limit {
		t.Fatalf("saturated input/ack p95 %v exceeded %v (baseRTT=%v)", p95, limit, baseRTT)
	}
}

// Regression test for P1-3: RemoteProxy.Close() MUST return promptly without
// deadlocking on laneMu even when the remote host stalls before sending initial Hello.
func TestScreenLaneCallerCloseUnblocksStalledHello(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	handlerEntered := make(chan struct{}, 1)
	pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsView,
		handler: func(hctx context.Context, _ *tunnel.ScreenLane) error {
			select {
			case handlerEntered <- struct{}{}:
			default:
			}
			// Intentionally stall without writing initial RecordHello until cancelled!
			<-hctx.Done()
			return nil
		},
	})

	dialDone := make(chan error, 1)
	go func() {
		_, derr := screen.Dial(ctx, pair.proxy.SocketPath())
		dialDone <- derr
	}()

	select {
	case <-handlerEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled ScreenHandler was never entered")
	}

	// RemoteProxy.Close() MUST unblock the stalled RecordHello read and return promptly!
	closeDone := make(chan error, 1)
	go func() { closeDone <- pair.proxy.Close() }()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("RemoteProxy.Close() deadlocked while waiting on stalled initial RecordHello")
	}
	select {
	case <-dialDone:
	case <-time.After(2 * time.Second):
		t.Fatal("screen.Dial did not unblock after RemoteProxy.Close()")
	}
}

// Regression test for P1-4: Concurrent open_screen RPCs on the same lease MUST
// serialize so at most one host screen session ever runs at a time.
func TestScreenLaneConcurrentOpenScreenSerialized(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var curActive atomic.Int32
	var maxActive atomic.Int32
	var entered atomic.Int32
	pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsView,
		handler: func(hctx context.Context, _ *tunnel.ScreenLane) error {
			n := curActive.Add(1)
			entered.Add(1)
			for {
				prev := maxActive.Load()
				if n <= prev || maxActive.CompareAndSwap(prev, n) {
					break
				}
			}
			defer curActive.Add(-1)
			<-hctx.Done()
			return nil
		},
	})

	const callers = 4
	var wg sync.WaitGroup
	lanes := make([]*tunnel.ScreenLane, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			lanes[idx], errs[idx] = pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
		}(i)
	}
	wg.Wait()

	for _, l := range lanes {
		if l != nil {
			_ = l.Close()
		}
	}
	_ = pair.hostSess.RevokeDataBarrier(envelope.CodePreempted)

	if maxActive.Load() > 1 {
		t.Fatalf("concurrent open_screen ran %d overlapping host screen handlers, want <= 1", maxActive.Load())
	}
	if entered.Load() == 0 {
		t.Fatalf("expected at least one serialized screen handler invocation, errs=%v", errs)
	}
}

// Regression test for P1-5: When the last local `watch` client exits, the proxy
// stops remote streaming (`stop_stream`) and sends no more standalone credits.
func TestScreenLaneLastWatchExitStopsHostStreaming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-IDLE-STOP")
	up.SetContinuous(25*time.Millisecond, 1024) // 40 fps continuous video
	pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsView, up: up})

	cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	wDone := make(chan struct{})
	go func() {
		defer close(wDone)
		_, _ = cl.Watch(wctx, io.Discard, false, 6)
	}()
	<-wDone
	wcancel()
	_ = cl.Close()

	// Allow stop_stream to propagate and drain in-flight frames.
	time.Sleep(200 * time.Millisecond)
	sent := func() uint64 { return pair.remoteSess.CloseReport().ScreenRxFrames }
	f1 := sent()
	time.Sleep(400 * time.Millisecond)
	if f2 := sent(); f2-f1 > 1 {
		t.Fatalf("host kept streaming after last watch exited: %d records grew to %d over 400ms idle", f1, f2)
	}
}

// Regression test for Round 2 P1-4: Owner Stop (RevokeDataBarrier) MUST NOT
// deadlock when a concurrent open_screen reopen is waiting for a stalled old
// screen handler to exit.
func TestScreenLaneRevokeNeverDeadlocksDuringConcurrentReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	pair := startScreenPair(t, pairOpts{routes: relayOnly, rights: tunnel.LendRightsView,
		handler: func(hctx context.Context, _ *tunnel.ScreenLane) error {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			// Simulate a handler that blocks briefly on teardown until released.
			select {
			case <-releaseFirst:
			case <-time.After(600 * time.Millisecond):
			}
			return nil
		},
	})

	lane1, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
	if err != nil {
		t.Fatalf("OpenScreen gen1: %v", err)
	}
	defer lane1.Close()

	select {
	case <-firstEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("gen1 ScreenHandler never entered")
	}

	// Start a concurrent reopen (gen2) that waits on gen1's prevDone.
	reopenDone := make(chan error, 1)
	go func() {
		l2, rerr := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
		if l2 != nil {
			_ = l2.Close()
		}
		reopenDone <- rerr
	}()
	time.Sleep(50 * time.Millisecond)

	// Owner Stop MUST NOT deadlock behind reopen; unblocking releaseFirst lets
	// dataWG finish cleanly right after bridge.Revoke.
	revDone := make(chan error, 1)
	go func() {
		revDone <- pair.hostSess.RevokeDataBarrier(envelope.CodePreempted)
	}()
	close(releaseFirst)

	select {
	case err := <-revDone:
		if err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RevokeDataBarrier deadlocked against concurrent open_screen reopen")
	}
	select {
	case <-reopenDone:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent OpenScreen did not unblock after RevokeDataBarrier")
	}
}
