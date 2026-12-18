package ioshost_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

func makeIOSHostTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 251), G: uint8(y % 251), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeFakeXcrunScript(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "xcrun")
	script := `#!/bin/sh
if [ "$1" = "simctl" ]; then
  shift
  while [ "$1" = "--set" ]; do shift 2; done
  cmd="$1"
  case "$cmd" in
    list)
      echo '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"589C0CBE-9DBE-4537-8961-C899FAAAF66C","name":"iPhone 17 Pro","state":"Booted","isAvailable":true}]}}'
      exit 0
      ;;
    listapps)
      echo '{"com.example.demo":{"CFBundleIdentifier":"com.example.demo","CFBundleDisplayName":"Demo","CFBundleVersion":"1.0","ApplicationType":"User"}}'
      exit 0
      ;;
    *)
      exit 0
      ;;
  esac
fi
exit 0
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestIOSHostPostCommitWDALifecycleAndCLIDegradation verifies spec §§5, 7:
//  1. Verified post-Commit WDA runner serves live screen/2 MJPEG frames & input,
//     never emits "ready" before verification, sends DELETE /session ONLY on
//     normal release before the barrier, and sends ZERO DELETE /session on Stop.
//  2. Post-Commit verification failure (not_loopback / udid_mismatch / port_in_use)
//     ends ONLY the screen with wda_unavailable(<reason>) while cap/info and
//     cap/ios remain alive on the same lease.
func TestIOSHostPostCommitWDALifecycleAndCLIDegradation(t *testing.T) {
	t.Parallel()

	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	jpegFrame := makeIOSHostTestJPEG(t, 160, 120)

	startFakeWDA := func(t *testing.T) (wdaPort, mjpegPort int, deleteCount, actionCount *atomic.Int32) {
		t.Helper()
		deleteCount = &atomic.Int32{}
		actionCount = &atomic.Int32{}
		wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/status":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": map[string]any{"ready": true, "build": map[string]any{"upgradedAt": "tok"}},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/session":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": map[string]any{"sessionId": "11111111-2222-3333-4444-555555555555"},
				})
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/session/"):
				deleteCount.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"value": nil})
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/window/size"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"value": map[string]any{"width": 393, "height": 852},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/appium/settings"):
				_ = json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{}})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions"):
				actionCount.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"value": nil})
			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		t.Cleanup(wdaSrv.Close)

		mjpegSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			ticker := time.NewTicker(30 * time.Millisecond)
			defer ticker.Stop()
			for {
				_, err := w.Write([]byte("\r\n--BoundaryString\r\nContent-Type: image/jpeg\r\n\r\n"))
				if err != nil {
					return
				}
				if _, err := w.Write(jpegFrame); err != nil {
					return
				}
				if fl != nil {
					fl.Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
				}
			}
		}))
		t.Cleanup(mjpegSrv.Close)

		wu, _ := url.Parse(wdaSrv.URL)
		mu, _ := url.Parse(mjpegSrv.URL)
		wp, _ := strconv.Atoi(wu.Port())
		mp, _ := strconv.Atoi(mu.Port())
		return wp, mp, deleteCount, actionCount
	}

	runLease := func(t *testing.T, ownerStop bool, failReason ios.WDAFailureCode) {
		brokerURL := startIOSTestBroker(t)
		stateDir := shortTempDir(t, "ds-wda-pc-")
		xcrunPath := makeFakeXcrunScript(t, stateDir)
		devSet := filepath.Join(stateDir, "simset")
		_ = os.MkdirAll(devSet, 0o700)

		wp, mp, delCount, actCount := startFakeWDA(t)
		var cleanupRan atomic.Bool

		now := time.Now().UTC()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 1)
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:      lend.PlatformFilterIOS,
			Kind:          lend.KindFilterSimulator,
			RequireScreen: false,
			Transport:     lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		type bootOut struct {
			res *lend.BootstrapResult
			err error
		}
		bootCh := make(chan bootOut, 1)
		go func() {
			r, berr := offer.WaitForGrantWithSignaling(ctx, nil)
			bootCh <- bootOut{r, berr}
		}()
		<-waiting

		var (
			statusMu    sync.Mutex
			wdaStatuses []string
			activeCh    = make(chan lend.ActiveLendInfo, 1)
			revokeFnMu  sync.Mutex
			revokeFn    func(envelope.Code) error
		)

		workerDone := make(chan struct {
			res lend.WorkerResult
			err error
		}, 1)
		go func() {
			res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{},
					XcrunPath: xcrunPath,
					StartWDA: func(sctx context.Context, req ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
						if failReason != "" {
							return ioshost.WDAHandle{}, &ios.WDAFailureError{Reason: failReason, Detail: "injected failure"}
						}
						cl, cerr := wda.NewClient(wda.Endpoint{
							IsSimulator:  true,
							LoopbackHost: "127.0.0.1",
							WDAPort:      wp,
							MJPEGPort:    mp,
							Gate:         req.Gate,
						})
						if cerr != nil {
							return ioshost.WDAHandle{}, cerr
						}
						sid, cerr := cl.CreateSession(sctx)
						if cerr != nil {
							return ioshost.WDAHandle{}, cerr
						}
						win, cerr := cl.WindowSize(sctx, sid)
						if cerr != nil {
							return ioshost.WDAHandle{}, cerr
						}
						return ioshost.WDAHandle{
							Source:    cl,
							SessionID: sid,
							Window:    win,
							DeleteSession: func(dctx context.Context) error {
								return cl.DeleteSession(dctx, sid)
							},
							Abort: cl.Abort,
							WaitCleanup: func() error {
								cleanupRan.Store(true)
								return nil
							},
						}, nil
					},
				},
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
					return []lend.DeviceOption{{
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						Serial:         simUDID,
						State:          "booted",
						Model:          "iPhone 17 Pro",
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
					}}, nil
				},
				StartControl: func(sd, lid string, f uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
					revokeFnMu.Lock()
					revokeFn = onRevoke
					revokeFnMu.Unlock()
					return startIOSTestControl(sd, lid, f, onRevoke)
				},
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         lend.RightsDebug,
						TTL:            2 * time.Minute,
					}, nil
				}),
				OnGrantActivated: func(info lend.ActiveLendInfo) {
					activeCh <- info
				},
				OnWDAStatus: func(st string) {
					statusMu.Lock()
					wdaStatuses = append(wdaStatuses, st)
					statusMu.Unlock()
				},
			})
			workerDone <- struct {
				res lend.WorkerResult
				err error
			}{res, werr}
		}()

		cb := <-bootCh
		if cb.err != nil {
			t.Fatalf("WaitForGrantWithSignaling: %v", cb.err)
		}
		defer cb.res.Signaling.Close()
		tk := cb.res.Grant.Ticket
		dl := tunnel.NewDualDeadline(tk.LeaseID, time.Unix(tk.ExpiresAtUnix, 0).UTC(), 2*time.Minute, nil, nil)
		dataDialer, err := lend.NewLendDataDialer(brokerURL, cb.res.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatalf("NewLendDataDialer: %v", err)
		}
		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:       cb.res,
			Secret:     sec,
			DataDialer: dataDialer,
			LeaseDL:    dl,
			CtlDL:      dl.WithGrace(tunnel.DefaultCtlTerminalGrace),
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession: %v", err)
		}
		defer callerSess.Close()

		callerAuth := &tunnel.CallerAuth{
			ExpectedHostPub:    cb.res.Grant.HostPubKey,
			DisklessX25519Priv: sec.CallerDataPriv,
			CheckDeadline:      dl.Check,
			CtlCheckDeadline:   dl.WithGrace(tunnel.DefaultCtlTerminalGrace).Check,
			Route:              cb.res.Grant.DataRouteID,
		}
		iosRemote := ioscap.NewRemoteSessionWithOptions(tk, callerSess, ioscap.RemoteSessionOptions{
			RelayScreen: tunnel.NewCallerRelayScreenAttacher(dataDialer, tk, callerAuth),
		})
		defer iosRemote.Close()

		proxy, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{
			Session:  iosRemote,
			StateDir: stateDir,
			LeaseID:  tk.LeaseID,
		})
		if err != nil {
			t.Fatalf("StartRemoteProxy: %v", err)
		}
		defer proxy.Close()

		<-activeCh

		if failReason != "" {
			// Screen dial MUST fail closed with capability_unsupported wda_unavailable(<reason>).
			_, derr := screen.Dial(ctx, proxy.SocketPath())
			if derr == nil || envelope.As(derr).Code != envelope.CodeCapabilityUnsupported || !strings.Contains(derr.Error(), "wda_unavailable("+string(failReason)+")") {
				t.Fatalf("expected wda_unavailable(%s), got %v", failReason, derr)
			}
			// cap/info and cap/ios MUST remain alive on the exact same lease!
			info, ierr := iosRemote.Info(ctx)
			if ierr != nil || info.Platform != tunnel.PlatformIOS || info.WDAEligibility != string(failReason) {
				t.Fatalf("cap/info failed or wrong status after WDA failure: info=%+v err=%v", info, ierr)
			}
			apps, aerr := iosRemote.Apps(ctx)
			if aerr != nil || len(apps) != 1 || apps[0].BundleID != "com.example.demo" {
				t.Fatalf("cap/ios apps failed after WDA failure: apps=%+v err=%v", apps, aerr)
			}
			// Release normally and verify recorded status.
			_ = iosRemote.NotifyCallerReleased(ctx, "done")
			wd := <-workerDone
			if wd.err != nil {
				t.Fatalf("worker err: %v", wd.err)
			}
			statusMu.Lock()
			gotStatuses := append([]string(nil), wdaStatuses...)
			statusMu.Unlock()
			if len(gotStatuses) != 1 || gotStatuses[0] != string(failReason) {
				t.Fatalf("wdaStatuses = %v, want [%s]", gotStatuses, failReason)
			}
			return
		}

		// Verified WDA: screen/2 MJPEG shot + tap input succeed end-to-end!
		cl, err := screen.Dial(ctx, proxy.SocketPath())
		if err != nil {
			t.Fatalf("screen.Dial: %v", err)
		}
		if h := cl.Hello(); h.Codec != screen.CodecMJPEG || h.Platform != screen.PlatformIOS {
			t.Fatalf("unexpected Hello: %+v", h)
		}
		shot, err := cl.Shot(ctx, false)
		if err != nil || shot.Codec != screen.CodecMJPEG || len(shot.AnnexB) == 0 {
			t.Fatalf("Shot failed: res=%+v err=%v", shot, err)
		}
		ack, err := cl.SendInput(ctx, screen.InputMessage{ID: 1, Epoch: cl.Hello().Epoch, Op: "tap", X: 80, Y: 60})
		if err != nil || !ack.OK {
			t.Fatalf("SendInput tap failed: ack=%+v err=%v", ack, err)
		}
		_ = cl.Close()
		if actCount.Load() < 1 {
			t.Fatalf("expected WDA /actions called for tap, got %d", actCount.Load())
		}

		if ownerStop {
			revokeFnMu.Lock()
			rf := revokeFn
			revokeFnMu.Unlock()
			if err := rf(envelope.CodePreempted); err != nil {
				t.Fatalf("owner stop revoke: %v", err)
			}
			wd := <-workerDone
			if wd.err != nil {
				t.Fatalf("worker err on Stop: %v", wd.err)
			}
			if delCount.Load() != 0 {
				t.Fatalf("Owner Stop MUST NOT send DELETE /session, got %d", delCount.Load())
			}
		} else {
			if err := iosRemote.NotifyCallerReleased(ctx, "caller_done"); err != nil {
				t.Fatalf("NotifyCallerReleased: %v", err)
			}
			wd := <-workerDone
			if wd.err != nil {
				t.Fatalf("worker err on release: %v", wd.err)
			}
			if delCount.Load() != 1 {
				t.Fatalf("normal caller release must send DELETE /session once before barrier, got %d", delCount.Load())
			}
		}
		if !cleanupRan.Load() {
			t.Fatalf("post-barrier WDA WaitCleanup did not run")
		}
		statusMu.Lock()
		gotStatuses := append([]string(nil), wdaStatuses...)
		statusMu.Unlock()
		if len(gotStatuses) != 1 || gotStatuses[0] != hostcap.WDAStatusReady {
			t.Fatalf("wdaStatuses = %v, want [ready]", gotStatuses)
		}
	}

	t.Run("verified_normal_release_deletes_session_before_barrier", func(t *testing.T) {
		runLease(t, false, "")
	})
	t.Run("verified_owner_stop_sends_zero_delete_session", func(t *testing.T) {
		runLease(t, true, "")
	})
	t.Run("post_commit_not_loopback_degrades_only_screen_keeps_cap_ios", func(t *testing.T) {
		runLease(t, false, ios.WDAFailureNotLoopback)
	})
	t.Run("post_commit_udid_mismatch_degrades_only_screen_keeps_cap_ios", func(t *testing.T) {
		runLease(t, false, ios.WDAFailureUDIDMismatch)
	})
}

// TestRegressionS3_6WorkerParksSlotOnUnconfirmedWDACleanupAndBlocksFailedOrphanReap
// verifies S3-6 at the lend.RunWorker seam:
//   - Case 1: when post-barrier WDA runner cleanup fails confirmation (e.g.
//     devicectl cannot confirm physical termination), RunWorker parks the slot
//     as cleanup_pending instead of releasing it cleanly, and a subsequent
//     grant for that slot is refused with cleanup_pending.
//   - Case 2: when a crash-leftover orphan WDA runner journal cannot be reaped
//     (devicectl fails), ioshost.Driver.OpenDevice fails closed with
//     cleanup_pending and RunWorker parks the slot instead of reusing it.
func TestRegressionS3_6WorkerParksSlotOnUnconfirmedWDACleanupAndBlocksFailedOrphanReap(t *testing.T) {
	t.Parallel()

	t.Run("failed_post_barrier_wda_cleanup_parks_slot_as_cleanup_pending", func(t *testing.T) {
		brokerURL := startIOSTestBroker(t)
		stateDir := shortTempDir(t, "ds-s36-pc-")
		simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
		devSet := filepath.Join(stateDir, "simset")
		_ = os.MkdirAll(devSet, 0o700)
		xcrunPath := makeFakeXcrunScript(t, stateDir)

		jpegFrame := makeIOSHostTestJPEG(t, 120, 200)
		wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/session":
				_, _ = w.Write([]byte(`{"value":{"sessionId":"ABCD1234-5678"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/session/ABCD1234-5678/window/size":
				_, _ = w.Write([]byte(`{"value":{"width":390,"height":844}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/session/ABCD1234-5678/appium/settings":
				_, _ = w.Write([]byte(`{"value":{}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer wdaSrv.Close()
		mjpegSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			for {
				_, err := w.Write([]byte("--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: " + strconv.Itoa(len(jpegFrame)) + "\r\n\r\n"))
				if err != nil {
					return
				}
				if _, err := w.Write(jpegFrame); err != nil {
					return
				}
				if _, err := w.Write([]byte("\r\n")); err != nil {
					return
				}
				if fl != nil {
					fl.Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
				}
			}
		}))
		defer mjpegSrv.Close()
		wu, _ := url.Parse(wdaSrv.URL)
		mu, _ := url.Parse(mjpegSrv.URL)
		wp, _ := strconv.Atoi(wu.Port())
		mp, _ := strconv.Atoi(mu.Port())

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		now := time.Now().UTC()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 1)
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterSimulator,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		type bootOut struct {
			res *lend.BootstrapResult
			err error
		}
		bootCh := make(chan bootOut, 1)
		go func() {
			r, berr := offer.WaitForGrantWithSignaling(ctx, nil)
			bootCh <- bootOut{r, berr}
		}()
		<-waiting

		workerDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{},
					XcrunPath: xcrunPath,
					StartWDA: func(sctx context.Context, req ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
						cl, cerr := wda.NewClient(wda.Endpoint{
							IsSimulator:  true,
							LoopbackHost: "127.0.0.1",
							WDAPort:      wp,
							MJPEGPort:    mp,
							Gate:         req.Gate,
						})
						if cerr != nil {
							return ioshost.WDAHandle{}, cerr
						}
						sid, cerr := cl.CreateSession(sctx)
						if cerr != nil {
							return ioshost.WDAHandle{}, cerr
						}
						win, cerr := cl.WindowSize(sctx, sid)
						if cerr != nil {
							return ioshost.WDAHandle{}, cerr
						}
						return ioshost.WDAHandle{
							Source:    cl,
							SessionID: sid,
							Window:    win,
							Abort:     cl.Abort,
							WaitCleanup: func() error {
								return envelope.New(envelope.CodeCleanupPending, "devicectl could not confirm WDA termination")
							},
						}, nil
					},
				},
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
					return []lend.DeviceOption{{
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						Serial:         simUDID,
						State:          "booted",
						Model:          "iPhone 17 Pro",
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
					}}, nil
				},
				StartControl: startIOSTestControl,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         lend.RightsDebug,
						TTL:            2 * time.Minute,
					}, nil
				}),
			})
			workerDone <- werr
		}()

		cb := <-bootCh
		if cb.err != nil {
			t.Fatalf("WaitForGrantWithSignaling: %v", cb.err)
		}
		defer cb.res.Signaling.Close()
		tk := cb.res.Grant.Ticket
		dl := tunnel.NewDualDeadline(tk.LeaseID, time.Unix(tk.ExpiresAtUnix, 0).UTC(), 2*time.Minute, nil, nil)
		dataDialer, err := lend.NewLendDataDialer(brokerURL, cb.res.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:       cb.res,
			Secret:     sec,
			DataDialer: dataDialer,
			LeaseDL:    dl,
			CtlDL:      dl.WithGrace(tunnel.DefaultCtlTerminalGrace),
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession: %v", err)
		}
		defer callerSess.Close()
		callerAuth := &tunnel.CallerAuth{
			ExpectedHostPub:    cb.res.Grant.HostPubKey,
			DisklessX25519Priv: sec.CallerDataPriv,
			CheckDeadline:      dl.Check,
			CtlCheckDeadline:   dl.WithGrace(tunnel.DefaultCtlTerminalGrace).Check,
			Route:              cb.res.Grant.DataRouteID,
		}
		iosRemote := ioscap.NewRemoteSessionWithOptions(tk, callerSess, ioscap.RemoteSessionOptions{
			RelayScreen: tunnel.NewCallerRelayScreenAttacher(dataDialer, tk, callerAuth),
		})
		defer iosRemote.Close()

		proxy, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{
			Session:  iosRemote,
			StateDir: stateDir,
			LeaseID:  tk.LeaseID,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		if err := proxy.EnsureReady(ctx); err != nil {
			t.Fatalf("EnsureReady: %v", err)
		}
		if err := iosRemote.NotifyCallerReleased(ctx, "caller_done"); err != nil {
			t.Fatalf("NotifyCallerReleased: %v", err)
		}
		if werr := <-workerDone; werr == nil || envelope.As(werr).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected worker to surface cleanup_pending error after failed WDA WaitCleanup, got %v", werr)
		}

		// The slot MUST now be parked as cleanup_pending!
		cpMap, err := store.ReadCleanupPending(stateDir)
		cp, hasCP := cpMap[simUDID]
		if err != nil || !hasCP {
			t.Fatalf("expected slot %s parked as cleanup_pending after failed WDA WaitCleanup, got hasCP=%v cp=%+v err=%v", simUDID, hasCP, cp, err)
		}

		// A second lend attempt on the same slot MUST be refused with cleanup_pending.
		sec2, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		waiting2 := make(chan struct{}, 1)
		offer2, err := lend.NewCallerOffer(sec2, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterSimulator,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting2 <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx2, cancel2 := context.WithTimeout(ctx, 10*time.Second)
		defer cancel2()
		go func() { _, _ = offer2.WaitForGrantWithSignaling(ctx2, nil) }()
		<-waiting2

		_, err2 := lend.RunWorker(ctx2, sec2.Invitation(), lend.WorkerConfig{
			HostDriver:        ioshost.Driver{Ops: ios.Runner{}, XcrunPath: xcrunPath},
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			Transport:         lend.TransportRelay,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindSimulator,
					Serial:         simUDID,
					State:          "booted",
					Model:          "iPhone 17 Pro",
					DeviceSet:      devSet,
					WDAEligibility: hostcap.WDAEligible,
				}}, nil
			},
			StartControl: startIOSTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:         lend.ActionGrant,
					Serial:         simUDID,
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindSimulator,
					DeviceSet:      devSet,
					WDAEligibility: hostcap.WDAEligible,
					Rights:         lend.RightsDebug,
					TTL:            2 * time.Minute,
				}, nil
			}),
		})
		if err2 == nil || envelope.As(err2).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected second lend on parked slot to fail with cleanup_pending, got %v", err2)
		}
	})

	t.Run("failed_orphan_reap_blocks_driver_open_and_parks_slot", func(t *testing.T) {
		brokerURL := startIOSTestBroker(t)
		stateDir := shortTempDir(t, "ds-s36-rp-")
		physUDID := "00008140-001122334455"
		coreID := "CORE-PHYS-S36"

		// Write an orphaned physical WDA journal for a dead host PID.
		jDir := ios.WDARunnerJournalDir(stateDir)
		if err := os.MkdirAll(jDir, 0o700); err != nil {
			t.Fatal(err)
		}
		jBytes, _ := json.Marshal(ios.WDARunnerJournal{
			LeaseID:      "lease-crashed-s36",
			Fence:        42,
			IsSimulator:  false,
			UDID:         physUDID,
			CoreDeviceID: coreID,
			BundleID:     "com.loaful.device-slot.wda.team123456.xctrunner",
			HostPID:      999998,
			RunnerPID:    999999,
			LeaseToken:   "ds-wda-crashed-token",
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(jDir, "wda-lease-crashed-s36-42.json"), jBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// Failing xcrun: devicectl fails so orphan reap cannot confirm termination!
		failXcrun := filepath.Join(stateDir, "xcrun-fail")
		if err := os.WriteFile(failXcrun, []byte("#!/bin/sh\necho 'device unreachable' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 1)
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterPhysical,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = offer.WaitForGrantWithSignaling(ctx, nil) }()
		<-waiting

		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver: ioshost.Driver{
				Ops:       ios.Runner{},
				XcrunPath: failXcrun,
				PIDAlive:  func(int) bool { return false },
			},
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			Transport:         lend.TransportRelay,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindPhysical,
					Serial:         physUDID,
					CoreDeviceID:   coreID,
					State:          "device",
					Model:          "Lab iPhone",
					WDAEligibility: hostcap.WDAEligible,
				}}, nil
			},
			StartControl: startIOSTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:         lend.ActionGrant,
					Serial:         physUDID,
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindPhysical,
					CoreDeviceID:   coreID,
					WDAEligibility: hostcap.WDAEligible,
					Rights:         lend.RightsDebug,
					TTL:            2 * time.Minute,
				}, nil
			}),
		})
		if werr == nil || envelope.As(werr).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected failed orphan WDA reap to fail closed with cleanup_pending, got %v", werr)
		}
		cpMap, err := store.ReadCleanupPending(stateDir)
		cp, hasCP := cpMap[physUDID]
		if err != nil || !hasCP {
			t.Fatalf("expected RunWorker to park %s as cleanup_pending after failed orphan reap, got hasCP=%v cp=%+v err=%v", physUDID, hasCP, cp, err)
		}
		if cp.Reason != store.CleanupReasonWDA {
			t.Fatalf("expected WDA cleanup_pending reason %q, got %q", store.CleanupReasonWDA, cp.Reason)
		}

		// 2. While device is STILL failing devicectl, a second lend attempt MUST stay blocked.
		sec2, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		waiting2 := make(chan struct{}, 1)
		offer2, err := lend.NewCallerOffer(sec2, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterPhysical,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting2 <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = offer2.WaitForGrantWithSignaling(ctx, nil) }()
		<-waiting2
		_, werr2 := lend.RunWorker(ctx, sec2.Invitation(), lend.WorkerConfig{
			HostDriver: ioshost.Driver{
				Ops:       ios.Runner{},
				XcrunPath: failXcrun,
				PIDAlive:  func(int) bool { return false },
			},
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			Transport:         lend.TransportRelay,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindPhysical,
					Serial:         physUDID,
					CoreDeviceID:   coreID,
					State:          "device",
					Model:          "Lab iPhone",
					WDAEligibility: hostcap.WDAEligible,
				}}, nil
			},
			StartControl: startIOSTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:         lend.ActionGrant,
					Serial:         physUDID,
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindPhysical,
					CoreDeviceID:   coreID,
					WDAEligibility: hostcap.WDAEligible,
					Rights:         lend.RightsDebug,
					TTL:            2 * time.Minute,
				}, nil
			}),
		})
		if werr2 == nil || envelope.As(werr2).Code != envelope.CodeCleanupPending {
			t.Fatalf("expected still-broken orphan slot to remain blocked with cleanup_pending, got %v", werr2)
		}

		// 3. Reconnect! devicectl now confirms runningProcesses: [] -> RunWorker
		// reaps the journal, retires the matching WDA cleanup_pending marker under
		// pool.lock, and immediately reuses the slot cleanly (S3-6)!
		okXcrun := filepath.Join(stateDir, "xcrun-ok")
		okScript := `#!/bin/sh
if [ "$1" = "devicectl" ] && [ "$3" = "info" ] && [ "$4" = "processes" ]; then
  echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[]}}'
  exit 0
fi
echo '{"info":{"outcome":"success"},"result":{}}'
exit 0
`
		if err := os.WriteFile(okXcrun, []byte(okScript), 0o755); err != nil {
			t.Fatal(err)
		}
		sec3, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		waiting3 := make(chan struct{}, 1)
		offer3, err := lend.NewCallerOffer(sec3, lend.RightsInfo, 2*time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterPhysical,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting3 <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		type bootOut struct {
			res *lend.BootstrapResult
			err error
		}
		boot3Ch := make(chan bootOut, 1)
		go func() {
			r, berr := offer3.WaitForGrantWithSignaling(ctx, nil)
			boot3Ch <- bootOut{r, berr}
		}()
		<-waiting3

		worker3Done := make(chan error, 1)
		go func() {
			_, werr3 := lend.RunWorker(ctx, sec3.Invitation(), lend.WorkerConfig{
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{},
					XcrunPath: okXcrun,
					PIDAlive:  func(int) bool { return false },
				},
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
					return []lend.DeviceOption{{
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindPhysical,
						Serial:         physUDID,
						CoreDeviceID:   coreID,
						State:          "device",
						Model:          "Lab iPhone",
						WDAEligibility: hostcap.WDAEligible,
					}}, nil
				},
				StartControl: startIOSTestControl,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         physUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindPhysical,
						CoreDeviceID:   coreID,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         lend.RightsInfo,
						TTL:            2 * time.Minute,
					}, nil
				}),
			})
			worker3Done <- werr3
		}()

		cb3 := <-boot3Ch
		if cb3.err != nil {
			t.Fatalf("reconnected WaitForGrantWithSignaling failed: %v", cb3.err)
		}
		defer cb3.res.Signaling.Close()
		tk3 := cb3.res.Grant.Ticket
		dl3 := tunnel.NewDualDeadline(tk3.LeaseID, time.Unix(tk3.ExpiresAtUnix, 0).UTC(), 2*time.Minute, nil, nil)
		dataDialer3, err := lend.NewLendDataDialer(brokerURL, cb3.res.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		callerSess3, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:       cb3.res,
			Secret:     sec3,
			DataDialer: dataDialer3,
			LeaseDL:    dl3,
			CtlDL:      dl3.WithGrace(tunnel.DefaultCtlTerminalGrace),
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession after reconnect: %v", err)
		}
		defer callerSess3.Close()
		iosRemote3 := ioscap.NewRemoteSessionWithOptions(tk3, callerSess3, ioscap.RemoteSessionOptions{})
		defer iosRemote3.Close()
		if err := iosRemote3.NotifyCallerReleased(ctx, "reuse_verified"); err != nil {
			t.Fatalf("NotifyCallerReleased after reuse: %v", err)
		}
		if werr3 := <-worker3Done; werr3 != nil {
			t.Fatalf("reconnected worker failed: %v", werr3)
		}
		effAfter, err := store.ReadEffectiveCleanupPending(stateDir, time.Now().UTC(), func(int) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if _, stillParked := effAfter[physUDID]; stillParked {
			t.Fatalf("expected slot %s cleared from cleanup_pending after confirmed reap & reuse, still found %+v", physUDID, effAfter[physUDID])
		}
	})

	// S3-6 negative guard: confirmed WDA reap MUST NOT clear an unrelated
	// cleanup_pending reason (e.g. simulator shutdown) OR a newer fence marker.
	t.Run("wda_reap_preserves_unrelated_cleanup_reason_and_newer_fence", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-s36-neg-")
		now := time.Now().UTC()

		// Case A: unrelated non-WDA cleanup_pending marker.
		unrelUDID := "11111111-2222-3333-4444-555555555555"
		if err := store.WriteCleanupPendingWithMeta(stateDir, unrelUDID, tunnel.PlatformIOS, tunnel.DeviceKindSimulator, true, "simulator shutdown unconfirmed", now); err != nil {
			t.Fatal(err)
		}
		lend.ApplyOrphanReapResult(stateDir, hostcap.OrphanReapResult{
			Reaped: []hostcap.OrphanReapEntry{{
				Serial: unrelUDID, Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindSimulator, LeaseID: "l1", Fence: 50,
			}},
		}, now, func(int) bool { return false }, time.Second)
		eff, err := store.ReadEffectiveCleanupPending(stateDir, now, func(int) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := eff[unrelUDID]; !ok {
			t.Fatalf("WDA reap cleared unrelated simulator-shutdown cleanup_pending marker!")
		}

		// Case B: newer fence WDA cleanup_pending marker (fence 99 > reaped fence 42).
		newerUDID := "00008140-999988887777"
		if err := lend.MarkWDACleanupPending(stateDir, newerUDID, tunnel.PlatformIOS, tunnel.DeviceKindPhysical, "l-new", 99, "newer unconfirmed cleanup", now, time.Second); err != nil {
			t.Fatal(err)
		}
		lend.ApplyOrphanReapResult(stateDir, hostcap.OrphanReapResult{
			Reaped: []hostcap.OrphanReapEntry{{
				Serial: newerUDID, Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindPhysical, LeaseID: "l-old", Fence: 42,
			}},
		}, now, func(int) bool { return false }, time.Second)
		eff2, err := store.ReadEffectiveCleanupPending(stateDir, now, func(int) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := eff2[newerUDID]; !ok {
			t.Fatalf("older WDA reap (fence 42) cleared newer WDA cleanup_pending marker (fence 99)!")
		}
	})
}
