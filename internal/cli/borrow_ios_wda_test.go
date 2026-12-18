package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/loaful/device-slot/internal/tunnel"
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
