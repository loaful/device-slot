package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/skill"
)

// playbookExample runs a marked Caller playbook example block from the embedded
// SKILL.md through a POSIX shell, with <placeholders> replaced from vars and
// $VARs from env, and returns the argv a recording device-slot shim got. The
// block must invoke device-slot exactly once with `--json <wantVerb>` and exit
// 0, so a broken line continuation or quote fails here.
func playbookExample(t *testing.T, marker, wantVerb string, vars, env map[string]string) []string {
	t.Helper()
	i := strings.Index(skill.Doc, marker)
	if i < 0 {
		t.Fatalf("SKILL.md has no %s block", marker)
	}
	rest := skill.Doc[i+len(marker):]
	start := strings.Index(rest, "```sh\n")
	if start < 0 {
		t.Fatal("playbook example is not a ```sh block")
	}
	rest = rest[start+len("```sh\n"):]
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatal("playbook example block is not closed")
	}
	block := rest[:end]
	for k, v := range vars {
		if !strings.Contains(block, k) {
			t.Fatalf("playbook example has no %s placeholder", k)
		}
		block = strings.ReplaceAll(block, k, sanitize.ShellWord(v))
	}
	if m := regexp.MustCompile(`<[a-z-]+>`).FindString(block); m != "" {
		t.Fatalf("playbook placeholder %s has no fixture value", m)
	}
	return runShellExample(t, block, wantVerb, env)
}

func runShellExample(t *testing.T, block, wantVerb string, env map[string]string) []string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	shim := t.TempDir()
	argvFile := filepath.Join(shim, "argv")
	script := "#!/bin/sh\nprintf '%s\\000' \"$@\" END >> " + sanitize.ShellWord(argvFile) + "\n"
	if err := os.WriteFile(filepath.Join(shim, "device-slot"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, "-c", block)
	cmd.Env = []string{"PATH=" + shim + string(os.PathListSeparator) + os.Getenv("PATH")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh ran the playbook example: %v\n%s\n--- block ---\n%s", err, out, block)
	}
	raw, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("the playbook example never invoked device-slot: %v", err)
	}
	words := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	if strings.Count(string(raw), "\x00END\x00") != 1 || words[len(words)-1] != "END" {
		t.Fatalf("the playbook example must invoke device-slot exactly once: %q", raw)
	}
	words = words[:len(words)-1]
	// --json before the verb keeps the link/approval event one JSON line.
	if len(words) < 2 || words[0] != "--json" || words[1] != wantVerb {
		t.Fatalf("playbook example does not run device-slot --json %s: %q", wantVerb, words)
	}
	return words
}

