package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/provider"
)

// fakeMac is the test presenter: it records every tool run and answers the
// approval dialog with a scripted result. It is reachable only through
// cli.Process.Mac, which the shipped binary sets to the real tools.
type fakeMac struct {
	mu     sync.Mutex
	calls  [][]string
	answer func(d dialogCall) (cli.MacToolResult, error)
}

// dialogCall is one approval dialog's argv, split into its data items.
type dialogCall struct {
	Title, Body, ApproveLabel string
	GiveUpSec                 int
	AskCode                   bool
}

func (f *fakeMac) Run(_ context.Context, tool string, args ...string) (cli.MacToolResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{tool}, args...))
	answer := f.answer
	f.mu.Unlock()
	if tool != "osascript" || len(args) < 3 || args[0] != "-e" {
		return cli.MacToolResult{Exit: 1, Stderr: "unexpected tool run"}, nil
	}
	switch args[2] {
	case "device-slot-dialog-v1":
		if len(args) != 8 {
			return cli.MacToolResult{Exit: 1, Stderr: "dialog argv has " + strconv.Itoa(len(args)) + " items"}, nil
		}
		secs, _ := strconv.Atoi(args[6])
		d := dialogCall{Title: args[3], Body: args[4], ApproveLabel: args[5], GiveUpSec: secs, AskCode: args[7] == "ask-code"}
		if answer == nil {
			return cli.MacToolResult{Stdout: "cancel\n"}, nil
		}
		return answer(d)
	case "device-slot-notify-v1":
		return cli.MacToolResult{Stdout: "posted\n"}, nil
	}
	return cli.MacToolResult{Exit: 1, Stderr: "unknown script"}, nil
}

func (f *fakeMac) reset(answer func(dialogCall) (cli.MacToolResult, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.answer = nil, answer
}

func (f *fakeMac) byScript(token string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if len(c) > 3 && c[3] == token {
			out = append(out, c[4:])
		}
	}
	return out
}

func (f *fakeMac) dialogs() [][]string       { return f.byScript("device-slot-dialog-v1") }
func (f *fakeMac) notifications() [][]string { return f.byScript("device-slot-notify-v1") }

func (f *fakeMac) allArgv() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, c := range f.calls {
		b.WriteString(strings.Join(c, "\x00"))
	}
	return b.String()
}

func verdict(v string) func(dialogCall) (cli.MacToolResult, error) {
	return func(dialogCall) (cli.MacToolResult, error) { return cli.MacToolResult{Stdout: v + "\n"}, nil }
}

// opProxy is a host.sock in its own state root that records each op and
// forwards it to the real daemon, so a test sees exactly what the CLI sent.
type opProxy struct {
	state string
	mu    sync.Mutex
	ops   []string
}

func startOpProxy(t *testing.T, h *approvalHost) *opProxy {
	t.Helper()
	p := &opProxy{state: shortCLIDir(t, "ds-gui-px-")}
	if err := os.MkdirAll(provider.ProviderDir(p.state), 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(filepath.Join(provider.ProviderDir(h.state), "host_key.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(provider.ProviderDir(p.state), "host_key.json"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", provider.HostControlSocket(p.state))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	real := h.daemon.ControlSocketPath()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					Op string `json:"op"`
				}
				_ = json.Unmarshal(line, &req)
				p.mu.Lock()
				p.ops = append(p.ops, req.Op)
				p.mu.Unlock()
				up, err := net.Dial("unix", real)
				if err != nil {
					return
				}
				defer up.Close()
				if _, err := up.Write(line); err != nil {
					return
				}
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return p
}

func (p *opProxy) takeOps() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.ops
	p.ops = nil
	return out
}

func runGUIApprove(t *testing.T, state, home string, mac cli.MacTools, args ...string) (int, envResp) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
	p := cli.Process{
		Argv0:   "device-slot",
		Args:    append([]string{"--json", "provider", "approve", "--gui"}, args...),
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Now:     time.Now,
		ADB:     staticADBClient{serials: []string{"SER1"}},
		Streams: envelope.Streams{In: strings.NewReader("y\nfull\n"), Out: &outBuf, Err: &errBuf, InTTY: true, ErrTTY: true, OutTTY: true},
	}
	if mac != nil {
		p.Mac = mac
	}
	code := cli.Execute(cli.BuildFor("device-slot"), p)
	if errBuf.Len() != 0 {
		t.Fatalf("--json --gui wrote to stderr: %q", errBuf.String())
	}
	return code, decodeEnv(t, outBuf.String())
}

