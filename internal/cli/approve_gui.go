package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
)

// approvalDialogTitle is the dialog's fixed, trusted title.
const approvalDialogTitle = "device-slot: approve device access?"

// notifyTitle titles every device-slot notification.
const notifyTitle = "device-slot"

// guiLockName is the state-root lock that keeps one approval dialog open at
// a time on this host.
const guiLockName = "approve-dialog.lock"

// runProviderApproveGUI is `provider approve --gui`: the macOS dialog entry
// point the URL handler opens. It still goes through host.sock prompt then
// approve. The dialog shows only host-validated prompt fields; Cancel (also
// Return, Escape, and the timeout) sends nothing, Deny sends deny, and only a
// click on Approve commits. Nobody reads this process's output when a link
// started it, so every outcome other than Cancel and timeout is also posted
// as a passive notification with fixed text.
func runProviderApproveGUI(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"provider", "approve"}
	reqID, code := in.Arg("request-id"), in.Str("code")
	if in.Bool("show-prompt") || in.Str("prompt-token") != "" {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--gui shows the prompt and asks for the decision itself; do not pass --show-prompt or --prompt-token")
	}
	if in.Given("url") && (reqID != "" || code != "") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--url carries the request id and code; do not also pass <request-id> or --code")
	}
	mac := servicesOf(env).mac
	if mac == nil {
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "provider approve --gui needs the macOS desktop; this build or platform has none").
			WithNextAction(env.Program + " provider approve <request-id>")
	}
	if env.NoInput {
		// A dialog asks the owner a question, which --no-input rules out.
		return registry.Result{}, registry.UsageFor(env.Program, path, "--gui asks for a decision in a dialog, and --no-input forbids asking; use the two-step --show-prompt / --prompt-token flow instead")
	}
	g := guiApproval{env: env, in: in, mac: mac, reqID: reqID, code: code}
	res, err := g.run()
	if g.notice != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = postNotification(ctx, mac, *g.notice)
		cancel()
	}
	return res, err
}

type guiApproval struct {
	env         *registry.Env
	in          registry.Input
	mac         MacTools
	reqID, code string
	// notice is the notification to post once run returns, if any.
	notice *notification
}

// fail records a fixed-text notification for err and returns it.
func (g *guiApproval) fail(err error) (registry.Result, error) {
	g.notice = failureNotice(g.reqID, err)
	return registry.Result{}, err
}