// TestSkillRoutesRolesFirst keeps the role router at the top of SKILL.md with
// the 5-step 1-command Caller SOP right after it, verifies progressive disclosure
// into references/{provider,local-slots,troubleshooting,commands}.md, checks
// clean web_url-only first-message guidance, bounded logcat and borrow release
// rules, and ensures the disclosed Provider reference routes humans to lend setup.
func TestSkillRoutesRolesFirst(t *testing.T) {
	var heads []string
	for _, line := range strings.Split(skill.Doc, "\n") {
		if h, ok := strings.CutPrefix(line, "## "); ok {
			heads = append(heads, h)
		}
	}
	if len(heads) != 3 ||
		heads[0] != "Which role are you?" ||
		heads[1] != "Caller SOP: remote physical Android phone (1 command)" ||
		heads[2] != "Disclosed references (`references/`)" {
		t.Fatalf("SKILL.md must stay focused on role router -> Caller SOP -> Disclosed references: %q", heads)
	}
	// Keep top-level SKILL.md compact (progressive disclosure, <= 160 lines).
	if nLines := strings.Count(skill.Doc, "\n") + 1; nLines > 160 {
		t.Errorf("top-level SKILL.md has %d lines; keep <= 160 lines via references/ disclosure", nLines)
	}

	router := skill.Doc[strings.Index(skill.Doc, "## Which role are you?"):strings.Index(skill.Doc, "## Caller SOP")]
	for _, want := range []string{
		"**Remote Caller**",
		"**Provider helper**",
		"**Local agent**",
		"**Local agent + watch-along (`lease` + `lend offer --lease`)**",
		`lend offer --lease "$DEVICE_SLOT_LEASE" --rights interact`,
		"`references/provider.md`",
		"`references/local-slots.md`",
		"never clicks Grant, approves, denies, or confirms on the owner's behalf",
		"`lease`",
		"run `lend setup` only to save a missing broker URL (step 1)",
		"`lend accept`",
		"never scan local host config files",
	} {
		if !strings.Contains(router, want) {
			t.Errorf("role router lacks %q", want)
		}
	}

	playbook := skill.Doc[strings.Index(skill.Doc, "## Caller SOP"):strings.Index(skill.Doc, "## Disclosed references")]
	rulesIdx := strings.Index(playbook, "### Guardrails")
	if rulesIdx < 0 {
		t.Fatal("Caller SOP lacks ### Guardrails section")
	}

	fastPath := playbook[:rulesIdx]
	var stepNums []string
	for _, line := range strings.Split(fastPath, "\n") {
		if m := regexp.MustCompile(`^([1-9][0-9]*)\. `).FindStringSubmatch(line); m != nil {
			stepNums = append(stepNums, m[1])
		}
	}
	if strings.Join(stepNums, ",") != "1,2,3,4,5" {
		t.Fatalf("Caller SOP fast path must have exactly 5 numbered steps (1..5), got %q", stepNums)
	}
	for _, want := range []string{
		"do not ask for it first",
		"`next_action` `device-slot lend setup --broker <broker-url>`",
		"ask the user once for the URL, save it, and run the failed command again",
		"it is used once. Save it only if the user asks",
		"Skip `device-slot version`, `adb version`, and network checks on the happy path",
		"so the `lend_link` event stays one JSON line on stderr",
		"keep stdout/stderr unfiltered",
		"drops `borrow_connected`, `borrow_ended`, and error envelopes",
		"prefer headless `--hold` for ADB-only work",
		`device-slot --json borrow --ui`,
		`device-slot --json borrow --hold`,
		`"` + `event":"lend_link` + `"`,
		"**send the link 1:1**",
		"ONLY three items",
		"`web_url` Markdown link",
		"`caller_fingerprint`",
		"`offer_expires_at`",
		"only if the owner says the web link did not open",
		"`direct_url`",
		"`device-slot lend accept`",
		"mid-turn progress update, not completion",
		"background output cannot wake an idle turn",
		"in the same turn until connected or exited",
		"`borrow_connected`",
		"The owner does not need to reply after clicking Grant",
		"`data.adb_server_socket`",
		"`data.android_serial`",
		"`data.device_slot_lease`",
		"`data.expires_at`",
		"bind `DEVICE_SLOT_LEASE` to `data.device_slot_lease` in the release shell",
		`device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`,
		"Owner Cancel",
		"`device_code_expired`",
		"wait for the user to ask to reopen",
	} {
		if !strings.Contains(fastPath, want) {
			t.Errorf("Caller 5-step SOP lacks %q", want)
		}
	}
	for _, forbid := range []string{
		"**Preflight.**",
		"Fallbacks, in the same 1:1 message",
	} {
		if strings.Contains(fastPath, forbid) {
			t.Errorf("Caller fast path must not contain %q", forbid)
		}
	}
	webV2 := strings.Index(fastPath, "`web_url` Markdown link")
	rawV2 := strings.Index(fastPath, "only if the owner says the web link did not open")
	directV2 := strings.Index(fastPath, "`direct_url`")
	if webV2 < 0 || directV2 < 0 || rawV2 < 0 || !(webV2 < directV2 && directV2 < rawV2) {
		t.Errorf("borrow fast path must keep web_url first and gate direct_url strictly as a fallback when web_url fails to open")
	}

	// Follow Step 1 on a machine with no saved broker: the Step 2 snippet
	// fails naming the command Step 1 saves with, that command saves the
	// user's URL, and the same snippet then uses it.
	const wantBroker = "https://relay.example.com/slot"
	stateDir, home := shortCLIDir(t, "ds-hold-ex-"), shortCLIDir(t, "ds-hold-home-")
	dryArgs := append(playbookExample(t, "<!-- playbook-ui-example -->", "borrow", nil, nil), "--dry-run")
	if code, out, _ := runNativeCLI(t, stateDir, home, nil, dryArgs...); code != 2 ||
		!strings.Contains(out, `"next_action":"device-slot lend setup --broker <broker-url>"`) {
		t.Fatalf("Step 2 --ui snippet with no saved broker: code=%d out=%q", code, out)
	}
	saveArgs := playbookExample(t, "<!-- playbook-save-broker-example -->", "lend", map[string]string{
		"<broker-url>": wantBroker,
	}, nil)
	if code, out, errOut := runNativeCLI(t, stateDir, home, nil, saveArgs...); code != 0 {
		t.Fatalf("Step 1 save snippet failed: code=%d out=%q err=%q", code, out, errOut)
	}
	code, dryOut, dryErr := runNativeCLI(t, stateDir, home, nil, dryArgs...)
	if code != 0 || !strings.Contains(dryOut, `"hold":true`) || !strings.Contains(dryOut, `"ui":true`) ||
		!strings.Contains(dryOut, `"dry_run":true`) || !strings.Contains(dryOut, `"broker":"`+wantBroker+`"`) {
		t.Fatalf("Step 2 --ui snippet did not use the saved broker: code=%d out=%q err=%q", code, dryOut, dryErr)
	}

	// Verify Step 5's embedded borrow release command bound to the current
	// holder's lease id overrides any stale inherited DEVICE_SLOT_LEASE.
	const wantLease = "sl-current-holder"
	const releaseCmd = `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`
	if !strings.Contains(fastPath, "`"+releaseCmd+"`") {
		t.Fatalf("Step 5 lacks exact release command %q", releaseCmd)
	}
	boundReleaseScript := "DEVICE_SLOT_LEASE=" + sanitize.ShellWord(wantLease) + "\n" +
		strings.Replace(releaseCmd, "device-slot ", "device-slot --json ", 1) + "\n"
	relArgs := runShellExample(t, boundReleaseScript, "borrow", map[string]string{
		"DEVICE_SLOT_LEASE": "sl-older-session",
	})
	relDryArgs := append(append([]string(nil), relArgs...), "--dry-run")
	relCode, relOut, relErr := runNativeCLI(t, shortCLIDir(t, "ds-rel-ex-"), shortCLIDir(t, "ds-rel-home-"), map[string]string{
		"DEVICE_SLOT_LEASE": "sl-older-session",
	}, relDryArgs[1:]...)
	if relCode != 4 || !strings.Contains(relOut, wantLease) || strings.Contains(relOut, "sl-older-session") {
		t.Fatalf("Step 5 bound borrow release dry-run resolved wrong lease: code=%d out=%q err=%q", relCode, relOut, relErr)
	}

	guardrails := playbook[rulesIdx:]
	for _, want := range []string{
		"`adb logcat -d -t 200`",
		"`timeout 15s adb logcat --pid=\"$PID\"`",
		"`ADB_SERVER_SOCKET`",
		"`device-slot borrow exec --request <id> -- <cmd...>`",
		"`device_width`/`device_height`",
		"`adb kill-server`",
		"`adb connect`",
		"`adb root`",
		"`adb -H`/`-P`",
	} {
		if !strings.Contains(guardrails, want) {
			t.Errorf("Guardrails section lacks %q", want)
		}
	}

	troubleDoc := skill.References["troubleshooting.md"]
	for _, want := range []string{
		"Only when `borrow` or an in-lease `adb` command fails",
		"`device-slot version`",
		"`adb version`",
		"`error.hint`",
		"`error.next_action`",
		"`screen_capture_ended`",
		"`borrow_ended`",
		"emits `borrow_ended` on stderr only on abnormal termination",
	} {
		if !strings.Contains(troubleDoc, want) {
			t.Errorf("references/troubleshooting.md lacks %q", want)
		}
	}
	// Redundant manual error-code prose table is pruned now that every envelope
	// error carries actionable hint/next_action and commands.md auto-generates it.
	if strings.Contains(troubleDoc, "**Errors.**") {
		t.Errorf("references/troubleshooting.md should not duplicate the manual **Errors.** lookup table")
	}

	provDoc := skill.References["provider.md"]
	for _, want := range []string{
		"device-slot lend setup --broker",
		`lend offer --lease "$DEVICE_SLOT_LEASE" --rights interact`,
	} {
		if !strings.Contains(provDoc, want) {
			t.Errorf("references/provider.md lacks %q", want)
		}
	}
	for _, doc := range []string{skill.Doc, provDoc, troubleDoc, skill.References["local-slots.md"]} {
		if strings.Contains(doc, "provider serve") || strings.Contains(doc, "provider setup") || strings.Contains(doc, "auth login") {
			t.Errorf("skill bundle must not document retired Pool commands")
		}
	}
}