func approvalLink(t *testing.T, req, code string) string {
	t.Helper()
	u, err := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "mac-cli-01", RequestID: req, Code: code})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func auditMentions(t *testing.T, h *approvalHost, reqID string) bool {
	t.Helper()
	raw, err := os.ReadFile(provider.AuditLogPath(h.state))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return bytes.Contains(raw, []byte(reqID))
}

// TestProviderApproveGUIDialogFlow drives `provider approve --gui` through
// the fake presenter against a real daemon: what the dialog shows, which
// host.sock ops each answer sends, and what the notifications say.
func TestProviderApproveGUIDialogFlow(t *testing.T) {
	h := startApprovalHost(t, 0)
	px := startOpProxy(t, h)
	mac := &fakeMac{}

	// No desktop (Process.Mac nil, as off darwin): capability_unsupported
	// before any host.sock op, the request untouched.
	full := h.request(t, "shared-ci")
	link := approvalLink(t, full.RequestID, full.Code)
	if code, r := runGUIApprove(t, px.state, h.home, nil, "--url", link); code != 5 || r.Error == nil || r.Error.Code != string(envelope.CodeCapabilityUnsupported) {
		t.Fatalf("--gui without a desktop: exit %d %+v", code, r.Error)
	}
	if ops := px.takeOps(); len(ops) != 0 {
		t.Fatalf("--gui without a desktop sent %v", ops)
	}

	// Cancel (also Return and Escape) and the timeout send only `prompt`:
	// the request stays pending with no attempt spent and nothing audited.
	for _, v := range []string{"cancel", "timeout"} {
		mac.reset(verdict(v))
		code, r := runGUIApprove(t, px.state, h.home, mac, "--url", link)
		if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeConfirmationRequired) || !strings.Contains(r.Error.Message, "nothing was sent") {
			t.Fatalf("%s: exit %d %+v", v, code, r.Error)
		}
		if ops := px.takeOps(); len(ops) != 1 || ops[0] != "prompt" {
			t.Fatalf("%s: host.sock ops %v, want [prompt]", v, ops)
		}
		if pa, _ := h.daemon.Approvals().Get(full.RequestID); pa.State != "pending" || pa.Attempts != 0 {
			t.Fatalf("%s changed the request: %+v", v, pa)
		}
		if auditMentions(t, h, full.RequestID) {
			t.Fatalf("%s was audited", v)
		}
		if n := mac.notifications(); len(n) != 0 {
			t.Fatalf("%s posted a notification: %v", v, n)
		}
	}

	// The dialog shows every mandatory prompt field from host.sock, the
	// full-rights label, a timeout within the approval window, and never
	// the code.
	ds := mac.dialogs()
	if len(ds) != 1 {
		t.Fatalf("dialogs %d, want 1", len(ds))
	}
	title, body, label, giveUp, ask := ds[0][0], ds[0][1], ds[0][2], ds[0][3], ds[0][4]
	if title != "device-slot: approve device access?" || ask != "no-code" {
		t.Fatalf("dialog title %q ask %q", title, ask)
	}
	if label != "Grant shared full access to every user of executor shared-ci" {
		t.Fatalf("full-rights approve label %q", label)
	}
	if secs, _ := strconv.Atoi(giveUp); secs < 1 || secs > 120 {
		t.Fatalf("giving up after %q, want 1..120 (the approval window)", giveUp)
	}
	pa, _ := h.daemon.Approvals().Get(full.RequestID)
	pr := pa.Prompt
	for _, want := range []string{
		pr.RequestID, "[UNVERIFIED DISKLESS CALLER]", pr.HostID + " / " + pr.Slot, pr.Executor + " (trust: shared_uid)",
		"every user of executor shared-ci", "Profile: " + pr.Profile, strings.Join(pr.EffectiveRights, ", "),
		pr.Deadline, "non-renewable", "Incumbent: none", "Request expires: " + pa.ExpiresAt,
		"Command (advisory, unverified):\nadb shell echo hi", "dismiss any request you did not expect",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("dialog body lacks %q:\n%s", want, body)
		}
	}
	if len(pr.RefusedRights) > 0 && !strings.Contains(body, strings.Join(pr.RefusedRights, ", ")) {
		t.Fatalf("dialog body lacks refused rights:\n%s", body)
	}

	// A dialog that cannot be shown (no desktop session) and a reply that is
	// not a verdict token send nothing beyond the prompt.
	for name, answer := range map[string]func(dialogCall) (cli.MacToolResult, error){
		"no session": func(dialogCall) (cli.MacToolResult, error) {
			return cli.MacToolResult{Exit: 1, Stderr: "execution error: No user interaction allowed. (-1713)"}, nil
		},
		"garbage":       verdict("Approve"),
		"button label":  verdict("button returned:Grant shared full access to every user of executor shared-ci"),
		"empty":         verdict(""),
		"approve-ish":   verdict("approved"),
		"deny prefixed": verdict(" deny"),
	} {
		mac.reset(answer)
		code, r := runGUIApprove(t, px.state, h.home, mac, "--url", link)
		if code == 0 || r.Error == nil {
			t.Fatalf("%s: exit %d, want a failure", name, code)
		}
		if ops := px.takeOps(); len(ops) != 1 || ops[0] != "prompt" {
			t.Fatalf("%s: host.sock ops %v, want [prompt]", name, ops)
		}
		if pa, _ := h.daemon.Approvals().Get(full.RequestID); pa.State != "pending" || pa.Attempts != 0 {
			t.Fatalf("%s changed the request: %+v", name, pa)
		}
		// A link launch has no reader for stderr: the failure is also a
		// passive notice (best effort without a desktop).
		if n := mac.notifications(); len(n) != 1 || n[0][1] != "Approval not completed" {
			t.Fatalf("%s: notifications %v, want one failure notice", name, n)
		}
	}

	// Approve on the full-rights label commits with confirm_full_rights.
	mac.reset(verdict("approve"))
	code, r := runGUIApprove(t, px.state, h.home, mac, "--url", link)
	if code != 0 || !r.OK {
		t.Fatalf("approve: exit %d %+v", code, r.Error)
	}
	if ops := px.takeOps(); strings.Join(ops, ",") != "prompt,approve" {
		t.Fatalf("approve ops %v", ops)
	}
	if n := mac.notifications(); len(n) != 1 || n[0][1] != "Request approved" || !strings.Contains(n[0][2], full.RequestID) {
		t.Fatalf("approve notification %v", n)
	}
	h.finish(t, full)

	// Deny denies: the caller's request is locked and audited once.
	denied := h.request(t, "iso-ci")
	mac.reset(func(d dialogCall) (cli.MacToolResult, error) {
		if d.ApproveLabel != "Approve" {
			t.Errorf("isolated_network approve label %q, want Approve", d.ApproveLabel)
		}
		return cli.MacToolResult{Stdout: "deny\n"}, nil
	})
	code, r = runGUIApprove(t, px.state, h.home, mac, "--url", approvalLink(t, denied.RequestID, denied.Code))
	if code != 0 || !r.OK || !strings.Contains(string(r.Data), `"denied":"`+denied.RequestID+`"`) {
		t.Fatalf("deny: exit %d %s %+v", code, r.Data, r.Error)
	}
	if ops := px.takeOps(); strings.Join(ops, ",") != "prompt,deny" {
		t.Fatalf("deny ops %v", ops)
	}
	if st := h.state1(t, denied.RequestID); st != "denied" {
		t.Fatalf("denied request state %q", st)
	}
	if !auditMentions(t, h, denied.RequestID) {
		t.Fatal("deny was not audited")
	}

	// A link without its code asks for it in the dialog; the field takes the
	// code or the whole link. A wrong code spends one attempt and says so.
	asked := h.request(t, "iso-ci")
	bare := approvalLink(t, asked.RequestID, "")
	mac.reset(func(d dialogCall) (cli.MacToolResult, error) {
		if !d.AskCode || !strings.Contains(d.Body, "paste the code from the caller, or the whole approval link") {
			t.Errorf("link without a code did not ask for it: ask=%v body:\n%s", d.AskCode, d.Body)
		}
		return cli.MacToolResult{Stdout: "approve\nAAAA-AAAA-AAAA-AAAA\n"}, nil
	})
	code, r = runGUIApprove(t, px.state, h.home, mac, "--url", bare)
	if code == 0 || r.Error == nil || r.Error.Code != string(envelope.CodeApprovalBindingFailed) {
		t.Fatalf("wrong code: exit %d %+v", code, r.Error)
	}
	if n := mac.notifications(); len(n) != 1 || !strings.Contains(n[0][2], "did not match") {
		t.Fatalf("wrong-code notification %v", n)
	}
	if pa, _ := h.daemon.Approvals().Get(asked.RequestID); pa.State != "pending" || pa.Attempts != 1 {
		t.Fatalf("wrong code: %+v", pa)
	}
	mac.reset(verdict("approve\n" + approvalLink(t, asked.RequestID, asked.Code)))
	if code, r := runGUIApprove(t, px.state, h.home, mac, "--url", bare); code != 0 || !r.OK {
		t.Fatalf("pasted link: exit %d %+v", code, r.Error)
	}
	h.finish(t, asked)
	pasted := h.request(t, "iso-ci")
	mac.reset(verdict("approve\n  " + pasted.Code + "  "))
	if code, r := runGUIApprove(t, px.state, h.home, mac, pasted.RequestID); code != 0 || !r.OK {
		t.Fatalf("typed code: exit %d %+v", code, r.Error)
	}
	h.finish(t, pasted)
	px.takeOps()

	// A link for another host, a malformed link, and an unknown request
	// open no dialog; each posts a fixed-text notification instead.
	other, _ := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "other-mac", RequestID: "apr-0123456789ab", Code: full.Code})
	for name, args := range map[string][]string{
		"other host": {"--url", other},
		"malformed":  {"--url", "device-slot://approve?v=1&host=mac-cli-01&req=apr-0123456789ab&x=1"},
		"unknown":    {"--url", approvalLink(t, "apr-0123456789ab", full.Code)},
	} {
		mac.reset(verdict("approve"))
		code, r := runGUIApprove(t, px.state, h.home, mac, args...)
		if code == 0 || r.Error == nil {
			t.Fatalf("%s: exit %d", name, code)
		}
		if len(mac.dialogs()) != 0 {
			t.Fatalf("%s opened a dialog", name)
		}
		if n := mac.notifications(); len(n) != 1 || n[0][1] != "Approval not completed" {
			t.Fatalf("%s notification %v", name, n)
		}
		if ops := px.takeOps(); len(ops) > 1 || (len(ops) == 1 && ops[0] != "prompt") {
			t.Fatalf("%s ops %v", name, ops)
		}
	}

	// One dialog at a time: while the host lock is held, a second link opens
	// no modal.
	held := h.request(t, "iso-ci")
	lf, err := os.OpenFile(filepath.Join(provider.ProviderDir(px.state), "approve-dialog.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	mac.reset(verdict("approve"))
	code, r = runGUIApprove(t, px.state, h.home, mac, "--url", approvalLink(t, held.RequestID, held.Code))
	_ = lf.Close()
	if code == 0 || r.Error == nil || r.Error.Code != string(envelope.CodeResourceLocked) || len(mac.dialogs()) != 0 {
		t.Fatalf("second dialog: exit %d %+v dialogs=%d", code, r.Error, len(mac.dialogs()))
	}
	if pa, _ := h.daemon.Approvals().Get(held.RequestID); pa.State != "pending" {
		t.Fatalf("locked-out dialog changed the request: %+v", pa)
	}

	// --gui keeps the prompt-token contract out: it decides in the dialog.
	for _, args := range [][]string{{held.RequestID, "--show-prompt"}, {held.RequestID, "--code", held.Code, "--prompt-token", "ptok-0123456789abcdef"}} {
		if code, r := runGUIApprove(t, px.state, h.home, mac, args...); code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeUsageError) {
			t.Fatalf("--gui %v: exit %d %+v", args, code, r.Error)
		}
	}
}

