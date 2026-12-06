package adbadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

// requireRealADB locates the real stock adb binary and FAILS (never skips)
// when missing (Goal 03 BOUNDARIES).
func requireRealADB(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	path, err := (adb.Runner{}).FindBinary(os.Getenv, home)
	if err != nil {
		t.Fatalf("real adb binary required by Goal 03 BOUNDARIES (must fail, not skip): %v", err)
	}
	return path
}

func runADB(t *testing.T, adbBin, sockEnv, serial string, timeout time.Duration, args ...string) (int, string, string, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbBin, args...)
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"ADB_SERVER_SOCKET=" + sockEnv,
	}
	if serial != "" {
		env = append(env, "ANDROID_SERIAL="+serial)
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("adb %v timed out after %s (stdout=%q stderr=%q)", args, timeout, stdout.String(), stderr.String())
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			t.Fatalf("exec adb %v: %v", args, err)
		}
	}
	return code, stdout.String(), stderr.String(), elapsed
}

func startAdapterStack(t *testing.T, fake *fakeDeviceServer, leaseID string, profile adbproto.Profile, enrolledPkgs []string, allowChromeDedicated bool, ttl time.Duration, onCleanupPending func(string, string) error) (*adbbridge.HostBridge, *Server) {
	t.Helper()
	stateDir := shortTempDir(t, "dsa-*")
	revRoot := shortTempDir(t, "dsr-*")

	var pol adbproto.Policy
	if profile == adbproto.ProfileH5 {
		pol = adbproto.H5Policy(nil, allowChromeDedicated)
	} else {
		pol = adbproto.FullPolicy()
	}

	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     leaseID,
			Slot:        fake.leasedSerial,
			Serial:      fake.leasedSerial,
			Fence:       1,
			Profile:     profile,
			ExpiresAt:   time.Now().Add(ttl),
			TransportID: 7,
			DeviceProps: map[string]string{
				"product": "example",
				"model":   "FakePhone",
				"device":  "example",
			},
			EnrolledPackages: enrolledPkgs,
		},
		Policy:                pol,
		DialUpstream:          fake.dialer(),
		RevSocketRoot:         revRoot,
		OnCleanupPending:      onCleanupPending,
		ReverseCleanupTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}

	srv, err := Start(Config{
		Session:  bridge,
		Policy:   pol,
		StateDir: stateDir,
	})
	if err != nil {
		_ = bridge.Close()
		t.Fatalf("adbadapter.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = bridge.Close()
	})
	return bridge, srv
}

