package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/store"
)

// TestHelperFakeLocalWDARunner runs in a re-exec'd child process when invoked
// by fake `xcrun simctl launch` so real `/usr/sbin/lsof`, real HTTP/MJPEG
// loopback connections, and real `-pgid` SIGKILL barriers execute end-to-end.
func TestHelperFakeLocalWDARunner(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_TEST_FAKE_WDA_RUNNER") != "1" {
		return
	}
	// Place ourselves in our own process group so WDARunner.Abort's
	// killProcessGroup(-pid) kills only this helper process.
	_ = unix.Setpgid(0, 0)

	wdaPort := os.Getenv("SIMCTL_CHILD_USE_PORT")
	mjpegPort := os.Getenv("SIMCTL_CHILD_MJPEG_SERVER_PORT")
	token := os.Getenv("SIMCTL_CHILD_UPGRADE_TIMESTAMP")
	pidFile := os.Getenv("DEVICE_SLOT_TEST_WDA_PID_FILE")
	actionLog := os.Getenv("DEVICE_SLOT_TEST_WDA_ACTION_LOG")
	bindHost := "127.0.0.1"
	if os.Getenv("DEVICE_SLOT_TEST_WDA_BIND_WILDCARD") == "1" {
		bindHost = "0.0.0.0"
	}

	jpegFrame := makeCLITestJPEG(t, 160, 120)

	wdaLn, err := net.Listen("tcp4", net.JoinHostPort(bindHost, wdaPort))
	if err != nil {
		os.Exit(2)
	}
	mjpegLn, err := net.Listen("tcp4", net.JoinHostPort(bindHost, mjpegPort))
	if err != nil {
		_ = wdaLn.Close()
		os.Exit(3)
	}

	appendLog := func(line string) {
		if actionLog == "" {
			return
		}
		f, err := os.OpenFile(actionLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}

	wdaMux := http.NewServeMux()
	wdaMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": map[string]any{
					"ready": true,
					"os":    map[string]any{"name": "iOS", "version": "27.0"},
					"build": map[string]any{"upgradedAt": token},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": map[string]any{"sessionId": "11111111-2222-3333-4444-555555555555"},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/session/"):
			appendLog("DELETE " + r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/window/size"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": map[string]any{"width": 393, "height": 852},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/appium/settings"):
			_ = json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions"):
			appendLog("POST " + r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wda/keys"):
			appendLog("POST " + r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wda/pressButton"):
			appendLog("POST " + r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil})
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	})
	wdaSrv := &http.Server{Handler: wdaMux}
	go func() { _ = wdaSrv.Serve(wdaLn) }()

	mjpegSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=--BoundaryString")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := w.Write([]byte("\r\n--BoundaryString\r\nContent-Type: image/jpeg\r\n\r\n")); err != nil {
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
	})}
	go func() { _ = mjpegSrv.Serve(mjpegLn) }()

	if pidFile != "" {
		tmp := pidFile + ".tmp"
		_ = os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(tmp, pidFile)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	select {
	case <-sigCh:
	case <-time.After(2 * time.Minute):
	}
	_ = wdaSrv.Close()
	_ = mjpegSrv.Close()
	os.Exit(0)
}

func allocFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

type fakeLocalIOSScreenEnv struct {
	t            *testing.T
	root         string
	stateDir     string
	homeDir      string
	binDir       string
	simUDID      string
	simSet       string
	wdaPort      int
	mjpegPort    int
	pidFile      string
	actionLog    string
	termLog      string
	failTermFlag string
}