// TestProviderApproveGUINeverLeaksCodeOrCommand is the canary: across every
// path above, no osascript argv carries a verification code, and no
// notification carries the advisory command or a link.
func TestProviderApproveGUINeverLeaksCodeOrCommand(t *testing.T) {
	h := startApprovalHost(t, 0)
	mac := &fakeMac{}
	for _, v := range []string{"cancel", "deny", "approve"} {
		ch := h.request(t, "iso-ci")
		mac.reset(verdict(v))
		runGUIApprove(t, h.state, h.home, mac, "--url", approvalLink(t, ch.RequestID, ch.Code))
		argv := mac.allArgv()
		norm := provider.NormalizeSAS(ch.Code)
		if strings.Contains(argv, ch.Code) || strings.Contains(argv, norm) {
			t.Fatalf("%s: an osascript argv carries the code", v)
		}
		for _, n := range mac.notifications() {
			joined := strings.Join(n, " ")
			if strings.Contains(joined, "adb shell") || strings.Contains(joined, "device-slot://") {
				t.Fatalf("%s: notification leaks the command or a link: %q", v, joined)
			}
		}
		if v == "approve" {
			h.finish(t, ch)
		}
	}
}

// TestOnApprovalPendingNeverDelaysGrant: with an OnApprovalPending consumer
// that never returns, device-code requests are still created and approved
// on time, and the consumer heard of the first one.
func TestOnApprovalPendingNeverDelaysGrant(t *testing.T) {
	heard := make(chan string, 1)
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	h := startApprovalHostWith(t, 0, func(c *provider.DaemonConfig) {
		c.OnApprovalPending = func(id string) {
			select {
			case heard <- id:
			default:
			}
			// Stuck far longer than a request may take, but bounded so a
			// regression fails the test instead of hanging it.
			select {
			case <-never:
			case <-time.After(30 * time.Second):
			}
		}
	})
	start := time.Now()
	var chs []*provider.DeviceCodeChallenge
	for i := 0; i < 3; i++ {
		chs = append(chs, h.request(t, "iso-ci"))
	}
	select {
	case id := <-heard:
		if id != chs[0].RequestID {
			t.Fatalf("hook heard %s, want %s", id, chs[0].RequestID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnApprovalPending never heard of the first request")
	}
	mac := &fakeMac{}
	mac.reset(verdict("approve"))
	if code, r := runGUIApprove(t, h.state, h.home, mac, "--url", approvalLink(t, chs[2].RequestID, chs[2].Code)); code != 0 || !r.OK {
		t.Fatalf("approve with a stuck hook: exit %d %+v", code, r.Error)
	}
	h.finish(t, chs[2])
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("three requests and a grant took %v with a stuck hook", took)
	}
}

// TestProviderApproveGUIRefusals: --no-input forbids the dialog (exit 2, no
// host.sock op, no dialog), and a code pasted where the request id goes is
// never echoed into the failure notification.
func TestProviderApproveGUIRefusals(t *testing.T) {
	h := startApprovalHost(t, 0)
	px := startOpProxy(t, h)
	mac := &fakeMac{}
	ch := h.request(t, "iso-ci")

	mac.reset(verdict("approve"))
	code, r := runGUIApprove(t, px.state, h.home, mac, "--no-input", "--url", approvalLink(t, ch.RequestID, ch.Code))
	if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeUsageError) {
		t.Fatalf("--gui --no-input: exit %d %+v", code, r.Error)
	}
	if ops := px.takeOps(); len(ops) != 0 || len(mac.dialogs()) != 0 {
		t.Fatalf("--gui --no-input sent %v and opened %d dialogs", ops, len(mac.dialogs()))
	}
	if pa, _ := h.daemon.Approvals().Get(ch.RequestID); pa.State != "pending" {
		t.Fatalf("--no-input changed the request: %+v", pa)
	}

	for _, pasted := range []string{ch.Code, provider.NormalizeSAS(ch.Code)} {
		mac.reset(verdict("approve"))
		code, r = runGUIApprove(t, px.state, h.home, mac, pasted)
		if code == 0 || r.Error == nil {
			t.Fatalf("code as request id: exit %d", code)
		}
		n := mac.notifications()
		if len(n) != 1 || len(mac.dialogs()) != 0 {
			t.Fatalf("code as request id: notifications %v dialogs %d", n, len(mac.dialogs()))
		}
		if argv := mac.allArgv(); strings.Contains(argv, ch.Code) || strings.Contains(argv, provider.NormalizeSAS(ch.Code)) {
			t.Fatalf("an osascript argv carries the code pasted as the request id: %q", n)
		}
	}
}