func TestRealAdbAllowed(t *testing.T) {
	adbBin := requireRealADB(t)
	fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
	bridge, srv := startAdapterStack(t, fake, "sl-all1", adbproto.ProfileFull, nil, false, 2*time.Minute, nil)

	// Verify 0500 lease directory and 0600 socket permissions BEFORE any adb call.
	dirFI, err := os.Stat(srv.LeaseDir())
	if err != nil || dirFI.Mode().Perm() != 0o500 {
		t.Fatalf("lease dir mode = (%v, %v), want 0500", dirFI.Mode().Perm(), err)
	}
	sockFI, err := os.Stat(srv.SocketPath())
	if err != nil || sockFI.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = (%v, %v), want 0600", sockFI.Mode().Perm(), err)
	}
	if len(srv.SocketPath()) > adbproto.MaxUnixSocketPathBytes {
		t.Fatalf("socket path exceeds 103 bytes: %d", len(srv.SocketPath()))
	}

	// 1. devices & devices -l list ONLY the leased device (OTHER99 is hidden).
	code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "devices")
	if code != 0 || !strings.Contains(out, "LEASED01\tdevice") || strings.Contains(out, "OTHER99") {
		t.Fatalf("adb devices: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "devices", "-l")
	if code != 0 || !strings.Contains(out, "LEASED01") || !strings.Contains(out, "model:FakePhone") || strings.Contains(out, "OTHER99") {
		t.Fatalf("adb devices -l: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "get-state")
	if code != 0 || strings.TrimSpace(out) != "device" {
		t.Fatalf("adb get-state: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "get-serialno")
	if code != 0 || strings.TrimSpace(out) != "LEASED01" {
		t.Fatalf("adb get-serialno: code=%d out=%q err=%q", code, out, errOut)
	}

	// 2. shell and exec-out.
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "shell", "echo", "hello-scoped")
	if code != 0 || strings.TrimSpace(out) != "hello-scoped" {
		t.Fatalf("adb shell: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "exec-out", "echo", "exec-ok")
	if code != 0 || strings.TrimSpace(out) != "exec-ok" {
		t.Fatalf("adb exec-out: code=%d out=%q err=%q", code, out, errOut)
	}

	// 3. install with NUL-separated settings preflight and package request (G7, X5).
	apkData := append([]byte("PK\x03\x04\x00\x00fake-apk-with-nuls\x00"), bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef, 0x00}, 4096)...)
	apkPath := filepath.Join(t.TempDir(), "test.apk")
	if err := os.WriteFile(apkPath, apkData, 0o600); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(apkData)
	wantHash := hex.EncodeToString(wantSum[:])

	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 10*time.Second, "install", "-r", "-t", apkPath)
	if code != 0 || !strings.Contains(out, "Success") {
		t.Fatalf("adb install -r -t: code=%d out=%q err=%q", code, out, errOut)
	}
	fake.mu.Lock()
	abbReqs := append([]string(nil), fake.abbReqs...)
	gotHash := fake.installedHash
	gotSize := fake.installedSize
	fake.mu.Unlock()
	if gotSize != len(apkData) || gotHash != wantHash {
		t.Fatalf("installed payload mismatch: size=%d (want %d), sha256=%s (want %s)", gotSize, len(apkData), gotHash, wantHash)
	}
	sawSettings := false
	sawPackage := false
	for _, r := range abbReqs {
		if strings.HasPrefix(r, "abb_exec:settings\x00get\x00global\x00") {
			sawSettings = true
		}
		if strings.HasPrefix(r, "abb_exec:package\x00install\x00") && strings.Contains(r, "\x00-S\x00"+strconv.Itoa(len(apkData))) {
			sawPackage = true
		}
	}
	if !sawSettings || !sawPackage {
		t.Fatalf("expected both NUL-separated settings preflight and package install requests; got %q", abbReqs)
	}

	// 4. push and pull (verifying binary payload with NUL bytes survives intact).
	pushData := append([]byte{0x00, 0x01, 0x02, 0xff}, bytes.Repeat([]byte("sync-payload\x00!"), 5000)...)
	pushSrc := filepath.Join(t.TempDir(), "push.bin")
	pullDst := filepath.Join(t.TempDir(), "pull.bin")
	if err := os.WriteFile(pushSrc, pushData, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 10*time.Second, "push", pushSrc, "/data/local/tmp/push.bin")
	if code != 0 {
		t.Fatalf("adb push: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 10*time.Second, "pull", "/data/local/tmp/push.bin", pullDst)
	if code != 0 {
		t.Fatalf("adb pull: code=%d out=%q err=%q", code, out, errOut)
	}
	pulled, err := os.ReadFile(pullDst)
	if err != nil || !bytes.Equal(pulled, pushData) {
		t.Fatalf("pulled file mismatch: err=%v len=%d want=%d", err, len(pulled), len(pushData))
	}

	// 5. logcat -d.
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "logcat", "-d")
	if code != 0 || !strings.Contains(out, "logcat-ok") {
		t.Fatalf("adb logcat -d: code=%d out=%q err=%q", code, out, errOut)
	}

	// 6. forward (served strictly on caller; zero host:forward:* sent to fake host server!).
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "forward", "tcp:0", "tcp:8080")
	if code != 0 {
		t.Fatalf("adb forward tcp:0 tcp:8080: code=%d out=%q err=%q", code, out, errOut)
	}
	fwdPort, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || fwdPort <= 0 {
		t.Fatalf("unexpected forward port output %q", out)
	}
	code, listOut, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "forward", "--list")
	if code != 0 || !strings.Contains(listOut, fmt.Sprintf("LEASED01 tcp:%d tcp:8080", fwdPort)) {
		t.Fatalf("adb forward --list: code=%d out=%q err=%q", code, listOut, errOut)
	}
	// Dial caller forward port and verify bidirectional bytes through fake device tcp:8080.
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", fwdPort), 2*time.Second)
	if err != nil {
		t.Fatalf("dial caller forward port: %v", err)
	}
	if _, err := c.Write([]byte("fwd-echo-123")); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	echo := make([]byte, len("fwd-echo-123"))
	if _, err := io.ReadFull(c, echo); err != nil {
		_ = c.Close()
		t.Fatalf("read forward echo: %v", err)
	}
	_ = c.Close()
	if string(echo) != "fwd-echo-123" {
		t.Fatalf("forward echo = %q", string(echo))
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "forward", "--remove", fmt.Sprintf("tcp:%d", fwdPort))
	if code != 0 {
		t.Fatalf("adb forward --remove: code=%d out=%q err=%q", code, out, errOut)
	}
	// Confirm NO host:forward:* or host:killforward* ever reached the host fake server.
	fake.mu.Lock()
	for _, r := range append(append([]string(nil), fake.hostReqs...), fake.deviceReqs...) {
		if strings.HasPrefix(r, "host:forward:") || strings.HasPrefix(r, "host:killforward") {
			fake.mu.Unlock()
			t.Fatalf("caller forward leaked to host ADB server: %q", r)
		}
	}
	fake.mu.Unlock()

	// 7. DevTools proxy over plain device service (no host forward).
	targets, err := bridge.ListDevToolsTargets(context.Background())
	if err != nil || len(targets) == 0 {
		t.Fatalf("ListDevToolsTargets = (%+v, %v)", targets, err)
	}
	wt, err := adbbridge.ResolveDevToolsTarget(targets, "com.example.app", 0, false)
	if err != nil {
		t.Fatalf("ResolveDevToolsTarget(com.example.app): %v", err)
	}
	dtProxy, err := StartDevToolsProxy(bridge, wt, 0)
	if err != nil {
		t.Fatalf("StartDevToolsProxy: %v", err)
	}
	defer dtProxy.Close()
	resp, err := http.Get(dtProxy.BaseURL() + "/json/version")
	if err != nil {
		t.Fatalf("GET CDP /json/version: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "com.example.app") {
		t.Fatalf("CDP /json/version = (%d, %q)", resp.StatusCode, string(body))
	}

	// 8. host:track-devices streams ONLY the leased serial and closes cleanly on revoke.
	tc, err := net.DialTimeout("unix", srv.SocketPath(), time.Second)
	if err != nil {
		t.Fatalf("dial track-devices: %v", err)
	}
	defer tc.Close()
	_ = tc.SetDeadline(time.Now().Add(2 * time.Second))
	if err := adbproto.SendRequest(tc, "host:track-devices"); err != nil {
		t.Fatalf("host:track-devices: %v", err)
	}
	trackInitial, err := adbproto.ReadMessage(tc)
	if err != nil || trackInitial != "LEASED01\tdevice\n" || strings.Contains(trackInitial, "OTHER99") {
		t.Fatalf("track-devices initial = (%q, %v), want LEASED01 only", trackInitial, err)
	}

	// 9. Transport-id selection matches advertised transport_id:7 while refusing other IDs (S5).
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "", 5*time.Second, "-t", "7", "shell", "echo", "by-tid")
	if code != 0 || strings.TrimSpace(out) != "by-tid" {
		t.Fatalf("adb -t 7 shell echo by-tid: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "", 3*time.Second, "-t", "99", "shell", "echo", "nope")
	if code == 0 || !strings.Contains(out+errOut, "service_not_allowed") {
		t.Fatalf("adb -t 99 unexpectedly succeeded: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestRealAdbRefused(t *testing.T) {
	adbBin := requireRealADB(t)
	dummyAPK := filepath.Join(t.TempDir(), "dummy.apk")
	if err := os.WriteFile(dummyAPK, []byte("PK\x03\x04dummy"), 0o600); err != nil {
		t.Fatal(err)
	}

	assertRawAdapterRefused := func(t *testing.T, sockPath, leasedSerial string, afterTransport bool, svc string) {
		t.Helper()
		start := time.Now()
		c, err := net.DialTimeout("unix", sockPath, time.Second)
		if err != nil {
			t.Fatalf("dial adapter for %q: %v", svc, err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(time.Second))
		if afterTransport {
			if err := adbproto.WriteMessage(c, "host:tport:serial:"+leasedSerial); err != nil {
				t.Fatalf("tport write for %q: %v", svc, err)
			}
			if _, err := adbproto.ReadOKAYTransport(c); err != nil {
				t.Fatalf("tport status for %q: %v", svc, err)
			}
		}
		if err := adbproto.WriteMessage(c, svc); err != nil {
			t.Fatalf("write %q: %v", svc, err)
		}
		err = adbproto.ReadStatus(c)
		elapsed := time.Since(start)
		if elapsed > time.Second {
			t.Errorf("service %q took %s (> 1s)", svc, elapsed)
		}
		var wf *adbproto.WireFailError
		if !errors.As(err, &wf) {
			t.Errorf("service %q returned %v, want WireFailError", svc, err)
			return
		}
		want := "service_not_allowed: " + svc
		if wf.Message != want {
			t.Errorf("service %q wire FAIL = %q, want exact %q", svc, wf.Message, want)
		}
	}

	for _, profile := range []adbproto.Profile{adbproto.ProfileFull, adbproto.ProfileH5} {
		t.Run("profile_"+string(profile), func(t *testing.T) {
			fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
			var enrolled []string
			if profile == adbproto.ProfileH5 {
				enrolled = []string{"com.example.app"}
			}
			bridge, srv := startAdapterStack(t, fake, "sl-ref-"+string(profile), profile, enrolled, false, 2*time.Minute, nil)

			// 1. Stock adb commands refused on BOTH full and h5 within 1s.
			type cliCase struct {
				serial      string
				args        []string
				wantService string
			}
			commonCLI := []cliCase{
				{"LEASED01", []string{"kill-server"}, "host:kill"},
				{"LEASED01", []string{"connect", "127.0.0.1:5555"}, "host:connect:127.0.0.1:5555"},
				{"LEASED01", []string{"disconnect"}, "host:disconnect:"},
				{"LEASED01", []string{"pair", "127.0.0.1:5555", "123456"}, "host:pair:123456:127.0.0.1:5555"},
				{"LEASED01", []string{"mdns", "services"}, "host:mdns:services"},
				{"LEASED01", []string{"reconnect"}, "host-serial:LEASED01:reconnect"},
				{"", []string{"reconnect"}, "host:reconnect"},
				{"OTHER99", []string{"get-state"}, "host-serial:OTHER99:get-state"},
				{"LEASED01", []string{"root"}, "root:"},
				{"LEASED01", []string{"unroot"}, "unroot:"},
				{"LEASED01", []string{"remount"}, "remount:"},
				{"LEASED01", []string{"reboot"}, "reboot:"},
				{"LEASED01", []string{"usb"}, "usb:"},
				{"LEASED01", []string{"tcpip", "5555"}, "tcpip:5555"},
				{"LEASED01", []string{"sideload", dummyAPK}, "sideload-host:"},
				{"LEASED01", []string{"attach"}, "host:attach"},
				{"LEASED01", []string{"forward", "tcp:0", "localabstract:evil_ipc"}, "localabstract:evil_ipc"},
				{"LEASED01", []string{"forward", "tcp:0", "localreserved:foo"}, "localreserved:foo"},
				{"LEASED01", []string{"forward", "tcp:0", "localfilesystem:/data/local/tmp/sock"}, "localfilesystem:/data/local/tmp/sock"},
				{"LEASED01", []string{"forward", "tcp:0", "dev:/dev/null"}, "dev:/dev/null"},
			}
			for _, tc := range commonCLI {
				code, out, errOut, elapsed := runADB(t, adbBin, srv.ADBServerSocketEnv(), tc.serial, 3*time.Second, tc.args...)
				combined := out + "\n" + errOut
				if code == 0 {
					t.Errorf("profile=%s adb %v unexpectedly succeeded: %q", profile, tc.args, combined)
				}
				if elapsed > time.Second {
					t.Errorf("profile=%s adb %v took %s (> 1s)", profile, tc.args, elapsed)
				}
				if !strings.Contains(combined, "service_not_allowed") || !strings.Contains(combined, tc.wantService) {
					t.Errorf("profile=%s adb %v output %q missing service_not_allowed + %q", profile, tc.args, combined, tc.wantService)
				}
			}

			// 2. Additional stock adb commands refused specifically on h5 (spec §5.1).
			if profile == adbproto.ProfileH5 {
				h5CLI := []cliCase{
					{"LEASED01", []string{"shell", "echo", "hi"}, "shell,v2,"},
					{"LEASED01", []string{"exec-out", "echo", "hi"}, "exec:echo 'hi'"},
					{"LEASED01", []string{"install", "-r", "-t", dummyAPK}, "abb_exec:settings"},
					{"LEASED01", []string{"push", dummyAPK, "/data/local/tmp/x"}, "sync:"},
					{"LEASED01", []string{"pull", "/data/local/tmp/x", filepath.Join(t.TempDir(), "x")}, "sync:"},
					{"LEASED01", []string{"jdwp"}, "jdwp"},
					{"LEASED01", []string{"forward", "tcp:0", "tcp:8080"}, "tcp:8080"},
					{"LEASED01", []string{"forward", "tcp:0", "localabstract:chrome_devtools_remote"}, "localabstract:chrome_devtools_remote"},
					{"LEASED01", []string{"forward", "tcp:0", "localabstract:webview_devtools_remote_9999"}, "localabstract:webview_devtools_remote_9999"},
				}
				for _, tc := range h5CLI {
					code, out, errOut, elapsed := runADB(t, adbBin, srv.ADBServerSocketEnv(), tc.serial, 3*time.Second, tc.args...)
					combined := out + "\n" + errOut
					if code == 0 {
						t.Errorf("h5 adb %v unexpectedly succeeded: %q", tc.args, combined)
					}
					if elapsed > time.Second {
						t.Errorf("h5 adb %v took %s (> 1s)", tc.args, elapsed)
					}
					if !strings.Contains(combined, "service_not_allowed") || !strings.Contains(combined, tc.wantService) {
						t.Errorf("h5 adb %v output %q missing service_not_allowed + %q", tc.args, combined, tc.wantService)
					}
				}
				// Meanwhile enrolled com.example.app (pid 4242) IS allowed on h5 and serves CDP!
				code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 3*time.Second, "forward", "tcp:0", "localabstract:webview_devtools_remote_4242")
				if code != 0 {
					t.Fatalf("h5 refused enrolled webview 4242: code=%d out=%q err=%q", code, out, errOut)
				}
				dtPort := strings.TrimSpace(out)
				resp, err := http.Get("http://127.0.0.1:" + dtPort + "/json/version")
				if err != nil {
					t.Fatalf("h5 GET enrolled webview /json/version: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 200 || !strings.Contains(string(body), "com.example.app") {
					t.Fatalf("h5 enrolled webview CDP = (%d, %q)", resp.StatusCode, string(body))
				}

				// Dedicated Chrome test profile on h5 allows chrome_devtools_remote while still refusing shell.
				_, srvChrome := startAdapterStack(t, fake, "sl-h5-chr", adbproto.ProfileH5, enrolled, true, 2*time.Minute, nil)
				code, out, errOut, _ = runADB(t, adbBin, srvChrome.ADBServerSocketEnv(), "LEASED01", 3*time.Second, "forward", "tcp:0", "localabstract:chrome_devtools_remote")
				if code != 0 {
					t.Fatalf("h5 dedicated Chrome profile refused chrome_devtools_remote: code=%d out=%q err=%q", code, out, errOut)
				}
				code, out, errOut, _ = runADB(t, adbBin, srvChrome.ADBServerSocketEnv(), "LEASED01", 3*time.Second, "shell", "id")
				if code == 0 || !strings.Contains(out+errOut, "service_not_allowed") {
					t.Fatalf("h5 dedicated Chrome profile unexpectedly allowed shell: code=%d out=%q err=%q", code, out, errOut)
				}
			}

			// 3. Raw smart-socket matrix verifying exact refused service strings
			// (including services without a stock CLI flag and NUL-delimited abb_exec).
			rawHostRefused := []string{
				"host:kill",
				"host:connect:127.0.0.1:5555",
				"host:disconnect:",
				"host:pair:123456:127.0.0.1:5555",
				"host:mdns:services",
				"host:reconnect",
				"host:track-devices:OTHER99",
				"host:tport:serial:OTHER99",
				"host-serial:OTHER99:features",
			}
			for _, svc := range rawHostRefused {
				assertRawAdapterRefused(t, srv.SocketPath(), "LEASED01", false, svc)
			}

			rawDeviceRefused := []string{
				"localabstract:other_app",
				"localreserved:priv",
				"localfilesystem:/data/local/tmp/sock",
				"dev:/dev/null",
				"vsock:2:5555",
				"host:attach",
				"root:",
				"remount:",
				"remount",
				"reboot:",
				"reboot:bootloader",
				"usb:",
				"tcpip:5555",
				"sideload:123",
				"sideload-host:123:65536",
				"emu:kill",
				"unrecognized:svc",
			}
			if profile == adbproto.ProfileH5 {
				rawDeviceRefused = append(rawDeviceRefused,
					"shell:id",
					"shell,v2,TERM=dumb,raw:id",
					"exec:id",
					"abb:settings\x00get\x00global\x00foo",
					"abb_exec:settings\x00get\x00global\x00enable_adb_incremental_install_default",
					"abb_exec:package\x00install\x00-r\x00-t\x00-S\x009",
					"sync:",
					"tcp:8080",
					"jdwp",
					"localabstract:chrome_devtools_remote",
					"localabstract:webview_devtools_remote_9999",
				)
			}
			for _, svc := range rawDeviceRefused {
				assertRawAdapterRefused(t, srv.SocketPath(), "LEASED01", true, svc)
			}

			// 4. HostBridge directly MUST refuse host:forward:* and host:killforward*
			// on every profile (spec §5.1, H2, X4, A2).
			for _, svc := range []string{
				"host:forward:tcp:9000;tcp:8080",
				"host:killforward:tcp:9000",
				"host:killforward-all",
				"host:attach",
				"reverse:forward:tcp:18080;tcp:3000",
			} {
				_, err := bridge.OpenService(context.Background(), svc)
				sna, ok := adbproto.IsServiceNotAllowed(err)
				if !ok || sna.Service != svc {
					t.Errorf("HostBridge.OpenService(%q) = %v, want ServiceNotAllowedError(%q)", svc, err, svc)
				}
			}
		})
	}
}

func TestReverseEndToEndExpiryPreemptionAndCleanupPending(t *testing.T) {
	adbBin := requireRealADB(t)

	// Start a real caller-workspace HTTP server (and streaming endpoint) on loopback.
	streamStarted := make(chan struct{}, 4)
	streamClosed := make(chan struct{}, 4)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("chunk-1\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			streamStarted <- struct{}{}
			<-r.Context().Done()
			streamClosed <- struct{}{}
			return
		}
		_, _ = w.Write([]byte("workspace-h5-ok"))
	}))
	defer wsSrv.Close()
	wsPort := wsSrv.Listener.Addr().(*net.TCPAddr).Port

	t.Run("reverse_reaches_workspace_and_preemption_closes_stream_and_removes_mapping", func(t *testing.T) {
		fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
		bridge, srv := startAdapterStack(t, fake, "sl-rev-e2e", adbproto.ProfileH5, nil, false, 2*time.Minute, nil)

		// Port < 1024 refused.
		code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 3*time.Second, "reverse", "tcp:80", fmt.Sprintf("tcp:%d", wsPort))
		if code == 0 {
			t.Fatalf("expected reverse tcp:80 refused: out=%q err=%q", out, errOut)
		}

		// Valid reverse tcp:18080 tcp:<wsPort>.
		code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18080", fmt.Sprintf("tcp:%d", wsPort))
		if code != 0 {
			t.Fatalf("adb reverse failed: code=%d out=%q err=%q", code, out, errOut)
		}
		// Idempotent repeat of same (18080, wsPort) succeeds.
		code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18080", fmt.Sprintf("tcp:%d", wsPort))
		if code != 0 {
			t.Fatalf("idempotent adb reverse repeat failed: code=%d out=%q err=%q", code, out, errOut)
		}
		// Reuse of 18080 with a different workspace port conflicts.
		code, out, errOut, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18080", fmt.Sprintf("tcp:%d", wsPort+1))
		if code == 0 {
			t.Fatalf("conflicting reverse reuse unexpectedly succeeded: out=%q err=%q", out, errOut)
		}
		// reverse --list reports tcp:18080 tcp:<wsPort>.
		code, listOut, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--list")
		if code != 0 || !strings.Contains(listOut, fmt.Sprintf("tcp:18080 tcp:%d", wsPort)) {
			t.Fatalf("adb reverse --list: code=%d out=%q err=%q", code, listOut, errOut)
		}

		// Verify host registered a host-chosen 0600 AF_UNIX socket (NOT tcp:<wsPort>!).
		hostSock, ok := fake.reverseSockPath(18080)
		if !ok {
			t.Fatalf("host reverse unix socket not registered on fake device")
		}
		fi, err := os.Stat(hostSock)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("host reverse unix socket mode = (%v, %v), want 0600", fi.Mode().Perm(), err)
		}

		// Simulate device connecting to host unix socket and sending HTTP GET to workspace server.
		client := &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", hostSock)
				},
			},
			Timeout: 3 * time.Second,
		}
		resp, err := client.Get("http://127.0.0.1:18080/")
		if err != nil {
			t.Fatalf("device HTTP GET over host reverse unix socket failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "workspace-h5-ok" {
			t.Fatalf("reverse HTTP body = %q, want workspace-h5-ok", string(body))
		}

		// Open a live long-running stream over reverse, then trigger preemption!
		liveConn, err := net.Dial("unix", hostSock)
		if err != nil {
			t.Fatalf("dial live reverse stream: %v", err)
		}
		defer liveConn.Close()
		_, _ = liveConn.Write([]byte("GET /stream HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"))
		buf := make([]byte, 128)
		_ = liveConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := liveConn.Read(buf)
		if err != nil || !strings.Contains(string(buf[:n]), "chunk-1") {
			t.Fatalf("live reverse stream initial read = (%q, %v)", string(buf[:n]), err)
		}
		<-streamStarted

		// Preempt lease: must close live stream, unlink unix socket, and remove device rule!
		if err := bridge.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("Revoke(preempted): %v", err)
		}
		_ = liveConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := liveConn.Read(buf); err == nil {
			t.Fatalf("live reverse stream remained readable after preemption")
		}
		select {
		case <-streamClosed:
		case <-time.After(2 * time.Second):
			t.Fatalf("workspace server stream handler did not observe close after preemption")
		}
		if _, exists := fake.reverseSockPath(18080); exists {
			t.Fatalf("device reverse rule survived preemption")
		}
		if _, err := os.Stat(hostSock); !os.IsNotExist(err) {
			t.Fatalf("host reverse unix socket survived preemption: %v", err)
		}
	})

	t.Run("expiry_closes_live_stream_and_unconfirmable_parks_cleanup_pending", func(t *testing.T) {
		fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
		var pendingSerial string
		var mu sync.Mutex
		bridge, srv := startAdapterStack(t, fake, "sl-rev-exp", adbproto.ProfileH5, nil, false, 350*time.Millisecond, func(serial, detail string) error {
			mu.Lock()
			pendingSerial = serial
			mu.Unlock()
			return nil
		})

		code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 3*time.Second, "reverse", "tcp:18081", fmt.Sprintf("tcp:%d", wsPort))
		if code != 0 {
			t.Fatalf("adb reverse failed: code=%d out=%q err=%q", code, out, errOut)
		}
		hostSock, ok := fake.reverseSockPath(18081)
		if !ok {
			t.Fatalf("host reverse unix socket missing")
		}
		liveConn, err := net.Dial("unix", hostSock)
		if err != nil {
			t.Fatalf("dial live reverse stream: %v", err)
		}
		defer liveConn.Close()
		_, _ = liveConn.Write([]byte("GET /stream HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"))
		buf := make([]byte, 128)
		_ = liveConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = liveConn.Read(buf)
		<-streamStarted

		// Make reverse:killforward fail right before TTL expires -> slot must park cleanup_pending!
		fake.mu.Lock()
		fake.killFail = true
		fake.mu.Unlock()

		select {
		case <-bridge.Done():
		case <-time.After(3 * time.Second):
			t.Fatalf("bridge expiry did not fire")
		}
		// Wait for full revocation barrier + cleanup_pending parking.
		err = bridge.Revoke(envelope.CodeLeaseExpired)
		if envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("expired Revoke err = %v, want cleanup_pending", err)
		}
		_ = liveConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := liveConn.Read(buf); err == nil {
			t.Fatalf("live reverse stream remained open after expiry")
		}
		if !bridge.CleanupPending() {
			t.Fatalf("bridge did not enter cleanup_pending")
		}
		mu.Lock()
		gotPending := pendingSerial
		mu.Unlock()
		if gotPending != "LEASED01" {
			t.Fatalf("OnCleanupPending serial = %q, want LEASED01", gotPending)
		}
	})
}

