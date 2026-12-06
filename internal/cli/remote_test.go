package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

type cliFakeADBUpstream struct {
	ln net.Listener
}

func startCLIFakeADBUpstream(t *testing.T) *cliFakeADBUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake adb: %v", err)
	}
	s := &cliFakeADBUpstream{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handleConn(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (f *cliFakeADBUpstream) dialer() adbbridge.UpstreamDialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", f.ln.Addr().String())
	}
}

func (f *cliFakeADBUpstream) handleConn(c net.Conn) {
	defer c.Close()
	for {
		req, err := adbproto.ReadMessage(c)
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(req, "host:tport:serial:"):
			_ = adbproto.WriteOKAYTransport(c, 1)
		case strings.HasPrefix(req, "host:transport:"):
			_ = adbproto.WriteOKAY(c)
		case req == "host:features" || (strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features")):
			_ = adbproto.WriteOKAYData(c, "cmd,stat_v2,abb_exec")
			return
		case strings.HasPrefix(req, "shell:echo "):
			_ = adbproto.WriteOKAY(c)
			_, _ = io.WriteString(c, strings.TrimPrefix(req, "shell:echo ")+"\n")
			return
		case req == "reverse:list-forward":
			_ = adbproto.WriteOKAY(c)
			_ = adbproto.WriteMessage(c, "")
			return
		default:
			_ = adbproto.WriteFAIL(c, "unsupported service: "+req)
			return
		}
	}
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

func TestCLIDeviceCodeOffTTYAndPrintBeforePollAndZeroCallerDisk(t *testing.T) {
	hostState := shortCLIDir(t, "ds-cli-host-")
	hostHome := shortCLIDir(t, "ds-cli-hhome-")
	callerState := shortCLIDir(t, "ds-cli-call-")
	callerHome := shortCLIDir(t, "ds-cli-chome-")

	fakeADB := startCLIFakeADBUpstream(t)
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/slot"

	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     hostState,
		HostID:       "mac-cli-01",
		BrokerURL:    brokerURL,
		DialUpstream: fakeADB.dialer(),
		Slots: []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		},
		ReconnectBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := daemon.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatal(err)
	}
	hostPubB64 := base64.StdEncoding.EncodeToString(daemon.HostPubKey())

	// 1. CLI `provider enroll` with trust: shared_uid MUST fail closed without --acknowledge-shared-uid.
	code, out, _ := runNativeCLI(t, hostState, hostHome, nil,
		"provider", "enroll", "shared-ci", "--trust", "shared_uid", "--slots", "SER1",
	)
	if code != 2 {
		t.Fatalf("shared_uid enroll without ack expected exit 2, got %d (%s)", code, out)
	}
	r := decodeEnv(t, out)
	if r.OK || r.Error == nil || r.Error.Code != string(envelope.CodeConfirmationRequired) {
		t.Fatalf("expected confirmation_required, got %+v", r)
	}

	// Enroll properly with --acknowledge-shared-uid --confirm shared-ci.
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "enroll", "shared-ci",
		"--trust", "shared_uid",
		"--slots", "SER1",
		"--acknowledge-shared-uid",
		"--confirm", "shared-ci",
	)
	if code != 0 {
		t.Fatalf("shared_uid enroll failed (code=%d): %s", code, out)
	}
	if !strings.Contains(out, "every user of executor shared-ci") {
		t.Fatalf("shared_uid enroll output must disclose audience, got %s", out)
	}

	// 2. CLI `doctor` MUST surface shared_uid audience warning ("every user of executor shared-ci").
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil, "doctor")
	if code != 0 {
		t.Fatalf("doctor failed (code=%d): %s", code, out)
	}
	var docEnv struct {
		OK   bool              `json:"ok"`
		Data slot.DoctorResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &docEnv); err != nil || !docEnv.OK {
		t.Fatalf("decode doctor: err=%v out=%s", err, out)
	}
	foundSharedWarn := false
	for _, ch := range docEnv.Data.Checks {
		if ch.Name == "provider_executor_shared-ci" && ch.Status == "warn" &&
			strings.Contains(ch.Detail, "every user of executor shared-ci") {
			foundSharedWarn = true
			break
		}
	}
	if !foundSharedWarn {
		t.Fatalf("doctor did not report shared_uid audience warning: %+v", docEnv.Data.Checks)
	}

	// 3. DONE WHEN (d) & S3-04: `exec --device-code` off a TTY without --wait (or
	//    without --host-pub) MUST exit 2 BEFORE any broker/host I/O!
	for _, extraArgs := range [][]string{
		{"exec", "--device-code", "--broker", brokerURL, "--host", "mac-cli-01", "--host-pub", hostPubB64, "--slot", "SER1", "--executor", "shared-ci", "--", "true"},
		{"exec", "--device-code", "--wait", "0s", "--broker", brokerURL, "--host", "mac-cli-01", "--host-pub", hostPubB64, "--slot", "SER1", "--executor", "shared-ci", "--", "true"},
		{"exec", "--device-code", "--wait", "5s", "--broker", brokerURL, "--host", "mac-cli-01", "--slot", "SER1", "--executor", "shared-ci", "--", "true"},
	} {
		code, out, _ = runNativeCLI(t, callerState, callerHome, nil, extraArgs...)
		if code != 2 {
			t.Fatalf("exec %v expected exit 2, got %d (%s)", extraArgs, code, out)
		}
	}
	if st := daemon.Status(context.Background()); len(st.PendingApprovals) != 0 {
		t.Fatalf("pre-flight refusal must happen before any broker/host I/O, found %d pending approvals", len(st.PendingApprovals))
	}

	// 4. DONE WHEN (d) & (e) & (f) & S3-01: `exec --device-code --wait 10s`:
	//    - prints approval info (request_id + 80-bit SAS) BEFORE polling succeeds
	//    - direct `provider approve --code ...` WITHOUT --show-prompt / --prompt-token MUST fail closed
	//    - host inspects mandatory prompt via `provider approve --show-prompt` and receives --prompt-token
	//    - host refuses approval without --confirm-full-rights on shared_uid
	//    - host approves with --code + --prompt-token + --confirm-full-rights
	//    - child runs real `adb shell echo cli-diskless-ok` (or verifies ADB_SERVER_SOCKET)
	//    - ZERO files written in callerState or callerHome!
	errR, errW := io.Pipe()
	var childOut bytes.Buffer

	cmdArgs := []string{"sh", "-c", `printf 'serial=%s lease=%s sock=%s\n' "$ANDROID_SERIAL" "$DEVICE_SLOT_LEASE" "$ADB_SERVER_SOCKET"`}
	useStockADB := false
	if _, err := exec.LookPath("adb"); err == nil {
		useStockADB = true
		cmdArgs = []string{"adb", "shell", "echo", "cli-diskless-ok"}
	}

	var (
		execWG   sync.WaitGroup
		execCode int
	)
	execWG.Add(1)
	go func() {
		defer execWG.Done()
		defer errW.Close()
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR": callerState,
			"HOME":                  callerHome,
			"PATH":                  os.Getenv("PATH"),
		}
		environ := []string{
			"DEVICE_SLOT_STATE_DIR=" + callerState,
			"HOME=" + callerHome,
			"PATH=" + os.Getenv("PATH"),
		}
		args := append([]string{
			"exec", "--device-code", "--wait", "10s",
			"--broker", brokerURL,
			"--host", "mac-cli-01",
			"--host-pub", hostPubB64,
			"--slot", "SER1",
			"--executor", "shared-ci",
			"--ttl", "2m",
			"--",
		}, cmdArgs...)
		execCode = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    args,
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return environ },
			Home:    callerHome,
			Cwd:     callerHome,
			Streams: envelope.Streams{
				In:     strings.NewReader(""),
				Out:    &childOut,
				Err:    errW,
				OutTTY: false,
			},
		})
	}()

	// Read the approval_required JSON line synchronously from stderr pipe BEFORE approving!
	scanner := bufio.NewScanner(errR)
	if !scanner.Scan() {
		t.Fatalf("expected approval_required line on stderr before polling completes; err=%v", scanner.Err())
	}
	noticeLine := scanner.Text()
	var (
		errRestMu sync.Mutex
		errRest   bytes.Buffer
	)
	// Drain any remaining stderr lines concurrently so pipe never blocks.
	go func() {
		for scanner.Scan() {
			errRestMu.Lock()
			errRest.WriteString(scanner.Text())
			errRest.WriteByte('\n')
			errRestMu.Unlock()
		}
	}()

	var notice cli.DeviceCodeNotice
	if err := json.Unmarshal([]byte(noticeLine), &notice); err != nil {
		t.Fatalf("parse DeviceCodeNotice %q: %v", noticeLine, err)
	}
	if notice.Event != "approval_required" || notice.RequestID == "" || len(provider.NormalizeSAS(notice.Code)) != 16 {
		t.Fatalf("invalid DeviceCodeNotice: %+v", notice)
	}
	// S3-01: ApproveCmd MUST lead with --show-prompt, NEVER a prompt-skipping --code command.
	if !strings.Contains(notice.ApproveCmd, "--show-prompt") || strings.Contains(notice.ApproveCmd, "--code") {
		t.Fatalf("DeviceCodeNotice.ApproveCmd must lead with --show-prompt, got %q", notice.ApproveCmd)
	}

	// S3-01: Direct `provider approve --code ... --confirm-full-rights` BEFORE inspecting prompt MUST fail closed!
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "approve", notice.RequestID, "--code", notice.Code, "--confirm-full-rights",
	)
	if code != 2 || !strings.Contains(out, string(envelope.CodeConfirmationRequired)) {
		t.Fatalf("direct approve without --prompt-token expected exit 2 (confirmation_required), got code=%d out=%s", code, out)
	}
	// Forged --prompt-token before --show-prompt MUST also fail closed on the host authority!
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "approve", notice.RequestID, "--code", notice.Code, "--prompt-token", "ptok-forged000000", "--confirm-full-rights",
	)
	if code != 2 || !strings.Contains(out, string(envelope.CodeConfirmationRequired)) {
		t.Fatalf("forged --prompt-token expected exit 2 (confirmation_required), got code=%d out=%s", code, out)
	}

	// Host inspects mandatory prompt via CLI `provider approve <id> --show-prompt`.
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil, "provider", "approve", notice.RequestID, "--show-prompt")
	if code != 0 {
		t.Fatalf("provider approve --show-prompt failed (code=%d): %s", code, out)
	}
	for _, wantSub := range []string{
		"[UNVERIFIED DISKLESS CALLER]",
		"every user of executor shared-ci",
		"SER1",
		"mac-cli-01",
		"advisory",
	} {
		if !strings.Contains(out, wantSub) {
			t.Fatalf("prompt output missing %q:\n%s", wantSub, out)
		}
	}
	var promptOut struct {
		OK   bool `json:"ok"`
		Data struct {
			PromptToken    string `json:"prompt_token"`
			NextApproveCmd string `json:"next_approve_cmd"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &promptOut); err != nil || !promptOut.OK || promptOut.Data.PromptToken == "" {
		t.Fatalf("prompt output missing prompt_token: err=%v out=%s", err, out)
	}
	if !strings.Contains(promptOut.Data.NextApproveCmd, "--prompt-token "+promptOut.Data.PromptToken) ||
		!strings.Contains(promptOut.Data.NextApproveCmd, "--confirm-full-rights") {
		t.Fatalf("unexpected next_approve_cmd: %q", promptOut.Data.NextApproveCmd)
	}

	// Host approval WITHOUT --confirm-full-rights MUST fail closed on shared_uid full grant.
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "approve", notice.RequestID, "--code", notice.Code, "--prompt-token", promptOut.Data.PromptToken,
	)
	if code != 2 {
		t.Fatalf("shared_uid approve without --confirm-full-rights expected exit 2, got %d (%s)", code, out)
	}

	// Host approves WITH --code + --prompt-token + --confirm-full-rights.
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "approve", notice.RequestID,
		"--code", notice.Code,
		"--prompt-token", promptOut.Data.PromptToken,
		"--confirm-full-rights",
	)
	if code != 0 {
		t.Fatalf("provider approve failed (code=%d): %s", code, out)
	}

	execWG.Wait()
	if execCode != 0 {
		errRestMu.Lock()
		es := errRest.String()
		errRestMu.Unlock()
		t.Fatalf("exec --device-code exited %d (stdout=%q stderr=%q)", execCode, childOut.String(), es)
	}
	if useStockADB {
		if strings.TrimSpace(childOut.String()) != "cli-diskless-ok" {
			t.Fatalf("stock adb over CLI device-code tunnel stdout = %q, want cli-diskless-ok", childOut.String())
		}
	} else {
		if !strings.Contains(childOut.String(), "serial=SER1") || !strings.Contains(childOut.String(), "sock=localfilesystem:") {
			t.Fatalf("child env missing serial/socket: %q", childOut.String())
		}
	}

	// DONE WHEN (d): Verify ZERO files or directories were written by device-slot
	// in callerState or callerHome (stock adb itself may create ~/.android).
	if entries, err := os.ReadDir(callerState); err != nil || len(entries) != 0 {
		t.Fatalf("callerState must have ZERO files written during diskless device-code exec, found %d (err=%v)", len(entries), err)
	}
	if entries, err := os.ReadDir(callerHome); err != nil {
		t.Fatalf("read callerHome: %v", err)
	} else {
		for _, e := range entries {
			if e.Name() == ".android" && useStockADB {
				continue
			}
			t.Fatalf("unexpected file/dir %q created in callerHome during diskless device-code exec", e.Name())
		}
	}
}

func TestCLIDeviceCodeRefusesRogueHostImpersonation(t *testing.T) {
	rogueState := shortCLIDir(t, "ds-rogue-host-")
	rogueHome := shortCLIDir(t, "ds-rogue-hhome-")
	callerState := shortCLIDir(t, "ds-rogue-call-")
	callerHome := shortCLIDir(t, "ds-rogue-chome-")

	fakeADB := startCLIFakeADBUpstream(t)
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/slot"

	// Rogue host connects under target host ID "mac-target" with its own keypair.
	rogueDaemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     rogueState,
		HostID:       "mac-target",
		BrokerURL:    brokerURL,
		DialUpstream: fakeADB.dialer(),
		Slots: []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		},
		ReconnectBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rogueDaemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rogueDaemon.Close() })
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := rogueDaemon.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runNativeCLI(t, rogueState, rogueHome, nil,
		"provider", "enroll", "shared-ci", "--trust", "shared_uid", "--slots", "SER1",
		"--acknowledge-shared-uid", "--confirm", "shared-ci",
	)
	if code != 0 {
		t.Fatalf("rogue enroll failed: code=%d out=%s", code, out)
	}

	// Caller pins the REAL owner's Ed25519 host public key (different from rogueDaemon!).
	realHostPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	realHostPubB64 := base64.StdEncoding.EncodeToString(realHostPub)
	marker := filepath.Join(callerHome, "should-never-run")

	code, out, stderr := runNativeCLI(t, callerState, callerHome, nil,
		"exec", "--device-code", "--wait", "5s",
		"--broker", brokerURL,
		"--host", "mac-target",
		"--host-pub", realHostPubB64,
		"--slot", "SER1",
		"--executor", "shared-ci",
		"--ttl", "2m",
		"--", "sh", "-c", "touch "+marker,
	)
	if code != 3 || !strings.Contains(out, string(envelope.CodeApprovalBindingFailed)) {
		t.Fatalf("rogue host impersonation expected exit 3 (approval_binding_failed), got code=%d out=%s err=%s", code, out, stderr)
	}
	if strings.Contains(stderr, "approval_required") {
		t.Fatalf("caller must refuse rogue host BEFORE printing approval notice, got stderr=%q", stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("child command executed against rogue host!")
	}
}

func TestCLIAuthProviderBrokerAndRemoteLeasingLifecycle(t *testing.T) {
	hostState := shortCLIDir(t, "ds-life-host-")
	hostHome := shortCLIDir(t, "ds-life-hhome-")
	brokerState := shortCLIDir(t, "ds-life-brk-")
	callerState := shortCLIDir(t, "ds-life-call-")
	callerHome := shortCLIDir(t, "ds-life-chome-")

	// Verify `broker serve --dry-run` defaults to RequireCallerAuth=true and StateDir!=empty (S3-03).
	code, out, _ := runNativeCLI(t, brokerState, hostHome, nil, "broker", "serve", "--dry-run")
	if code != 0 || !strings.Contains(out, `"require_caller_auth":true`) || !strings.Contains(out, brokerState) {
		t.Fatalf("broker serve --dry-run defaults unexpected: code=%d out=%s", code, out)
	}

	fakeADB := startCLIFakeADBUpstream(t)
	bs, err := broker.NewServer(broker.Config{
		PathPrefix:        "/slot",
		StateDir:          brokerState,
		RequireCallerAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/slot"

	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     hostState,
		HostID:       "mac-life-01",
		BrokerURL:    brokerURL,
		DialUpstream: fakeADB.dialer(),
		Slots: []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
			{Serial: "SER2", Platform: "android", Kind: "physical", Online: true},
		},
		ReconnectBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := daemon.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatal(err)
	}
	hostPubB64 := base64.StdEncoding.EncodeToString(daemon.HostPubKey())

	// 1. `auth status` before login is read-only (creates 0 files).
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "status")
	if code != 0 || !strings.Contains(out, `"initialized":false`) {
		t.Fatalf("auth status before login: code=%d out=%s", code, out)
	}
	if entries, _ := os.ReadDir(callerState); len(entries) != 0 {
		t.Fatalf("read-only auth status wrote to callerState")
	}

	// S3-06: Remote `lease --dry-run` with empty stateDir (unenrolled caller) MUST fail closed (exit 3) even with valid 32B pin!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", "http://127.0.0.1:1", "--host", "fixture-host", "--host-pub", hostPubB64,
		"--slot", "fixture-slot", "--executor", "fixture-executor", "--dry-run",
	)
	if code != 3 || !strings.Contains(out, string(envelope.CodeTicketInvalid)) {
		t.Fatalf("remote lease --dry-run without caller enrollment expected exit 3 (ticket_invalid), got code=%d out=%s", code, out)
	}

	// 2. Initialize identity locally (no broker session yet) and enroll alice + exec-iso on host.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "login", "--principal", "alice")
	if code != 0 {
		t.Fatalf("auth login (identity init) failed (code=%d): %s", code, out)
	}
	var initRes struct {
		OK   bool `json:"ok"`
		Data struct {
			Principal string `json:"principal"`
			PubKey    string `json:"pub_key"`
			LoggedIn  bool   `json:"logged_in"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &initRes); err != nil || !initRes.OK || initRes.Data.LoggedIn || initRes.Data.PubKey == "" {
		t.Fatalf("unexpected local identity init output: %s", out)
	}
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "principal", "alice", "--pubkey", initRes.Data.PubKey,
	)
	if code != 0 {
		t.Fatalf("provider principal failed (code=%d): %s", code, out)
	}
	repFile := filepath.Join(hostHome, "probe-report.json")
	repJSON, _ := json.Marshal(isolation.ProbeReport{
		Executor:                "exec-iso",
		TestedAt:                "2026-12-06T12:00:00Z",
		TestedBy:                "owner-alice",
		InboundSocketIsolated:   true,
		InboundLoopbackIsolated: true,
		OutboundReverseIsolated: true,
	})
	if err := os.WriteFile(repFile, repJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "enroll", "exec-iso", "--trust", "isolated_network", "--isolation-report", repFile,
	)
	if code != 0 {
		t.Fatalf("provider enroll exec-iso failed (code=%d): %s", code, out)
	}

	// 3. S3-03 & S3-06: Before broker `auth login`, RequireCallerAuth=true MUST reject both live and `--dry-run` remote lease!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m", "--dry-run",
	)
	if code != 3 || !strings.Contains(out, string(envelope.CodeTicketInvalid)) {
		t.Fatalf("pre-login remote lease --dry-run expected exit 3 (ticket_invalid), got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m",
	)
	if code != 3 || !strings.Contains(out, string(envelope.CodeTicketInvalid)) {
		t.Fatalf("pre-login remote lease expected exit 3 (ticket_invalid), got code=%d out=%s", code, out)
	}

	// 4. `auth login --broker` authenticates with the broker, persists session.json, and NEVER prints secrets.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"auth", "login", "--principal", "alice", "--broker", brokerURL,
	)
	if code != 0 {
		t.Fatalf("auth login failed (code=%d): %s", code, out)
	}
	if strings.Contains(out, "priv_key") || strings.Contains(out, `"token"`) {
		t.Fatalf("auth login leaked secret key or token: %s", out)
	}
	var authRes struct {
		OK   bool `json:"ok"`
		Data struct {
			Principal string `json:"principal"`
			PubKey    string `json:"pub_key"`
			LoggedIn  bool   `json:"logged_in"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &authRes); err != nil || !authRes.OK || !authRes.Data.LoggedIn || authRes.Data.PubKey == "" {
		t.Fatalf("unexpected auth login output: %s", out)
	}

	// 5. `broker status`, `ls --broker` (with S3-06 --fields/--limit/--platform parity), and `provider status`.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "broker", "status", "--broker", brokerURL)
	if code != 0 || !strings.Contains(out, "mac-life-01") {
		t.Fatalf("broker status failed: code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"ls", "--broker", brokerURL, "--fields", "serial,state,fence,host_id", "--limit", "1",
	)
	if code != 0 {
		t.Fatalf("ls --broker --fields --limit failed: code=%d out=%s", code, out)
	}
	var lsRes struct {
		OK   bool `json:"ok"`
		Data struct {
			Source    string           `json:"source"`
			Items     []map[string]any `json:"items"`
			Total     int              `json:"total"`
			Truncated bool             `json:"truncated"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &lsRes); err != nil || !lsRes.OK {
		t.Fatalf("decode remote ls: err=%v out=%s", err, out)
	}
	if lsRes.Data.Total != 2 || !lsRes.Data.Truncated || len(lsRes.Data.Items) != 1 {
		t.Fatalf("remote ls limit/truncation mismatch: %+v", lsRes.Data)
	}
	item0 := lsRes.Data.Items[0]
	if len(item0) != 4 || item0["serial"] != "SER1" || item0["host_id"] != "mac-life-01" {
		t.Fatalf("remote ls field projection mismatch: %+v", item0)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "ls", "--broker", brokerURL, "--platform", "ios")
	if code != 5 || !strings.Contains(out, string(envelope.CodeCapabilityUnsupported)) {
		t.Fatalf("ls --broker --platform ios expected exit 5, got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil, "provider", "status")
	if code != 0 || !strings.Contains(out, `"daemon_running":true`) {
		t.Fatalf("provider status failed: code=%d out=%s", code, out)
	}

	// 6. S3-02 & S3-06 validation on remote `lease`: full read-only --dry-run resolution, --export-env, takeover flag rules.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--slot", "SER1", "--executor", "exec-iso", "--dry-run",
	)
	if code != 2 {
		t.Fatalf("remote lease --dry-run without --host-pub expected exit 2, got code=%d out=%s", code, out)
	}
	// Unresolved executor, slot, host, and mismatched pin MUST fail in --dry-run and write ZERO leases/fences!
	wrongPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongPubB64 := base64.StdEncoding.EncodeToString(wrongPub)
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", wrongPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--dry-run",
	)
	if code != 3 || !strings.Contains(out, string(envelope.CodeApprovalBindingFailed)) {
		t.Fatalf("remote lease --dry-run wrong --host-pub expected exit 3 (approval_binding_failed), got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "unknown-exec", "--dry-run",
	)
	if code != 6 || !strings.Contains(out, string(envelope.CodeExecutorIsolationUnverified)) {
		t.Fatalf("remote lease --dry-run unknown executor expected exit 6 (executor_isolation_unverified), got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "MISSING-SLOT", "--executor", "exec-iso", "--dry-run",
	)
	if code != 4 || !strings.Contains(out, string(envelope.CodeNotFound)) {
		t.Fatalf("remote lease --dry-run missing slot expected exit 4 (not_found), got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "unknown-host", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--dry-run",
	)
	if code == 0 {
		t.Fatalf("remote lease --dry-run unknown host must fail, got out=%s", out)
	}
	// Valid remote `lease --dry-run` resolves end-to-end (fence=1, dry_run=true) and creates NO lease and advances NO fence!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m", "--dry-run",
	)
	if code != 0 {
		t.Fatalf("valid remote lease --dry-run failed: code=%d out=%s", code, out)
	}
	var dryRes struct {
		OK   bool             `json:"ok"`
		Data slot.LeaseResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &dryRes); err != nil || !dryRes.OK || !dryRes.Data.DryRun || dryRes.Data.Changed || dryRes.Data.Fence != 1 || dryRes.Data.Principal != "alice" {
		t.Fatalf("unexpected valid remote lease --dry-run output: %s", out)
	}
	if fAfterDry, ferr := store.ReadFence(hostState, "SER1"); ferr != nil || fAfterDry != 0 {
		t.Fatalf("remote lease --dry-run must NOT advance persisted fence, got fence=%d err=%v", fAfterDry, ferr)
	}
	if _, statErr := os.Stat(store.LeaseFile(hostState, "SER1")); !os.IsNotExist(statErr) {
		t.Fatalf("remote lease --dry-run must NOT create lease file, stat err=%v", statErr)
	}
	if st := daemon.Status(context.Background()); len(st.ActiveLeases) != 0 {
		t.Fatalf("remote lease --dry-run must NOT activate any remote lease, found %+v", st.ActiveLeases)
	}

	// S3-06 shared-pool parity: both an expired local scoped holder whose PID is
	// still alive (revocation barrier incomplete -> resource_locked) AND a live
	// local holder with matching owner name "alice" (-> held_by_other) MUST
	// return identical error codes in `--dry-run` and live `lease` while leaving
	// the persisted pool record and fence untouched.
	livePID := os.Getpid()
	expRec := store.LeaseRecord{
		LeaseID:      "sl-local-exp-scoped",
		Serial:       "SER2",
		Slot:         "SER2",
		Platform:     "android",
		Kind:         "physical",
		Owner:        "local-scoped",
		PID:          &livePID,
		Fence:        7,
		Transport:    "local",
		Profile:      "full",
		Scoped:       true,
		CreatedAt:    time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		TTLSec:       60,
		ExpiresEpoch: time.Now().Add(-10 * time.Second).Unix(),
		ExpiresAt:    time.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
	}
	if err := store.WriteLeaseAtomic(hostState, "SER2", expRec); err != nil {
		t.Fatalf("seed expired local scoped lease: %v", err)
	}
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		args := append([]string{
			"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
			"--slot", "SER2", "--executor", "exec-iso", "--ttl", "5m",
		}, extra...)
		code, out, _ = runNativeCLI(t, callerState, callerHome, nil, args...)
		if code != 5 || !strings.Contains(out, string(envelope.CodeResourceLocked)) || !strings.Contains(out, "revocation barrier") {
			t.Fatalf("expired local scoped lease (%v) expected exit 5 (resource_locked/revocation barrier), got code=%d out=%s", extra, code, out)
		}
	}
	if recAfter, okAfter, rerr := store.ReadLeaseRaw(hostState, "SER2"); rerr != nil || !okAfter || recAfter.LeaseID != expRec.LeaseID {
		t.Fatalf("expired local scoped pool record mutated: ok=%v rec=%+v err=%v", okAfter, recAfter, rerr)
	}
	if f2, ferr := store.ReadFence(hostState, "SER2"); ferr != nil || f2 != 0 {
		t.Fatalf("expired local scoped check must not advance SER2 fence: got %d err=%v", f2, ferr)
	}

	localSameOwnerRec := store.LeaseRecord{
		LeaseID:      "sl-local-alice",
		Serial:       "SER2",
		Slot:         "SER2",
		Platform:     "android",
		Kind:         "physical",
		Owner:        "alice",
		PID:          &livePID,
		Fence:        8,
		Transport:    "local",
		Profile:      "full",
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		TTLSec:       300,
		ExpiresEpoch: time.Now().Add(5 * time.Minute).Unix(),
		ExpiresAt:    time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
	}
	if err := store.WriteLeaseAtomic(hostState, "SER2", localSameOwnerRec); err != nil {
		t.Fatalf("seed live local alice lease: %v", err)
	}
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		args := append([]string{
			"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
			"--slot", "SER2", "--executor", "exec-iso", "--ttl", "5m",
		}, extra...)
		code, out, _ = runNativeCLI(t, callerState, callerHome, nil, args...)
		if code != 5 || !strings.Contains(out, string(envelope.CodeHeldByOther)) {
			t.Fatalf("live local holder owner=alice (%v) expected exit 5 (held_by_other), got code=%d out=%s", extra, code, out)
		}
	}
	if recAfter, okAfter, rerr := store.ReadLeaseRaw(hostState, "SER2"); rerr != nil || !okAfter || recAfter.LeaseID != localSameOwnerRec.LeaseID {
		t.Fatalf("live local alice pool record mutated: ok=%v rec=%+v err=%v", okAfter, recAfter, rerr)
	}
	if f2, ferr := store.ReadFence(hostState, "SER2"); ferr != nil || f2 != 0 {
		t.Fatalf("live local alice check must not advance SER2 fence: got %d err=%v", f2, ferr)
	}
	if err := store.DeleteLease(hostState, "SER2"); err != nil {
		t.Fatalf("cleanup seeded local SER2 lease: %v", err)
	}
	code, out, stderr := runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--export-env",
	)
	if code != 5 || !strings.Contains(out+stderr, "remote lease --export-env is not supported") {
		t.Fatalf("remote lease --export-env expected exit 5 (capability_unsupported), got code=%d out=%q err=%q", code, out, stderr)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--replace-lease", "sl-1", "--replace-fence", "1",
	)
	if code != 2 {
		t.Fatalf("remote lease --replace-lease without --takeover expected exit 2, got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--takeover", "--replace-lease", "sl-1",
	)
	if code != 2 {
		t.Fatalf("remote lease --takeover missing --replace-fence expected exit 2, got code=%d out=%s", code, out)
	}

	// 7. Remote `lease`, enrolled `exec` refusal of takeover (S3-02), `lease --takeover`, `renew`, `exec` on SER2, `preempt`, `drain`/`undrain`, `release`.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m",
	)
	if code != 0 {
		t.Fatalf("remote lease failed (code=%d): %s", code, out)
	}
	var l1 struct {
		OK   bool             `json:"ok"`
		Data slot.LeaseResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &l1); err != nil || !l1.OK || l1.Data.LeaseID == "" || l1.Data.Fence == 0 {
		t.Fatalf("decode remote lease: %s", out)
	}

	// S3-02: Enrolled one-shot `exec` MUST refuse --replace-lease/--replace-fence (exit 2) and keep incumbent l1 alive!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"exec", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso",
		"--replace-lease", l1.Data.LeaseID, "--replace-fence", fmt.Sprintf("%d", l1.Data.Fence),
		"--", "true",
	)
	if code != 2 {
		t.Fatalf("enrolled exec with --replace-lease expected exit 2, got code=%d out=%s", code, out)
	}

	// S3-06: While l1 holds SER1, plain remote `lease --dry-run` fails with already_leased,
	// while `lease --takeover --dry-run` previews next fence WITHOUT revoking l1 or advancing host fence!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m", "--dry-run",
	)
	if code != 5 || !strings.Contains(out, string(envelope.CodeAlreadyLeased)) {
		t.Fatalf("remote lease --dry-run while already leased expected exit 5 (already_leased), got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso",
		"--takeover", "--replace-lease", l1.Data.LeaseID, "--replace-fence", fmt.Sprintf("%d", l1.Data.Fence),
		"--ttl", "5m", "--dry-run",
	)
	if code != 0 || !strings.Contains(out, `"dry_run":true`) {
		t.Fatalf("remote lease --takeover --dry-run failed: code=%d out=%s", code, out)
	}
	if fStill, ferr := store.ReadFence(hostState, "SER1"); ferr != nil || fStill != l1.Data.Fence {
		t.Fatalf("remote lease --takeover --dry-run must NOT advance fence: got %d want %d (err=%v)", fStill, l1.Data.Fence, ferr)
	}

	// Incumbent l1 is still alive and renewable.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"renew", "SER1", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--lease", l1.Data.LeaseID, "--fence", fmt.Sprintf("%d", l1.Data.Fence), "--ttl", "10m",
	)
	if code != 0 || !strings.Contains(out, l1.Data.LeaseID) {
		t.Fatalf("remote renew failed: code=%d out=%s", code, out)
	}

	// Generation-named `lease --takeover` succeeds and advances fence.
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso",
		"--takeover", "--replace-lease", l1.Data.LeaseID, "--replace-fence", fmt.Sprintf("%d", l1.Data.Fence),
		"--ttl", "5m",
	)
	if code != 0 {
		t.Fatalf("remote lease --takeover failed (code=%d): %s", code, out)
	}
	var lt struct {
		OK   bool             `json:"ok"`
		Data slot.LeaseResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &lt); err != nil || !lt.OK || lt.Data.Fence <= l1.Data.Fence {
		t.Fatalf("remote takeover must advance fence: l1=%d lt=%+v", l1.Data.Fence, lt)
	}

	// S3-03: Enrolled `exec` on idle SER2 authenticates with the stored broker session token and completes cleanly!
	code, out, stderr = runNativeCLI(t, callerState, callerHome, nil,
		"exec", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER2", "--executor", "exec-iso", "--ttl", "2m",
		"--", "sh", "-c", `printf 'ok=%s\n' "$ANDROID_SERIAL"`,
	)
	if code != 0 || strings.TrimSpace(out) != "ok=SER2" {
		t.Fatalf("enrolled remote exec on SER2 failed: code=%d out=%q err=%q", code, out, stderr)
	}

	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "preempt", "SER1", "--reason", "cli-maintenance",
	)
	if code != 0 || !strings.Contains(out, `"preempted":true`) {
		t.Fatalf("provider preempt failed: code=%d out=%s", code, out)
	}

	code, out, _ = runNativeCLI(t, hostState, hostHome, nil, "provider", "drain")
	if code != 0 || !strings.Contains(out, `"draining":true`) {
		t.Fatalf("provider drain failed: code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m",
	)
	if code == 0 || !strings.Contains(out, string(envelope.CodeSlotOffline)) {
		t.Fatalf("lease during drain expected slot_offline, got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil, "provider", "undrain")
	if code != 0 {
		t.Fatalf("provider undrain failed: code=%d out=%s", code, out)
	}

	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m",
	)
	if code != 0 {
		t.Fatalf("remote lease #2 failed (code=%d): %s", code, out)
	}
	var l2 struct {
		OK   bool             `json:"ok"`
		Data slot.LeaseResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &l2); err != nil || l2.Data.Fence <= lt.Data.Fence {
		t.Fatalf("remote lease #2 fence must advance: lt=%d l2=%+v", lt.Data.Fence, l2)
	}

	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"release", "SER1", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--lease", l2.Data.LeaseID, "--fence", fmt.Sprintf("%d", l2.Data.Fence),
	)
	if code != 0 || !strings.Contains(out, `"released":true`) {
		t.Fatalf("remote release failed: code=%d out=%s", code, out)
	}

	// 8. S3-03: `auth logout` revokes server-side token & deletes session.json; subsequent remote lease MUST fail!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "logout")
	if code != 0 || !strings.Contains(out, `"logged_out":true`) {
		t.Fatalf("auth logout failed: code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--broker", brokerURL, "--host", "mac-life-01", "--host-pub", hostPubB64,
		"--slot", "SER1", "--executor", "exec-iso", "--ttl", "5m",
	)
	if code != 3 || !strings.Contains(out, string(envelope.CodeTicketInvalid)) {
		t.Fatalf("post-logout remote lease expected exit 3 (ticket_invalid), got code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "status")
	if code != 0 || !strings.Contains(out, `"initialized":true`) || !strings.Contains(out, `"logged_in":false`) {
		t.Fatalf("auth status after logout: code=%d out=%s", code, out)
	}
	code, out, _ = runNativeCLI(t, hostState, hostHome, nil,
		"provider", "unenroll", "exec-iso", "--confirm", "exec-iso",
	)
	if code != 0 || !strings.Contains(out, `"removed":true`) {
		t.Fatalf("provider unenroll failed: code=%d out=%s", code, out)
	}
}

func TestCLIAuthLogoutFailureAndBrokerMismatch(t *testing.T) {
	callerState := shortCLIDir(t, "ds-lout-call-")
	callerHome := shortCLIDir(t, "ds-lout-chome-")

	var (
		failLogout atomic.Bool
		logoutHits atomic.Int32
	)
	failLogout.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slot/v1/auth/login":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "tok-secret-test",
				"principal":  "alice",
				"expires_at": time.Now().Add(time.Hour).Unix(),
			})
		case "/slot/v1/auth/logout":
			logoutHits.Add(1)
			if failLogout.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "broker_unreachable", "error": "broker overloaded"})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	brokerURL := srv.URL + "/slot"
	code, out, _ := runNativeCLI(t, callerState, callerHome, nil,
		"auth", "login", "--principal", "alice", "--broker", brokerURL,
	)
	if code != 0 {
		t.Fatalf("auth login failed: code=%d out=%s", code, out)
	}
	sessPath := filepath.Join(callerState, "auth", "session.json")
	if _, err := os.Stat(sessPath); err != nil {
		t.Fatalf("expected session.json after login: %v", err)
	}

	// 1. Mismatched --broker URL MUST fail closed (exit 2), send 0 requests, and preserve session.json!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"auth", "logout", "--broker", "http://127.0.0.1:1/wrong",
	)
	if code != 2 || !strings.Contains(out, string(envelope.CodeInvalidInput)) {
		t.Fatalf("mismatched --broker logout expected exit 2 (invalid_input), got code=%d out=%s", code, out)
	}
	if logoutHits.Load() != 0 {
		t.Fatalf("mismatched --broker sent token to wrong endpoint (%d hits)", logoutHits.Load())
	}
	if _, err := os.Stat(sessPath); err != nil {
		t.Fatalf("session.json must survive mismatched --broker error: %v", err)
	}

	// 2. Remote revocation 503 MUST fail loudly AND preserve session.json for retry!
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "logout")
	if code == 0 {
		t.Fatalf("auth logout with 503 server error must not succeed: out=%s", out)
	}
	if logoutHits.Load() != 1 {
		t.Fatalf("expected 1 logout attempt, got %d", logoutHits.Load())
	}
	if _, err := os.Stat(sessPath); err != nil {
		t.Fatalf("session.json must be preserved when remote revocation fails: %v", err)
	}

	// 3. Once broker recovers, retry succeeds and removes session.json while keeping identity.json.
	failLogout.Store(false)
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "logout")
	if code != 0 || !strings.Contains(out, `"logged_out":true`) {
		t.Fatalf("retry auth logout failed: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(sessPath); !os.IsNotExist(err) {
		t.Fatalf("session.json should be removed after successful logout, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(callerState, "auth", "identity.json")); err != nil {
		t.Fatalf("identity.json must stay intact after logout: %v", err)
	}
}

func TestCLIRemoteBoundariesAndLegacyAdbSlotIsolation(t *testing.T) {
	stateDir := shortCLIDir(t, "ds-bnd-")
	home := shortCLIDir(t, "ds-bnd-h-")

	// 1. Remote boundaries fail closed with capability_unsupported (exit 5).
	cases := [][]string{
		{"exec", "--platform", "ios", "--transport", "p2p", "--broker", "ws://127.0.0.1:9999/slot", "--host", "h1", "--slot", "SIM1", "--executor", "e1", "--", "true"},
		{"exec", "--platform", "ios", "--broker", "ws://127.0.0.1:9999/slot", "--host", "h1", "--slot", "SIM1", "--executor", "e1", "--", "true"},
		{"exec", "--broker", "ws://127.0.0.1:9999/slot", "--host", "h1", "--slot", "emulator-5554", "--executor", "e1", "--", "true"},
		{"lease", "--platform", "ios", "--transport", "p2p", "--broker", "ws://127.0.0.1:9999/slot", "--host", "h1", "--slot", "SIM1", "--executor", "e1"},
		{"lease", "--platform", "ios", "--broker", "ws://127.0.0.1:9999/slot", "--host", "h1", "--slot", "SIM1", "--executor", "e1"},
		{"lease", "--broker", "ws://127.0.0.1:9999/slot", "--host", "h1", "--slot", "emulator-5554", "--executor", "e1"},
	}
	for _, args := range cases {
		code, out, _ := runNativeCLI(t, stateDir, home, nil, args...)
		if code != 5 || !strings.Contains(out, string(envelope.CodeCapabilityUnsupported)) {
			t.Fatalf("args %v expected exit 5 (capability_unsupported), got code=%d out=%s", args, code, out)
		}
	}

	// 2. Legacy `argv[0] == "adb-slot"` MUST NOT expose broker/provider/auth or remote flags.
	var helpBuf, schemaBuf bytes.Buffer
	_ = cli.Execute(cli.BuildFor("adb-slot"), cli.Process{
		Argv0:   "adb-slot",
		Args:    []string{"--help"},
		Home:    home,
		Cwd:     home,
		Streams: envelope.Streams{Out: &helpBuf, Err: &bytes.Buffer{}, OutTTY: true},
	})
	_ = cli.Execute(cli.BuildFor("adb-slot"), cli.Process{
		Argv0:   "adb-slot",
		Args:    []string{"schema"},
		Home:    home,
		Cwd:     home,
		Streams: envelope.Streams{Out: &schemaBuf, Err: &bytes.Buffer{}, OutTTY: false},
	})
	var schemaEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Groups   json.RawMessage `json:"groups"`
			Commands json.RawMessage `json:"commands"`
		} `json:"data"`
	}
	if err := json.Unmarshal(schemaBuf.Bytes(), &schemaEnv); err != nil || !schemaEnv.OK {
		t.Fatalf("decode legacy adb-slot schema: err=%v raw=%s", err, schemaBuf.String())
	}
	surface := string(schemaEnv.Data.Groups) + "\n" + string(schemaEnv.Data.Commands)
	for _, forbidden := range []string{"broker", "provider", "auth", "--device-code", "--host-pub", "--executor", "--mux", "--direct-discovery-timeout", "--tsnet-control-url", "--tsnet-ephemeral", "--transport-report"} {
		if strings.Contains(helpBuf.String(), forbidden) {
			t.Fatalf("legacy adb-slot --help leaked %q:\n%s", forbidden, helpBuf.String())
		}
		if strings.Contains(surface, `"`+strings.TrimPrefix(forbidden, "--")+`"`) {
			t.Fatalf("legacy adb-slot schema commands/groups leaked %q", forbidden)
		}
	}
}

