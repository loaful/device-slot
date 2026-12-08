package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

type failingADBClient struct {
	findErr      error
	devicesErr   error
	devices      map[string]adb.DeviceInfo
	devicesCalls *int
}

func (f failingADBClient) FindBinary(func(string) string, string) (string, error) {
	if f.findErr != nil {
		return "", f.findErr
	}
	return "/fake/adb", nil
}

func (f failingADBClient) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	if f.devicesCalls != nil {
		*f.devicesCalls++
	}
	if f.devicesErr != nil {
		return nil, f.devicesErr
	}
	return f.devices, nil
}

func (f failingADBClient) QueryEmulatorAVD(context.Context, string, string, string) string {
	return ""
}

type staticADBClient struct {
	serials []string
}

func (s staticADBClient) FindBinary(_ func(string) string, _ string) (string, error) {
	return "/usr/bin/fake-adb", nil
}

func (s staticADBClient) Devices(_ context.Context, _, _ string) (map[string]adb.DeviceInfo, error) {
	out := map[string]adb.DeviceInfo{}
	for _, ser := range s.serials {
		out[ser] = adb.DeviceInfo{Serial: ser, State: "device", Props: map[string]string{"model": "Pixel_CLI"}}
	}
	return out, nil
}

func (s staticADBClient) QueryEmulatorAVD(_ context.Context, _, _, _ string) string { return "" }

func shortCLIDir(t *testing.T, prefix string) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func runNativeCLI(t *testing.T, stateDir, home string, extraEnv map[string]string, args ...string) (int, string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	envMap := map[string]string{
		"DEVICE_SLOT_STATE_DIR": stateDir,
		"HOME":                  home,
		"PATH":                  os.Getenv("PATH"),
	}
	for k, v := range extraEnv {
		envMap[k] = v
	}
	environ := make([]string, 0, len(envMap))
	for k, v := range envMap {
		environ = append(environ, k+"="+v)
	}
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    args,
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return environ },
		Home:    home,
		Cwd:     home,
		ADB:     staticADBClient{serials: []string{"SER1"}},
		Streams: envelope.Streams{
			In:     strings.NewReader(""),
			Out:    &outBuf,
			Err:    &errBuf,
			OutTTY: false,
		},
	})
	return code, outBuf.String(), errBuf.String()
}

type envResp struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeEnv(t *testing.T, raw string) envResp {
	t.Helper()
	var r envResp
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("decode JSON envelope %q: %v", raw, err)
	}
	return r
}

func TestCLIBrokerStatusAndDryRun(t *testing.T) {
	state := shortCLIDir(t, "ds-brk-st-")
	home := shortCLIDir(t, "ds-brk-hm-")

	code, out, _ := runNativeCLI(t, state, home, nil, "--json", "broker", "serve", "--listen", "127.0.0.1:8090", "--broker-id", "brk-cli", "--dry-run")
	if code != 0 || !strings.Contains(out, `"dry_run":true`) || !strings.Contains(out, `"broker_id":"brk-cli"`) {
		t.Fatalf("broker serve --dry-run = (%d, %s)", code, out)
	}

	bs, err := broker.NewServer(broker.Config{BrokerID: "brk-live-1", PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})

	code, out, _ = runNativeCLI(t, state, home, nil, "--json", "broker", "status", "--broker", ts.URL+"/slot")
	if code != 0 {
		t.Fatalf("broker status = (%d, %s)", code, out)
	}
	r := decodeEnv(t, out)
	if !r.OK || !strings.Contains(string(r.Data), `"broker_id":"brk-live-1"`) || !strings.Contains(string(r.Data), `"active_lend_channels":0`) {
		t.Fatalf("unexpected broker status data: %s", out)
	}
}

func TestCLIUnparkLocalRecovery(t *testing.T) {
	var mu sync.Mutex
	reverseList := "host-1 tcp:8080 localabstract:old\n"

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				for {
					req, err := adbproto.ReadMessage(conn)
					if err != nil {
						return
					}
					switch {
					case strings.HasPrefix(req, "host:tport:serial:"):
						_ = adbproto.WriteOKAYTransport(conn, 1)
					case strings.HasPrefix(req, "host:transport:"):
						_ = adbproto.WriteOKAY(conn)
					case req == "reverse:list-forward":
						mu.Lock()
						payload := reverseList
						mu.Unlock()
						_ = adbproto.WriteOKAY(conn)
						_ = adbproto.WriteMessage(conn, payload)
						return
					default:
						_ = adbproto.WriteFAIL(conn, "unsupported: "+req)
						return
					}
				}
			}(c)
		}
	}()
	adbPort := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	state := shortCLIDir(t, "ds-unpark-st-")
	home := shortCLIDir(t, "ds-unpark-hm-")
	now := time.Now().UTC()
	if _, err := store.BumpFence(state, "SER1", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCleanupPending(state, "SER1", "lingering reverse", now); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"DEVICE_SLOT_ADB_PORT": adbPort}

	// 1. Fails closed while reverse mapping remains on device.
	code, out, _ := runNativeCLI(t, state, home, env, "--json", "unpark", "SER1")
	resp := decodeEnv(t, out)
	if code != 5 || resp.Error == nil || resp.Error.Code != string(envelope.CodeCleanupPending) || !strings.Contains(resp.Error.Message, "reverse") {
		t.Fatalf("unpark with lingering reverse = (%d, %s), want exit 5 cleanup_pending mentioning reverse", code, out)
	}

	// 2. Once reverse is clean, dry-run previews and real unpark clears marker.
	mu.Lock()
	reverseList = ""
	mu.Unlock()

	code, out, _ = runNativeCLI(t, state, home, env, "--json", "unpark", "SER1", "--dry-run")
	if code != 0 || !strings.Contains(out, `"was_parked":true`) || !strings.Contains(out, `"dry_run":true`) {
		t.Fatalf("unpark --dry-run = (%d, %s)", code, out)
	}
	if _, err := os.Stat(store.CleanupPendingFile(state, "SER1")); err != nil {
		t.Fatalf("unpark --dry-run removed marker: %v", err)
	}

	code, out, _ = runNativeCLI(t, state, home, env, "--json", "unpark", "SER1")
	if code != 0 || !strings.Contains(out, `"changed":true`) || !strings.Contains(out, `"verified_clean":true`) {
		t.Fatalf("unpark = (%d, %s)", code, out)
	}
	if _, err := os.Stat(store.CleanupPendingFile(state, "SER1")); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker still present after unpark")
	}

	// 3. Subsequent lease succeeds cleanly.
	code, out, _ = runNativeCLI(t, state, home, env, "--json", "lease", "--slot", "SER1", "--owner", "after-unpark")
	if code != 0 || !strings.Contains(out, `"fence":2`) {
		t.Fatalf("lease after unpark = (%d, %s), want fence 2", code, out)
	}
	_ = io.EOF
}