func TestBarrierStalledWriterAndAdapterKilled(t *testing.T) {
	adbBin := requireRealADB(t)

	t.Run("stalled_writer_through_adapter_delivers_zero_bytes_after_revocation", func(t *testing.T) {
		clientPipe, serverPipe := net.Pipe()
		defer serverPipe.Close()

		var afterRevoke atomic.Bool
		var bytesAfter atomic.Int64
		firstRead := make(chan struct{})
		releaseRead := make(chan struct{})
		readerDone := make(chan struct{})

		go func() {
			defer close(readerDone)
			if req, err := adbproto.ReadMessage(serverPipe); err != nil || req != "host:tport:serial:LEASED01" {
				return
			}
			_ = adbproto.WriteOKAYTransport(serverPipe, 1)
			if svc, err := adbproto.ReadMessage(serverPipe); err != nil || svc != "tcp:8080" {
				return
			}
			_ = adbproto.WriteOKAY(serverPipe)

			buf := make([]byte, 32)
			if _, err := serverPipe.Read(buf); err != nil {
				return
			}
			close(firstRead)
			<-releaseRead
			for {
				n, err := serverPipe.Read(buf)
				if n > 0 && afterRevoke.Load() {
					bytesAfter.Add(int64(n))
				}
				if err != nil {
					return
				}
			}
		}()

		var dialed atomic.Int32
		bridge, err := adbbridge.New(adbbridge.Config{
			Meta: adbbridge.LeaseMeta{
				LeaseID:   "sl-stalled",
				Slot:      "LEASED01",
				Serial:    "LEASED01",
				Fence:     1,
				Profile:   adbproto.ProfileFull,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy: adbproto.FullPolicy(),
			DialUpstream: func(context.Context) (net.Conn, error) {
				if dialed.Add(1) == 1 {
					return clientPipe, nil
				}
				return nil, errors.New("unexpected extra dial")
			},
			RevSocketRoot: shortTempDir(t, "dsr-*"),
		})
		if err != nil {
			t.Fatal(err)
		}
		srv, err := Start(Config{
			Session:  bridge,
			Policy:   adbproto.FullPolicy(),
			StateDir: shortTempDir(t, "dsa-*"),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		// Connect raw client to adapter, open tcp:8080, write initial chunk, then stall writer.
		c, err := net.Dial("unix", srv.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = adbproto.WriteMessage(c, "host:tport:serial:LEASED01")
		if _, err := adbproto.ReadOKAYTransport(c); err != nil {
			t.Fatal(err)
		}
		if err := adbproto.SendRequest(c, "tcp:8080"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("before")); err != nil {
			t.Fatal(err)
		}
		<-firstRead

		// Push payload continuously until stalled against serverPipe; then revoke.
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			chunk := bytes.Repeat([]byte("X"), 64*1024)
			for {
				if _, err := c.Write(chunk); err != nil {
					return
				}
			}
		}()
		time.Sleep(40 * time.Millisecond)

		if err := bridge.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		afterRevoke.Store(true)
		close(releaseRead)
		<-readerDone
		<-writerDone

		if got := bytesAfter.Load(); got != 0 {
			t.Fatalf("delivered %d byte(s) after Revoke acknowledged, want 0", got)
		}
	})

	t.Run("killed_adapter_leaves_failing_adb_not_unscoped_server", func(t *testing.T) {
		fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
		stateDir := shortTempDir(t, "dsk-*")
		readyFile := filepath.Join(shortTempDir(t, "dsr-*"), "ready")

		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperAdapterProcess$")
		cmd.Env = append(os.Environ(),
			"GO_WANT_ADAPTER_HELPER=1",
			"HELPER_UPSTREAM_ADDR="+fake.addr(),
			"HELPER_STATE_DIR="+stateDir,
			"HELPER_LEASE_ID=sl-kill9",
			"HELPER_READY_FILE="+readyFile,
		)
		var helperErr bytes.Buffer
		cmd.Stderr = &helperErr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start adapter helper: %v", err)
		}
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})

		// Wait until helper binds socket and locks dir to 0500.
		deadline := time.Now().Add(5 * time.Second)
		var sockPath string
		for {
			if raw, err := os.ReadFile(readyFile); err == nil && len(bytes.TrimSpace(raw)) > 0 {
				sockPath = strings.TrimSpace(string(raw))
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("adapter helper not ready in time (stderr=%q)", helperErr.String())
			}
			time.Sleep(20 * time.Millisecond)
		}

		// Live adapter answers stock `adb devices` with LEASED01 only.
		sockEnv := "localfilesystem:" + sockPath
		code, out, errOut, _ := runADB(t, adbBin, sockEnv, "LEASED01", 5*time.Second, "devices")
		if code != 0 || !strings.Contains(out, "LEASED01\tdevice") {
			t.Fatalf("live helper adb devices failed: code=%d out=%q err=%q", code, out, errOut)
		}

		// Hard kill (SIGKILL) adapter process — zero cleanup runs!
		if err := cmd.Process.Signal(unix.SIGKILL); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()

		// 0500 directory and stale socket remain on disk (spec §5, §8.2, E3e).
		leaseDir := store.LeaseSocketDir(stateDir, "sl-kill9")
		fi, err := os.Stat(leaseDir)
		if err != nil || fi.Mode().Perm() != 0o500 {
			t.Fatalf("after SIGKILL lease dir mode = (%v, %v), want 0500", fi.Mode().Perm(), err)
		}

		// Stock `adb devices` against the dead socket inside 0500 dir MUST FAIL
		// and MUST NOT autostart an unscoped adb server on that socket!
		code, out, errOut, _ = runADB(t, adbBin, sockEnv, "LEASED01", 5*time.Second, "devices")
		if code == 0 {
			t.Fatalf("adb devices succeeded after SIGKILL (autostarted unscoped server!): out=%q err=%q", out, errOut)
		}
		// Verify nothing is listening on sockPath (no lingering unscoped server!).
		if c, derr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); derr == nil {
			_ = c.Close()
			t.Fatalf("an unscoped adb server bound %s after SIGKILL!", sockPath)
		}

		// Next mutating store reap cleans up the 0500 stale directory cleanly.
		if _, err := store.ReadAndReapLeases(stateDir, time.Now(), func(int) bool { return false }, true); err != nil {
			t.Fatalf("reap stale 0500 dir: %v", err)
		}
		if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
			t.Fatalf("stale 0500 lease dir survived reap: %v", err)
		}
	})
}