func TestCLIDirectTransportDryRunAndRelayOnlyHostRefusal(t *testing.T) {
	stateDir := shortCLIDir(t, "ds-dt-st-")
	home := shortCLIDir(t, "ds-dt-hm-")

	// 1. provider serve --direct --dry-run reports direct_enabled=true without starting tsnet.
	code, out, _ := runNativeCLI(t, stateDir, home, nil,
		"provider", "serve", "--broker", "ws://127.0.0.1:8080/slot", "--direct", "--dry-run", "--json",
	)
	if code != 0 || !strings.Contains(out, `"direct_enabled":true`) {
		t.Fatalf("provider serve --direct --dry-run failed: code=%d out=%s", code, out)
	}

	// 2. exec --transport auto --dry-run populates meta.transport.requested="auto".
	dummyPub := base64.StdEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))
	code, out, _ = runNativeCLI(t, stateDir, home, nil,
		"exec", "--transport", "auto", "--broker", "ws://127.0.0.1:8080/slot",
		"--host", "h1", "--host-pub", dummyPub, "--slot", "SER1", "--executor", "e1",
		"--dry-run", "--json", "--", "true",
	)
	if code != 0 {
		t.Fatalf("exec --transport auto --dry-run failed: code=%d out=%s", code, out)
	}
	var envResp struct {
		OK   bool `json:"ok"`
		Meta struct {
			Transport *envelope.TransportMeta `json:"transport"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(out), &envResp); err != nil || !envResp.OK {
		t.Fatalf("decode exec dry-run envelope: err=%v out=%s", err, out)
	}
	if envResp.Meta.Transport == nil || envResp.Meta.Transport.Requested != "auto" {
		t.Fatalf("expected meta.transport.requested=auto, got %+v", envResp.Meta.Transport)
	}

	// 3. Against a relay-only host (DirectHost == nil), --transport p2p fails closed with capability_unsupported (exit 5).
	brkState := shortCLIDir(t, "ds-dt-bs-")
	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "brk-dt",
		PathPrefix:        "/slot",
		StateDir:          brkState,
		RequireCallerAuth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := strings.Replace(httpSrv.URL, "http://", "ws://", 1) + "/slot"

	hostState := shortCLIDir(t, "ds-dt-hs-")
	fakeADB := startCLIFakeADBUpstream(t)
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     hostState,
		HostID:       "relay-only-host",
		BrokerURL:    brokerURL,
		DialUpstream: fakeADB.dialer(),
		Slots: []provider.HostSlot{
			{Serial: "USB100", Platform: "android", Kind: "physical", Online: true, TransportID: 1},
		},
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })

	callerState := shortCLIDir(t, "ds-dt-cs-")
	callerHome := shortCLIDir(t, "ds-dt-ch-")
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil, "auth", "login", "--principal", "p2p-user", "--json")
	if code != 0 {
		t.Fatalf("auth login failed: code=%d out=%s", code, out)
	}
	var loginEnv struct {
		Data struct {
			PubKey string `json:"pub_key"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &loginEnv)
	pubBytes, _ := base64.StdEncoding.DecodeString(loginEnv.Data.PubKey)
	if _, err := daemon.Store().EnrollPrincipal("p2p-user", ed25519.PublicKey(pubBytes), "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:  "iso-exec",
		Trust: isolation.TrustIsolatedNetwork,
		Slots: []string{"USB100"},
		IsolationReport: &isolation.ProbeReport{
			Executor:                "iso-exec",
			TestedAt:                time.Now().UTC().Format(time.RFC3339),
			TestedBy:                "owner",
			InboundSocketIsolated:   true,
			InboundLoopbackIsolated: true,
			OutboundReverseIsolated: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := daemon.WaitBrokerConnected(waitCtx); err != nil {
		waitCancel()
		t.Fatal(err)
	}
	waitCancel()
	hostPubB64 := base64.StdEncoding.EncodeToString(daemon.HostPubKey())

	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--transport", "p2p", "--broker", brokerURL, "--host", "relay-only-host",
		"--host-pub", hostPubB64, "--slot", "USB100", "--executor", "iso-exec", "--json",
	)
	if code != 5 || !strings.Contains(out, string(envelope.CodeCapabilityUnsupported)) {
		t.Fatalf("lease --transport p2p against relay-only host expected exit 5 capability_unsupported, got code=%d out=%s", code, out)
	}

	// 4. --transport auto --dry-run against relay-only host succeeds, sets
	// meta.transport.requested="auto", and leaves meta.transport.selected unset
	// because lease does not open a data path (Goal 05 S3).
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"lease", "--transport", "auto", "--broker", brokerURL, "--host", "relay-only-host",
		"--host-pub", hostPubB64, "--slot", "USB100", "--executor", "iso-exec", "--dry-run", "--json",
	)
	if code != 0 || !strings.Contains(out, `"requested":"auto"`) {
		t.Fatalf("lease --transport auto --dry-run failed: code=%d out=%s", code, out)
	}
	var leaseDryEnv struct {
		OK   bool `json:"ok"`
		Meta struct {
			Transport *envelope.TransportMeta `json:"transport"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(out), &leaseDryEnv); err != nil || !leaseDryEnv.OK {
		t.Fatalf("decode lease dry-run: err=%v out=%s", err, out)
	}
	if leaseDryEnv.Meta.Transport == nil || leaseDryEnv.Meta.Transport.Selected != "" {
		t.Fatalf("lease dry-run MUST leave meta.transport.selected unset before data negotiation, got %+v", leaseDryEnv.Meta.Transport)
	}

	// 5. Diskless --device-code --transport p2p fails closed with capability_unsupported (Goal 05 S6).
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"exec", "--device-code", "--wait", "5s", "--transport", "p2p",
		"--broker", brokerURL, "--host", "relay-only-host",
		"--host-pub", hostPubB64, "--slot", "USB100", "--executor", "iso-exec",
		"--", "true",
	)
	if code != 5 || !strings.Contains(out, string(envelope.CodeCapabilityUnsupported)) {
		t.Fatalf("diskless --device-code --transport p2p expected exit 5 capability_unsupported, got code=%d out=%s", code, out)
	}

	// 6. --transport-report pointing at an existing directory fails fast with
	// exit 2 (invalid_input) before acquiring a remote lease (Goal 05 S3).
	existingDir := shortCLIDir(t, "ds-rep-dir-")
	code, out, _ = runNativeCLI(t, callerState, callerHome, nil,
		"exec", "--transport", "relay", "--transport-report", existingDir,
		"--broker", brokerURL, "--host", "relay-only-host",
		"--host-pub", hostPubB64, "--slot", "USB100", "--executor", "iso-exec",
		"--", "true",
	)
	if code != 2 || !strings.Contains(out, string(envelope.CodeInvalidInput)) {
		t.Fatalf("--transport-report <existing-dir> expected exit 2 invalid_input, got code=%d out=%s", code, out)
	}

	// 7. --transport-report pointing at an unwritable destination preserves the
	// child's exact exit status AND surfaces a visible JSON transport_report_error
	// diagnostic on stderr instead of failing silently (Goal 05 S3).
	readOnlyParent := shortCLIDir(t, "ds-rep-ro-")
	unwritableReport := filepath.Join(readOnlyParent, "report.json")
	if err := os.Chmod(readOnlyParent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnlyParent, 0o700) })

	code, out, errOut := runNativeCLI(t, callerState, callerHome, nil,
		"exec", "--transport", "relay", "--transport-report", unwritableReport,
		"--broker", brokerURL, "--host", "relay-only-host",
		"--host-pub", hostPubB64, "--slot", "USB100", "--executor", "iso-exec",
		"--", "/bin/sh", "-c", "printf 'child-ok\\n'; exit 13",
	)
	if code != 13 {
		t.Fatalf("expected child exit 13 preserved on report write error, got code=%d out=%q err=%q", code, out, errOut)
	}
	if out != "child-ok\n" {
		t.Fatalf("child stdout polluted: got %q", out)
	}
	if !strings.Contains(errOut, `"event":"transport_report_error"`) {
		t.Fatalf("expected visible transport_report_error JSON diagnostic on stderr, got %q", errOut)
	}
}
