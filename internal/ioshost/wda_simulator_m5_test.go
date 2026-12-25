package ioshost_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/upgrade"
	"github.com/loaful/device-slot/internal/wda"
)

// TestV100MatrixM5RealSimulatorWDA executes verification matrix row M5 against
// a real pinned WebDriverAgent build on a throwaway `simctl --set /tmp/...`
// iOS simulator (NEVER touching the default CoreSimulator set, ~/.device-slot,
// or any paired iPhone). Gated by DEVICE_SLOT_RUN_SIMULATOR=1.
func TestV100MatrixM5RealSimulatorWDA(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_SIMULATOR") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_SIMULATOR=1 to run real iOS simulator WDA matrix row M5")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("M5 requires macOS Xcode and CoreSimulator")
	}
	runner := ios.Runner{}
	xcrunPath, err := runner.FindXcrun(os.Getenv)
	if err != nil {
		t.Skipf("xcrun unavailable: %v", err)
	}

	// 1. Discover newest available iOS runtime and iPhone device type.
	rtID, devTypeID := pickAvailableIOSRuntimeAndDeviceType(t, xcrunPath)
	t.Logf("M5 runtime=%s deviceType=%s", rtID, devTypeID)

	// 2. Create throwaway CoreSimulator device set under /tmp (never default set).
	simSet, err := os.MkdirTemp("/tmp", "ds-sim-m5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(simSet) })

	createOut, err := exec.Command(xcrunPath, "simctl", "--set", simSet, "create", "device-slot-M5", devTypeID, rtID).CombinedOutput()
	if err != nil {
		t.Fatalf("simctl create throwaway simulator failed: %v\n%s", err, string(createOut))
	}
	udid := strings.TrimSpace(string(createOut))
	t.Logf("M5 throwaway simulator UDID=%s set=%s", udid, simSet)
	t.Cleanup(func() {
		_, _ = exec.Command(xcrunPath, "simctl", "--set", simSet, "shutdown", udid).CombinedOutput()
		_, _ = exec.Command(xcrunPath, "simctl", "--set", simSet, "delete", udid).CombinedOutput()
	})

	// 3. Prepare pinned WDA v16.15.3 simulator build into a throwaway stateDir.
	stateDir, err := os.MkdirTemp("/tmp", "ds-state-m5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	ver := upgrade.PinnedWDAVersion

	projDir := strings.TrimSpace(os.Getenv("DEVICE_SLOT_TEST_WDA_PROJECT"))
	if projDir == "" {
		fetchDir := ios.WDASourceDir(stateDir, ver)
		projDir, err = upgrade.FetchAndExtractWDAArchive(context.Background(), upgrade.PinnedFetchConfig{
			URL:            upgrade.PinnedWDAURL,
			ExpectedSHA256: upgrade.PinnedWDASHA256,
			DestDir:        fetchDir,
		})
		if err != nil {
			t.Fatalf("FetchAndExtractWDAArchive(%s): %v", ver, err)
		}
	}
	const gen = "gen-m5"
	genDir := ios.WDAGenerationDir(stateDir, ver, gen)
	simBuildDir := filepath.Join(genDir, "build-sim")
	buildStart := time.Now()
	if err := runner.BuildWDASimulator(context.Background(), os.Getenv, ios.WDABuildOptions{
		ProjectDir:     projDir,
		DerivedDataDir: simBuildDir,
	}); err != nil {
		t.Fatalf("BuildWDASimulator: %v", err)
	}
	t.Logf("M5 WDA %s simulator build succeeded in %s", ver, time.Since(buildStart).Round(time.Millisecond))

	if err := ios.WriteWDAGenerationManifest(genDir, ios.WDAGenerationManifest{Generation: gen, WDAVersion: ver, SimBuilt: true}); err != nil {
		t.Fatalf("WriteWDAGenerationManifest: %v", err)
	}
	arts := ios.FindWDABuildArtifactsForConfig(stateDir, ver, ios.WDALookupConfig{Generation: gen})
	if !arts.SimBuilt {
		t.Fatalf("FindWDABuildArtifactsForConfig did not locate built simulator runner under %s", simBuildDir)
	}

	// 4. Boot the throwaway simulator with bootstatus -b.
	bootTracker := ios.NewProcessTracker()
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	var phases []string
	err = runner.BootSimulator(bootCtx, bootTracker, xcrunPath, simSet, udid, func(p string) {
		phases = append(phases, p)
	})
	bootCancel()
	if err != nil {
		t.Fatalf("BootSimulator failed: %v", err)
	}
	t.Logf("M5 simulator booted cleanly (phases=%v)", phases)

	// 5. Start & verify WDA runner with hard lsof loopback-only gate + /status token check.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	gate := session.NewGate(nil)

	wdaClient, err := wda.NewClient(wda.Endpoint{
		IsSimulator:  true,
		LoopbackHost: "127.0.0.1",
		WDAPort:      wda.DefaultSimWDAPort,
		MJPEGPort:    wda.DefaultSimMJPEGPort,
		Gate:         gate,
	})
	if err != nil {
		t.Fatalf("wda.NewClient: %v", err)
	}

	var verifiedStatus wda.Status
	statusProbe := func(pctx context.Context, leaseToken string) (bool, error) {
		st, serr := wdaClient.Status(pctx)
		if serr != nil {
			return false, serr
		}
		if !st.Ready {
			return false, nil
		}
		if st.UpgradedAt != leaseToken {
			return false, &ios.WDAFailureError{Reason: ios.WDAFailureUDIDMismatch, Detail: "upgradedAt mismatch"}
		}
		verifiedStatus = st
		return true, nil
	}

	target := ios.Target{IsSimulator: true, UDID: udid, DeviceSet: simSet}
	stagingDir, err := os.MkdirTemp(stateDir, "stage-")
	if err != nil {
		t.Fatal(err)
	}
	wdaRunner, err := runner.StartWDARunner(ctx, ios.WDARunnerConfig{
		Target:         target,
		StateDir:       stateDir,
		StagingDir:     stagingDir,
		LeaseID:        "sl-m5-sim",
		Fence:          1,
		RunnerAppPath:  arts.SimRunnerApp,
		ProductsDir:    arts.SimProductsDir,
		BundleID:       ios.DefaultWDARunnerBundleID,
		WDAPort:        wda.DefaultSimWDAPort,
		MJPEGPort:      wda.DefaultSimMJPEGPort,
		XcrunPath:      xcrunPath,
		LsofPath:       ios.DefaultLsofPath,
		StartupTimeout: 90 * time.Second,
		Gate:           gate,
	}, statusProbe)
	if err != nil {
		t.Fatalf("StartWDARunner failed: %v", err)
	}
	t.Cleanup(func() {
		_ = gate.Revoke(envelope.CodeLeaseExpired)
		wdaRunner.WaitCleanup()
	})

	// Confirm explicit lsof loopback-only listen on BOTH 8100 and 9100 for our exact PID.
	lsofRes, err := runner.CheckLoopbackListeners(ctx, nil, ios.DefaultLsofPath, wdaRunner.RunnerPID(), wda.DefaultSimWDAPort, wda.DefaultSimMJPEGPort)
	if err != nil || !lsofRes.HasWDAPort || !lsofRes.HasMJPEG || len(lsofRes.NonLoopback) > 0 {
		t.Fatalf("lsof loopback check failed: res=%+v err=%v", lsofRes, err)
	}
	t.Logf("M5 lsof verified loopback-only pid=%d listeners=%v upgradedAt=%s os=%s %s",
		wdaRunner.RunnerPID(), lsofRes.Listeners, verifiedStatus.UpgradedAt, verifiedStatus.OSName, verifiedStatus.OSVersion)

	// 6. Create WDA session + query window size + start the screen/2 host screen + local screen.sock.
	sid, err := wdaClient.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	win, err := wdaClient.WindowSize(ctx, sid)
	if err != nil {
		t.Fatalf("WindowSize: %v", err)
	}
	t.Logf("M5 WDA session=%s window=%dx%d pt", sid, win.Width, win.Height)

	host, err := screen.NewIOSHostScreen(screen.IOSScreenConfig{
		WDA:        wdaClient,
		SessionID:  sid,
		Rights:     screen.RightsInteract,
		DeviceKind: screen.DeviceKindSimulator,
		DeviceName: "device-slot-M5",
		Window:     win,
	})
	if err != nil {
		t.Fatalf("NewIOSHostScreen: %v", err)
	}
	defer host.Close(envelope.CodeLeaseExpired)
	lanes := screen.NewLocalLanes(host, screen.RightsInteract)
	defer lanes.Close()

	sockSrv, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{Session: lanes, StateDir: stateDir, LeaseID: "sl-m5-sim"})
	if err != nil {
		t.Fatalf("StartRemoteProxy: %v", err)
	}
	defer sockSrv.Close()

	// Wait for first JPEG frame so geometry epoch settles.
	cl, err := screen.Dial(ctx, sockSrv.SocketPath())
	if err != nil {
		t.Fatalf("screen.Dial: %v", err)
	}
	defer cl.Close()
	shot, err := cl.Shot(ctx, false)
	if err != nil || shot.Codec != screen.CodecMJPEG || len(shot.AnnexB) < 512 {
		t.Fatalf("initial MJPEG shot failed: res=%+v err=%v", shot, err)
	}
	t.Logf("M5 initial screen/2 shot: codec=%s epoch=%d %dx%d jpeg_bytes=%d",
		shot.Codec, shot.Epoch, shot.Width, shot.Height, len(shot.AnnexB))

	sendSwipe := func(sctx context.Context, x1Frac, y1Frac, x2Frac, y2Frac float64) error {
		cur := cl.Hello()
		x1 := int32(float64(cur.Width) * x1Frac)
		y1 := int32(float64(cur.Height) * y1Frac)
		x2 := int32(float64(cur.Width) * x2Frac)
		y2 := int32(float64(cur.Height) * y2Frac)
		pts := [][2]int32{
			{x1, y1},
			{x1 + (x2-x1)/3, y1 + (y2-y1)/3},
			{x1 + 2*(x2-x1)/3, y1 + 2*(y2-y1)/3},
			{x2, y2},
		}
		for idx, pt := range pts {
			act := "move"
			if idx == 0 {
				act = "down"
			} else if idx == len(pts)-1 {
				act = "up"
			}
			ack, serr := cl.SendInput(sctx, screen.InputMessage{
				Epoch: cur.Epoch, Op: "touch", Action: act, PointerID: 1,
				X: pt[0], Y: pt[1],
			})
			if serr != nil || !ack.OK {
				return fmt.Errorf("swipe step %s (epoch=%d %dx%d) failed: ack=%+v err=%v", act, cur.Epoch, cur.Width, cur.Height, ack, serr)
			}
			if idx < len(pts)-1 {
				time.Sleep(40 * time.Millisecond)
			}
		}
		return nil
	}

	// 7. Exercise real screen/2 inputs: home, swipe, tap, text!
	h := cl.Hello()
	if ack, err := cl.SendInput(ctx, screen.InputMessage{Epoch: h.Epoch, Op: "home"}); err != nil || !ack.OK {
		t.Fatalf("home input failed: ack=%+v err=%v", ack, err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := sendSwipe(ctx, 0.75, 0.5, 0.25, 0.5); err != nil {
		t.Fatalf("swipe input failed: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	// Pull down Spotlight search to verify tap + text!
	if err := sendSwipe(ctx, 0.5, 0.33, 0.5, 0.66); err != nil {
		t.Fatalf("spotlight swipe failed: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	curH := cl.Hello()
	if ack, err := cl.SendInput(ctx, screen.InputMessage{
		Epoch: curH.Epoch, Op: "tap",
		X: int32(curH.Width / 2), Y: int32(curH.Height / 2),
	}); err != nil || !ack.OK {
		t.Fatalf("tap input failed: ack=%+v err=%v", ack, err)
	}
	if ack, err := cl.SendInput(ctx, screen.InputMessage{
		Epoch: cl.Hello().Epoch, Op: "text", Text: "Settings",
	}); err != nil || !ack.OK {
		t.Fatalf("text input failed: ack=%+v err=%v", ack, err)
	}
	time.Sleep(300 * time.Millisecond)
	_, _ = cl.SendInput(ctx, screen.InputMessage{Epoch: cl.Hello().Epoch, Op: "home"})
	time.Sleep(400 * time.Millisecond)
	t.Logf("M5 screen/2 inputs verified: home, swipe, tap, text")

	// 8. Measure MJPEG fps & average bytes/frame across all 3 path presets!
	// Close the screen temporarily? No — check live Status
	// and measure directly on a fresh MJPEG stream while logging any stream error.
	if st, serr := wdaClient.Status(ctx); serr != nil {
		t.Fatalf("WDA /status after inputs failed: %v", serr)
	} else {
		t.Logf("M5 WDA /status before presets: ready=%v upgradedAt=%s", st.Ready, st.UpgradedAt)
	}
	presets := []struct {
		name     string
		settings wda.MJPEGSettings
	}{
		{"direct_lan", wda.MJPEGSettings{Framerate: 30, Quality: 60, ScalingFactor: 50}},
		{"direct_p2p", wda.MJPEGSettings{Framerate: 20, Quality: 45, ScalingFactor: 50}},
		{"relay_turn", wda.MJPEGSettings{Framerate: 8, Quality: 30, ScalingFactor: 33}},
	}
	for _, p := range presets {
		if err := wdaClient.ApplyMJPEGSettings(ctx, sid, p.settings); err != nil {
			t.Fatalf("ApplyMJPEGSettings(%s): %v", p.name, err)
		}
		time.Sleep(300 * time.Millisecond) // let WDA apply new settings
		sampleCtx, sampleCancel := context.WithTimeout(ctx, 5*time.Second)
		var (
			frames       int
			totalBytes   int64
			lastW, lastH int
		)
		// Gently swipe twice during the 5 s sample so Simulator refreshes frames actively.
		go func() {
			for i := range 2 {
				select {
				case <-sampleCtx.Done():
					return
				case <-time.After(700 * time.Millisecond):
				}
				// Re-sync geometry epoch via a fresh shot client if needed.
				if sc, derr := screen.Dial(sampleCtx, sockSrv.SocketPath()); derr == nil {
					cur := sc.Hello()
					x1, x2 := int32(float64(cur.Width)*0.75), int32(float64(cur.Width)*0.25)
					if i%2 == 1 {
						x1, x2 = x2, x1
					}
					_, _ = sc.SendInput(sampleCtx, screen.InputMessage{Epoch: cur.Epoch, Op: "touch", Action: "down", PointerID: 1, X: x1, Y: int32(cur.Height / 2)})
					time.Sleep(40 * time.Millisecond)
					_, _ = sc.SendInput(sampleCtx, screen.InputMessage{Epoch: cur.Epoch, Op: "touch", Action: "up", PointerID: 1, X: x2, Y: int32(cur.Height / 2)})
					_ = sc.Close()
				}
			}
		}()
		t0 := time.Now()
		streamErr := wdaClient.StreamMJPEG(sampleCtx, func(f wda.JPEGFrame) bool {
			frames++
			totalBytes += int64(len(f.Data))
			if cfg, derr := jpeg.DecodeConfig(bytes.NewReader(f.Data)); derr == nil {
				lastW, lastH = cfg.Width, cfg.Height
			}
			return true
		})
		elapsed := time.Since(t0)
		sampleCancel()
		if frames == 0 {
			st2, s2err := wdaClient.Status(ctx)
			t.Fatalf("preset %s received 0 MJPEG frames (elapsed=%s streamErr=%v status=%+v statusErr=%v)",
				p.name, elapsed.Round(time.Millisecond), streamErr, st2, s2err)
		}
		fps := float64(frames) / elapsed.Seconds()
		avgBytes := float64(totalBytes) / float64(frames)
		t.Logf("M5 preset=%s (%dfps/q%d/scale%d): frames=%d elapsed=%.2fs measured_fps=%.2f avg_bytes=%.0f (%.1f KiB) dims=%dx%d",
			p.name, p.settings.Framerate, p.settings.Quality, p.settings.ScalingFactor,
			frames, elapsed.Seconds(), fps, avgBytes, avgBytes/1024.0, lastW, lastH)
	}

	// 9. Measure swipe-to-visible latency directly at the `screen.sock`
	// device-slot-screen/2 RecordVideo seam (p50, p95 nearest-rank, max —
	// recorded, NOT gated! S3-7).
	if err := wdaClient.ApplyMJPEGSettings(ctx, sid, wda.MJPEGSettings{Framerate: 30, Quality: 60, ScalingFactor: 50}); err != nil {
		t.Fatalf("restore direct_lan preset for latency probe: %v", err)
	}
	time.Sleep(600 * time.Millisecond) // allow geometry epoch to settle back to 414x896
	// Re-dial input cl so it picks up the settled post-preset geometry epoch & dimensions!
	_ = cl.Close()
	cl, err = screen.Dial(ctx, sockSrv.SocketPath())
	if err != nil {
		t.Fatalf("re-dial screen.sock after preset changes: %v", err)
	}
	defer cl.Close()
	t.Logf("M5 post-preset Hello settled: epoch=%d dims=%dx%d", cl.Hello().Epoch, cl.Hello().Width, cl.Hello().Height)

	// Dedicated screen.sock watcher observing RecordVideo frames concurrently so
	// the FIRST qualifying changed frame after each swipe start is captured
	// immediately and never overwritten by later frames (S3-7).
	watchCl, err := screen.Dial(ctx, sockSrv.SocketPath())
	if err != nil {
		t.Fatalf("dial screen.sock watcher for latency probe: %v", err)
	}
	defer watchCl.Close()

	pr, pw := io.Pipe()
	obsCtx, obsCancel := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		defer pw.Close()
		_, _ = watchCl.Watch(obsCtx, pw, false, 0)
	}()

	var (
		obsMu         sync.Mutex
		hasBaseline   bool
		currentDigest [32]byte
		baselineCh    = make(chan struct{}, 1)
		armed         bool
		armedAt       time.Time
		armedBase     [32]byte
		firstChangeCh chan time.Time
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			rec, rerr := screen.ReadRawRecord(pr)
			if rerr != nil {
				return
			}
			if rec.Type != screen.RecordVideo {
				continue
			}
			vf, derr := screen.DecodeVideoRecord(rec.Body)
			if derr != nil || len(vf.AnnexB) == 0 {
				continue
			}
			d := sha256.Sum256(vf.AnnexB)
			now := time.Now()
			obsMu.Lock()
			currentDigest = d
			if !hasBaseline {
				hasBaseline = true
				select {
				case baselineCh <- struct{}{}:
				default:
				}
			}
			if armed && !now.Before(armedAt) && d != armedBase {
				ch := firstChangeCh
				armed = false
				obsMu.Unlock()
				select {
				case ch <- now:
				default:
				}
				continue
			}
			obsMu.Unlock()
		}
	}()

	select {
	case <-baselineCh:
	case <-time.After(10 * time.Second):
		obsCancel()
		_ = pr.Close()
		t.Fatalf("M5 latency observer did not receive an initial baseline RecordVideo frame on screen.sock")
	}

	nearestRank := func(sorted []time.Duration, pct float64) time.Duration {
		idx := int(math.Ceil(pct*float64(len(sorted)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		return sorted[idx]
	}

	// 9a. Measure tap-to-visible latency on a controlled visual transition:
	// launch Apple Settings (com.apple.Preferences) to its root list before
	// each tap so every tap hits an interactive Settings row and triggers a
	// push navigation transition observed at screen.sock RecordVideo (S3-7).
	const totalSamples = 8
	var (
		tapLatencies []time.Duration
		tapMisses    int
	)
	for i := range totalSamples {
		_ = exec.Command(xcrunPath, "simctl", "--set", simSet, "terminate", udid, "com.apple.Preferences").Run()
		if out, lerr := exec.Command(xcrunPath, "simctl", "--set", simSet, "launch", udid, "com.apple.Preferences").CombinedOutput(); lerr != nil {
			t.Fatalf("tap sample %d launch Settings failed: %v (%s)", i, lerr, string(out))
		}
		time.Sleep(900 * time.Millisecond)

		cur := cl.Hello()
		tx := int32(cur.Width / 2)
		ty := int32(float64(cur.Height) * 0.44)
		changeCh := make(chan time.Time, 1)
		tSend := time.Now()
		obsMu.Lock()
		armed = true
		armedAt = tSend
		armedBase = currentDigest
		firstChangeCh = changeCh
		obsMu.Unlock()

		tapErrCh := make(chan error, 1)
		go func() {
			ack, serr := cl.SendInput(ctx, screen.InputMessage{
				Epoch: cur.Epoch, Op: "tap", X: tx, Y: ty,
			})
			if serr != nil {
				tapErrCh <- serr
				return
			}
			if !ack.OK {
				tapErrCh <- fmt.Errorf("tap ack not OK: %+v", ack)
				return
			}
			tapErrCh <- nil
		}()

		var visibleAt time.Time
		select {
		case ts := <-changeCh:
			visibleAt = ts
		case <-time.After(6 * time.Second):
		}
		obsMu.Lock()
		armed = false
		obsMu.Unlock()

		if terr := <-tapErrCh; terr != nil {
			t.Fatalf("tap-to-visible sample %d failed: %v", i, terr)
		}
		if visibleAt.IsZero() {
			tapMisses++
		} else {
			tapLatencies = append(tapLatencies, visibleAt.Sub(tSend))
		}
		time.Sleep(300 * time.Millisecond)
	}
	if len(tapLatencies) == 0 {
		t.Fatalf("M5 tap-to-visible observed 0 visual changes out of %d sent (misses=%d)", totalSamples, tapMisses)
	}
	sort.Slice(tapLatencies, func(i, j int) bool { return tapLatencies[i] < tapLatencies[j] })
	tapP50 := nearestRank(tapLatencies, 0.50)
	tapP95 := nearestRank(tapLatencies, 0.95)
	tapMax := tapLatencies[len(tapLatencies)-1]
	t.Logf("M5 tap-to-visible at screen.sock (sent=%d observed=%d missed=%d, direct_lan 30/60/50, Settings row tap, nearest-rank ceil(p*n), reported not gated): p50=%dms p95=%dms max=%dms samples=%v",
		totalSamples, len(tapLatencies), tapMisses, tapP50.Milliseconds(), tapP95.Milliseconds(), tapMax.Milliseconds(), tapLatencies)

	// Return to Home screen before labeled swipe-to-visible probe.
	_ = exec.Command(xcrunPath, "simctl", "--set", simSet, "terminate", udid, "com.apple.Preferences").Run()
	_, _ = cl.SendInput(ctx, screen.InputMessage{Epoch: cl.Hello().Epoch, Op: "home"})
	time.Sleep(700 * time.Millisecond)

	// 9b. Measure labeled swipe-to-visible latency on Home screen.
	var (
		latencies []time.Duration
		misses    int
	)
	for i := range totalSamples {
		// Alternate swipe-left / swipe-right on Home screen to guarantee visible pixel change.
		x1f, x2f := 0.80, 0.20
		if i%2 == 1 {
			x1f, x2f = x2f, x1f
		}
		changeCh := make(chan time.Time, 1)
		tSend := time.Now()
		obsMu.Lock()
		armed = true
		armedAt = tSend
		armedBase = currentDigest
		firstChangeCh = changeCh
		obsMu.Unlock()

		swipeErrCh := make(chan error, 1)
		go func() {
			swipeErrCh <- sendSwipe(ctx, x1f, 0.5, x2f, 0.5)
		}()

		var visibleAt time.Time
		select {
		case ts := <-changeCh:
			visibleAt = ts
		case <-time.After(6 * time.Second):
		}
		obsMu.Lock()
		armed = false
		obsMu.Unlock()

		if serr := <-swipeErrCh; serr != nil {
			t.Fatalf("latency sample %d swipe failed: %v", i, serr)
		}
		if visibleAt.IsZero() {
			misses++
		} else {
			latencies = append(latencies, visibleAt.Sub(tSend))
		}
		time.Sleep(500 * time.Millisecond)
	}
	obsCancel()
	_ = watchCl.Close()
	_ = pr.Close()
	<-watchDone
	<-readDone

	if len(latencies) == 0 {
		t.Fatalf("M5 swipe-to-visible observed 0 visual changes out of %d sent (misses=%d)", totalSamples, misses)
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := nearestRank(latencies, 0.50)
	p95 := nearestRank(latencies, 0.95)
	maxLat := latencies[len(latencies)-1]
	t.Logf("M5 swipe-to-visible at screen.sock (sent=%d observed=%d missed=%d, direct_lan 30/60/50, nearest-rank ceil(p*n), reported not gated): p50=%dms p95=%dms max=%dms samples=%v",
		totalSamples, len(latencies), misses, p50.Milliseconds(), p95.Milliseconds(), maxLat.Milliseconds(), latencies)

	// 10. Measure Owner Stop barrier latency (<= 500 ms) and confirm runner PID exit
	// plus independent closure of BOTH fixed simulator ports (S3-7).
	runnerPID := wdaRunner.RunnerPID()
	stopStart := time.Now()
	if err := gate.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("Owner Stop barrier failed: %v", err)
	}
	stopDur := time.Since(stopStart)
	t.Logf("M5 Owner Stop barrier completed in %s (budget <= 500ms)", stopDur.Round(time.Millisecond))
	if stopDur > 500*time.Millisecond {
		t.Fatalf("Owner Stop exceeded 500 ms: %s", stopDur)
	}
	if err := wdaRunner.WaitCleanup(); err != nil {
		t.Fatalf("M5 post-barrier WaitCleanup returned error: %v", err)
	}

	// Confirm the runner PID has actually exited (ESRCH).
	if runnerPID > 1 {
		if kerr := unix.Kill(runnerPID, 0); !errors.Is(kerr, unix.ESRCH) {
			t.Fatalf("runner PID %d still alive after Stop/WaitCleanup (kill -0 err=%v)", runnerPID, kerr)
		}
	}
	// Confirm lsof sees zero listeners on runnerPID.
	postLsof, _ := runner.CheckLoopbackListeners(context.Background(), nil, ios.DefaultLsofPath, runnerPID, wda.DefaultSimWDAPort, wda.DefaultSimMJPEGPort)
	if len(postLsof.Listeners) != 0 {
		t.Fatalf("runner PID %d still has listeners after Stop: %+v", runnerPID, postLsof)
	}
	// Independently verify BOTH fixed ports (8100 and 9100) refuse connections.
	for _, port := range []int{wda.DefaultSimWDAPort, wda.DefaultSimMJPEGPort} {
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		if conn, derr := net.DialTimeout("tcp", addr, 250*time.Millisecond); derr == nil {
			_ = conn.Close()
			t.Fatalf("fixed WDA port %s still accepting TCP connections after Owner Stop", addr)
		}
	}
}

func pickAvailableIOSRuntimeAndDeviceType(t *testing.T, xcrunPath string) (string, string) {
	t.Helper()
	rtRaw, err := exec.Command(xcrunPath, "simctl", "list", "runtimes", "-j").Output()
	if err != nil {
		t.Fatalf("simctl list runtimes: %v", err)
	}
	var rtDoc struct {
		Runtimes []struct {
			Identifier           string `json:"identifier"`
			Platform             string `json:"platform"`
			IsAvailable          bool   `json:"isAvailable"`
			SupportedDeviceTypes []struct {
				Identifier    string `json:"identifier"`
				ProductFamily string `json:"productFamily"`
			} `json:"supportedDeviceTypes"`
		} `json:"runtimes"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rtRaw), &rtDoc); err != nil {
		t.Fatalf("parse runtimes: %v", err)
	}
	type candidate struct {
		rt string
		dt string
	}
	var cands []candidate
	for _, r := range rtDoc.Runtimes {
		if !r.IsAvailable || (!strings.EqualFold(r.Platform, "iOS") && !strings.Contains(r.Identifier, "SimRuntime.iOS-")) {
			continue
		}
		var dtID string
		for _, dt := range r.SupportedDeviceTypes {
			if strings.EqualFold(dt.ProductFamily, "iPhone") && strings.Contains(dt.Identifier, "iPhone") {
				dtID = dt.Identifier
			}
		}
		if dtID != "" {
			cands = append(cands, candidate{rt: r.Identifier, dt: dtID})
		}
	}
	if len(cands) == 0 {
		t.Skip("no available iOS simulator runtime with iPhone device type installed")
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].rt < cands[j].rt })
	chosen := cands[len(cands)-1]
	return chosen.rt, chosen.dt
}

var _ = fmt.Sprintf