// TestHelperAdapterProcess is invoked as a subprocess by
// TestBarrierStalledWriterAndAdapterKilled to exercise real SIGKILL teardown.
func TestHelperAdapterProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ADAPTER_HELPER") != "1" {
		return
	}
	upstreamAddr := os.Getenv("HELPER_UPSTREAM_ADDR")
	stateDir := os.Getenv("HELPER_STATE_DIR")
	leaseID := os.Getenv("HELPER_LEASE_ID")
	readyFile := os.Getenv("HELPER_READY_FILE")

	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:   leaseID,
			Slot:      "LEASED01",
			Serial:    "LEASED01",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(5 * time.Minute),
		},
		Policy: adbproto.FullPolicy(),
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", upstreamAddr)
		},
		RevSocketRoot: shortTempDir(t, "dsrh-*"),
	})
	if err != nil {
		os.Exit(11)
	}
	srv, err := Start(Config{
		Session:  bridge,
		Policy:   adbproto.FullPolicy(),
		StateDir: stateDir,
	})
	if err != nil {
		os.Exit(12)
	}
	if err := os.WriteFile(readyFile, []byte(srv.SocketPath()+"\n"), 0o600); err != nil {
		os.Exit(13)
	}
	// Block until SIGKILL.
	select {}
}