func newFakeLocalIOSScreenEnv(t *testing.T, buildWDA bool, wildcardBind bool) *fakeLocalIOSScreenEnv {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "ds-iosscr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	stateDir := filepath.Join(root, "st")
	homeDir := filepath.Join(root, "hm")
	binDir := filepath.Join(root, "bin")
	simSet := filepath.Join(homeDir, "Library", "Developer", "CoreSimulator", "Devices")
	appDir := filepath.Join(root, "wda-app")
	dataDir := filepath.Join(root, "wda-data")
	platDir := filepath.Join(root, "plat")
	for _, d := range []string{stateDir, homeDir, binDir, simSet, filepath.Join(appDir, "PlugIns", "WebDriverAgentRunner.xctest"), filepath.Join(dataDir, "tmp"), platDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	wdaPort := allocFreeLoopbackPort(t)
	mjpegPort := allocFreeLoopbackPort(t)
	for mjpegPort == wdaPort {
		mjpegPort = allocFreeLoopbackPort(t)
	}

	if buildWDA {
		const gen = "gen-local-screen"
		genDir := writeWDAGeneration(t, stateDir, ios.WDAGenerationManifest{Generation: gen, WDAVersion: lend.DefaultWDAVersion, SimBuilt: true})
		runnerApp := filepath.Join(genDir, "build-sim", "Build", "Products", "Debug-iphonesimulator", "WebDriverAgentRunner-Runner.app")
		xctestDir := filepath.Join(runnerApp, "PlugIns", "WebDriverAgentRunner.xctest")
		if err := os.MkdirAll(xctestDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{
			filepath.Join(runnerApp, "Info.plist"),
			filepath.Join(runnerApp, "WebDriverAgentRunner-Runner"),
			filepath.Join(xctestDir, "Info.plist"),
		} {
			if err := os.WriteFile(f, []byte("placeholder"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cfg := lend.Config{
			Version: lend.ConfigVersion,
			IOSWDA: &lend.IOSWDAConfig{
				WDAVersion:   lend.DefaultWDAVersion,
				Generation:   gen,
				SimWDAPort:   wdaPort,
				SimMJPEGPort: mjpegPort,
			},
		}
		if _, err := lend.SaveConfig(stateDir, cfg); err != nil {
			t.Fatal(err)
		}
	}

	pidFile := filepath.Join(root, "wda.pid")
	actionLog := filepath.Join(root, "wda-actions.log")
	termLog := filepath.Join(root, "sim-terminate.log")
	failTermFlag := filepath.Join(root, "fail-terminate")

	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wildcardEnv := "0"
	if wildcardBind {
		wildcardEnv = "1"
	}

	xcrunScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--sdk" ]; then
  echo %q
  exit 0
fi
if [ "$1" = "devicectl" ]; then
  echo '{"info":{"outcome":"success"},"result":{"devices":[]}}'
  exit 0
fi
if [ "$1" = "simctl" ]; then
  shift
  while [ "$1" = "--set" ]; do shift 2; done
  cmd="$1"
  shift
  case "$cmd" in
    list)
      echo '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"iPhone 17 Pro","state":"Booted","isAvailable":true}]}}'
      exit 0
      ;;
    install)
      exit 0
      ;;
    io)
      printf 'Display class: 0\n    Default width: 1206\n    Default height: 2622\n'
      exit 0
      ;;
    get_app_container)
      kind="$3"
      if [ "$kind" = "app" ]; then
        echo %q
      else
        echo %q
      fi
      exit 0
      ;;
    launch)
      while [ "${1#-}" != "$1" ]; do shift; done
      udid="$1"
      bundle="$2"
      rm -f %q
      DEVICE_SLOT_TEST_FAKE_WDA_RUNNER=1 \
      DEVICE_SLOT_TEST_WDA_PID_FILE=%q \
      DEVICE_SLOT_TEST_WDA_ACTION_LOG=%q \
      DEVICE_SLOT_TEST_WDA_BIND_WILDCARD=%q \
      %q -test.run=^TestHelperFakeLocalWDARunner$ </dev/null >/dev/null 2>&1 &
      i=0
      while [ ! -s %q ] && [ "$i" -lt 200 ]; do
        sleep 0.02
        i=$((i+1))
      done
      pid=$(cat %q 2>/dev/null || true)
      if [ -z "$pid" ]; then
        echo "fake runner failed to start" >&2
        exit 1
      fi
      echo "${bundle}: ${pid}"
      exit 0
      ;;
    terminate)
      echo "terminate $@" >> %q
      if [ -f %q ]; then
        echo "simulated terminate failure" >&2
        exit 1
      fi
      exit 0
      ;;
  esac
