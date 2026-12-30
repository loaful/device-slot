package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	expiresUnix := time.Now().Add(5 * time.Minute).Unix()
	released := false
	androidCtl, err := startBorrowControlServer(stateDir, androidLease, borrowControlStatus{
		Serial:       "USB-EXEC-1",
		Rights:       lend.RightsDebug,
		ExpiresUnix:  expiresUnix,
		ScreenSocket: screenSock,
		execEnv: &borrowControlExecEnv{
			Platform:        tunnel.PlatformAndroid,
			DeviceKind:      "physical",
			Serial:          "USB-EXEC-1",
			Rights:          lend.RightsDebug,
			ExpiresUnix:     expiresUnix,
			ADBServerSocket: androidSock,
			AndroidSerial:   "USB-EXEC-1",
			ScreenSocket:    screenSock,
		},
	}, func() bool {
		released = true
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = androidCtl.Close() })

	// Cross-version wire contract (S3): `status <lease>` MUST stay strictly
	// within the pre-upgrade 6c04a85 schema so older CLIs with
	// DisallowUnknownFields() can attach screen UI to a newer borrow worker.
	statusReply, _, err := borrowControlCall(context.Background(), stateDir, androidLease, "status")
	if err != nil {
		t.Fatalf("status call failed: %v", err)
	}
	statusJSON, ok := strings.CutPrefix(statusReply, "OK ")
	if !ok {
		t.Fatalf("unexpected status reply: %q", statusReply)
	}
	var legacyStatus struct {
		LeaseID      string           `json:"lease_id"`
		Serial       string           `json:"serial"`
		Rights       lend.Rights      `json:"rights,omitempty"`
		ExpiresUnix  int64            `json:"expires_unix"`
		ScreenSocket string           `json:"screen_socket,omitempty"`
		Link         *lend.LinkStatus `json:"link,omitempty"`
	}
	dec := json.NewDecoder(strings.NewReader(statusJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&legacyStatus); err != nil {
		t.Fatalf("new worker status reply broke legacy strict decoder: %v\nraw=%s", err, statusJSON)
	}
	if legacyStatus.LeaseID != androidLease || legacyStatus.ScreenSocket != screenSock {
		t.Fatalf("unexpected legacy status decoded: %+v", legacyStatus)
	}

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
		Serial:       "ios-sim-redacted",
		Rights:       lend.RightsDebug,
		ExpiresUnix:  expiresUnix,
		ScreenSocket: screenSock,
		execEnv: &borrowControlExecEnv{
			Platform:     tunnel.PlatformIOS,
			DeviceKind:   "simulator",
			Serial:       "ios-sim-redacted",
			Rights:       lend.RightsDebug,
			ExpiresUnix:  expiresUnix,
			IOSSocket:    iosSock,
			ScreenSocket: screenSock,
		},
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

func TestBorrowExecCrossVersionAndAdmissionGuards(t *testing.T) {
	reg := BuildFor(registry.DefaultProgram)
	stateDir := shortCLIStateDir(t, "ds-bxg-")
	home := t.TempDir()
	marker := filepath.Join(home, "child-ran")

	runProc := func(args ...string) (int, string, *envelope.Error) {
		t.Helper()
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR": stateDir,
			"HOME":                  home,
			"PATH":                  "/usr/bin:/bin",
		}
		var out, errb bytes.Buffer
		code := Execute(reg, Process{
			Argv0:   registry.DefaultProgram,
			Args:    args,
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return []string{"PATH=/usr/bin:/bin"} },
			Home:    home,
			Cwd:     home,
			Streams: envelope.Streams{Out: &out, Err: &errb},
		})
		var envDoc struct {
			Error *envelope.Error `json:"error"`
		}
		_ = json.Unmarshal(out.Bytes(), &envDoc)
		return code, out.String(), envDoc.Error
	}

	assertRefused := func(t *testing.T, wantCode envelope.Code, args ...string) *envelope.Error {
		t.Helper()
		_ = os.Remove(marker)
		code, out, errObj := runProc(args...)
		if code == 0 || errObj == nil {
			t.Fatalf("args=%v expected error %s, got code=%d out=%s", args, wantCode, code, out)
		}
		if errObj.Code != wantCode {
			t.Fatalf("args=%v code=%s want=%s out=%s", args, errObj.Code, wantCode, out)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("args=%v launched child despite refusal", args)
		}
		return errObj
	}

	// 1. Pre-upgrade legacy foreground hold (only knows status + release, returns 6c04a85 fields
	//    with a redacted iOS serial and no platform/endpoints): MUST be refused with
	//    capability_unsupported and an actionable hint, never fabricating ANDROID_SERIAL.
	legacyLease := "sl-legacyhold1"
	legacySrv, err := bindBorrowControl(stateDir, legacyLease, "lease", map[string]int{"status": 0, "release": 0}, func(op string, _ []string) string {
		if op == "status" {
			return replyJSON(borrowControlStatus{
				LeaseID:     legacyLease,
				Serial:      "ios-redacted",
				Rights:      lend.RightsDebug,
				ExpiresUnix: time.Now().Add(5 * time.Minute).Unix(),
			})
		}
		return "OK confirmed=true"
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacySrv.Close() })

	e := assertRefused(t, envelope.CodeCapabilityUnsupported, "borrow", "exec", "--lease", legacyLease, "--json", "--", "/bin/sh", "-c", "touch "+marker)
	if !strings.Contains(e.Hint, "--request") {
		t.Fatalf("legacy compatibility error missing actionable hint: %+v", e)
	}
	assertRefused(t, envelope.CodeCapabilityUnsupported, "borrow", "exec", "--lease", legacyLease, "--dry-run", "--json", "--", "/bin/sh", "-c", "touch "+marker)

	// 2. Incomplete exec_env (missing platform or missing endpoints): refused before dry-run or child launch.
	incompleteLease := "sl-incomp1"
	incompleteSrv, err := startBorrowControlServer(stateDir, incompleteLease, borrowControlStatus{
		Serial:      "ios-redacted",
		ExpiresUnix: time.Now().Add(5 * time.Minute).Unix(),
		execEnv: &borrowControlExecEnv{
			Platform:    tunnel.PlatformIOS,
			Serial:      "ios-redacted",
			ExpiresUnix: time.Now().Add(5 * time.Minute).Unix(),
			// Neither IOSSocket nor ScreenSocket populated.
		},
	}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = incompleteSrv.Close() })
	assertRefused(t, envelope.CodeCapabilityUnsupported, "borrow", "exec", "--lease", incompleteLease, "--dry-run", "--json", "--", "true")

	// 3. Expired lease snapshot rejected on --lease before dry-run or child launch (S2).
	expiredLease := "sl-expired1"
	pastUnix := time.Now().Add(-10 * time.Second).Unix()
	expiredSrv, err := startBorrowControlServer(stateDir, expiredLease, borrowControlStatus{
		Serial:      "USB-EXP-1",
		ExpiresUnix: pastUnix,
		execEnv: &borrowControlExecEnv{
			Platform:        tunnel.PlatformAndroid,
			Serial:          "USB-EXP-1",
			ExpiresUnix:     pastUnix,
			ADBServerSocket: "localfilesystem:/tmp/fake.sock",
			AndroidSerial:   "USB-EXP-1",
		},
	}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = expiredSrv.Close() })
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--lease", expiredLease, "--json", "--", "/bin/sh", "-c", "touch "+marker)
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--lease", expiredLease, "--dry-run", "--json", "--", "/bin/sh", "-c", "touch "+marker)

	// 4. Closing admission check rejects --lease while teardown is underway (S2).
	var closing atomic.Bool
	closingLease := "sl-closing1"
	futureUnix := time.Now().Add(5 * time.Minute).Unix()
	closingSrv, err := startBorrowControlServer(stateDir, closingLease, borrowControlStatus{
		Serial:      "USB-CLS-1",
		ExpiresUnix: futureUnix,
		execEnv: &borrowControlExecEnv{
			Platform:        tunnel.PlatformAndroid,
			Serial:          "USB-CLS-1",
			ExpiresUnix:     futureUnix,
			ADBServerSocket: "localfilesystem:/tmp/fake.sock",
			AndroidSerial:   "USB-CLS-1",
		},
		acceptExec: func() error {
			if closing.Load() {
				return envelope.New(envelope.CodeLeaseExpired, "borrow session %s is ending", closingLease)
			}
			return nil
		},
	}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closingSrv.Close() })

	// Before closing: dry-run succeeds.
	code, out, _ := runProc("borrow", "exec", "--lease", closingLease, "--dry-run", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("expected open lease dry-run to succeed, got code=%d out=%s", code, out)
	}
	// Once closing begins: refused before dry-run or child launch.
	closing.Store(true)
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--lease", closingLease, "--json", "--", "/bin/sh", "-c", "touch "+marker)
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--lease", closingLease, "--dry-run", "--json", "--", "/bin/sh", "-c", "touch "+marker)

	// 5. Detached request closing admission check rejects --request during teardown (S2).
	var reqClosing atomic.Bool
	req, err := startBorrowRequest(stateDir, os.Getpid(), time.Now, func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { req.finish(nil, false) })
	req.live(borrowHoldInfo{
		LeaseID:         "sl-reqclose1",
		Platform:        tunnel.PlatformAndroid,
		DeviceKind:      "physical",
		Serial:          "USB-REQ-1",
		Rights:          lend.RightsDebug,
		ExpiresAt:       time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
		ADBServerSocket: "localfilesystem:/tmp/req.sock",
		AndroidSerial:   "USB-REQ-1",
		DeviceSlotLease: "sl-reqclose1",
	}, func() bool { return true }, func() error {
		if reqClosing.Load() {
			return envelope.New(envelope.CodeLeaseExpired, "borrow request is ending")
		}
		return nil
	})
	code, out, _ = runProc("borrow", "exec", "--request", req.id, "--dry-run", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("expected live request dry-run to succeed, got code=%d out=%s", code, out)
	}
	reqClosing.Store(true)
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--request", req.id, "--json", "--", "/bin/sh", "-c", "touch "+marker)
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--request", req.id, "--dry-run", "--json", "--", "/bin/sh", "-c", "touch "+marker)

	// 6. Legacy detached worker (no `exec_env` op, only `status`/`wait`/`release`) still works via
	//    `--request` fallback when live and unexpired, and rejects expired snapshots client-side.
	legacyReqID := "br-0123456789abcdef"
	legacyReqExp := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	legacyReqSrv, err := bindBorrowControl(stateDir, legacyReqID, "request", map[string]int{"status": 0, "wait": 1, "release": 0}, func(op string, _ []string) string {
		return replyJSON(borrowRequestStatus{
			RequestID: legacyReqID,
			Phase:     borrowPhaseLive,
			LeaseID:   "sl-legreq1",
			Hold: &borrowHoldInfo{
				LeaseID:             "sl-legreq1",
				Platform:            tunnel.PlatformIOS,
				DeviceKind:          "simulator",
				Serial:              "ios-sim-legacy",
				Rights:              lend.RightsDebug,
				ExpiresAt:           legacyReqExp,
				DeviceSlotIOSSocket: "/tmp/legacy-ios.sock",
				DeviceSlotLease:     "sl-legreq1",
			},
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacyReqSrv.Close() })
	code, out, _ = runProc("borrow", "exec", "--request", legacyReqID, "--dry-run", "--json", "--", "true")
	if code != 0 || !strings.Contains(out, `"/tmp/legacy-ios.sock"`) {
		t.Fatalf("legacy detached worker --request fallback failed: code=%d out=%s", code, out)
	}
	legacyReqExp = time.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339)
	assertRefused(t, envelope.CodeLeaseExpired, "borrow", "exec", "--request", legacyReqID, "--dry-run", "--json", "--", "true")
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