func TestAdapterCloseInterruptsStalledUpstreamWrite(t *testing.T) {
	clientPipe, serverPipe := net.Pipe()
	defer serverPipe.Close()

	entered := make(chan struct{})
	go func() {
		if req, err := adbproto.ReadMessage(serverPipe); err != nil || req != "host:tport:serial:LEASED01" {
			return
		}
		_ = adbproto.WriteOKAYTransport(serverPipe, 1)
		if svc, err := adbproto.ReadMessage(serverPipe); err != nil || svc != "tcp:8080" {
			return
		}
		_ = adbproto.WriteOKAY(serverPipe)
		// Read one chunk to confirm splice is active, then stop reading so the
		// upstream Write stalls indefinitely until Server.Close interrupts it.
		var b [6]byte
		if _, err := io.ReadFull(serverPipe, b[:]); err != nil {
			return
		}
		close(entered)
		// Stay open without reading until client side closes.
		time.Sleep(5 * time.Second)
	}()

	var dialed atomic.Int32
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:   "sl-s1close",
			Slot:      "LEASED01",
			Serial:    "LEASED01",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy: adbproto.FullPolicy(),
		DialUpstream: func(context.Context) (net.Conn, error) {
			if dialed.Add(1) == 1 {
				return clientPipe, nil
			}
			return nil, errors.New("unexpected extra dial")
		},
		RevSocketRoot: shortTempDir(t, "dsr-*"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	srv, err := Start(Config{
		Session:  bridge,
		Policy:   adbproto.FullPolicy(),
		StateDir: shortTempDir(t, "dsa-*"),
	})
	if err != nil {
		t.Fatal(err)
	}

	c, err := net.Dial("unix", srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = adbproto.WriteMessage(c, "host:tport:serial:LEASED01")
	if _, err := adbproto.ReadOKAYTransport(c); err != nil {
		t.Fatal(err)
	}
	if err := adbproto.SendRequest(c, "tcp:8080"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("hello!")); err != nil {
		t.Fatal(err)
	}
	<-entered
	// Send another chunk that blocks inside deviceStream.Write(serverPipe).
	go func() {
		_, _ = c.Write([]byte("stalled-upstream-write"))
	}()
	time.Sleep(30 * time.Millisecond)

	// Server.Close MUST return promptly without waiting for separate HostBridge.Revoke (S1).
	done := make(chan error, 1)
	go func() { done <- srv.Close() }()
	select {
	case cerr := <-done:
		if cerr != nil {
			t.Fatalf("Server.Close: %v", cerr)
		}
	case <-time.After(time.Second):
		t.Fatalf("Server.Close blocked on stalled upstream splice!")
	}
}

func TestReversePreservesReplyAfterDeviceHalfClose(t *testing.T) {
	adbBin := requireRealADB(t)
	fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
	_, srv := startAdapterStack(t, fake, "sl-halfcl", adbproto.ProfileH5, nil, false, 2*time.Minute, nil)

	// Workspace TCP server reads until client EOF (half-close), then writes reply.
	wsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wsLn.Close()
	go func() {
		c, err := wsLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, _ := io.ReadAll(c)
		_, _ = c.Write([]byte("reply-to:" + string(req)))
	}()
	wsPort := wsLn.Addr().(*net.TCPAddr).Port

	code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18090", fmt.Sprintf("tcp:%d", wsPort))
	if code != 0 {
		t.Fatalf("adb reverse failed: code=%d out=%q err=%q", code, out, errOut)
	}
	hostSock, ok := fake.reverseSockPath(18090)
	if !ok {
		t.Fatalf("host reverse unix socket missing")
	}

	devConn, err := net.Dial("unix", hostSock)
	if err != nil {
		t.Fatal(err)
	}
	defer devConn.Close()
	if _, err := devConn.Write([]byte("req-body")); err != nil {
		t.Fatal(err)
	}
	if err := devConn.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = devConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reply, err := io.ReadAll(devConn)
	if err != nil {
		t.Fatalf("read reverse reply after device CloseWrite: %v", err)
	}
	if string(reply) != "reply-to:req-body" {
		t.Fatalf("reverse reply after half-close = %q, want %q", string(reply), "reply-to:req-body")
	}
}

func TestReverseRemoveAllJoinsPendingRegistrationAndCleansOrParks(t *testing.T) {
	adbBin := requireRealADB(t)
	fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")

	addInstalled := make(chan struct{})
	releaseAdd := make(chan struct{})
	var relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseAdd) }) }
	t.Cleanup(release)

	fake.mu.Lock()
	fake.onDeviceSvc = func(svc string, conn net.Conn) bool {
		if !strings.HasPrefix(svc, "reverse:forward:norebind:") {
			return false
		}
		rest := strings.TrimPrefix(svc, "reverse:forward:norebind:")
		devSpec, localSpec, _ := strings.Cut(rest, ";")
		var port uint16
		_, _ = fmt.Sscanf(strings.TrimPrefix(devSpec, "tcp:"), "%d", &port)
		fake.mu.Lock()
		fake.reverses[port] = localSpec
		fake.mu.Unlock()
		_ = adbproto.WriteOKAY(conn)
		close(addInstalled)
		// Hold the second status so registration stays in flight while remove-all runs.
		<-releaseAdd
		_ = adbproto.WriteOKAY(conn)
		return true
	}
	fake.mu.Unlock()

	_, srv := startAdapterStack(t, fake, "sl-rempend", adbproto.ProfileH5, nil, false, 2*time.Minute, nil)

	addDone := make(chan int, 1)
	go func() {
		c, _, _, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18091", "tcp:3000")
		addDone <- c
	}()
	<-addInstalled

	// Stock `adb reverse --remove-all` cancels/joins the pending registration and
	// confirms the installed rule is actually removed before returning exit 0 (S3).
	code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--remove-all")
	if code != 0 {
		t.Fatalf("adb reverse --remove-all failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if _, exists := fake.reverseSockPath(18091); exists {
		t.Fatalf("device reverse rule 18091 remained after reverse --remove-all returned exit 0!")
	}
	release()
	<-addDone
}

