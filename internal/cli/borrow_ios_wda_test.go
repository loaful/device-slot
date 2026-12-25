package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestBorrowIOSPostCommitWDAFailureRequireScreenVsDebug verifies spec §7 end-to-end
// through the shipped `borrow` CLI:
//   - Case 1 (require_screen=true, e.g. `--rights view --hold`): post-Commit WDA
//     verification failure (`wda_unavailable(not_loopback)`) is terminal — the
//     Caller releases the lease cleanly and exits capability_unsupported (exit 5).
//   - Case 2 (require_screen=false, e.g. `--rights debug --hold`): post-Commit
//     WDA verification failure ends ONLY the screen; `ios info` stays alive and
//     succeeds until `borrow release`.
//
// askedVideo is an encoder that only says what it was asked for, so the screen
// goes on in MJPEG.
type askedVideo chan screen.EncoderOptions

func (askedVideo) Pairs() bool { return true }

func (v askedVideo) Start(_ context.Context, opt screen.EncoderOptions) (screen.VideoEncoder, error) {
	v <- opt
	return nil, &screen.VideoError{Reason: screen.FallbackVideoMissing}
}

func TestBorrowIOSPostCommitWDAFailureRequireScreenVsDebug(t *testing.T) {
	t.Parallel()

	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"

	makeXcrun := func(t *testing.T, dir string) string {
		t.Helper()
		p := filepath.Join(dir, "xcrun")
		script := `#!/bin/sh
if [ "$1" = "simctl" ]; then
  shift
  while [ "$1" = "--set" ]; do shift 2; done
  if [ "$1" = "list" ]; then
    echo '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"589C0CBE-9DBE-4537-8961-C899FAAAF66C","name":"iPhone 17 Pro","state":"Booted","isAvailable":true}]}}'
    exit 0
  fi
fi
exit 0
`
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	runCase := func(t *testing.T, rights lend.Rights) {
		b, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(b.Handler())
		defer srv.Close()
		brokerURL := srv.URL + "/slot"

		hostState := t.TempDir()
		callerState := t.TempDir()
		xcrunPath := makeXcrun(t, hostState)
		devSet := filepath.Join(hostState, "simset")
		_ = os.MkdirAll(devSet, 0o700)

		pr, pw := io.Pipe()
		var borrowErrBuf syncBuf
		borrowDone := make(chan int, 1)
		go func() {
			code := Execute(BuildFor(registry.DefaultProgram), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "borrow", "--broker", brokerURL, "--platform", "ios", "--kind", "simulator", "--rights", string(rights), "--transport", "relay", "--hold"},
				Streams: envelope.Streams{In: strings.NewReader(""), Out: pw, Err: &borrowErrBuf},
				Getenv: func(k string) string {
					if k == "DEVICE_SLOT_STATE_DIR" {
						return callerState
					}
					return ""
				},
				Environ: func() []string { return []string{"DEVICE_SLOT_STATE_DIR=" + callerState} },
				Home:    callerState,
				Cwd:     callerState,
				Now:     time.Now,
			})
			_ = pw.Close()
			borrowDone <- code
		}()

		// Read the invitation link emitted on stderr by `borrow`.
		var link string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for _, line := range strings.Split(borrowErrBuf.String(), "\n") {
				var ev struct {
					Event     string `json:"event"`
					DirectURL string `json:"direct_url"`
					WebURL    string `json:"web_url"`
				}
				if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "lend_link" {
					if ev.DirectURL != "" {
						link = ev.DirectURL
						break
					}
					if ev.WebURL != "" {
						link = ev.WebURL
						break
					}
				}
			}
			if link != "" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if link == "" {
			t.Fatalf("did not receive lend_link; stderr=%s", borrowErrBuf.String())
		}
		inv, err := lend.ParseInvitationURL(link)
		if err != nil {
			t.Fatalf("ParseInvitationURL: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		workerDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
				OpenLease: openLease,
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{},
					XcrunPath: xcrunPath,
					StartWDA: func(context.Context, ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
						return ioshost.WDAHandle{}, &ios.WDAFailureError{
							Reason: ios.WDAFailureNotLoopback,
							Detail: "injected wildcard bind",
						}
					},
				},
				StateDir:          hostState,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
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
				StartControl: startControlAdapter,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         rights,
						TTL:            2 * time.Minute,
					}, nil
				}),
			})
			workerDone <- werr
		}()

		dec := json.NewDecoder(pr)
		var holdDoc struct {
			OK   bool           `json:"ok"`
			Data borrowHoldInfo `json:"data"`
		}
		if err := dec.Decode(&holdDoc); err != nil {
			t.Fatalf("decode borrow hold output: %v stderr=%s", err, borrowErrBuf.String())
		}
		if !holdDoc.OK || holdDoc.Data.LeaseID == "" {
			t.Fatalf("unexpected borrow hold output: %+v", holdDoc)
		}

		if rights == lend.RightsView {
			// require_screen=true: borrow MUST exit automatically with capability_unsupported (exit 5)!
			var errDoc struct {
				OK    bool            `json:"ok"`
				Error *envelope.Error `json:"error"`
			}
			_ = dec.Decode(&errDoc)
			go func() { _, _ = io.Copy(io.Discard, pr) }()

			select {
			case code := <-borrowDone:
				if code != 5 {
					t.Fatalf("borrow --rights view exit code = %d, want 5 (capability_unsupported); errDoc=%+v stderr=%s", code, errDoc, borrowErrBuf.String())
				}
				if errDoc.Error == nil || errDoc.Error.Code != envelope.CodeCapabilityUnsupported || !strings.Contains(errDoc.Error.Message, "wda_unavailable(not_loopback)") {
					t.Fatalf("expected capability_unsupported wda_unavailable(not_loopback), got %+v", errDoc)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("borrow --rights view did not exit terminally on post-Commit WDA failure")
			}
			select {
			case werr := <-workerDone:
				if werr != nil {
					t.Fatalf("worker err: %v", werr)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("host worker did not exit after caller terminal release")
			}
			return
		}

		// require_screen=false (debug): screen fails with capability_unsupported,
		// while `ios info` stays alive until explicit `borrow release`!
		go func() { _, _ = io.Copy(io.Discard, pr) }()

		var shotOut, shotErr bytes.Buffer
		shotCode := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "screen", "shot", "--socket", holdDoc.Data.DeviceSlotScreenSocket, "--out", filepath.Join(callerState, "shot.png")},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &shotOut, Err: &shotErr},
			Getenv:  func(string) string { return "" },
			Home:    callerState,
			Cwd:     callerState,
			Now:     time.Now,
		})
		if shotCode != 5 || !strings.Contains(shotOut.String(), "wda_unavailable(not_loopback)") {
			t.Fatalf("expected screen shot to fail with wda_unavailable(not_loopback) (exit 5), got code=%d out=%s", shotCode, shotOut.String())
		}

		// `ios info` over ios.sock MUST still succeed!
		var infoOut, infoErr bytes.Buffer
		infoCode := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "ios", "info", "--socket", holdDoc.Data.DeviceSlotIOSSocket},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &infoOut, Err: &infoErr},
			Getenv:  func(string) string { return "" },
			Home:    callerState,
			Cwd:     callerState,
			Now:     time.Now,
		})
		if infoCode != 0 || !strings.Contains(infoOut.String(), `"not_loopback"`) {
			t.Fatalf("expected ios info to survive post-Commit WDA failure, got code=%d out=%s err=%s", infoCode, infoOut.String(), infoErr.String())
		}

		// Explicit `borrow release` ends the debug lease cleanly.
		var relOut, relErr bytes.Buffer
		relCode := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "release", "--lease", holdDoc.Data.LeaseID},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &relOut, Err: &relErr},
			Getenv: func(k string) string {
				if k == "DEVICE_SLOT_STATE_DIR" {
					return callerState
				}
				return ""
			},
			Home: callerState,
			Cwd:  callerState,
			Now:  time.Now,
		})
		if relCode != 0 {
			t.Fatalf("borrow release failed (%d): out=%s err=%s", relCode, relOut.String(), relErr.String())
		}
		if code := <-borrowDone; code != 0 {
			t.Fatalf("borrow --rights debug exit = %d, want 0", code)
		}
		if werr := <-workerDone; werr != nil {
			t.Fatalf("worker err: %v", werr)
		}
	}

	t.Run("require_screen_view_exits_capability_unsupported", func(t *testing.T) {
		runCase(t, lend.RightsView)
	})
	t.Run("debug_without_require_screen_keeps_cap_ios_alive", func(t *testing.T) {
		runCase(t, lend.RightsDebug)
	})
}

