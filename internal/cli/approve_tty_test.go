package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
)

type approvalHost struct {
	state, home string
	brokerURL   string
	daemon      *provider.Daemon
}

// startApprovalHost runs a real broker and host daemon with one shared_uid
// executor (full grants need typed consent) and one isolated_network executor.
func startApprovalHost(t *testing.T, approvalTTL time.Duration) *approvalHost {
	t.Helper()
	return startApprovalHostWith(t, approvalTTL, nil)
}

// startApprovalHostWith is startApprovalHost with a last say over the
// daemon config.
func startApprovalHostWith(t *testing.T, approvalTTL time.Duration, tweak func(*provider.DaemonConfig)) *approvalHost {
	t.Helper()
	h := &approvalHost{state: shortCLIDir(t, "ds-apr-host-"), home: shortCLIDir(t, "ds-apr-hhome-")}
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
	h.brokerURL = "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/slot"
	cfg := provider.DaemonConfig{
		StateDir:     h.state,
		HostID:       "mac-cli-01",
		BrokerURL:    h.brokerURL,
		DialUpstream: fakeADB.dialer(),
		Slots: []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		},
		ApprovalTTL:      approvalTTL,
		ReconnectBackoff: 20 * time.Millisecond,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	h.daemon, err = provider.NewDaemon(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.daemon.Close() })
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.daemon.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := runNativeCLI(t, h.state, h.home, nil,
		"provider", "enroll", "shared-ci", "--trust", "shared_uid", "--slots", "SER1", "--acknowledge-shared-uid", "--confirm", "shared-ci",
	); code != 0 {
		t.Fatalf("enroll shared-ci: %d %s", code, out)
	}
	if _, err := h.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:  "iso-ci",
		Trust: isolation.TrustIsolatedNetwork,
		IsolationReport: &isolation.ProbeReport{
			Executor:                "iso-ci",
			TestedAt:                time.Now().UTC().Format(time.RFC3339),
			TestedBy:                "owner",
			InboundSocketIsolated:   true,
			InboundLoopbackIsolated: true,
			OutboundReverseIsolated: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *approvalHost) request(t *testing.T, executor string) *provider.DeviceCodeChallenge {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ch, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       h.brokerURL,
		TargetHost:      "mac-cli-01",
		ExpectedHostPub: h.daemon.HostPubKey(),
		Slot:            "SER1",
		Executor:        executor,
		Profile:         adbproto.ProfileFull,
		TTLSec:          120,
		OneShotExec:     true,
		AdvisoryCommand: "adb shell echo hi",
		PollInterval:    10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode(%s): %v", executor, err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	return ch
}

// finish redeems an approved request on the caller side and releases its
// lease so the slot is free for the next request.
func (h *approvalHost) finish(t *testing.T, ch *provider.DeviceCodeChallenge) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tk, err := ch.Wait(ctx)
	if err != nil || tk == nil {
		t.Fatalf("caller wait after approval of %s: %v", ch.RequestID, err)
	}
	if _, err := ch.Release(ctx, tk); err != nil {
		t.Fatalf("release %s: %v", ch.RequestID, err)
	}
}

func (h *approvalHost) state1(t *testing.T, reqID string) string {
	t.Helper()
	pa, ok := h.daemon.Approvals().Get(reqID)
	if !ok {
		t.Fatalf("request %s vanished", reqID)
	}
	return pa.State
}

type ttyIO struct {
	in                   io.Reader
	inTTY, outTTY, errTY bool
	errW                 io.Writer // nil: capture stderr
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func runApproveCLI(t *testing.T, h *approvalHost, tio ttyIO, args ...string) (int, string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": h.state, "HOME": h.home, "PATH": os.Getenv("PATH")}
	in := tio.in
	if in == nil {
		in = strings.NewReader("")
	}
	var errW io.Writer = &errBuf
	if tio.errW != nil {
		errW = tio.errW
	}
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    args,
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    h.home,
		Cwd:     h.home,
		ADB:     staticADBClient{serials: []string{"SER1"}},
		Streams: envelope.Streams{In: in, Out: &outBuf, Err: errW, OutTTY: tio.outTTY, InTTY: tio.inTTY, ErrTTY: tio.errTY},
	})
	return code, outBuf.String(), errBuf.String()
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