func TestReverseRemoveAllJoinsAlreadyClosingReverse(t *testing.T) {
	adbBin := requireRealADB(t)

	t.Run("held_killforward_delays_remove_all_and_holds_port_until_confirmed", func(t *testing.T) {
		fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
		_, srv := startAdapterStack(t, fake, "sl-clhold", adbproto.ProfileH5, nil, false, 2*time.Minute, nil)

		code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18092", "tcp:3000")
		if code != 0 {
			t.Fatalf("adb reverse add failed: code=%d out=%q err=%q", code, out, errOut)
		}

		killStarted := make(chan struct{})
		releaseKill := make(chan struct{})
		var startOnce, relOnce sync.Once
		release := func() { relOnce.Do(func() { close(releaseKill) }) }
		t.Cleanup(release)

		fake.mu.Lock()
		fake.onDeviceSvc = func(svc string, conn net.Conn) bool {
			if svc != "reverse:killforward:tcp:18092" {
				return false
			}
			startOnce.Do(func() { close(killStarted) })
			<-releaseKill
			fake.mu.Lock()
			delete(fake.reverses, 18092)
			fake.mu.Unlock()
			_ = adbproto.WriteOKAY(conn)
			_ = adbproto.WriteOKAY(conn)
			return true
		}
		fake.mu.Unlock()

		type adbRes struct {
			code   int
			out    string
			errOut string
		}
		remDone := make(chan adbRes, 1)
		go func() {
			c, o, e, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--remove", "tcp:18092")
			remDone <- adbRes{code: c, out: o, errOut: e}
		}()
		<-killStarted

		// While killforward is still unconfirmed on the device, the port must stay
		// held against re-add (both adapter and HostBridge).
		addCode, addOut, addErr, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18092", "tcp:3001")
		if addCode == 0 {
			t.Fatalf("adb reverse re-add succeeded while port 18092 was still closing: out=%q err=%q", addOut, addErr)
		}

		// Concurrent stock `adb reverse --remove-all` MUST block until the closing
		// entry's host confirmation settles rather than returning exit 0 early (S3).
		remAllDone := make(chan adbRes, 1)
		go func() {
			c, o, e, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--remove-all")
			remAllDone <- adbRes{code: c, out: o, errOut: e}
		}()

		select {
		case res := <-remAllDone:
			sock, _ := fake.reverseSockPath(18092)
			t.Fatalf("adb reverse --remove-all exited %d while earlier --remove was unconfirmed and device still had %q; out=%q err=%q", res.code, sock, res.out, res.errOut)
		case <-time.After(150 * time.Millisecond):
		}

		// Releasing killforward allows both --remove and --remove-all to confirm and succeed.
		release()
		r1 := <-remDone
		r2 := <-remAllDone
		if r1.code != 0 {
			t.Fatalf("adb reverse --remove failed after release: code=%d out=%q err=%q", r1.code, r1.out, r1.errOut)
		}
		if r2.code != 0 {
			t.Fatalf("adb reverse --remove-all failed after release: code=%d out=%q err=%q", r2.code, r2.out, r2.errOut)
		}
		if sock, exists := fake.reverseSockPath(18092); exists {
			t.Fatalf("device reverse rule 18092 (%q) still present after confirmed removal", sock)
		}
	})

	t.Run("held_killforward_failure_propagates_cleanup_pending_to_joining_remove_all", func(t *testing.T) {
		fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")
		bridge, srv := startAdapterStack(t, fake, "sl-clfail", adbproto.ProfileH5, nil, false, 2*time.Minute, nil)

		code, out, errOut, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "tcp:18093", "tcp:3000")
		if code != 0 {
			t.Fatalf("adb reverse add failed: code=%d out=%q err=%q", code, out, errOut)
		}

		killStarted := make(chan struct{})
		releaseKill := make(chan struct{})
		var startOnce, relOnce sync.Once
		release := func() { relOnce.Do(func() { close(releaseKill) }) }
		t.Cleanup(release)

		fake.mu.Lock()
		fake.onDeviceSvc = func(svc string, conn net.Conn) bool {
			if svc != "reverse:killforward:tcp:18093" {
				return false
			}
			startOnce.Do(func() { close(killStarted) })
			<-releaseKill
			// Leave rule installed on device and fail killforward.
			_ = adbproto.WriteOKAY(conn)
			_ = adbproto.WriteFAIL(conn, "device offline during killforward")
			return true
		}
		fake.mu.Unlock()

		type adbRes struct {
			code   int
			out    string
			errOut string
		}
		remDone := make(chan adbRes, 1)
		go func() {
			c, o, e, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--remove", "tcp:18093")
			remDone <- adbRes{code: c, out: o, errOut: e}
		}()
		<-killStarted

		remAllDone := make(chan adbRes, 1)
		go func() {
			c, o, e, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--remove-all")
			remAllDone <- adbRes{code: c, out: o, errOut: e}
		}()

		select {
		case res := <-remAllDone:
			t.Fatalf("adb reverse --remove-all exited %d prematurely while killforward was held; out=%q err=%q", res.code, res.out, res.errOut)
		case <-time.After(150 * time.Millisecond):
		}

		release()
		r1 := <-remDone
		r2 := <-remAllDone
		if r1.code == 0 || !strings.Contains(r1.out+r1.errOut, "cleanup_pending") {
			t.Fatalf("adb reverse --remove: code=%d out=%q err=%q, want cleanup_pending failure", r1.code, r1.out, r1.errOut)
		}
		if r2.code == 0 || !strings.Contains(r2.out+r2.errOut, "cleanup_pending") {
			t.Fatalf("joining adb reverse --remove-all: code=%d out=%q err=%q, want cleanup_pending failure", r2.code, r2.out, r2.errOut)
		}
		if !bridge.CleanupPending() {
			t.Fatalf("HostBridge did not park cleanup_pending")
		}
		// Even after the failed close finishes, a subsequent --remove-all must still fail closed.
		afterCode, afterOut, afterErr, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 5*time.Second, "reverse", "--remove-all")
		if afterCode == 0 || !strings.Contains(afterOut+afterErr, "cleanup_pending") {
			t.Fatalf("subsequent adb reverse --remove-all after cleanup_pending: code=%d out=%q err=%q, want cleanup_pending failure", afterCode, afterOut, afterErr)
		}
	})
}