// TestCallerPlaybookTwoLinkTableAndScreenUI verifies D6 and F12 in SKILL.md:
// the 3-row "two links, two people" table and Rules copy, minimum-privilege
// preview rights, view/interact readiness without data.adb_server_socket,
// and runnable view / info / screen ui (--socket + --lease + --no-open) examples.
func TestCallerPlaybookTwoLinkTableAndScreenUI(t *testing.T) {
	playbook := skill.Doc[strings.Index(skill.Doc, "## Caller SOP"):strings.Index(skill.Doc, "## Disclosed references")]
	rulesIdx := strings.Index(playbook, "### Guardrails")
	if rulesIdx < 0 {
		t.Fatal("missing ### Guardrails section")
	}
	fastPath := playbook[:rulesIdx]
	rulesSec := playbook[rulesIdx:]

	// Parse the 3-row link table in Step 3.
	tableAnchor := strings.Index(fastPath, "**Two links, two people.**")
	if tableAnchor < 0 {
		t.Fatal("Remote Caller fast path lacks the **Two links, two people.** table")
	}
	var tableLines []string
	for _, line := range strings.Split(fastPath[tableAnchor:], "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "|") {
			tableLines = append(tableLines, trimmed)
		} else if len(tableLines) > 0 {
			break
		}
	}
	if len(tableLines) != 5 {
		t.Fatalf("expected header + separator + 3 link rows (5 lines), got %d:\n%s", len(tableLines), strings.Join(tableLines, "\n"))
	}
	splitRow := func(row string) []string {
		raw := strings.Split(strings.Trim(row, "|"), "|")
		out := make([]string, len(raw))
		for i, c := range raw {
			out[i] = strings.TrimSpace(c)
		}
		return out
	}
	rows := [][]string{splitRow(tableLines[2]), splitRow(tableLines[3]), splitRow(tableLines[4])}
	for i, cols := range rows {
		if len(cols) != 3 {
			t.Fatalf("table row %d has %d columns, want 3: %q", i, len(cols), cols)
		}
	}

	// Row 1: web_url -> phone owner, 1:1 private chat; Caller must not click owner launch button.
	if !strings.Contains(rows[0][0], "`lend_link.web_url`") || !strings.Contains(rows[0][0], "https://.../open#...") {
		t.Errorf("row 1 link = %q, want lend_link.web_url", rows[0][0])
	}
	if !strings.Contains(rows[0][1], "Phone owner") || !strings.Contains(rows[0][1], "1:1") {
		t.Errorf("row 1 recipient = %q, want Phone owner 1:1", rows[0][1])
	}
	for _, want := range []string{"must NOT click the owner launch button", "native host connection", "passive page"} {
		if !strings.Contains(rows[0][2], want) {
			t.Errorf("row 1 rule lacks %q: %q", want, rows[0][2])
		}
	}

	// Row 2: direct_url -> phone owner fallback.
	if !strings.Contains(rows[1][0], "`lend_link.direct_url`") || !strings.Contains(rows[1][0], "device-slot://lend?") {
		t.Errorf("row 2 link = %q, want lend_link.direct_url", rows[1][0])
	}
	if !strings.Contains(rows[1][1], "Phone owner") {
		t.Errorf("row 2 recipient = %q, want Phone owner", rows[1][1])
	}
	if !strings.Contains(rows[1][2], "did not launch the native app") {
		t.Errorf("row 2 rule lacks native-launch fallback condition: %q", rows[1][2])
	}

	// Row 3: screen ui -> Caller ONLY, own browser on the same machine.
	if !strings.Contains(rows[2][0], "`screen ui`") || !strings.Contains(rows[2][0], "http://127.0.0.1:<port>/#boot=") {
		t.Errorf("row 3 link = %q, want screen ui loopback URL", rows[2][0])
	}
	if !strings.Contains(rows[2][1], "Caller ONLY") || !strings.Contains(rows[2][1], "same machine") {
		t.Errorf("row 3 recipient = %q, want Caller ONLY on the same machine", rows[2][1])
	}
	for _, want := range []string{"Single-use loopback", "never share", "remote executor", "127.0.0.1"} {
		if !strings.Contains(rows[2][2], want) {
			t.Errorf("row 3 rule lacks %q: %q", want, rows[2][2])
		}
	}

	// Guardrails section reiterates the two-link boundary.
	for _, want := range []string{
		"**Two links, two people.**",
		"`lend_link.web_url`",
		"`lend_link.direct_url`",
		"phone owner",
		"`screen ui`",
		"Caller ONLY",
		"127.0.0.1",
		"remote executor",
	} {
		if !strings.Contains(rulesSec, want) {
			t.Errorf("Guardrails section lacks %q", want)
		}
	}

	// Minimum-privilege preview rights and F12 view/interact readiness rule.
	for _, want := range []string{
		"`--rights view`",
		"`--rights interact`",
		"`--rights debug`",
		"`--rights info`",
		"no screen UI",
		"Under `view` or `interact`, readiness uses `data.device_slot_screen_socket`",
		"does NOT require `data.adb_server_socket`",
		"omit `--no-open`",
	} {
		if !strings.Contains(fastPath, want) {
			t.Errorf("Caller fast path lacks %q", want)
		}
	}

	// Rendered view example executes cleanly through sh and borrow --dry-run.
	const wantBroker = "https://relay.example.com/slot"
	stateDir := shortCLIDir(t, "ds-view-ex-")
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion, Brokers: []string{wantBroker}}); err != nil {
		t.Fatal(err)
	}
	viewDry := append(playbookExample(t, "<!-- playbook-view-example -->", "borrow", nil, nil), "--dry-run")
	code, out, errOut := runNativeCLI(t, stateDir, shortCLIDir(t, "ds-view-home-"), nil, viewDry...)
	if code != 0 || !strings.Contains(out, `"rights":"view"`) || !strings.Contains(out, `"hold":true`) ||
		!strings.Contains(out, `"ui":true`) || !strings.Contains(out, `"dry_run":true`) || !strings.Contains(out, `"broker":"`+wantBroker+`"`) {
		t.Fatalf("playbook view example dry-run failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Rendered info example executes cleanly through sh and borrow --dry-run.
	infoArgs := playbookExample(t, "<!-- playbook-info-example -->", "borrow", map[string]string{
		"<ttl>": "5m",
	}, nil)
	infoDry := make([]string, 0, len(infoArgs)+1)
	inserted := false
	for _, a := range infoArgs[1:] {
		if a == "--" && !inserted {
			infoDry = append(infoDry, "--dry-run")
			inserted = true
		}
		infoDry = append(infoDry, a)
	}
	if !inserted {
		t.Fatalf("playbook info example lacks -- separator: %q", infoArgs)
	}
	// Inject a hermetic fake adb binary on PATH so --dry-run does not depend on
	// host PATH having stock adb installed.
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "adb"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runNativeCLI(t, stateDir, shortCLIDir(t, "ds-info-home-"), map[string]string{
		"PATH": fakeBin,
	}, infoDry...)
	if code != 0 || !strings.Contains(out, `"rights":"info"`) || !strings.Contains(out, `"dry_run":true`) ||
		!strings.Contains(out, `"broker":"`+wantBroker+`"`) {
		t.Fatalf("playbook info example dry-run failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Rendered screen ui example passes both --socket and --lease (plus --no-open)
	// and passes screen ui --dry-run.
	const (
		wantSock  = "/tmp/ds-brw-example/leases/sl-example1/screen.sock"
		wantLease = "sl-example1"
	)
	uiArgs := playbookExample(t, "<!-- playbook-screen-ui-example -->", "screen", nil, map[string]string{
		"DEVICE_SLOT_SCREEN_SOCKET": wantSock,
		"DEVICE_SLOT_LEASE":         wantLease,
	})
	wantUIArgs := []string{"--json", "screen", "ui", "--socket", wantSock, "--lease", wantLease, "--no-open"}
	if strings.Join(uiArgs, "\x00") != strings.Join(wantUIArgs, "\x00") {
		t.Fatalf("playbook screen ui example argv = %q, want %q", uiArgs, wantUIArgs)
	}
	uiDry := append(append([]string(nil), uiArgs[1:]...), "--dry-run")
	code, out, errOut = runNativeCLI(t, shortCLIDir(t, "ds-ui-ex-"), shortCLIDir(t, "ds-ui-home-"), nil, uiDry...)
	if code != 0 || !strings.Contains(out, `"dry_run":true`) || !strings.Contains(out, `"socket":"`+wantSock+`"`) ||
		!strings.Contains(out, `"opened":false`) {
		t.Fatalf("playbook screen ui example dry-run failed: code=%d out=%q err=%q", code, out, errOut)
	}
}

// TestCallerPlaybookNamesRealErrorCodes verifies the shift-left contract that
// replaced the manual troubleshooting.md **Errors.** table: every closed
// envelope error code carries self-describing Hint and NextAction defaults and
// is published in the auto-generated references/commands.md table.
func TestCallerPlaybookNamesRealErrorCodes(t *testing.T) {
	cmdsDoc := skill.References["commands.md"]
	if cmdsDoc == "" {
		t.Fatal("references/commands.md is missing from embedded skill bundle")
	}
	codes := envelope.CodeMap()
	if len(codes) == 0 {
		t.Fatal("envelope.CodeMap() is empty")
	}
	for code, info := range codes {
		if strings.TrimSpace(info.Hint) == "" {
			t.Errorf("envelope code %q lacks default Hint", code)
		}
		if strings.TrimSpace(info.NextAction) == "" {
			t.Errorf("envelope code %q lacks default NextAction", code)
		}
		if !strings.Contains(cmdsDoc, "`"+string(code)+"`") {
			t.Errorf("references/commands.md does not document envelope code %q", code)
		}
	}
}

// playbookADB is a fake device behind the host: getprop, a logcat snapshot
// (-d), and an unbounded logcat stream that runs until the reader goes away.
type playbookADB struct {
	ln       net.Listener
	mu       sync.Mutex
	services []string
	streamed int
}

func startPlaybookADB(t *testing.T) *playbookADB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &playbookADB{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *playbookADB) dialer() func(ctx context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", f.ln.Addr().String())
	}
}

func (f *playbookADB) handle(c net.Conn) {
	defer c.Close()
	for {
		req, err := adbproto.ReadMessage(c)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.services = append(f.services, req)
		f.mu.Unlock()
		switch {
		case strings.HasPrefix(req, "host:tport:serial:"):
			_ = adbproto.WriteOKAYTransport(c, 1)
		case strings.HasPrefix(req, "host:transport:"):
			_ = adbproto.WriteOKAY(c)
		case req == "host:features" || (strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features")):
			_ = adbproto.WriteOKAYData(c, "cmd,stat_v2,abb_exec")
			return
		case req == "reverse:list-forward":
			_ = adbproto.WriteOKAY(c)
			_ = adbproto.WriteMessage(c, "")
			return
		case strings.HasPrefix(req, "shell:") && strings.Contains(req, "getprop ro.product.model"):
			_ = adbproto.WriteOKAY(c)
			_, _ = io.WriteString(c, "Pixel_Playbook\n")
			return
		case strings.HasPrefix(req, "shell:") && strings.Contains(req, "logcat") && strings.Contains(req, "-d"):
			_ = adbproto.WriteOKAY(c)
			_, _ = io.WriteString(c, "12-07 10:00:00.000  1234  1234 I PlaybookApp: started\n12-07 10:00:00.100  1234  1234 I PlaybookApp: ready\n")
			return
		case strings.HasPrefix(req, "shell:") && strings.Contains(req, "logcat"):
			_ = adbproto.WriteOKAY(c)
			for i := 0; ; i++ {
				if _, err := fmt.Fprintf(c, "12-07 10:00:%02d.000  1234  1234 I PlaybookApp: tick %d\n", i%60, i); err != nil {
					return
				}
				f.mu.Lock()
				f.streamed++
				f.mu.Unlock()
				time.Sleep(50 * time.Millisecond)
			}
		default:
			_ = adbproto.WriteFAIL(c, "unsupported service: "+req)
			return
		}
	}
}

// TestBorrowPlaybookRunsEndToEnd runs the primary click-to-lend Caller playbook
// example (`<!-- playbook-example -->`) from SKILL.md end-to-end against a
// loopback broker, a fake physical Android phone behind `lend accept --gui`,
// and the stock adb client.
func TestBorrowPlaybookRunsEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("adb"); err != nil {
		t.Skip("stock adb client not on PATH")
	}
	hostState, hostHome := shortCLIDir(t, "ds-bpb-host-"), shortCLIDir(t, "ds-bpb-hhome-")
	callerState, callerHome := shortCLIDir(t, "ds-bpb-call-"), shortCLIDir(t, "ds-bpb-chome-")
	dev := startPlaybookADB(t)
	_, adbPort, err := net.SplitHostPort(dev.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, brokerURL := startFakeCLILendBroker(t)
	if _, err := lend.SaveConfig(hostState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := lend.SaveConfig(callerState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
		t.Fatal(err)
	}
	example := playbookExample(t, "<!-- playbook-example -->", "borrow", map[string]string{
		"<ttl>": "5m",
	}, nil)

	errR, errW := io.Pipe()
	var callerOut bytes.Buffer
	callerDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		env := map[string]string{
			"DEVICE_SLOT_STATE_DIR": callerState,
			"HOME":                  callerHome,
			"PATH":                  os.Getenv("PATH"),
		}
		callerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    example,
			Getenv:  func(k string) string { return env[k] },
			Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callerHome} },
			Home:    callerHome,
			Cwd:     callerHome,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &callerOut, Err: errW},
		})
	}()

	var noticeLine string
	var restStderr []string
	restDone := make(chan struct{})
	sc := bufio.NewScanner(errR)
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"event":"lend_link"`) {
			noticeLine = sc.Text()
			break
		}
	}
	go func() {
		defer close(restDone)
		for sc.Scan() {
			restStderr = append(restStderr, sc.Text())
		}
	}()
	var linkEvt struct {
		Event             string `json:"event"`
		WebURL            string `json:"web_url"`
		DirectURL         string `json:"direct_url"`
		CallerFingerprint string `json:"caller_fingerprint"`
		RID               string `json:"rid"`
		OfferExpiresAt    string `json:"offer_expires_at"`
	}
	if err := json.Unmarshal([]byte(noticeLine), &linkEvt); err != nil || linkEvt.Event != "lend_link" ||
		linkEvt.WebURL == "" || !strings.HasPrefix(linkEvt.DirectURL, "device-slot://lend?v=2&") ||
		linkEvt.CallerFingerprint == "" || linkEvt.OfferExpiresAt == "" {
		t.Fatalf("unexpected lend_link event (%v): %q", err, noticeLine)
	}

	// Host accepts via `lend accept --gui`, checks fingerprint matches chat, grants USB-PB-1.
	hostMac := newFakeGUIMacTools()
	dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"USB-PB-1": {Serial: "USB-PB-1", State: "device", Props: map[string]string{"model": "Pixel_Playbook", "transport_id": "1"}},
	}}
	hostDone := make(chan int, 1)
	go func() {
		hostEnv := map[string]string{
			"DEVICE_SLOT_STATE_DIR": hostState,
			"DEVICE_SLOT_ADB_PORT":  adbPort,
			"HOME":                  hostHome,
		}
		hostDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return hostEnv[k] },
			Environ: func() []string { return nil },
			Home:    hostHome,
			Cwd:     hostHome,
			ADB:     dynADB,
			Mac:     hostMac,
			Streams: envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()

	var launchURL string
	select {
	case launchURL = <-hostMac.openedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for lend page open")
	}
	browser := &http.Client{Timeout: 5 * time.Second}
	origin, tok := guiExchangeBoot(t, browser, launchURL)
	snap := guiWaitPending(t, browser, origin, tok)
	if snap.CallerFingerprint != linkEvt.CallerFingerprint {
		t.Fatalf("page fingerprint %q != chat fingerprint %q", snap.CallerFingerprint, linkEvt.CallerFingerprint)
	}
	if len(snap.Devices) != 1 || snap.Devices[0].SelectionToken == "" {
		t.Fatalf("unexpected picker devices: %+v", snap.Devices)
	}
	if stCode, _ := guiPostJSON(t, browser, origin, tok, "/api/grant",
		`{"serial":"USB-PB-1","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":300,"keep_awake":false}`); stCode != 200 {
		t.Fatalf("POST /api/grant status = %d, want 200", stCode)
	}

	select {
	case code := <-callerDone:
		<-restDone
		if code != 0 || !strings.Contains(callerOut.String(), "Pixel_Playbook") || !strings.Contains(callerOut.String(), "PlaybookApp: ready") {
			t.Fatalf("borrow playbook example: exit=%d stdout=%q", code, callerOut.String())
		}
		for _, line := range restStderr {
			if strings.Contains(line, `"event":"borrow_ended"`) {
				t.Fatalf("confirmed normal command-mode borrow must not emit borrow_ended, got stderr: %q", line)
			}
		}
	case <-time.After(30 * time.Second):
		t.Fatal("borrow playbook example timed out")
	}
	select {
	case hcode := <-hostDone:
		if hcode != 0 {
			t.Fatalf("lend accept --gui exit = %d, want 0", hcode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lend accept --gui did not exit after caller release")
	}
}

func TestBorrowUIPlaybookOpensWaitingPreviewBeforeGrantAndTransitionsLive(t *testing.T) {
	hostState, hostHome := shortCLIDir(t, "ds-uipb-host-"), shortCLIDir(t, "ds-uipb-hhome-")
	callerState, callerHome := shortCLIDir(t, "ds-uipb-call-"), shortCLIDir(t, "ds-uipb-chome-")
	dev := startPlaybookADB(t)
	_, adbPort, err := net.SplitHostPort(dev.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, brokerURL := startFakeCLILendBroker(t)
	if _, err := lend.SaveConfig(hostState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportRelay,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := lend.SaveConfig(callerState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}}); err != nil {
		t.Fatal(err)
	}
	uiExample := playbookExample(t, "<!-- playbook-ui-example -->", "borrow", nil, nil)

	callerMac := newFakeGUIMacTools()
	errR, errW := io.Pipe()
	outR, outW := io.Pipe()
	callerDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		defer outW.Close()
		env := map[string]string{
			"DEVICE_SLOT_STATE_DIR": callerState,
			"HOME":                  callerHome,
			"PATH":                  os.Getenv("PATH"),
		}
		callerDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    uiExample,
			Getenv:  func(k string) string { return env[k] },
			Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callerHome} },
			Home:    callerHome,
			Cwd:     callerHome,
			Mac:     callerMac,
			Streams: envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW},
		})
	}()

	// Step 1 & 2: Preview UI opens BEFORE Grant, and lend_link arrives on stderr.
	var callerUIURL string
	select {
	case callerUIURL = <-callerMac.openedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for borrow --ui to open caller preview page before Grant")
	}

	var noticeLine string
	errSc := bufio.NewScanner(errR)
	for errSc.Scan() {
		if strings.Contains(errSc.Text(), `"event":"lend_link"`) {
			noticeLine = errSc.Text()
			break
		}
	}
	go func() {
		for errSc.Scan() {
		}
	}()

	var linkEvt struct {
		Event             string `json:"event"`
		WebURL            string `json:"web_url"`
		DirectURL         string `json:"direct_url"`
		CallerFingerprint string `json:"caller_fingerprint"`
		OfferExpiresAt    string `json:"offer_expires_at"`
		ScreenUIOrigin    string `json:"screen_ui_origin"`
		ScreenUIOpened    *bool  `json:"screen_ui_opened"`
	}
	if err := json.Unmarshal([]byte(noticeLine), &linkEvt); err != nil ||
		linkEvt.WebURL == "" || linkEvt.ScreenUIOrigin == "" ||
		linkEvt.ScreenUIOpened == nil || !*linkEvt.ScreenUIOpened {
		t.Fatalf("unexpected borrow --ui lend_link (%v): %q", err, noticeLine)
	}

	// Verify the caller preview page exchanges #boot= and reports waiting_for_provider BEFORE Grant.
	browser := &http.Client{Timeout: 5 * time.Second}
	uiOrigin, uiHash, found := strings.Cut(callerUIURL, "/#boot=")
	if !found || uiOrigin != linkEvt.ScreenUIOrigin {
		t.Fatalf("callerUIURL = %q, want %s/#boot=...", callerUIURL, linkEvt.ScreenUIOrigin)
	}
	sessReq, _ := http.NewRequest(http.MethodPost, uiOrigin+"/api/session", strings.NewReader(`{"boot":"`+uiHash+`"}`))
	sessReq.Header.Set("Content-Type", "application/json")
	sessReq.Header.Set("Origin", uiOrigin)
	sessReq.Header.Set("Sec-Fetch-Site", "same-origin")
	sessResp, err := browser.Do(sessReq)
	if err != nil {
		t.Fatalf("POST /api/session: %v", err)
	}
	var sessBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(sessResp.Body).Decode(&sessBody)
	_ = sessResp.Body.Close()
	if sessResp.StatusCode != 200 || sessBody.Token == "" {
		t.Fatalf("session exchange status=%d token=%q", sessResp.StatusCode, sessBody.Token)
	}

	readUIState := func() (pendingStage, pendingFP, leaseID string, canRelease bool) {
		req, _ := http.NewRequest(http.MethodGet, uiOrigin+"/api/state", nil)
		req.Header.Set("X-Device-Slot-Token", sessBody.Token)
		resp, derr := browser.Do(req)
		if derr != nil {
			t.Fatalf("GET /api/state: %v", derr)
		}
		defer resp.Body.Close()
		var st struct {
			Pending *struct {
				Stage             string `json:"stage"`
				CallerFingerprint string `json:"caller_fingerprint"`
			} `json:"pending"`
			Lease *struct {
				LeaseID string `json:"lease_id"`
				Release bool   `json:"release"`
			} `json:"lease"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatalf("decode /api/state: %v", err)
		}
		if st.Pending != nil {
			pendingStage = st.Pending.Stage
			pendingFP = st.Pending.CallerFingerprint
		}
		if st.Lease != nil {
			leaseID = st.Lease.LeaseID
			canRelease = st.Lease.Release
		}
		return
	}
	pStage, pFP, preLease, _ := readUIState()
	if pStage != "waiting_for_provider" || pFP != linkEvt.CallerFingerprint || preLease != "" {
		t.Fatalf("pre-Grant UI state: stage=%q fp=%q lease=%q", pStage, pFP, preLease)
	}

	// Step 3: Provider opens link and clicks Grant.
	hostMac := newFakeGUIMacTools()
	dynADB := &dynamicFakeADB{devices: map[string]adb.DeviceInfo{
		"USB-PB-UI": {Serial: "USB-PB-UI", State: "device", Props: map[string]string{"model": "Pixel_UI", "transport_id": "1"}},
	}}
	hostDone := make(chan int, 1)
	go func() {
		hostEnv := map[string]string{
			"DEVICE_SLOT_STATE_DIR": hostState,
			"DEVICE_SLOT_ADB_PORT":  adbPort,
			"HOME":                  hostHome,
		}
		hostDone <- cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept", "--gui"},
			Getenv:  func(k string) string { return hostEnv[k] },
			Environ: func() []string { return nil },
			Home:    hostHome,
			Cwd:     hostHome,
			ADB:     dynADB,
			Mac:     hostMac,
			Streams: envelope.Streams{In: strings.NewReader(linkEvt.DirectURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()

	var hostLaunchURL string
	select {
	case hostLaunchURL = <-hostMac.openedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for provider lend page")
	}
	hOrigin, hTok := guiExchangeBoot(t, browser, hostLaunchURL)
	hSnap := guiWaitPending(t, browser, hOrigin, hTok)
	if stCode, _ := guiPostJSON(t, browser, hOrigin, hTok, "/api/grant",
		`{"serial":"USB-PB-UI","selection_token":"`+hSnap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":300,"keep_awake":false}`); stCode != 200 {
		t.Fatalf("POST /api/grant status = %d, want 200", stCode)
	}

	// stdout emits one ready JSON envelope on the same process, and preview UI transitions to active lease.
	outSc := bufio.NewScanner(outR)
	if !outSc.Scan() {
		t.Fatal("borrow --ui stdout closed without ready JSON envelope")
	}
	var readyEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			ADBServerSocket        string `json:"adb_server_socket"`
			DeviceSlotScreenSocket string `json:"device_slot_screen_socket"`
			AndroidSerial          string `json:"android_serial"`
			DeviceSlotLease        string `json:"device_slot_lease"`
			ScreenUIOrigin         string `json:"screen_ui_origin"`
		} `json:"data"`
	}
	if err := json.Unmarshal(outSc.Bytes(), &readyEnv); err != nil || !readyEnv.OK ||
		readyEnv.Data.ADBServerSocket == "" || readyEnv.Data.DeviceSlotScreenSocket == "" ||
		readyEnv.Data.DeviceSlotLease == "" || readyEnv.Data.ScreenUIOrigin != uiOrigin {
		t.Fatalf("unexpected borrow --ui ready stdout (%v): %s", err, outSc.Text())
	}

	postStage, _, postLease, canRelease := readUIState()
	if postStage != "" || postLease != readyEnv.Data.DeviceSlotLease || !canRelease {
		t.Fatalf("post-Grant UI state: pending=%q lease=%q release=%v", postStage, postLease, canRelease)
	}

	// Releasing from the preview UI button tears down both borrow --ui and host cleanly.
	relReq, _ := http.NewRequest(http.MethodPost, uiOrigin+"/api/release", strings.NewReader(`{}`))
	relReq.Header.Set("Content-Type", "application/json")
	relReq.Header.Set("Origin", uiOrigin)
	relReq.Header.Set("Sec-Fetch-Site", "same-origin")
	relReq.Header.Set("X-Device-Slot-Token", sessBody.Token)
	relResp, err := browser.Do(relReq)
	if err != nil {
		t.Fatalf("POST /api/release: %v", err)
	}
	_ = relResp.Body.Close()
	if relResp.StatusCode != 200 {
		t.Fatalf("POST /api/release status = %d, want 200", relResp.StatusCode)
	}

	select {
	case code := <-callerDone:
		if code != 0 {
			t.Fatalf("borrow --ui exit = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("borrow --ui did not exit after preview UI release")
	}
	select {
	case hcode := <-hostDone:
		if hcode != 0 {
			t.Fatalf("lend accept --gui exit = %d, want 0", hcode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lend accept --gui did not exit after preview UI release")
	}
}
