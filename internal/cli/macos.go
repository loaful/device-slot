package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
)

// MacTools runs Apple's fixed command-line tools (osascript and, for the URL
// handler, osacompile, plutil, codesign, lsregister) by name with an argv
// array. Main sets the real one on darwin only; tests inject a fake through
// Process.Mac. No flag, environment variable, or config key selects one, and
// a nil MacTools fails closed: the GUI commands report capability_unsupported
// and never fall back to another presenter.
type MacTools interface {
	Run(ctx context.Context, tool string, args ...string) (MacToolResult, error)
}

// MacToolResult is one finished tool run. Exit is the tool's exit status;
// a tool that could not start is an error instead.
type MacToolResult struct {
	Stdout string
	Stderr string
	Exit   int
}

// Apple tool names MacTools accepts. Each runs from its constant absolute
// path, never through PATH, so a planted binary cannot stand in for one.
const (
	toolOsascript  = "osascript"
	toolOsacompile = "osacompile"
	toolPlutil     = "plutil"
	toolCodesign   = "codesign"
	toolLsregister = "lsregister"
)

var macToolPaths = map[string]string{
	toolOsascript:  "/usr/bin/osascript",
	toolOsacompile: "/usr/bin/osacompile",
	toolPlutil:     "/usr/bin/plutil",
	toolCodesign:   "/usr/bin/codesign",
	toolLsregister: "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister",
}

// maxMacToolOutput caps what one tool run may return.
const maxMacToolOutput = 64 << 10

// execMacTools is the real MacTools: each tool runs through internal/execrun
// with a fixed environment, its output captured, and stopped when ctx ends.
type execMacTools struct {
	env []string
}

// newExecMacTools builds the real tools with a fixed environment: the system
// PATH, the user's HOME, and TMPDIR. Nothing else from the caller's
// environment reaches the tools.
func newExecMacTools(home, tmpdir string) execMacTools {
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	if home != "" {
		env = append(env, "HOME="+home)
	}
	if tmpdir != "" && filepath.IsAbs(tmpdir) {
		env = append(env, "TMPDIR="+tmpdir)
	}
	return execMacTools{env: env}
}

func (m execMacTools) Run(ctx context.Context, tool string, args ...string) (MacToolResult, error) {
	path, ok := macToolPaths[tool]
	if !ok {
		return MacToolResult{}, envelope.New(envelope.CodeInternal, "unknown macOS tool %q", tool)
	}
	if _, err := os.Stat(path); err != nil {
		return MacToolResult{}, envelope.New(envelope.CodeCapabilityUnsupported, "%s is not available on this Mac (%v)", path, err)
	}
	// A cancelled ctx stops the tool: execrun forwards SIGTERM, then kills
	// it after its grace period.
	sigs := make(chan os.Signal, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			sigs <- syscall.SIGTERM
		case <-done:
		}
	}()
	var out, errOut cappedOutput
	code, err := execrun.Run(path, execrun.Request{
		Command: append([]string{tool}, args...),
		BaseEnv: m.env,
		Streams: envelope.Streams{Out: &out, Err: &errOut},
		Signals: sigs,
	}, nil)
	if err != nil {
		return MacToolResult{}, err
	}
	return MacToolResult{Stdout: out.String(), Stderr: errOut.String(), Exit: code}, nil
}

// cappedOutput keeps the first maxMacToolOutput bytes a tool writes.
type cappedOutput struct{ b []byte }

func (c *cappedOutput) Write(p []byte) (int, error) {
	if room := maxMacToolOutput - len(c.b); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		c.b = append(c.b, p[:room]...)
	}
	return len(p), nil
}

func (c *cappedOutput) String() string { return string(c.b) }

// The AppleScript sources are constants. Every caller- or host-supplied
// string reaches them only as an `on run argv` item, never as script text.
// argv item 1 is a fixed version token, so no data item can be read as an
// osascript option.
const (
	dialogScriptToken = "device-slot-dialog-v1"
	notifyScriptToken = "device-slot-notify-v1"
)