func TestH5UnenrolledWebViewDenialBoundedUnderOneSecondOnStalledProc(t *testing.T) {
	adbBin := requireRealADB(t)
	fake := startFakeDeviceServer(t, "LEASED01", "OTHER99")

	releaseProc := make(chan struct{})
	var relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseProc) }) }
	t.Cleanup(release)

	fake.mu.Lock()
	fake.onDeviceSvc = func(svc string, conn net.Conn) bool {
		if strings.Contains(svc, "/proc/") {
			_ = adbproto.WriteOKAY(conn)
			select {
			case <-releaseProc:
			case <-time.After(2 * time.Second):
			}
			return true
		}
		return false
	}
	fake.mu.Unlock()

	_, srv := startAdapterStack(t, fake, "sl-h5bound", adbproto.ProfileH5, []string{"com.example.app"}, false, 2*time.Minute, nil)

	// 1. Stock `adb forward` path on stalled /proc must refuse in < 1s with exact service string (S4).
	code, out, errOut, elapsed := runADB(t, adbBin, srv.ADBServerSocketEnv(), "LEASED01", 3*time.Second, "forward", "tcp:0", "localabstract:webview_devtools_remote_9999")
	combined := out + "\n" + errOut
	if code == 0 {
		t.Fatalf("stalled h5 forward unexpectedly succeeded: %q", combined)
	}
	if elapsed > time.Second {
		t.Fatalf("stalled h5 forward denial took %s (> 1s)", elapsed)
	}
	if !strings.Contains(combined, "service_not_allowed") || !strings.Contains(combined, "localabstract:webview_devtools_remote_9999") {
		t.Fatalf("stalled h5 forward denial output %q missing service_not_allowed + exact service", combined)
	}

	// 2. Direct Stage 2 open path on stalled /proc must also refuse in < 1s with exact service string.
	start := time.Now()
	c, err := net.DialTimeout("unix", srv.SocketPath(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_ = adbproto.WriteMessage(c, "host:tport:serial:LEASED01")
	if _, err := adbproto.ReadOKAYTransport(c); err != nil {
		t.Fatal(err)
	}
	const svc = "localabstract:webview_devtools_remote_9999"
	_ = adbproto.WriteMessage(c, svc)
	err = adbproto.ReadStatus(c)
	directElapsed := time.Since(start)
	if directElapsed > time.Second {
		t.Fatalf("stalled h5 direct denial took %s (> 1s)", directElapsed)
	}
	var wf *adbproto.WireFailError
	if !errors.As(err, &wf) || wf.Message != "service_not_allowed: "+svc {
		t.Fatalf("stalled h5 direct denial = %v, want service_not_allowed: %s", err, svc)
	}
}