func (g *guiApproval) run() (registry.Result, error) {
	env := g.env
	linkHost := ""
	if g.in.Given("url") {
		link, err := provider.ParseApprovalURL(g.in.Str("url"))
		if err != nil {
			return g.fail(err)
		}
		g.reqID, g.code, linkHost = link.RequestID, link.Code, link.HostID
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return g.fail(err)
	}
	if linkHost != "" {
		if err := checkApprovalLinkHost(stateDir, linkHost); err != nil {
			return g.fail(err)
		}
	}
	unlock, err := lockApprovalDialog(stateDir)
	if err != nil {
		return g.fail(err)
	}
	defer unlock()

	sock := provider.HostControlSocket(stateDir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if g.reqID == "" {
		picked, err := pickOnlyPendingApproval(ctx, env, sock)
		if err != nil {
			return g.fail(err)
		}
		g.reqID = picked
	}
	pa, _, err := fetchApprovalPrompt(ctx, sock, g.reqID)
	if err != nil {
		return g.fail(err)
	}
	cancel()

	expires, err := time.Parse(time.RFC3339, pa.ExpiresAt)
	if err != nil {
		return g.fail(envelope.New(envelope.CodeInternal, "request %s has no readable expiry", g.reqID))
	}
	giveUp := int(expires.Sub(env.Now()) / time.Second)
	if giveUp < 1 {
		return g.fail(envelope.New(envelope.CodeDeviceCodeExpired, "approval request %s expired", g.reqID))
	}
	d := approvalDialog{
		Title:        approvalDialogTitle,
		Body:         approvalDialogBody(pa, g.code == ""),
		ApproveLabel: approveButtonLabel(pa),
		GiveUpSec:    giveUp,
		AskCode:      g.code == "",
	}
	// The dialog may stay open until the request expires; the deadline
	// stops it a little after that if the timeout did not.
	dctx, dcancel := context.WithTimeout(context.Background(), time.Duration(giveUp+10)*time.Second)
	verdict, answer, err := showApprovalDialog(dctx, g.mac, d)
	dcancel()
	if err != nil {
		// No dialog was answered, so nothing is sent. The notice is best
		// effort: a session with no desktop cannot show it either.
		return g.fail(envelope.As(err).WithNextAction(fmt.Sprintf("%s provider approve %s", env.Program, g.reqID)))
	}
	notSent := func(why string) error {
		return envelope.New(envelope.CodeConfirmationRequired, "approval of request %q was not confirmed (%s); nothing was sent and the request is still pending", g.reqID, why).
			WithNextAction(fmt.Sprintf("%s provider approve %s", env.Program, g.reqID))
	}
	switch verdict {
	case verdictCancel:
		return registry.Result{}, notSent("the dialog was cancelled")
	case verdictTimeout:
		return registry.Result{}, notSent("the dialog timed out")
	case verdictDeny:
		dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer dcancel()
		if _, err := provider.CallHostControl(dctx, sock, provider.HostControlReq{
			Op:        "deny",
			RequestID: g.reqID,
			Approver:  resolveApprover(env, g.in.Str("approver")),
		}); err != nil {
			return g.fail(err)
		}
		g.notice = &notification{Title: notifyTitle, Subtitle: "Request denied", Body: fmt.Sprintf("Denied request %s; the caller gets lease_not_approved.", g.reqID)}
		return ok(providerApproveOutput{Denied: g.reqID})
	}

	code := g.code
	if code == "" {
		c, err := codeFromAnswer(stateDir, g.reqID, answer)
		if err != nil {
			return g.fail(err)
		}
		code = c
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer ccancel()
	res, err := commitApproval(cctx, sock, provider.HostControlReq{
		Op:                "approve",
		RequestID:         g.reqID,
		Code:              code,
		PromptToken:       pa.PromptToken,
		Approver:          resolveApprover(env, g.in.Str("approver")),
		ConfirmFullRights: pa.RequiresFull,
	})
	if err != nil {
		return g.fail(err)
	}
	g.notice = &notification{Title: notifyTitle, Subtitle: "Request approved", Body: fmt.Sprintf("Approved request %s: slot %s until %s.", res.RequestID, res.Slot, res.ExpiresAt)}
	return ok(providerApproveOutput{Approved: &res})
}

// codeFromAnswer reads the dialog's code field: the verification code, or
// the whole approval link for this request.
func codeFromAnswer(stateDir, reqID, answer string) (string, error) {
	if strings.HasPrefix(answer, provider.ApprovalURLPrefix) {
		link, err := provider.ParseApprovalURL(answer)
		if err != nil {
			return "", err
		}
		if link.RequestID != reqID || link.Code == "" {
			return "", envelope.New(envelope.CodeInvalidInput, "the pasted approval link is for another request or carries no code; nothing was sent")
		}
		if err := checkApprovalLinkHost(stateDir, link.HostID); err != nil {
			return "", err
		}
		return link.Code, nil
	}
	if answer == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "no verification code was entered; nothing was sent")
	}
	if why := sanitize.Check(sanitize.Code, answer); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "verification code %s; nothing was sent", why)
	}
	return answer, nil
}

// approveButtonLabel is "Approve", or for a trust: shared_uid full-rights
// grant the full consent it maps to (confirm_full_rights).
func approveButtonLabel(pa provider.PendingApproval) string {
	if pa.RequiresFull {
		return "Grant shared full access to " + isolation.SharedUIDAudience(pa.Prompt.Executor)
	}
	return "Approve"
}

var (
	spaceRuns   = regexp.MustCompile(` {2,}`)
	requestIDRe = regexp.MustCompile(`^apr-[0-9a-f]{12}$`)
)