// approvalDialogScript shows the approval dialog. Cancel is the default
// button and the cancel button, so Return, Escape, and the timeout all answer
// cancel; only a click on Deny or on the Approve label answers deny or
// approve. It prints one constant verdict token on the first line; an
// approve with a code field adds the field's text on the following lines.
const approvalDialogScript = `on run argv
	if (count of argv) is not 6 or item 1 of argv is not "` + dialogScriptToken + `" then error "bad arguments" number 64
	set theTitle to item 2 of argv
	set theBody to item 3 of argv
	set approveLabel to item 4 of argv
	set giveUp to (item 5 of argv) as integer
	set askCode to (item 6 of argv) is "ask-code"
	activate
	try
		if askCode then
			set r to display dialog theBody with title theTitle default answer "" buttons {"Deny", "Cancel", approveLabel} default button "Cancel" cancel button "Cancel" giving up after giveUp with icon caution
		else
			set r to display dialog theBody with title theTitle buttons {"Deny", "Cancel", approveLabel} default button "Cancel" cancel button "Cancel" giving up after giveUp with icon caution
		end if
	on error number -128
		return "cancel"
	end try
	if gave up of r then return "timeout"
	set picked to button returned of r
	considering case
		if picked is "Deny" then return "deny"
		if picked is approveLabel then
			if askCode then return "approve" & linefeed & (text returned of r)
			return "approve"
		end if
	end considering
	return "cancel"
end run`

// notificationScript posts one passive notification. It has no action:
// clicking it never approves anything.
const notificationScript = `on run argv
	if (count of argv) is not 4 or item 1 of argv is not "` + notifyScriptToken + `" then error "bad arguments" number 64
	display notification (item 4 of argv) with title (item 2 of argv) subtitle (item 3 of argv)
	return "posted"
end run`

// dialogVerdict is what the owner did with the approval dialog.
type dialogVerdict string

const (
	verdictCancel  dialogVerdict = "cancel"
	verdictTimeout dialogVerdict = "timeout"
	verdictDeny    dialogVerdict = "deny"
	verdictApprove dialogVerdict = "approve"
)

// approvalDialog is one dialog to show.
type approvalDialog struct {
	Title        string
	Body         string
	ApproveLabel string
	GiveUpSec    int
	AskCode      bool
}

// dialogArgs is the osascript argv for d: the constant script, then the data
// items.
func dialogArgs(d approvalDialog) []string {
	ask := "no-code"
	if d.AskCode {
		ask = "ask-code"
	}
	return []string{"-e", approvalDialogScript, dialogScriptToken, d.Title, d.Body, d.ApproveLabel, strconv.Itoa(d.GiveUpSec), ask}
}

// showApprovalDialog runs the dialog and returns the verdict and, for an
// approve that asked for the code, the field's text. Anything but an exact
// verdict token is an error, and an error never approves or denies.
func showApprovalDialog(ctx context.Context, mac MacTools, d approvalDialog) (dialogVerdict, string, error) {
	res, err := mac.Run(ctx, toolOsascript, dialogArgs(d)...)
	if err != nil {
		return "", "", err
	}
	if res.Exit != 0 {
		return "", "", noDesktopSession(res)
	}
	first, rest, _ := strings.Cut(strings.TrimSuffix(res.Stdout, "\n"), "\n")
	switch v := dialogVerdict(first); v {
	case verdictCancel, verdictTimeout, verdictDeny:
		return v, "", nil
	case verdictApprove:
		if !d.AskCode {
			return v, "", nil
		}
		return v, strings.TrimSpace(rest), nil
	}
	return "", "", envelope.New(envelope.CodeInternal, "the approval dialog returned no verdict; nothing was sent")
}

// noDesktopSession is the error for an osascript that could not show its UI,
// as in an SSH session with no logged-in desktop.
func noDesktopSession(res MacToolResult) error {
	why := strings.TrimSpace(res.Stderr)
	if len(why) > 200 {
		why = why[:200]
	}
	return envelope.New(envelope.CodeCapabilityUnsupported, "osascript could not show a dialog (exit %d: %s); a desktop session is required", res.Exit, why)
}

// notification is one passive desktop notification. Its text is fixed or
// host-validated: never an advisory command, an approval code, or a link.
type notification struct {
	Title, Subtitle, Body string
}

func notificationArgs(n notification) []string {
	return []string{"-e", notificationScript, notifyScriptToken, n.Title, n.Subtitle, n.Body}
}

// postNotification posts n and reports whether it was shown; a failure is
// never fatal to the caller.
func postNotification(ctx context.Context, mac MacTools, n notification) error {
	res, err := mac.Run(ctx, toolOsascript, notificationArgs(n)...)
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return noDesktopSession(res)
	}
	return nil
}
