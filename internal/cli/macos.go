package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
)

// MacTools runs Apple's fixed command-line tools (osascript, caffeinate, and
// for the URL handler osacompile, plutil, codesign, lsregister) by name with
// an argv array. Main sets the real one on darwin only; tests inject a fake
// through Process.Mac. No flag, environment variable, or config key selects
// one, and a nil MacTools fails closed: the GUI commands report
// capability_unsupported and never fall back to another presenter.
type MacTools interface {
	Run(ctx context.Context, tool string, args ...string) (MacToolResult, error)
}

// MacInputTools extends MacTools with stdin streaming so sensitive values
// (such as a single-use loopback #boot= URL opened via NSWorkspace) travel on
// stdin and never appear in process argv.
type MacInputTools interface {
	MacTools
	RunWithInput(ctx context.Context, stdin io.Reader, tool string, args ...string) (MacToolResult, error)
}

// MacStartTools extends MacTools with an onStart callback invoked strictly
// after the underlying child process has started (used by keep-awake so the
// lend page never advertises an active assertion before caffeinate starts).
type MacStartTools interface {
	MacTools
	RunWithStart(ctx context.Context, onStart func(), tool string, args ...string) (MacToolResult, error)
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
	toolCaffeinate = "caffeinate"
)

var macToolPaths = map[string]string{
	toolOsascript:  "/usr/bin/osascript",
	toolOsacompile: "/usr/bin/osacompile",
	toolPlutil:     "/usr/bin/plutil",
	toolCodesign:   "/usr/bin/codesign",
	toolLsregister: "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister",
	toolCaffeinate: "/usr/bin/caffeinate",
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
	return m.runTool(ctx, nil, nil, tool, args...)
}

func (m execMacTools) RunWithInput(ctx context.Context, stdin io.Reader, tool string, args ...string) (MacToolResult, error) {
	return m.runTool(ctx, stdin, nil, tool, args...)
}

func (m execMacTools) RunWithStart(ctx context.Context, onStart func(), tool string, args ...string) (MacToolResult, error) {
	return m.runTool(ctx, nil, onStart, tool, args...)
}

func (m execMacTools) runTool(ctx context.Context, stdin io.Reader, onStart func(), tool string, args ...string) (MacToolResult, error) {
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
		Streams: envelope.Streams{In: stdin, Out: &out, Err: &errOut},
		Signals: sigs,
		OnStart: onStart,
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
	infoDialogScriptToken = "device-slot-info-v1"
)

// infoDialogScript shows a passive OK-only message dialog (used when Finder
// opens the applet with no active lends, or when a clicked v2 link cannot run).
const infoDialogScript = `on run argv
	if (count of argv) is not 3 or item 1 of argv is not "` + infoDialogScriptToken + `" then error "bad arguments" number 64
	set theTitle to item 2 of argv
	set theBody to item 3 of argv
	activate
	try
		display dialog theBody with title theTitle buttons {"OK"} default button "OK" cancel button "OK" giving up after 60
	on error number -128
		return "ok"
	end try
	return "ok"
end run`

// openLoopbackURLScript reads one ephemeral loopback lend-page URL from stdin
// (never argv) and opens it via NSWorkspace.sharedWorkspace.openURL. It
// refuses anything except literal http://127.0.0.1:<port>/#boot=<token>.
const openLoopbackURLScript = `ObjC.import("AppKit");
ObjC.import("Foundation");
function run() {
	var data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
	var raw = $.NSString.alloc.initWithDataEncoding(data, $.NSUTF8StringEncoding);
	if (raw.isNil()) return "empty";
	var s = raw.js.trim();
	var m = /^http:\/\/127\.0\.0\.1:([1-9][0-9]{0,4})\/#boot=[A-Za-z0-9_-]{32,128}$/.exec(s);
	if (!m || Number(m[1]) > 65535) return "refused";
	var u = $.NSURL.URLWithString(s);
	if (u.isNil()) return "invalid";
	return $.NSWorkspace.sharedWorkspace.openURL(u) ? "opened" : "failed";
}`

var loopbackBootURLRe = regexp.MustCompile(`^http://127\.0\.0\.1:([1-9][0-9]{0,4})/#boot=[A-Za-z0-9_-]{32,128}$`)

func isValidLoopbackBootURL(raw string) bool {
	m := loopbackBootURLRe.FindStringSubmatch(raw)
	if len(m) != 2 {
		return false
	}
	port, err := strconv.Atoi(m[1])
	return err == nil && port >= 1 && port <= 65535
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

func infoDialogArgs(title, body string) []string {
	return []string{"-e", infoDialogScript, infoDialogScriptToken, title, body}
}

func showInfoDialog(ctx context.Context, mac MacTools, title, body string) error {
	res, err := mac.Run(ctx, toolOsascript, infoDialogArgs(title, body)...)
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return noDesktopSession(res)
	}
	return nil
}

// openLendPageURL opens an ephemeral loopback #boot= URL in the default macOS
// browser via NSWorkspace, delivering the URL strictly on stdin (never argv)
// and never echoing the URL in any error message.
func openLendPageURL(ctx context.Context, mac MacTools, rawURL string) error {
	if !isValidLoopbackBootURL(rawURL) {
		return envelope.New(envelope.CodeInvalidInput, "refusing to open non-loopback or malformed loopback page URL")
	}
	im, ok := mac.(MacInputTools)
	if !ok {
		return envelope.New(envelope.CodeCapabilityUnsupported, "macOS URL opener requires stdin-capable MacTools; refusing to pass #boot URL in argv")
	}
	res, err := im.RunWithInput(ctx, strings.NewReader(rawURL+"\n"), toolOsascript, "-l", "JavaScript", "-e", openLoopbackURLScript)
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return noDesktopSession(res)
	}
	if strings.TrimSpace(res.Stdout) != "opened" {
		return envelope.New(envelope.CodeInternal, "could not open loopback page in default browser (%s)", clip(strings.TrimSpace(res.Stdout)))
	}
	return nil
}