fi
exit 0
`, platDir, simUDID, appDir, dataDir, pidFile, pidFile, actionLog, wildcardEnv, testExe, pidFile, pidFile, termLog, failTermFlag)

	xcrunPath := filepath.Join(binDir, "xcrun")
	if err := os.WriteFile(xcrunPath, []byte(xcrunScript), 0o755); err != nil {
		t.Fatal(err)
	}

	env := &fakeLocalIOSScreenEnv{
		t:            t,
		root:         root,
		stateDir:     stateDir,
		homeDir:      homeDir,
		binDir:       binDir,
		simUDID:      simUDID,
		simSet:       simSet,
		wdaPort:      wdaPort,
		mjpegPort:    mjpegPort,
		pidFile:      pidFile,
		actionLog:    actionLog,
		termLog:      termLog,
		failTermFlag: failTermFlag,
	}
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 1 {
				_ = unix.Kill(-pid, unix.SIGKILL)
				_ = unix.Kill(pid, unix.SIGKILL)
			}
		}
	})
	return env
}

func (e *fakeLocalIOSScreenEnv) envMap() map[string]string {
	pathEnv := e.binDir + ":/usr/sbin:/usr/bin:/bin"
	return map[string]string{
		"DEVICE_SLOT_STATE_DIR": e.stateDir,
		"HOME":                  e.homeDir,
		"PATH":                  pathEnv,
	}
}

func (e *fakeLocalIOSScreenEnv) environ() []string {
	m := e.envMap()
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func (e *fakeLocalIOSScreenEnv) runnerPID() int {
	raw, err := os.ReadFile(e.pidFile)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

func (e *fakeLocalIOSScreenEnv) runSync(args ...string) (int, map[string]any, string) {
	e.t.Helper()
	m := e.envMap()
	var outBuf, errBuf bytes.Buffer
	code := Execute(BuildFor(registry.DefaultProgram), Process{
		Argv0:   "device-slot",
		Args:    append([]string{"--json"}, args...),
		Getenv:  func(k string) string { return m[k] },
		Environ: e.environ,
		Home:    e.homeDir,
		Cwd:     e.homeDir,
		Now:     time.Now,
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &outBuf, Err: &errBuf},
		ADB:     fakeADBClient{},
		Proc:    proc.OS{PathEnv: m["PATH"]},
	})
	var doc map[string]any
	_ = json.Unmarshal(outBuf.Bytes(), &doc)
	return code, doc, outBuf.String()
}

// With a sim-video on PATH the local screen of a simulator is its H.264: the
// dry-run says so, the inputs go to WebDriverAgent, no process is left after the
// release, and the end of the simulator ends the screen although sim-video itself
// does not notice it.
func TestLocalIOSScreenOfSimVideo(t *testing.T) {
	t.Parallel()
	for _, simulatorEnds := range []bool{false, true} {
		t.Run(fmt.Sprintf("simulator_ends=%v", simulatorEnds), func(t *testing.T) {
			t.Parallel()
			e := newFakeLocalIOSScreenEnv(t, true, false)
			sample, err := filepath.Abs("../ioshost/testdata/sim-video.mp4")
			if err != nil {
				t.Fatal(err)
			}
			pids := filepath.Join(e.root, "sim-video.pids")
			script := fmt.Sprintf("#!/bin/sh\necho $$ >> %[1]q\necho \"$@\" >> %[1]q.args\ncat %[2]q\nwhile read -r l; do cat %[2]q; done\n", pids, sample)
			if err := os.WriteFile(filepath.Join(e.binDir, "sim-video"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if _, doc, raw := e.runSync("screen", "serve", "--platform", "ios", "--simulator", "--dry-run"); doc["data"].(map[string]any)["codec"] != "h264" {
				t.Fatalf("dry-run: %s", raw)
			}

			m := e.envMap()
			pr, pw := io.Pipe()
			served := make(chan int, 1)
			go func() {
				code := Execute(BuildFor(registry.DefaultProgram), Process{
					Argv0: "device-slot", Args: []string{"--json", "screen", "serve", "--platform", "ios", "--simulator", "--owner", "ios-local-dev", "--bit-rate", "3456789"},
					Getenv: func(k string) string { return m[k] }, Environ: e.environ, Home: e.homeDir, Cwd: e.homeDir, Now: time.Now,
					Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: io.Discard}, ADB: fakeADBClient{}, Proc: proc.OS{PathEnv: m["PATH"]},
				})
				_ = pw.Close()
				served <- code
			}()
			var doc struct {
				Data screenServeInfo `json:"data"`
			}
			if err := json.NewDecoder(pr).Decode(&doc); err != nil {
				t.Fatal(err)
			}
			go func() { _, _ = io.Copy(io.Discard, pr) }()
			if doc.Data.Codec != screen.CodecH264 || doc.Data.Fallback != "" || doc.Data.Width != 120 || doc.Data.Height != 262 {
				t.Fatalf("serve: %+v", doc.Data)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cl, err := screen.Dial(ctx, doc.Data.Socket)
			if err != nil {
				t.Fatal(err)
			}
			defer cl.Close()
			if b, _ := os.ReadFile(pids + ".args"); !bytes.Contains(b, []byte("3456789")) {
				t.Errorf("sim-video was asked for %q", b)
			}
			if shot, err := cl.Shot(ctx, true); err != nil || shot.Codec != screen.CodecH264 || !bytes.Contains(shot.AnnexB, []byte{0, 0, 0, 1, 0x25, 0xb8}) {
				t.Fatalf("shot: %s of %d bytes, %v", shot.Codec, len(shot.AnnexB), err)
			}
			if ack, err := cl.SendInput(ctx, screen.InputMessage{Epoch: cl.Hello().Epoch, Op: "tap", X: 60, Y: 131}); err != nil || !ack.OK {
				t.Fatalf("tap: %+v, %v", ack, err)
			}
			if b, _ := os.ReadFile(e.actionLog); !bytes.Contains(b, []byte("actions")) {
				t.Errorf("WebDriverAgent saw %q", b)
			}

			if simulatorEnds {
				_ = syscall.Kill(e.runnerPID(), syscall.SIGKILL)
				if _, err := cl.Watch(ctx, io.Discard, false, 0); err == nil || ctx.Err() != nil {
					t.Errorf("the screen went on without its simulator: %v", err)
				}
			}
			e.runSync("release", e.simUDID, "--owner", "ios-local-dev", "--lease", doc.Data.LeaseID, "--fence", strconv.FormatUint(doc.Data.Fence, 10))
			select {
			case <-served:
			case <-time.After(20 * time.Second):
				t.Fatal("screen serve did not end")
			}
			b, _ := os.ReadFile(pids)
			for _, f := range strings.Fields(string(b)) {
				if pid, _ := strconv.Atoi(f); pidAlive(pid) {
					t.Errorf("sim-video %d is left", pid)
				}
			}
		})
	}
}

func TestScreenServeIOSDryRunWithAndWithoutWDA(t *testing.T) {
	t.Run("without_wda_dry_run_reports_not_built_and_live_refuses_cleanly", func(t *testing.T) {
		e := newFakeLocalIOSScreenEnv(t, false, false)

		code, doc, raw := e.runSync("screen", "serve", "--platform", "ios", "--simulator", "--dry-run")
		if code != 0 || doc["ok"] != true {
			t.Fatalf("dry-run without WDA failed: code=%d raw=%s", code, raw)
		}
		data, _ := doc["data"].(map[string]any)
		if data["platform"] != "ios" || data["codec"] != "mjpeg" || data["wda_eligibility"] != "not_built" || data["wda_ready"] != false || data["dry_run"] != true {
			t.Fatalf("unexpected dry-run data without WDA: %+v", data)
		}
		if _, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID); err != nil || ok {
			t.Fatalf("dry-run wrote lease: ok=%v err=%v", ok, err)
		}

		// Live serve without WDA must fail closed with capability_unsupported (exit 5),
		// actionable lend setup --ios hint, and release its acquired lease cleanly.
		code, doc, raw = e.runSync("screen", "serve", "--platform", "ios", "--simulator")
		if code != 5 || doc["ok"] != false {
			t.Fatalf("live serve without WDA = (code=%d raw=%s), want exit 5 capability_unsupported", code, raw)
		}
		errObj, _ := doc["error"].(map[string]any)
		if errObj["code"] != string(envelope.CodeCapabilityUnsupported) || !strings.Contains(fmt.Sprint(errObj["hint"]), "lend setup --ios") {
			t.Fatalf("unexpected missing-WDA error: %+v", errObj)
		}
		if _, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID); err != nil || ok {
			t.Fatalf("lease leaked after missing-WDA refusal: ok=%v err=%v", ok, err)
		}
	})

	t.Run("with_wda_dry_run_reports_eligible", func(t *testing.T) {
		e := newFakeLocalIOSScreenEnv(t, true, false)

		code, doc, raw := e.runSync("screen", "serve", "--platform", "ios", "--simulator", "--dry-run")
		if code != 0 || doc["ok"] != true {
			t.Fatalf("dry-run with WDA failed: code=%d raw=%s", code, raw)
		}
		data, _ := doc["data"].(map[string]any)
		if data["platform"] != "ios" || data["codec"] != "mjpeg" || data["wda_eligibility"] != "eligible" || data["wda_ready"] != true || data["dry_run"] != true {
			t.Fatalf("unexpected dry-run data with WDA: %+v", data)
		}
		if _, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID); err != nil || ok {
			t.Fatalf("dry-run wrote lease: ok=%v err=%v", ok, err)
		}
	})
}

func TestScreenServeIOSLiveShotTapAndControlRelease(t *testing.T) {
	e := newFakeLocalIOSScreenEnv(t, true, false)
	m := e.envMap()

	pr, pw := io.Pipe()
	var errBuf bytes.Buffer
	serveDone := make(chan int, 1)
	go func() {
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "screen", "serve", "--platform", "ios", "--simulator", "--owner", "ios-local-dev"},
			Getenv:  func(k string) string { return m[k] },
			Environ: e.environ,
			Home:    e.homeDir,
			Cwd:     e.homeDir,
			Now:     time.Now,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: &errBuf},
			ADB:     fakeADBClient{},
			Proc:    proc.OS{PathEnv: m["PATH"]},
		})
		_ = pw.Close()
		serveDone <- code
	}()

	var startDoc struct {
		OK   bool            `json:"ok"`
		Data screenServeInfo `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&startDoc); err != nil {
		t.Fatalf("decode iOS screen serve startup: %v (stderr=%q)", err, errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	info := startDoc.Data
	if !startDoc.OK || info.Platform != "ios" || info.Codec != screen.CodecMJPEG || info.Serial != e.simUDID || info.Socket == "" || info.LeaseID == "" || info.Width == 0 {
		t.Fatalf("unexpected iOS screen serve startup envelope: %+v", startDoc)
	}
	runnerPID := e.runnerPID()
	if runnerPID <= 1 || !pidAlive(runnerPID) {
		t.Fatalf("expected live fake WDA runner pid, got %d", runnerPID)
	}

	// 1. Pure-Go MJPEG->PNG screenshot with PATH="" (zero ffmpeg!).
	shotPath := filepath.Join(e.root, "ios-shot.png")
	var shotOut, shotErr bytes.Buffer
	shotCode := Execute(BuildFor(registry.DefaultProgram), Process{
		Argv0: "device-slot",
		Args:  []string{"--json", "screen", "shot", "--serial", e.simUDID, "-o", shotPath},
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return e.stateDir
			}
			return ""
		},
		Home:    e.homeDir,
		Cwd:     e.homeDir,
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &shotOut, Err: &shotErr},
	})
	if shotCode != 0 {
		t.Fatalf("screen shot against local iOS serve failed: code=%d out=%s err=%s", shotCode, shotOut.String(), shotErr.String())
	}
	pngRaw, err := os.ReadFile(shotPath)
	if err != nil {
		t.Fatalf("read shot png: %v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(pngRaw))
	if err != nil || cfg.Width != 160 || cfg.Height != 120 {
		t.Fatalf("unexpected PNG output: cfg=%+v err=%v", cfg, err)
	}

	// 2. Touch tap over screen.sock reaches WDA /actions.
	code, doc, raw := e.runSync("screen", "tap", "80", "60", "--serial", e.simUDID, "--hold-ms", "1")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen tap against local iOS serve failed: code=%d raw=%s", code, raw)
	}
	waitFor(t, 2*time.Second, func() bool {
		b, _ := os.ReadFile(e.actionLog)
		return strings.Contains(string(b), "/actions")
	})

	// 3. Clean release via CLI executes synchronous session.Gate barrier + -pgid kill.
	fenceBefore, err := store.ReadFence(e.stateDir, e.simUDID)
	if err != nil || fenceBefore == 0 {
		t.Fatalf("fence before release = (%d, %v)", fenceBefore, err)
	}
	code, doc, raw = e.runSync("release", e.simUDID, "--owner", "ios-local-dev", "--lease", info.LeaseID, "--fence", strconv.FormatUint(info.Fence, 10))
	if code != 0 || doc["ok"] != true {
		t.Fatalf("release failed: code=%d raw=%s", code, raw)
	}

	select {
	case sc := <-serveDone:
		if sc != 0 {
			t.Fatalf("iOS screen serve exited %d, want 0 (stderr=%q)", sc, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("iOS screen serve did not exit after release")
	}

	waitFor(t, 3*time.Second, func() bool { return !pidAlive(runnerPID) })
	if _, err := os.Stat(info.Socket); !os.IsNotExist(err) {
		t.Fatalf("screen.sock survived release: %v", err)
	}
	if _, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID); err != nil || ok {
		t.Fatalf("lease survived release: ok=%v err=%v", ok, err)
	}
	if fenceAfter, err := store.ReadFence(e.stateDir, e.simUDID); err != nil || fenceAfter != fenceBefore {
		t.Fatalf("fence after release = (%d, %v), want %d", fenceAfter, err, fenceBefore)
	}
	if ents, _ := os.ReadDir(ios.WDARunnerJournalDir(e.stateDir)); len(ents) != 0 {
		t.Fatalf("WDA runner journal survived clean release: %v", ents)
	}
}

func TestScreenUIIOSOneCommandAndBrowserRelease(t *testing.T) {
	e := newFakeLocalIOSScreenEnv(t, true, false)
	m := e.envMap()

	pr, pw := io.Pipe()
	var errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "screen", "ui", "--platform", "ios", "--simulator", "--no-open"},
			Getenv:  func(k string) string { return m[k] },
			Environ: e.environ,
			Home:    e.homeDir,
			Cwd:     e.homeDir,
			Now:     time.Now,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: &errBuf},
			ADB:     fakeADBClient{},
			Proc:    proc.OS{PathEnv: m["PATH"]},
		})
		_ = pw.Close()
	}()

	var doc struct {
		OK   bool         `json:"ok"`
		Data screenUIInfo `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&doc); err != nil {
		t.Fatalf("decode iOS screen ui envelope: %v (stderr=%q)", err, errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	info := doc.Data
	if !doc.OK || !info.SelfHosted || info.Platform != "ios" || info.Codec != screen.CodecMJPEG || info.Serial != e.simUDID || info.LeaseID == "" || !bootURLRe.MatchString(info.URL) {
		t.Fatalf("unexpected one-command iOS screen ui envelope: %+v", doc)
	}
	runnerPID := e.runnerPID()
	if runnerPID <= 1 || !pidAlive(runnerPID) {
		t.Fatalf("expected live WDA runner pid, got %d", runnerPID)
	}

	client := newUIClient(t, info)
	st := client.state()
	if st.Lease == nil || st.Lease.LeaseID != info.LeaseID || !st.Lease.Release {
		t.Fatalf("unexpected /api/state on iOS screen ui: %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(info.Origin, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader:   http.Header{"Origin": []string{info.Origin}},
		Subprotocols: []string{screenui.WSSubprotocol, "auth." + client.token},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	_, msg, err := ws.Read(ctx)
	if err != nil || len(msg) < 5 || msg[4] != byte(screen.RecordHello) || int(binary.BigEndian.Uint32(msg[:4])) != len(msg)-4 {
		t.Fatalf("first ws record: %v (%d bytes)", err, len(msg))
	}
	var hello screen.HelloMessage
	if err := json.Unmarshal(msg[5:], &hello); err != nil || hello.Codec != screen.CodecMJPEG {
		t.Fatalf("expected MJPEG hello over WebSocket, got %+v err=%v", hello, err)
	}
	_ = ws.CloseNow()

	// Browser Release tears down the local iOS WDA runner and lease cleanly.
	code, body := client.do(http.MethodPost, "/api/release", `{}`)
	var relSt screenui.StateView
	if code != http.StatusOK || json.Unmarshal(body, &relSt) != nil || !relSt.Released {
		t.Fatalf("POST /api/release: %d %s", code, body)
	}
	select {
	case ec := <-done:
		if ec != 0 {
			t.Fatalf("iOS screen ui exited %d, want 0 (stderr=%q)", ec, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("iOS screen ui did not exit after browser Release")
	}
	waitFor(t, 3*time.Second, func() bool { return !pidAlive(runnerPID) })
	if _, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID); err != nil || ok {
		t.Fatalf("iOS lease survived browser Release: ok=%v err=%v", ok, err)
	}
}

func TestScreenServeIOSDetachWithUIAndStopArgv(t *testing.T) {
	bin := testBinaries(t)
	e := newFakeLocalIOSScreenEnv(t, true, false)

	cmd := exec.Command(bin, "--json", "screen", "serve", "--platform", "ios", "--simulator", "--ui", "--no-open", "--detach")
	cmd.Env = e.environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("detached iOS screen serve --ui --no-open --detach failed: %v\n%s", err, string(out))
	}
	var doc struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(out, &doc); err != nil || !doc.OK {
		t.Fatalf("decode detached iOS envelope: %v\n%s", err, string(out))
	}
	d := doc.Data
	if d["platform"] != "ios" || d["codec"] != "mjpeg" || d["socket"] == nil || d["stop_argv"] == nil {
		t.Fatalf("unexpected detached iOS envelope: %+v", d)
	}
	launchURL, _ := d["screen_ui_url"].(string)
	if !strings.Contains(launchURL, "/#boot=") || !uiReleaseEnabled(t, launchURL) {
		t.Fatalf("detached iOS screen UI release not enabled: url=%q", launchURL)
	}
	rec, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID)
	if err != nil || !ok || rec.PID == nil || !pidAlive(*rec.PID) {
		t.Fatalf("detached iOS worker lease = (%+v, ok=%v, err=%v)", rec, ok, err)
	}
	workerPID := *rec.PID
	runnerPID := e.runnerPID()
	t.Cleanup(func() {
		_ = unix.Kill(workerPID, unix.SIGKILL)
	})

	// Shot works against the detached iOS serve worker.
	shotPath := filepath.Join(e.root, "detach-shot.png")
	shotCmd := exec.Command(bin, "--json", "screen", "shot", "--serial", e.simUDID, "-o", shotPath)
	shotCmd.Env = e.environ()
	if sout, serr := shotCmd.CombinedOutput(); serr != nil {
		t.Fatalf("screen shot against detached iOS worker failed: %v\n%s", serr, string(sout))
	}
	if fi, serr := os.Stat(shotPath); serr != nil || fi.Size() == 0 {
		t.Fatalf("detached iOS shot missing or empty: %v", serr)
	}

	// Execute stop_argv as printed to end worker, WDA runner, and lease while keeping fence.
	fenceBefore, _ := store.ReadFence(e.stateDir, e.simUDID)
	stopAny := d["stop_argv"].([]any)
	stopArgs := []string{"--json"}
	for _, a := range stopAny[1:] {
		stopArgs = append(stopArgs, a.(string))
	}
	stopCmd := exec.Command(bin, stopArgs...)
	stopCmd.Env = e.environ()
	if sout, serr := stopCmd.CombinedOutput(); serr != nil {
		t.Fatalf("stop_argv failed: %v\n%s", serr, string(sout))
	}
	waitFor(t, 5*time.Second, func() bool { return !pidAlive(workerPID) && !pidAlive(runnerPID) })
	if _, ok, _ := store.ReadLeaseRaw(e.stateDir, e.simUDID); ok {
		t.Fatal("detached iOS lease survived stop_argv")
	}
	if fenceAfter, _ := store.ReadFence(e.stateDir, e.simUDID); fenceAfter < fenceBefore {
		t.Fatalf("fence regressed: %d -> %d", fenceBefore, fenceAfter)
	}
}

func TestScreenServeIOSUnconfirmedTeardownParksWDACleanupAndUnparkRecovers(t *testing.T) {
	e := newFakeLocalIOSScreenEnv(t, true, false)
	m := e.envMap()

	pr, pw := io.Pipe()
	var errBuf bytes.Buffer
	serveDone := make(chan int, 1)
	go func() {
		serveDone <- Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "screen", "serve", "--platform", "ios", "--simulator", "--owner", "park-test"},
			Getenv:  func(k string) string { return m[k] },
			Environ: e.environ,
			Home:    e.homeDir,
			Cwd:     e.homeDir,
			Now:     time.Now,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: &errBuf},
			ADB:     fakeADBClient{},
			Proc:    proc.OS{PathEnv: m["PATH"]},
		})
		_ = pw.Close()
	}()

	var startDoc struct {
		OK   bool            `json:"ok"`
		Data screenServeInfo `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&startDoc); err != nil || !startDoc.OK {
		t.Fatalf("decode startup: %v %+v (stderr=%q)", err, startDoc, errBuf.String())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	// Inject post-barrier `simctl terminate` failure before releasing!
	if err := os.WriteFile(e.failTermFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, doc, raw := e.runSync("release", e.simUDID, "--owner", "park-test", "--lease", startDoc.Data.LeaseID, "--fence", strconv.FormatUint(startDoc.Data.Fence, 10))
	if code != 5 || doc["ok"] != false {
		t.Fatalf("release with unconfirmed WDA terminate = (code=%d raw=%s), want exit 5 cleanup_pending", code, raw)
	}
	select {
	case <-serveDone:
	case <-time.After(time.Minute):
		t.Fatal("screen serve did not exit after failed-cleanup release")
	}

	// Verify slot is parked with Reason=wda_cleanup and Platform=ios, and WDA journal is retained.
	cps, err := store.ReadCleanupPending(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	cp, ok := cps[e.simUDID]
	if !ok || cp.Platform != "ios" || cp.Kind != "simulator" || cp.Reason != store.CleanupReasonWDA {
		t.Fatalf("unexpected parked iOS cleanup_pending record: ok=%v cp=%+v", ok, cp)
	}
	if ents, _ := os.ReadDir(ios.WDARunnerJournalDir(e.stateDir)); len(ents) == 0 {
		t.Fatal("expected retained WDA runner journal after unconfirmed teardown")
	}

	// Clear the injected terminate failure and recover cleanly via `device-slot unpark` (Plan 004).
	_ = os.Remove(e.failTermFlag)
	code, doc, raw = e.runSync("unpark", e.simUDID)
	if code != 0 || doc["ok"] != true {
		t.Fatalf("unpark after WDA cleanup_pending failed: code=%d raw=%s", code, raw)
	}
	if _, err := os.Stat(store.CleanupPendingFile(e.stateDir, e.simUDID)); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker survived unpark: %v", err)
	}
	if ents, _ := os.ReadDir(ios.WDARunnerJournalDir(e.stateDir)); len(ents) != 0 {
		t.Fatalf("WDA runner journal survived unpark: %v", ents)
	}
}

func TestScreenServeIOSNonLoopbackWDARejectedByLsof(t *testing.T) {
	e := newFakeLocalIOSScreenEnv(t, true, true)

	code, doc, raw := e.runSync("screen", "serve", "--platform", "ios", "--simulator")
	if code != 5 || doc["ok"] != false {
		t.Fatalf("wildcard-bound WDA must fail closed with exit 5 capability_unsupported, got code=%d raw=%s", code, raw)
	}
	errObj, _ := doc["error"].(map[string]any)
	if errObj["code"] != string(envelope.CodeCapabilityUnsupported) || !strings.Contains(fmt.Sprint(errObj["message"]), "not_loopback") {
		t.Fatalf("expected wda_unavailable(not_loopback), got %+v", errObj)
	}
	if runnerPID := e.runnerPID(); runnerPID > 1 {
		waitFor(t, 3*time.Second, func() bool { return !pidAlive(runnerPID) })
	}
	if _, ok, err := store.ReadLeaseRaw(e.stateDir, e.simUDID); err != nil || ok {
		t.Fatalf("lease leaked after non-loopback WDA rejection: ok=%v err=%v", ok, err)
	}
}