// approvalDialogBody lays out every mandatory prompt field from host.sock,
// host-validated fields first, then the caller's advisory command, whole
// (the host caps it at 512 bytes) with runs of spaces collapsed.
func approvalDialogBody(pa provider.PendingApproval, askCode bool) string {
	p := pa.Prompt
	var b strings.Builder
	fmt.Fprintf(&b, "Approve only a request you or your own agent started; dismiss any request you did not expect.\n\n")
	fmt.Fprintf(&b, "Request: %s\n", p.RequestID)
	if p.CallerVerified {
		fmt.Fprintf(&b, "Caller: %s (verified principal)\n", p.CallerLabel)
	} else {
		fmt.Fprintf(&b, "Caller: %s\n", p.CallerLabel)
	}
	fmt.Fprintf(&b, "Host / slot: %s / %s\n", p.HostID, p.Slot)
	fmt.Fprintf(&b, "Executor: %s (trust: %s)\n", p.Executor, p.TrustMode)
	if p.TrustMode == string(isolation.TrustSharedUID) {
		fmt.Fprintf(&b, "WARNING, shared lease: %s can use or replace it\n", p.Audience)
	} else {
		fmt.Fprintf(&b, "Audience: %s\n", p.Audience)
	}
	fmt.Fprintf(&b, "Profile: %s\n", p.Profile)
	fmt.Fprintf(&b, "Effective rights: %s\n", strings.Join(p.EffectiveRights, ", "))
	if len(p.RefusedRights) > 0 {
		fmt.Fprintf(&b, "Refused rights: %s\n", strings.Join(p.RefusedRights, ", "))
	}
	renew := "renewable"
	if p.NonRenewable {
		renew = "non-renewable"
	}
	fmt.Fprintf(&b, "Lease deadline: %s (ttl %ds, %s)\n", p.Deadline, p.TTLSec, renew)
	if p.DisplacesIncumbent {
		holder := p.IncumbentHolder
		if holder == "" {
			holder = "unknown"
		}
		fmt.Fprintf(&b, "Incumbent: DISPLACES lease %s (fence %d, holder %s)\n", p.IncumbentLeaseID, p.IncumbentFence, holder)
	} else {
		fmt.Fprintf(&b, "Incumbent: none\n")
	}
	fmt.Fprintf(&b, "Request expires: %s\n", pa.ExpiresAt)
	if p.AdvisoryCommand != "" {
		fmt.Fprintf(&b, "\n----------------------------------------\nCommand (advisory, unverified):\n%s\n", spaceRuns.ReplaceAllString(p.AdvisoryCommand, " "))
	}
	if askCode {
		fmt.Fprintf(&b, "\nThe link carried no verification code: paste the code from the caller, or the whole approval link, into the field below.\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// failureNotice is the fixed-text notification for a --gui failure. It names
// at most the request id (validated as apr-<12 hex>) and the error code;
// never a link, a code, or the advisory command.
func failureNotice(reqID string, err error) *notification {
	e := envelope.As(err)
	subject := "the approval request"
	// Only a well-formed request id is named: a positional argument is
	// checked only as a generic id, which a pasted code would also pass.
	if requestIDRe.MatchString(reqID) {
		subject = "request " + reqID
	}
	var body string
	switch e.Code {
	case envelope.CodeNotFound:
		body = fmt.Sprintf("Could not open %s: it is unknown or expired here, or the provider is not running.", subject)
	case envelope.CodeDeviceCodeExpired:
		body = fmt.Sprintf("Could not open %s: it expired.", subject)
	case envelope.CodeResourceLocked:
		body = "Another approval dialog is already open; answer it first."
	case envelope.CodeInvalidInput:
		body = fmt.Sprintf("Could not use %s: it is malformed or for another host. Nothing was sent.", subject)
	case envelope.CodeApprovalBindingFailed:
		body = fmt.Sprintf("The verification code for %s did not match; nothing was approved.", subject)
	default:
		body = fmt.Sprintf("Could not finish %s (%s).", subject, e.Code)
	}
	return &notification{Title: notifyTitle, Subtitle: "Approval not completed", Body: body + " Run `device-slot provider status` in Terminal for details."}
}

// lockApprovalDialog takes the host-wide approval-dialog lock without
// blocking, so a second link clicked while a dialog is open opens no second
// modal.
func lockApprovalDialog(stateDir string) (func(), error) {
	dir := provider.ProviderDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "creating %s: %v", dir, err)
	}
	p := filepath.Join(dir, guiLockName)
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "opening %s: %v", p, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, envelope.New(envelope.CodeResourceLocked, "another approval dialog is already open on this host")
		}
		return nil, envelope.New(envelope.CodeInternal, "locking %s: %v", p, err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}
