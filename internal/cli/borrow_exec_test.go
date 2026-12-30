package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestGlobalJSONFlagAcceptedAnywhereAtTTY(t *testing.T) {
	reg := BuildFor(registry.DefaultProgram)
	stateDir := t.TempDir()
	home := t.TempDir()
	env := map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir, "HOME": home, "PATH": "/usr/bin:/bin"}

	cases := [][]string{
		{"--json", "version"},
		{"version", "--json"},
		{"--json", "lend", "status"},
		{"lend", "--json", "status"},
		{"lend", "status", "--json"},
		{"borrow", "--broker", "https://relay.example.com/slot", "--dry-run", "--json", "--", "true"},
		{"borrow", "--ui", "--no-open", "--broker", "https://relay.example.com/slot", "--dry-run", "--json"},
		{"schema", "borrow.exec", "--json"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var out, errb bytes.Buffer
			code := Execute(reg, Process{
				Argv0:   registry.DefaultProgram,
				Args:    args,
				Getenv:  func(k string) string { return env[k] },
				Environ: func() []string { return nil },
				Home:    home,
				Cwd:     home,
				Streams: envelope.Streams{Out: &out, Err: &errb, OutTTY: true},
			})
			if code != 0 {
				t.Fatalf("args=%v exit=%d stdout=%s stderr=%s", args, code, out.String(), errb.String())
			}
			if errb.Len() != 0 {
				t.Fatalf("args=%v unexpected stderr=%q", args, errb.String())
			}
			var doc map[string]any
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("args=%v stdout is not JSON: %v\n%s", args, err, out.String())
			}
			if ok, _ := doc["ok"].(bool); !ok {
				t.Fatalf("args=%v expected ok=true, got %v", args, doc)
			}
		})
	}
}