var fullTTY = func(stdin string) ttyIO {
	return ttyIO{in: strings.NewReader(stdin), inTTY: true, outTTY: true, errTY: true}
}

func TestProviderApproveSingleStepAtTTY(t *testing.T) {
	h := startApprovalHost(t, 0)

	// Not an interactive terminal: piped stdin with a TTY stdout never
	// consents, even with a consenting answer waiting on stdin; --json and
	// --no-input keep the two-step contract too.
	full := h.request(t, "shared-ci")
	for name, tc := range map[string]struct {
		tio  ttyIO
		args []string
	}{
		"piped stdin":          {ttyIO{in: strings.NewReader("full\ny\n"), outTTY: true, errTY: true}, []string{"provider", "approve", full.RequestID, "--code", full.Code}},
		"piped stdin no code":  {ttyIO{in: strings.NewReader(full.Code + "\nfull\n"), outTTY: true, errTY: true}, []string{"provider", "approve", full.RequestID}},
		"piped stderr":         {ttyIO{in: strings.NewReader("full\n"), inTTY: true, outTTY: true}, []string{"provider", "approve", full.RequestID, "--code", full.Code}},
		"json at a terminal":   {fullTTY("full\n"), []string{"--json", "provider", "approve", full.RequestID, "--code", full.Code}},
		"no-input":             {fullTTY("full\n"), []string{"--no-input", "provider", "approve", full.RequestID, "--code", full.Code}},
		"piped stdout no flag": {ttyIO{in: strings.NewReader("full\n"), inTTY: true, errTY: true}, []string{"provider", "approve", full.RequestID, "--code", full.Code}},
	} {
		code, out, errOut := runApproveCLI(t, h, tc.tio, tc.args...)
		if code != 2 {
			t.Fatalf("%s: exit %d, want 2 (stdout=%q stderr=%q)", name, code, out, errOut)
		}
		if strings.Contains(errOut, "Type full") || strings.Contains(errOut, "Type y") {
			t.Fatalf("%s: asked a question off an interactive terminal: %q", name, errOut)
		}
		if st := h.state1(t, full.RequestID); st != "pending" {
			t.Fatalf("%s: request state %q, want pending", name, st)
		}
	}
	// The two-step refusal comes before any state lookup: with no HOME and no
	// state dir it is still confirmation_required naming --show-prompt.
	var noEnvOut bytes.Buffer
	code0 := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "provider", "approve", "apr-1234567890ab", "--code", "ABCD-ABCD-ABCD-ABCD"},
		Getenv:  func(string) string { return "" },
		Environ: func() []string { return nil },
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &noEnvOut, Err: io.Discard},
	})
	if r := decodeEnv(t, noEnvOut.String()); code0 != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeConfirmationRequired) {
		t.Fatalf("two-step refusal without state: exit %d %s", code0, noEnvOut.String())
	}
	// A bare `provider approve` off a terminal stays a usage error (exit 2).
	if code, out, _ := runApproveCLI(t, h, ttyIO{}, "provider", "approve"); code != 2 || !strings.Contains(out, string(envelope.CodeUsageError)) {
		t.Fatalf("bare approve off a TTY: exit %d %s", code, out)
	}

	// At a terminal, Enter, EOF, a wrong word, and "y" for a full-rights grant
	// never consent; the request stays pending and keeps its attempts.
	for name, stdin := range map[string]string{
		"enter":           "\n",
		"eof":             "",
		"full then eof":   "full",
		"full then eof+":  "full\x04",
		"no":              "n\n",
		"yes":             "yes\n",
		"y for full":      "y\n",
		"FULL upper-case": "FULL\n",
	} {
		code, out, errOut := runApproveCLI(t, h, fullTTY(stdin), "provider", "approve", full.RequestID, "--code", full.Code)
		if code != 2 || !strings.Contains(errOut, "nothing was sent") {
			t.Fatalf("%s: exit %d (stdout=%q stderr=%q), want 2 not confirmed", name, code, out, errOut)
		}
		if !strings.Contains(errOut, "every user of executor shared-ci") || !strings.Contains(errOut, "[UNVERIFIED DISKLESS CALLER]") {
			t.Fatalf("%s: prompt fields missing from stderr: %q", name, errOut)
		}
		if pa, _ := h.daemon.Approvals().Get(full.RequestID); pa.State != "pending" || pa.Attempts != 0 {
			t.Fatalf("%s: request %+v, want pending with no attempts", name, pa)
		}
	}

	// "y" typed and then ended with Ctrl-D (no Enter) does not consent either.
	isoEOF := h.request(t, "iso-ci")
	if code, out, errOut := runApproveCLI(t, h, fullTTY("y"), "provider", "approve", isoEOF.RequestID, "--code", isoEOF.Code); code != 2 || !strings.Contains(errOut, "end of input") {
		t.Fatalf("unterminated y: exit %d stdout=%q stderr=%q", code, out, errOut)
	}
	if pa, _ := h.daemon.Approvals().Get(isoEOF.RequestID); pa.State != "pending" || pa.Attempts != 0 {
		t.Fatalf("unterminated y changed the request: %+v", pa)
	}
	// A prompt that cannot be shown is never answered: with stderr failing,
	// a waiting "y" sends nothing.
	if code, _, _ := runApproveCLI(t, h, ttyIO{in: strings.NewReader("y\n"), inTTY: true, outTTY: true, errTY: true, errW: failingWriter{}}, "provider", "approve", isoEOF.RequestID, "--code", isoEOF.Code); code != 2 {
		t.Fatalf("failing stderr: exit %d, want 2", code)
	}
	if pa, _ := h.daemon.Approvals().Get(isoEOF.RequestID); pa.State != "pending" || pa.Attempts != 0 {
		t.Fatalf("failing stderr changed the request: %+v", pa)
	}
	if _, err := provider.CallHostControl(context.Background(), h.daemon.ControlSocketPath(), provider.HostControlReq{Op: "deny", RequestID: isoEOF.RequestID}); err != nil {
		t.Fatalf("deny leftover request: %v", err)
	}

	// Typing "full" grants a shared_uid full-rights request in one step.
	code, out, errOut := runApproveCLI(t, h, fullTTY("full\n"), "provider", "approve", full.RequestID, "--code", full.Code)
	if code != 0 || !strings.Contains(out, "approved "+full.RequestID) {
		t.Fatalf("full consent: exit %d stdout=%q stderr=%q", code, out, errOut)
	}
	h.finish(t, full)

	// With no request id and no code: the only pending request is picked, the
	// code is asked for, and "y" consents.
	iso := h.request(t, "iso-ci")
	code, out, errOut = runApproveCLI(t, h, fullTTY(strings.ToLower(iso.Code)+"\ny\n"), "provider", "approve")
	if code != 0 || !strings.Contains(out, "approved "+iso.RequestID) || !strings.Contains(errOut, "Verification code") {
		t.Fatalf("picked request: exit %d stdout=%q stderr=%q", code, out, errOut)
	}
	h.finish(t, iso)

	// Two pending requests and no id: exit 2 listing both.
	a, b := h.request(t, "iso-ci"), h.request(t, "iso-ci")
	code, out, errOut = runApproveCLI(t, h, fullTTY("y\n"), "provider", "approve")
	if code != 2 || !strings.Contains(errOut, a.RequestID) || !strings.Contains(errOut, b.RequestID) {
		t.Fatalf("ambiguous pick: exit %d stdout=%q stderr=%q", code, out, errOut)
	}

	// Pasting the whole link at the code question works; a link for another
	// request does not and sends nothing.
	linkA, err := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "mac-cli-01", RequestID: a.RequestID, Code: a.Code})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runApproveCLI(t, h, fullTTY(linkA+"\ny\n"), "provider", "approve", b.RequestID); code != 2 || !strings.Contains(errOut, "another request") {
		t.Fatalf("pasted link for another request: exit %d stderr=%q", code, errOut)
	}
	if code, out, errOut := runApproveCLI(t, h, fullTTY(linkA+"\ny\n"), "provider", "approve", a.RequestID); code != 0 || !strings.Contains(out, "approved "+a.RequestID) {
		t.Fatalf("pasted link: exit %d stdout=%q stderr=%q", code, out, errOut)
	}
	h.finish(t, a)

	// --url: names the request and code; it must be for this host.
	linkB, _ := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "mac-cli-01", RequestID: b.RequestID, Code: b.Code})
	wrongHost, _ := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "other-mac", RequestID: b.RequestID, Code: b.Code})
	if code, _, errOut := runApproveCLI(t, h, fullTTY("y\n"), "provider", "approve", "--url", wrongHost); code != 2 || !strings.Contains(errOut, "this host is \"mac-cli-01\"") {
		t.Fatalf("wrong-host link: exit %d stderr=%q", code, errOut)
	}
	if code, _, errOut := runApproveCLI(t, h, fullTTY("y\n"), "provider", "approve", b.RequestID, "--url", linkB); code != 2 || !strings.Contains(errOut, "--url carries") {
		t.Fatalf("--url with request id: exit %d stderr=%q", code, errOut)
	}
	smuggled := linkB + "&cmd=x"
	if code, out, errOut := runApproveCLI(t, h, fullTTY("y\n"), "provider", "approve", "--url", smuggled); code != 2 || strings.Contains(out+errOut, b.Code) {
		t.Fatalf("smuggled link: exit %d, or the output quotes the code: stdout=%q stderr=%q", code, out, errOut)
	}
	if st := h.state1(t, b.RequestID); st != "pending" {
		t.Fatalf("refused links changed request state to %q", st)
	}
	// Off a terminal, --url feeds the two-step contract.
	code, out, _ = runApproveCLI(t, h, ttyIO{}, "provider", "approve", "--url", linkB, "--show-prompt")
	if code != 0 {
		t.Fatalf("--url --show-prompt: exit %d %s", code, out)
	}
	var shown struct {
		Data struct {
			PromptToken string `json:"prompt_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil || shown.Data.PromptToken == "" {
		t.Fatalf("decode --show-prompt: %v %s", err, out)
	}
	if code, out, _ := runApproveCLI(t, h, ttyIO{}, "provider", "approve", "--url", linkB, "--prompt-token", shown.Data.PromptToken); code != 0 {
		t.Fatalf("--url --prompt-token: exit %d %s", code, out)
	}
	h.finish(t, b)
}

// The approval deadline ends the question: nothing is sent.
func TestProviderApproveTTYTimesOutWithoutConsent(t *testing.T) {
	h := startApprovalHost(t, 2*time.Second)
	ch := h.request(t, "iso-ci")
	stdin, w := io.Pipe()
	defer w.Close()
	start := time.Now()
	code, _, errOut := runApproveCLI(t, h, ttyIO{in: stdin, inTTY: true, outTTY: true, errTY: true}, "provider", "approve", ch.RequestID, "--code", ch.Code)
	if code != 2 || !strings.Contains(errOut, "expired") || !strings.Contains(errOut, "nothing was sent") {
		t.Fatalf("timeout: exit %d stderr=%q", code, errOut)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("question outlived the approval deadline: %v", time.Since(start))
	}
	if pa, _ := h.daemon.Approvals().Get(ch.RequestID); pa.Attempts != 0 || pa.State == "approved" || pa.State == "redeemed" {
		t.Fatalf("timed-out question changed the request: %+v", pa)
	}
}

// The caller's approval_required line carries a literal approve_url for the
// pinned host, and a host owner's deny ends the caller's exec with
// lease_not_approved (exit 3).
func TestDeviceCodeNoticeCarriesApproveURLAndDenyEndsExec(t *testing.T) {
	h := startApprovalHost(t, 0)
	callerState, callerHome := shortCLIDir(t, "ds-apr-call-"), shortCLIDir(t, "ds-apr-chome-")
	errR, errW := io.Pipe()
	var (
		wg       sync.WaitGroup
		execCode int
		execOut  bytes.Buffer
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer errW.Close()
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": callerState, "HOME": callerHome, "PATH": os.Getenv("PATH")}
		execCode = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0: "device-slot",
			Args: []string{"--json", "exec", "--device-code", "--transport", "relay", "--wait", "20s",
				"--broker", h.brokerURL, "--host", "mac-cli-01", "--host-pub", b64(h.daemon.HostPubKey()),
				"--executor", "iso-ci", "--slot", "SER1", "--ttl", "2m", "--", "true"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    callerHome,
			Cwd:     callerHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &execOut, Err: errW},
		})
	}()
	sc := bufio.NewScanner(errR)
	if !sc.Scan() {
		t.Fatalf("no approval_required line: %v", sc.Err())
	}
	line := sc.Text()
	go func() {
		for sc.Scan() {
		}
	}()
	if strings.Contains(line, `\`+"u0026") || !strings.Contains(line, `"approve_url":"device-slot://approve?v=1&host=mac-cli-01&req=`) {
		t.Fatalf("approval_required line lacks a literal approve_url: %s", line)
	}
	var notice cli.DeviceCodeNotice
	if err := json.Unmarshal([]byte(line), &notice); err != nil {
		t.Fatal(err)
	}
	link, err := provider.ParseApprovalURL(notice.ApproveURL)
	if err != nil || link.RequestID != notice.RequestID || link.Code != notice.Code || link.HostID != "mac-cli-01" {
		t.Fatalf("approve_url %q parses to %+v, %v; notice %+v", notice.ApproveURL, link, err, notice)
	}
	if !strings.Contains(notice.ApproveCmd, "--show-prompt") {
		t.Fatalf("approve_cmd changed: %q", notice.ApproveCmd)
	}
	// approve_web_url is the broker's approval page with the same fields in
	// the fragment only, alongside (not instead of) approve_url.
	wantWeb := "http" + strings.TrimPrefix(h.brokerURL, "ws") + "/open#" + strings.TrimPrefix(notice.ApproveURL, provider.ApprovalURLPrefix)
	if notice.ApproveWebURL != wantWeb || !strings.Contains(line, `"approve_web_url":"`+wantWeb+`"`) {
		t.Fatalf("approve_web_url = %q, want %q; line %s", notice.ApproveWebURL, wantWeb, line)
	}
	if pre, _, _ := strings.Cut(notice.ApproveWebURL, "#"); strings.Contains(pre, notice.Code) || strings.Contains(pre, "?") {
		t.Fatalf("approve_web_url puts fields before the fragment: %q", notice.ApproveWebURL)
	}

	if code, out, _ := runNativeCLI(t, h.state, h.home, nil, "provider", "deny", notice.RequestID, "--approver", "owner"); code != 0 {
		t.Fatalf("provider deny: %d %s", code, out)
	}
	wg.Wait()
	if execCode != 3 {
		t.Fatalf("exec after deny exited %d, want 3: %s", execCode, execOut.String())
	}
	r := decodeEnv(t, execOut.String())
	if r.Error == nil || r.Error.Code != string(envelope.CodeLeaseNotApproved) {
		t.Fatalf("exec after deny = %s, want lease_not_approved", execOut.String())
	}
}