// TestRegressionS3_1AndS3_3RequiredScreenDelayedFailureTimeoutAndCommandMode
// verifies S3-1 and S3-3 end-to-end through the shipped `borrow` CLI:
//   - S3-1a: required-screen hold with short InitialHelloTimeout (50 ms) and
//     delayed post-Commit WDA failure (350 ms) retries across startup, observes
//     the late wda_unavailable(not_loopback), releases the Provider, and exits 5.
//   - S3-1b: required-screen hold whose WDA startup hangs past the bounded
//     RequiredScreenReadyTimeout releases the Provider and exits 5
//     (wda_unavailable(startup_timeout)) instead of staying held until expiry.
//   - S3-3a: one-shot command mode (`borrow --rights view -- <long-cmd>`) resolves
//     required-screen readiness before spawning the child so a delayed WDA failure
//     never leaves a long-running child holding the Provider reserved; exits 5.
//   - S3-3b: one-shot command mode with startup exhaustion never spawns the child,
//     releases the Provider cleanly, and exits 5.
func TestRegressionS3_1AndS3_3RequiredScreenDelayedFailureTimeoutAndCommandMode(t *testing.T) {
	t.Parallel()

	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"

	makeXcrun := func(t *testing.T, dir string) string {
		t.Helper()
		p := filepath.Join(dir, "xcrun")
		script := `#!/bin/sh
if [ "$1" = "simctl" ]; then
  shift
  while [ "$1" = "--set" ]; do shift 2; done
  if [ "$1" = "list" ]; then
    echo '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"589C0CBE-9DBE-4537-8961-C899FAAAF66C","name":"iPhone 17 Pro","state":"Booted","isAvailable":true}]}}'
    exit 0
  fi
fi
exit 0
`
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	runScenario := func(t *testing.T, borrowArgs []string, helloTO, readyTO time.Duration, startWDA func(context.Context, ioshost.WDAStartRequest) (ioshost.WDAHandle, error), wantSubstr string) {
		t.Helper()
		b, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(b.Handler())
		defer srv.Close()
		brokerURL := srv.URL + "/slot"

		hostState := t.TempDir()
		callerState := t.TempDir()
		xcrunPath := makeXcrun(t, hostState)
		devSet := filepath.Join(hostState, "simset")
		_ = os.MkdirAll(devSet, 0o700)

		fullArgs := append([]string{"--json", "borrow", "--broker", brokerURL, "--platform", "ios", "--kind", "simulator", "--rights", "view", "--transport", "relay"}, borrowArgs...)
		var outBuf, errBuf syncBuf
		borrowDone := make(chan int, 1)
		go func() {
			code := Execute(BuildFor(registry.DefaultProgram), Process{
				Argv0:   "device-slot",
				Args:    fullArgs,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &errBuf},
				Getenv: func(k string) string {
					switch k {
					case "DEVICE_SLOT_STATE_DIR":
						return callerState
					case "PATH":
						return "/usr/bin:/bin"
					}
					return ""
				},
				Environ:                    func() []string { return []string{"DEVICE_SLOT_STATE_DIR=" + callerState, "PATH=/usr/bin:/bin"} },
				Home:                       callerState,
				Cwd:                        callerState,
				Now:                        time.Now,
				ScreenInitialHelloTimeout:  helloTO,
				RequiredScreenReadyTimeout: readyTO,
			})
			borrowDone <- code
		}()

		var link string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for _, line := range strings.Split(errBuf.String(), "\n") {
				var ev struct {
					Event     string `json:"event"`
					DirectURL string `json:"direct_url"`
					WebURL    string `json:"web_url"`
				}
				if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "lend_link" {
					if ev.DirectURL != "" {
						link = ev.DirectURL
						break
					}
					if ev.WebURL != "" {
						link = ev.WebURL
						break
					}
				}
			}
			if link != "" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if link == "" {
			t.Fatalf("did not receive lend_link; stderr=%s", errBuf.String())
		}
		inv, err := lend.ParseInvitationURL(link)
		if err != nil {
			t.Fatalf("ParseInvitationURL: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		workerDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
				OpenLease: openLease,
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{},
					XcrunPath: xcrunPath,
					StartWDA:  startWDA,
				},
				StateDir:          hostState,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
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
				StartControl: startControlAdapter,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         lend.RightsView,
						TTL:            2 * time.Minute,
					}, nil
				}),
			})
			workerDone <- werr
		}()

		select {
		case code := <-borrowDone:
			if code != 5 {
				t.Fatalf("borrow exit code = %d, want 5 (capability_unsupported); out=%s err=%s", code, outBuf.String(), errBuf.String())
			}
			if !strings.Contains(outBuf.String(), wantSubstr) {
				t.Fatalf("borrow output missing %q: out=%s err=%s", wantSubstr, outBuf.String(), errBuf.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("required-screen borrow remained held/hung after WDA failure or startup timeout; out=%s err=%s", outBuf.String(), errBuf.String())
		}

		select {
		case werr := <-workerDone:
			if werr != nil {
				t.Fatalf("host worker returned error after caller release: %v", werr)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("host worker did not exit after required-screen caller release")
		}
	}

	t.Run("S3_1_hold_late_wda_failure_past_initial_hello_timeout", func(t *testing.T) {
		runScenario(t, []string{"--hold"}, 50*time.Millisecond, 5*time.Second, func(sctx context.Context, _ ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
			select {
			case <-time.After(350 * time.Millisecond):
			case <-sctx.Done():
				return ioshost.WDAHandle{}, sctx.Err()
			}
			return ioshost.WDAHandle{}, &ios.WDAFailureError{
				Reason: ios.WDAFailureNotLoopback,
				Detail: "late wildcard bind detected",
			}
		}, "wda_unavailable(not_loopback)")
	})

	t.Run("S3_1_hold_startup_deadline_exhaustion_releases_and_exits_5", func(t *testing.T) {
		runScenario(t, []string{"--hold"}, 50*time.Millisecond, 300*time.Millisecond, func(sctx context.Context, _ ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
			<-sctx.Done()
			return ioshost.WDAHandle{}, sctx.Err()
		}, "wda_unavailable(startup_timeout)")
	})

	t.Run("S3_3_command_mode_delayed_wda_failure_never_starts_long_child", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "child-ran")
		runScenario(t, []string{"--", "/bin/sh", "-c", "touch '" + marker + "'; sleep 60"}, 50*time.Millisecond, 5*time.Second, func(sctx context.Context, _ ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
			select {
			case <-time.After(250 * time.Millisecond):
			case <-sctx.Done():
				return ioshost.WDAHandle{}, sctx.Err()
			}
			return ioshost.WDAHandle{}, &ios.WDAFailureError{
				Reason: ios.WDAFailureNotLoopback,
				Detail: "delayed command-mode WDA failure",
			}
		}, "wda_unavailable(not_loopback)")
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("command-mode child ran despite pre-start WDA verification failure")
		}
	})

	t.Run("S3_3_command_mode_startup_timeout_never_starts_long_child", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "child-ran-timeout")
		runScenario(t, []string{"--", "/bin/sh", "-c", "touch '" + marker + "'; sleep 60"}, 50*time.Millisecond, 300*time.Millisecond, func(sctx context.Context, _ ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
			<-sctx.Done()
			return ioshost.WDAHandle{}, sctx.Err()
		}, "wda_unavailable(startup_timeout)")
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("command-mode child ran despite WDA startup timeout")
		}
	})

	t.Run("S3_3_command_mode_verified_wda_runs_child_and_exits_0", func(t *testing.T) {
		var jpegBuf bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, 64, 96))
		img.SetRGBA(10, 10, color.RGBA{R: 200, G: 80, B: 40, A: 255})
		if err := jpeg.Encode(&jpegBuf, img, &jpeg.Options{Quality: 70}); err != nil {
			t.Fatal(err)
		}
		jpegBytes := jpegBuf.Bytes()
		wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/session":
				_, _ = w.Write([]byte(`{"value":{"sessionId":"CMDMODE1-5678"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/session/CMDMODE1-5678/window/size":
				_, _ = w.Write([]byte(`{"value":{"width":390,"height":844}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/session/CMDMODE1-5678/appium/settings":
				_, _ = w.Write([]byte(`{"value":{}}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/session/CMDMODE1-5678":
				_, _ = w.Write([]byte(`{"value":null}`))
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
				if _, err := w.Write([]byte("--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: " + strconv.Itoa(len(jpegBytes)) + "\r\n\r\n")); err != nil {
					return
				}
				if _, err := w.Write(jpegBytes); err != nil {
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

		b, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(b.Handler())
		defer srv.Close()
		brokerURL := srv.URL + "/slot"

		hostState := t.TempDir()
		callerState := t.TempDir()
		xcrunPath := makeXcrun(t, hostState)
		devSet := filepath.Join(hostState, "simset")
		_ = os.MkdirAll(devSet, 0o700)
		marker := filepath.Join(t.TempDir(), "child-ok")
		asked := make(askedVideo, 4)

		var outBuf, errBuf syncBuf
		borrowDone := make(chan int, 1)
		go func() {
			code := Execute(BuildFor(registry.DefaultProgram), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "borrow", "--broker", brokerURL, "--platform", "ios", "--kind", "simulator", "--rights", "view", "--transport", "relay", "--relay-max-fps", "60", "--relay-bit-rate", "2000000", "--", "/bin/sh", "-c", "test -n \"$DEVICE_SLOT_SCREEN_SOCKET\" && echo OK > '" + marker + "'"},
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &errBuf},
				Getenv: func(k string) string {
					switch k {
					case "DEVICE_SLOT_STATE_DIR":
						return callerState
					case "PATH":
						return "/usr/bin:/bin"
					}
					return ""
				},
				Environ: func() []string { return []string{"DEVICE_SLOT_STATE_DIR=" + callerState, "PATH=/usr/bin:/bin"} },
				Home:    callerState,
				Cwd:     callerState,
				Now:     time.Now,
			})
			borrowDone <- code
		}()

		var link string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for _, line := range strings.Split(errBuf.String(), "\n") {
				var ev struct {
					Event     string `json:"event"`
					DirectURL string `json:"direct_url"`
					WebURL    string `json:"web_url"`
				}
				if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "lend_link" {
					if ev.DirectURL != "" {
						link = ev.DirectURL
						break
					}
					if ev.WebURL != "" {
						link = ev.WebURL
						break
					}
				}
			}
			if link != "" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if link == "" {
			t.Fatalf("did not receive lend_link; stderr=%s", errBuf.String())
		}
		inv, err := lend.ParseInvitationURL(link)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		workerDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
				OpenLease: openLease,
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
							Video:     asked,
							SessionID: sid,
							Window:    win,
							DeleteSession: func(dctx context.Context) error {
								return cl.DeleteSession(dctx, sid)
							},
							Abort: cl.Abort,
						}, nil
					},
				},
				StateDir:          hostState,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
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
				StartControl: startControlAdapter,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         lend.RightsView,
						TTL:            2 * time.Minute,
					}, nil
				}),
			})
			workerDone <- werr
		}()

		select {
		case code := <-borrowDone:
			if code != 0 {
				t.Fatalf("verified command-mode borrow exit = %d, want 0; out=%s err=%s", code, outBuf.String(), errBuf.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("verified command-mode borrow timed out")
		}
		raw, err := os.ReadFile(marker)
		if err != nil || strings.TrimSpace(string(raw)) != "OK" {
			t.Fatalf("expected child command marker OK, got %q err=%v", string(raw), err)
		}
		if werr := <-workerDone; werr != nil {
			t.Fatalf("worker err: %v", werr)
		}
		select {
		case opt := <-asked:
			if opt.MaxFPS != 60 || opt.VideoBitRate != 2_000_000 {
				t.Errorf("the encoder was asked for %+v", opt)
			}
		default:
			t.Error("no encoder was asked")
		}
	})

	// S3-1: Delayed successful cold start that exceeds per-attempt
	// InitialHelloTimeout (50 ms) but completes within RequiredScreenReadyTimeout
	// (aligned with serial Provider boot + WDA + session budget) MUST succeed!
	t.Run("S3_1_hold_delayed_successful_cold_start_past_initial_hello_timeout", func(t *testing.T) {
		var jpegBuf bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, 64, 96))
		img.SetRGBA(10, 10, color.RGBA{R: 40, G: 180, B: 90, A: 255})
		if err := jpeg.Encode(&jpegBuf, img, &jpeg.Options{Quality: 70}); err != nil {
			t.Fatal(err)
		}
		jpegBytes := jpegBuf.Bytes()
		wdaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/session":
				_, _ = w.Write([]byte(`{"value":{"sessionId":"COLDSTRT-5678"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/session/COLDSTRT-5678/window/size":
				_, _ = w.Write([]byte(`{"value":{"width":390,"height":844}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/session/COLDSTRT-5678/appium/settings":
				_, _ = w.Write([]byte(`{"value":{}}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/session/COLDSTRT-5678":
				_, _ = w.Write([]byte(`{"value":null}`))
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
				if _, err := w.Write([]byte("--BoundaryString\r\nContent-Type: image/jpeg\r\nContent-Length: " + strconv.Itoa(len(jpegBytes)) + "\r\n\r\n")); err != nil {
					return
				}
				if _, err := w.Write(jpegBytes); err != nil {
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

		b, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(b.Handler())
		defer srv.Close()
		brokerURL := srv.URL + "/slot"

		hostState := t.TempDir()
		callerState := t.TempDir()
		xcrunPath := makeXcrun(t, hostState)
		devSet := filepath.Join(hostState, "simset")
		_ = os.MkdirAll(devSet, 0o700)

		pr, pw := io.Pipe()
		var errBuf syncBuf
		borrowDone := make(chan int, 1)
		go func() {
			code := Execute(BuildFor(registry.DefaultProgram), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "borrow", "--broker", brokerURL, "--platform", "ios", "--kind", "simulator", "--rights", "view", "--transport", "relay", "--hold"},
				Streams: envelope.Streams{In: strings.NewReader(""), Out: pw, Err: &errBuf},
				Getenv: func(k string) string {
					if k == "DEVICE_SLOT_STATE_DIR" {
						return callerState
					}
					return ""
				},
				Environ:                    func() []string { return []string{"DEVICE_SLOT_STATE_DIR=" + callerState} },
				Home:                       callerState,
				Cwd:                        callerState,
				Now:                        time.Now,
				ScreenInitialHelloTimeout:  50 * time.Millisecond,
				RequiredScreenReadyTimeout: 5 * time.Second,
			})
			_ = pw.Close()
			borrowDone <- code
		}()

		var link string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for _, line := range strings.Split(errBuf.String(), "\n") {
				var ev struct {
					Event     string `json:"event"`
					DirectURL string `json:"direct_url"`
					WebURL    string `json:"web_url"`
				}
				if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "lend_link" {
					if ev.DirectURL != "" {
						link = ev.DirectURL
						break
					}
					if ev.WebURL != "" {
						link = ev.WebURL
						break
					}
				}
			}
			if link != "" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if link == "" {
			t.Fatalf("did not receive lend_link; stderr=%s", errBuf.String())
		}
		inv, err := lend.ParseInvitationURL(link)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		workerDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
				OpenLease: openLease,
				HostDriver: ioshost.Driver{
					Ops:       ios.Runner{},
					XcrunPath: xcrunPath,
					StartWDA: func(sctx context.Context, req ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
						// Delay 350ms (> 50ms InitialHelloTimeout) before WDA succeeds.
						select {
						case <-time.After(350 * time.Millisecond):
						case <-sctx.Done():
							return ioshost.WDAHandle{}, sctx.Err()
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
						}, nil
					},
				},
				StateDir:          hostState,
				ConfiguredBrokers: []string{brokerURL},
				Transport:         lend.TransportRelay,
				DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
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
				StartControl: startControlAdapter,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:         lend.ActionGrant,
						Serial:         simUDID,
						Platform:       tunnel.PlatformIOS,
						DeviceKind:     tunnel.DeviceKindSimulator,
						DeviceSet:      devSet,
						WDAEligibility: hostcap.WDAEligible,
						Rights:         lend.RightsView,
						TTL:            2 * time.Minute,
					}, nil
				}),
			})
			workerDone <- werr
		}()

		dec := json.NewDecoder(pr)
		var holdDoc struct {
			OK   bool           `json:"ok"`
			Data borrowHoldInfo `json:"data"`
		}
		if err := dec.Decode(&holdDoc); err != nil {
			t.Fatalf("decode hold output: %v", err)
		}
		go func() { _, _ = io.Copy(io.Discard, pr) }()

		// Wait until delayed cold start succeeds and screen shot works on screen.sock!
		var shotOK bool
		shotDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(shotDeadline) {
			var shotOut, shotErr bytes.Buffer
			sc := Execute(BuildFor(registry.DefaultProgram), Process{
				Argv0:   "device-slot",
				Args:    []string{"--json", "screen", "shot", "--socket", holdDoc.Data.DeviceSlotScreenSocket, "--out", filepath.Join(callerState, "cold.png")},
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &shotOut, Err: &shotErr},
				Getenv:  func(string) string { return "" },
				Home:    callerState,
				Cwd:     callerState,
				Now:     time.Now,
			})
			if sc == 0 {
				shotOK = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !shotOK {
			t.Fatalf("delayed cold-start required-screen hold never produced a screen shot")
		}

		var relOut, relErr bytes.Buffer
		relCode := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "borrow", "release", "--lease", holdDoc.Data.LeaseID},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &relOut, Err: &relErr},
			Getenv: func(k string) string {
				if k == "DEVICE_SLOT_STATE_DIR" {
					return callerState
				}
				return ""
			},
			Home: callerState,
			Cwd:  callerState,
			Now:  time.Now,
		})
		if relCode != 0 {
			t.Fatalf("borrow release failed (%d): %s %s", relCode, relOut.String(), relErr.String())
		}
		if code := <-borrowDone; code != 0 {
			t.Fatalf("delayed cold-start borrow exit = %d, want 0; err=%s", code, errBuf.String())
		}
		if werr := <-workerDone; werr != nil {
			t.Fatalf("worker err: %v", werr)
		}
	})
}