func TestBorrowExecByLeaseUnitAndroidAndIOS(t *testing.T) {
	reg := BuildFor(registry.DefaultProgram)
	stateDir := shortCLIStateDir(t, "ds-bex-")
	home := t.TempDir()

	// Android remote borrow control server.
	androidLease := "sl-androidexec1"
	androidSock := "localfilesystem:" + filepath.Join(stateDir, "adb.sock")
	screenSock := filepath.Join(stateDir, "screen.sock")
	released := false
	androidCtl, err := startBorrowControlServer(stateDir, androidLease, borrowControlStatus{
		Platform:        tunnel.PlatformAndroid,
		DeviceKind:      "physical",
		Serial:          "USB-EXEC-1",
		Rights:          lend.RightsDebug,
		ExpiresUnix:     time.Now().Add(5 * time.Minute).Unix(),
		ADBServerSocket: androidSock,
		AndroidSerial:   "USB-EXEC-1",
		ScreenSocket:    screenSock,
	}, func() bool {
		released = true
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = androidCtl.Close() })

	runProc := func(args []string, extraEnv ...string) (int, string, string) {
		t.Helper()
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR":     stateDir,
			"HOME":                      home,
			"PATH":                      "/usr/bin:/bin",
			"ANDROID_SERIAL":            "STALE-LOCAL-SERIAL",
			"ADB_SERVER_SOCKET":         "tcp:localhost:9999",
			"SIMULATOR_UDID":            "STALE-SIM-UDID",
			"DEVICE_SLOT_IOS_SOCKET":    "/tmp/stale-ios.sock",
			"DEVICE_SLOT_SCREEN_SOCKET": "/tmp/stale-screen.sock",
		}
		for _, kv := range extraEnv {
			k, v, _ := strings.Cut(kv, "=")
			envMap[k] = v
		}
		baseEnv := make([]string, 0, len(envMap))
		for k, v := range envMap {
			baseEnv = append(baseEnv, k+"="+v)
		}
		var out, errb bytes.Buffer
		code := Execute(reg, Process{
			Argv0:   registry.DefaultProgram,
			Args:    args,
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return baseEnv },
			Home:    home,
			Cwd:     home,
			Streams: envelope.Streams{Out: &out, Err: &errb},
		})
		return code, out.String(), errb.String()
	}

	// Dry-run with trailing --json resolves env without invoking child.
	code, stdout, stderr := runProc([]string{"borrow", "exec", "--lease", androidLease, "--dry-run", "--json", "--", "/bin/sh", "-c", "exit 42"})
	if code != 0 || stderr != "" {
		t.Fatalf("dry-run failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var dryEnv struct {
		OK   bool              `json:"ok"`
		Data BorrowExecPreview `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &dryEnv); err != nil || !dryEnv.OK {
		t.Fatalf("parse dry-run envelope: err=%v stdout=%s", err, stdout)
	}
	if !dryEnv.Data.DryRun || dryEnv.Data.LeaseID != androidLease || dryEnv.Data.Env["ADB_SERVER_SOCKET"] != androidSock || dryEnv.Data.Env["ANDROID_SERIAL"] != "USB-EXEC-1" || dryEnv.Data.Env["DEVICE_SLOT_SCREEN_SOCKET"] != screenSock {
		t.Fatalf("unexpected dry-run data: %+v", dryEnv.Data)
	}

	// Live run via DEVICE_SLOT_LEASE fallback: checks injected env, stripped stale env, passthrough args, and child exit code.
	script := `printf 'SERIAL=%s\nADB=%s\nSCREEN=%s\nLEASE=%s\nSIM=%s\nIOS=%s\nARG=%s\n' "$ANDROID_SERIAL" "$ADB_SERVER_SOCKET" "$DEVICE_SLOT_SCREEN_SOCKET" "$DEVICE_SLOT_LEASE" "$SIMULATOR_UDID" "$DEVICE_SLOT_IOS_SOCKET" "$1"; exit 7`
	code, stdout, stderr = runProc(
		[]string{"borrow", "exec", "--", "/bin/sh", "-c", script, "sh", "--json"},
		"DEVICE_SLOT_LEASE="+androidLease,
	)
	if code != 7 || stderr != "" {
		t.Fatalf("android borrow exec: code=%d want 7; stdout=%q stderr=%q", code, stdout, stderr)
	}
	wantLines := []string{
		"SERIAL=USB-EXEC-1",
		"ADB=" + androidSock,
		"SCREEN=" + screenSock,
		"LEASE=" + androidLease,
		"SIM=",
		"IOS=",
		"ARG=--json",
	}
	for _, want := range wantLines {
		if !strings.Contains(stdout, want+"\n") {
			t.Fatalf("android borrow exec output missing %q:\n%s", want, stdout)
		}
	}
	if released {
		t.Fatal("borrow exec must not release the active borrow after child exit")
	}

	// iOS remote borrow control server: injects iOS vars and strips Android vars.
	iosLease := "sl-iosexec1"
	iosSock := filepath.Join(stateDir, "ios.sock")
	iosCtl, err := startBorrowControlServer(stateDir, iosLease, borrowControlStatus{
		Platform:     tunnel.PlatformIOS,
		DeviceKind:   "simulator",
		Serial:       "ios-sim-redacted",
		Rights:       lend.RightsDebug,
		ExpiresUnix:  time.Now().Add(5 * time.Minute).Unix(),
		IOSSocket:    iosSock,
		ScreenSocket: screenSock,
	}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iosCtl.Close() })

	iosScript := `printf 'PLAT=%s\nKIND=%s\nIOS=%s\nSCREEN=%s\nLEASE=%s\nADB=%s\nSERIAL=%s\n' "$DEVICE_SLOT_PLATFORM" "$DEVICE_SLOT_DEVICE_KIND" "$DEVICE_SLOT_IOS_SOCKET" "$DEVICE_SLOT_SCREEN_SOCKET" "$DEVICE_SLOT_LEASE" "$ADB_SERVER_SOCKET" "$ANDROID_SERIAL"`
	code, stdout, stderr = runProc([]string{"borrow", "exec", "--lease", iosLease, "--", "/bin/sh", "-c", iosScript})
	if code != 0 || stderr != "" {
		t.Fatalf("ios borrow exec failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, want := range []string{
		"PLAT=ios",
		"KIND=simulator",
		"IOS=" + iosSock,
		"SCREEN=" + screenSock,
		"LEASE=" + iosLease,
		"ADB=",
		"SERIAL=",
	} {
		if !strings.Contains(stdout, want+"\n") {
			t.Fatalf("ios borrow exec output missing %q:\n%s", want, stdout)
		}
	}

	// Error cases: missing command, conflicting flags, unknown lease.
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode envelope.Code
	}{
		{"missing_cmd", []string{"borrow", "exec", "--lease", androidLease}, envelope.CodeUsageError},
		{"both_flags", []string{"borrow", "exec", "--request", "br-0123456789abcdef", "--lease", androidLease, "--", "true"}, envelope.CodeUsageError},
		{"missing_target", []string{"borrow", "exec", "--", "true"}, envelope.CodeUsageError},
		{"unknown_lease", []string{"borrow", "exec", "--lease", "sl-doesnotexist", "--", "true"}, envelope.CodeNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, out, _ := runProc(tc.args)
			if c == 0 {
				t.Fatalf("expected error for %v, got exit 0: %s", tc.args, out)
			}
			var errEnv struct {
				Error *envelope.Error `json:"error"`
			}
			if err := json.Unmarshal([]byte(out), &errEnv); err != nil || errEnv.Error == nil {
				t.Fatalf("expected JSON error envelope for %v, got: %s", tc.args, out)
			}
			if errEnv.Error.Code != tc.wantCode {
				t.Fatalf("code = %s, want %s (%s)", errEnv.Error.Code, tc.wantCode, out)
			}
		})
	}
}

func TestBorrowExecDetachE2E(t *testing.T) {
	r := newBorrowDetachRig(t)
	d := r.detach()
	reqID, _ := d["request_id"].(string)
	webURL, _ := d["web_url"].(string)

	// Before owner approval, borrow exec returns retryable lease_pending.
	pending := r.caller("borrow", "exec", "--request", reqID, "--json", "--", "/bin/sh", "-c", "echo should-not-run")
	if pending.code != 5 {
		t.Fatalf("pending borrow exec exit = %d, want 5; stdout=%s stderr=%s", pending.code, pending.stdout, pending.stderr)
	}
	if e := r.errOf(pending); e.Code != envelope.CodeLeasePending || !e.Retryable {
		t.Fatalf("pending borrow exec error = %+v, want retryable lease_pending", e)
	}

	// Owner grants the borrow.
	provDone := r.provide(webURL, lend.ActionGrant)
	waitRes := r.caller("borrow", "wait", "--request", reqID, "--timeout", "30s", "--json")
	if waitRes.code != 0 {
		t.Fatalf("borrow wait failed: exit=%d stdout=%s stderr=%s", waitRes.code, waitRes.stdout, waitRes.stderr)
	}
	hold := offerData(t, waitRes)
	wantLease, _ := hold["device_slot_lease"].(string)
	wantADB, _ := hold["adb_server_socket"].(string)
	wantSerial, _ := hold["android_serial"].(string)
	if wantLease == "" || wantADB == "" || wantSerial != "USB-DET-1" {
		t.Fatalf("unexpected hold endpoints: %v", hold)
	}

	// First command via --request: verify env injection and non-zero exit code propagation.
	c1 := r.caller("borrow", "exec", "--request", reqID, "--", "/bin/sh", "-c",
		`printf '%s|%s|%s\n' "$ADB_SERVER_SOCKET" "$ANDROID_SERIAL" "$DEVICE_SLOT_LEASE"; exit 9`)
	if c1.code != 9 {
		t.Fatalf("borrow exec #1 exit = %d, want 9; stdout=%q stderr=%q", c1.code, c1.stdout, c1.stderr)
	}
	if got := strings.TrimSpace(c1.stdout); got != wantADB+"|"+wantSerial+"|"+wantLease {
		t.Fatalf("borrow exec #1 env = %q, want %q", got, wantADB+"|"+wantSerial+"|"+wantLease)
	}

	// Second command via --lease on the same live borrow: proves borrow stayed alive and --lease works too.
	marker := filepath.Join(r.callHome, "ran.txt")
	c2 := r.caller("borrow", "exec", "--lease", wantLease, "--", "/bin/sh", "-c",
		`printf '%s' "$ADB_SERVER_SOCKET" > "$1"`, "sh", marker)
	if c2.code != 0 {
		t.Fatalf("borrow exec #2 (--lease) failed: exit=%d stdout=%q stderr=%q", c2.code, c2.stdout, c2.stderr)
	}
	gotMarker, err := os.ReadFile(marker)
	if err != nil || string(gotMarker) != wantADB {
		t.Fatalf("borrow exec #2 marker = %q (err=%v), want %q", string(gotMarker), err, wantADB)
	}

	// Release the borrow; subsequent borrow exec returns lease_expired.
	rel := r.caller("borrow", "release", "--request", reqID, "--json")
	if rel.code != 0 {
		t.Fatalf("borrow release failed: exit=%d stdout=%s stderr=%s", rel.code, rel.stdout, rel.stderr)
	}
	select {
	case <-provDone:
	case <-time.After(10 * time.Second):
		t.Fatal("provider did not finish after release")
	}

	after := r.caller("borrow", "exec", "--request", reqID, "--json", "--", "true")
	if after.code == 0 {
		t.Fatalf("borrow exec after release succeeded unexpectedly: %s", after.stdout)
	}
	if e := r.errOf(after); e.Code != envelope.CodeLeaseExpired {
		t.Fatalf("borrow exec after release code = %s, want lease_expired", e.Code)
	}
}
