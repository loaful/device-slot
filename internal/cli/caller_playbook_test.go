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
	"net/http/httptest"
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
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/provider"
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
// the 5-step Remote Caller fast path right after it, verifies host dry-run
// probes and happy-path preflights are forbidden/deferred, checks clean
// web_url-only first-message guidance, bounded logcat and borrow release rules,
// and ensures the v1 Pool mode and Host quickstart sections remain accurate.
func TestSkillRoutesRolesFirst(t *testing.T) {
	var heads []string
	for _, line := range strings.Split(skill.Doc, "\n") {
		if h, ok := strings.CutPrefix(line, "## "); ok {
			heads = append(heads, h)
		}
	}
	if len(heads) < 2 || heads[0] != "Which role are you?" || heads[1] != "Remote Caller playbook (cloud executor agent)" {
		t.Fatalf("SKILL.md must open with the role router and then the Remote Caller playbook: %q", heads)
	}
	router := skill.Doc[strings.Index(skill.Doc, "## Which role are you?"):strings.Index(skill.Doc, "## Remote Caller playbook")]
	for _, want := range []string{
		"**Remote Caller**",
		"**Local agent**",
		"**Device-host helper**",
		"never clicks Grant, approves, denies, or confirms on the owner's behalf",
		"`lease`",
		"`lend setup` (including `--dry-run`)",
		"`lend accept`",
		"`provider setup` (including `--dry-run`)",
		"`provider serve`",
		"`provider status`",
		"`provider url-handler install`",
		"never scan local host config files to guess a broker URL",
	} {
		if !strings.Contains(router, want) {
			t.Errorf("role router lacks %q", want)
		}
	}

	playbook := skill.Doc[strings.Index(skill.Doc, "## Remote Caller playbook"):strings.Index(skill.Doc, "## Local iOS")]
	rulesIdx := strings.Index(playbook, "### Rules")
	troubleIdx := strings.Index(playbook, "### Troubleshooting and errors")
	poolIdx := strings.Index(playbook, "### Pool mode Caller playbook")
	if rulesIdx < 0 || troubleIdx < 0 || poolIdx < 0 || !(rulesIdx < troubleIdx && troubleIdx < poolIdx) {
		t.Fatalf("Remote Caller playbook must order fast path -> ### Rules -> ### Troubleshooting and errors -> ### Pool mode Caller playbook (rules=%d trouble=%d pool=%d)",
			rulesIdx, troubleIdx, poolIdx)
	}

	fastPath := playbook[:rulesIdx]
	var stepNums []string
	for _, line := range strings.Split(fastPath, "\n") {
		if m := regexp.MustCompile(`^([1-9][0-9]*)\. `).FindStringSubmatch(line); m != nil {
			stepNums = append(stepNums, m[1])
		}
	}
	if strings.Join(stepNums, ",") != "1,2,3,4,5" {
		t.Fatalf("Remote Caller fast path must have exactly 5 numbered steps (1..5), got %q", stepNums)
	}
	for _, want := range []string{
		"$DEVICE_SLOT_BROKER",
		"ask the user once immediately",
		"bind the chosen URL to `DEVICE_SLOT_BROKER` in the same shell invocation",
		"Skip `device-slot version`, `adb version`, and network checks on the happy path",
		"so the `lend_link` event stays one JSON line on stderr",
		`device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --hold`,
		`"` + `event":"lend_link` + `"`,
		"**Send the link 1:1**",
		"Include ONLY three items in the first message",
		"`web_url` Markdown link",
		"`caller_fingerprint`",
		"`offer_expires_at`",
		"only if the owner says the web link did not open",
		"`direct_url`",
		"`device-slot lend accept`",
		"the owner does not need to reply after clicking Grant",
		"`data.adb_server_socket`",
		"`data.android_serial`",
		"`data.device_slot_lease`",
		"`data.expires_at`",
		"bind `DEVICE_SLOT_LEASE` to this holder's `data.device_slot_lease` in the release shell",
		`device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`,
		"Owner Cancel",
		"`device_code_expired`",
		"wait for the user to ask to reopen",
	} {
		if !strings.Contains(fastPath, want) {
			t.Errorf("Remote Caller 5-step fast path lacks %q", want)
		}
	}
	for _, forbid := range []string{
		"**Preflight.**",
		"Fallbacks, in the same 1:1 message",
	} {
		if strings.Contains(fastPath, forbid) {
			t.Errorf("Remote Caller fast path must not contain %q", forbid)
		}
	}
	webV2 := strings.Index(fastPath, "`web_url` Markdown link")
	rawV2 := strings.Index(fastPath, "only if the owner says the web link did not open")
	directV2 := strings.Index(fastPath, "`direct_url`")
	if webV2 < 0 || directV2 < 0 || rawV2 < 0 || !(webV2 < directV2 && directV2 < rawV2) {
		t.Errorf("borrow fast path must keep web_url first and gate direct_url strictly as a fallback when web_url fails to open")
	}

	// Verify the Step 2 --hold snippet executes cleanly through sh, honors a
	// current-turn broker URL bound in the same shell over a conflicting
	// inherited DEVICE_SLOT_BROKER, and passes borrow --hold --dry-run.
	holdIdx := strings.Index(fastPath, "```sh\n")
	if holdIdx < 0 {
		t.Fatal("Remote Caller fast path lacks the --hold ```sh snippet")
	}
	holdRest := fastPath[holdIdx+len("```sh\n"):]
	holdEnd := strings.Index(holdRest, "```")
	if holdEnd < 0 {
		t.Fatal("Remote Caller --hold ```sh snippet is not closed")
	}
	if strings.Contains(fastPath[:holdIdx], "<!-- playbook-example -->") {
		t.Fatal("expected --hold snippet before <!-- playbook-example --> in Step 2")
	}
	const wantBroker = "https://turn-selected.example.com/slot"
	boundHoldScript := "DEVICE_SLOT_BROKER=" + sanitize.ShellWord(wantBroker) + "\n" + holdRest[:holdEnd]
	holdArgs := runShellExample(t, boundHoldScript, "borrow", map[string]string{
		"DEVICE_SLOT_BROKER": "https://stale-inherited.example.invalid/slot",
	})
	dryArgs := append(append([]string(nil), holdArgs...), "--dry-run")
	code, dryOut, dryErr := runNativeCLI(t, shortCLIDir(t, "ds-hold-ex-"), shortCLIDir(t, "ds-hold-home-"), map[string]string{
		"DEVICE_SLOT_BROKER": "https://stale-inherited.example.invalid/slot",
	}, dryArgs[1:]...)
	if code != 0 || !strings.Contains(dryOut, `"hold":true`) || !strings.Contains(dryOut, `"dry_run":true`) ||
		!strings.Contains(dryOut, `"broker":"`+wantBroker+`"`) {
		t.Fatalf("Step 2 --hold snippet failed dry-run or picked wrong broker: code=%d out=%q err=%q", code, dryOut, dryErr)
	}

	// Verify Step 4's embedded borrow release command bound to the current
	// holder's lease id overrides any stale inherited DEVICE_SLOT_LEASE.
	const wantLease = "sl-current-holder"
	const releaseCmd = `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`
	if !strings.Contains(fastPath, "`"+releaseCmd+"`") {
		t.Fatalf("Step 4 lacks exact release command %q", releaseCmd)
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
		t.Fatalf("Step 4 bound borrow release dry-run resolved wrong lease: code=%d out=%q err=%q", relCode, relOut, relErr)
	}

	rulesAndTrouble := playbook[rulesIdx:poolIdx]
	for _, want := range []string{
		"`adb logcat -d -t 200`",
		"`timeout 15s adb logcat --pid=\"$PID\"`",
		"`ADB_SERVER_SOCKET`",
		"`adb kill-server`",
		"`adb connect`",
		"`adb root`",
		"`adb -H`/`-P`",
		"Only when `borrow` or an in-lease `adb` command fails",
		"`device-slot version`",
		"`adb version`",
		"`INSTALL_FAILED_USER_RESTRICTED`",
		"`borrow_ended`",
		"emits `borrow_ended` on stderr only on abnormal termination",
	} {
		if !strings.Contains(rulesAndTrouble, want) {
			t.Errorf("Rules/Troubleshooting section lacks %q", want)
		}
	}

	poolSec := playbook[poolIdx:]
	webV1, rawV1 := strings.Index(poolSec, "`approve_web_url` as a Markdown link"), strings.Index(poolSec, "Fallbacks, in the same message: the `approve_url`")
	if webV1 < 0 || rawV1 < 0 || webV1 > rawV1 {
		t.Errorf("v1 Pool mode playbook must keep approve_web_url first and approve_url as fallback")
	}
	hostStart := strings.Index(skill.Doc, "## Host quickstart")
	hostEnd := strings.Index(skill.Doc, "## Version and upgrade")
	if hostStart < 0 || hostEnd < 0 || hostEnd <= hostStart {
		t.Fatal("SKILL.md missing Host quickstart section")
	}
	hostSec := skill.Doc[hostStart:hostEnd]
	lendIdx := strings.Index(hostSec, "device-slot lend setup --broker")
	provIdx := strings.Index(hostSec, "device-slot provider setup --broker")
	if lendIdx < 0 || provIdx < 0 || lendIdx > provIdx {
		t.Errorf("Host quickstart must route humans to lend setup before Pool mode provider setup")
	}
}

// TestCallerPlaybookNamesRealErrorCodes keeps the playbook's error branches
// in step with the envelope's closed code table: every backticked name at the
// head of an Errors entry must be a code.
func TestCallerPlaybookNamesRealErrorCodes(t *testing.T) {
	start := strings.Index(skill.Doc, "**Errors.**")
	if start < 0 {
		t.Fatal("SKILL.md playbook has no **Errors.** step")
	}
	codes := envelope.CodeMap()
	named := 0
	for _, line := range strings.Split(skill.Doc[start:], "\n")[1:] {
		entry, isEntry := strings.CutPrefix(strings.TrimSpace(line), "- ")
		if !isEntry {
			break
		}
		head, _, found := strings.Cut(entry, ":")
		if !found {
			t.Fatalf("Errors entry without a ':' after its codes: %q", line)
		}
		names := regexp.MustCompile("`([^`]*)`").FindAllStringSubmatch(head, -1)
		if len(names) == 0 {
			t.Errorf("playbook Errors entry names no backticked code: %q", line)
		}
		for _, m := range names {
			if _, ok := codes[envelope.Code(m[1])]; !ok {
				t.Errorf("playbook Errors entry names %q, which is not an envelope error code", m[1])
			}
			named++
		}
	}
	if named < 8 {
		t.Fatalf("playbook Errors step names only %d codes", named)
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

type playbookRun struct {
	notice    string
	noticeObj cli.DeviceCodeNotice
	approve   string
	exitCode  int
	stdout    string
	duration  time.Duration
	leasedMid bool
	// leasedStreaming: the slot was leased while the device was streaming.
	leasedStreaming bool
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
		Version: lend.ConfigVersion,
		Brokers: []string{brokerURL},
	}); err != nil {
		t.Fatal(err)
	}

	example := playbookExample(t, "<!-- playbook-example -->", "borrow", map[string]string{
		"<ttl>": "5m",
	}, map[string]string{
		"DEVICE_SLOT_BROKER": brokerURL,
	})

	errR, errW := io.Pipe()
	var callerOut bytes.Buffer
	callerDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		env := map[string]string{
			"DEVICE_SLOT_STATE_DIR": callerState,
			"HOME":                  callerHome,
			"PATH":                  os.Getenv("PATH"),
			"DEVICE_SLOT_BROKER":    brokerURL,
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

// TestCallerPlaybookRunsEndToEnd runs the SKILL.md v1 Pool mode Caller playbook
// (`<!-- v1-playbook-example -->`) on hermetic fixtures: a host state root and
// a caller state root, a real broker on loopback, a host daemon over a fake
// device, and the stock adb client. With DEVICE_SLOT_PLAYBOOK_TRANSCRIPT set it
// writes the transcript there.
func TestCallerPlaybookRunsEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("adb"); err != nil {
		t.Skip("stock adb client not on PATH")
	}
	hostState, hostHome := shortCLIDir(t, "ds-pb-host-"), shortCLIDir(t, "ds-pb-hhome-")
	callerState, callerHome := shortCLIDir(t, "ds-pb-call-"), shortCLIDir(t, "ds-pb-chome-")
	dev := startPlaybookADB(t)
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

	// Host quickstart: setup, enroll, serve, share.
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "setup", "--broker", brokerURL, "--executor", "cloud-ci", "--slot", "SER1"); code != 0 {
		t.Fatalf("provider setup: %s", out)
	}
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:         hostState,
		HostID:           "devbox-01",
		BrokerURL:        brokerURL,
		DialUpstream:     dev.dialer(),
		Slots:            []provider.HostSlot{{Serial: "SER1", Platform: "android", Kind: "physical", Online: true}},
		ReconnectBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := daemon.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatal(err)
	}
	// A 5m cap, below the 10m a card suggests by default: the example must
	// take its TTL from the card.
	enrollArgs := []string{"provider", "enroll", "cloud-ci", "--trust", "shared_uid", "--slots", "SER1", "--max-ttl", "5m", "--acknowledge-shared-uid", "--confirm", "cloud-ci"}
	if code, out, _ := runNativeCLI(t, hostState, hostHome, nil, enrollArgs...); code != 0 {
		t.Fatalf("provider enroll: %s", out)
	}
	code, shareRaw, _ := runNativeCLI(t, hostState, hostHome, nil, "provider", "share")
	var card struct {
		Data struct {
			Ready    bool   `json:"ready"`
			Broker   string `json:"broker"`
			HostID   string `json:"host_id"`
			HostPub  string `json:"host_pub"`
			Slot     string `json:"slot"`
			Executor struct {
				Name      string `json:"name"`
				MaxTTLSec int    `json:"max_ttl_sec"`
			} `json:"executor"`
			ApprovalTTLSec int    `json:"approval_ttl_sec"`
			CallerExec     string `json:"caller_exec"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(shareRaw), &card); err != nil || code != 0 || !card.Data.Ready || card.Data.Executor.MaxTTLSec != 300 {
		t.Fatalf("share card not ready with a 300s cap: %d %s", code, shareRaw)
	}
	cardTTL := ""
	if fields := strings.Fields(card.Data.CallerExec); len(fields) > 1 {
		for i := range fields[:len(fields)-1] {
			if fields[i] == "--ttl" {
				cardTTL = fields[i+1]
			}
		}
	}
	if cardTTL != "5m" {
		t.Fatalf("card caller_exec --ttl = %q, want 5m: %s", cardTTL, card.Data.CallerExec)
	}

	// v1 Pool mode playbook example, with the card's values.
	example := playbookExample(t, "<!-- v1-playbook-example -->", "exec", map[string]string{
		"<host-id>":  card.Data.HostID,
		"<executor>": card.Data.Executor.Name,
		"<slot>":     card.Data.Slot,
		"<ttl>":      cardTTL,
	}, map[string]string{
		"DEVICE_SLOT_BROKER":   card.Data.Broker,
		"DEVICE_SLOT_HOST_PUB": card.Data.HostPub,
	})

	runCaller := func(args []string, consent string) playbookRun {
		t.Helper()
		var r playbookRun
		errR, errW := io.Pipe()
		var out bytes.Buffer
		done := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(done)
			defer errW.Close()
			env := map[string]string{"DEVICE_SLOT_STATE_DIR": callerState, "HOME": callerHome, "PATH": os.Getenv("PATH"),
				"DEVICE_SLOT_BROKER": card.Data.Broker, "DEVICE_SLOT_HOST_PUB": card.Data.HostPub}
			r.exitCode = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
				Argv0:   "device-slot",
				Args:    args,
				Getenv:  func(k string) string { return env[k] },
				Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + callerHome} },
				Home:    callerHome,
				Cwd:     callerHome,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: errW},
			})
		}()
		sc := bufio.NewScanner(errR)
		for sc.Scan() {
			if strings.Contains(sc.Text(), `"event":"approval_required"`) {
				r.notice = sc.Text()
				break
			}
		}
		go func() {
			for sc.Scan() {
			}
		}()
		if err := json.Unmarshal([]byte(r.notice), &r.noticeObj); err != nil {
			t.Fatalf("no approval_required event (%v): %q", err, r.notice)
		}
		// The human approves at the host's terminal with the posted link.
		hostTTY := ttyIOFor(consent + "\n")
		code, approveOut, approveErr := runHostApprove(t, hostState, hostHome, hostTTY, "provider", "approve", "--url", r.noticeObj.ApproveURL)
		if code != 0 {
			t.Fatalf("host approve --url: %d %s %s", code, approveOut, approveErr)
		}
		r.approve = strings.TrimSpace(approveOut)
		// While the child runs, look at the slot from the host side.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-done:
				deadline = time.Now()
				continue
			default:
			}
			for _, s := range daemon.Status(context.Background()).Slots {
				if s.Serial == "SER1" && s.State == "leased" {
					r.leasedMid = true
					dev.mu.Lock()
					if dev.streamed > 0 {
						r.leasedStreaming = true
					}
					dev.mu.Unlock()
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Fatal("caller exec did not finish")
		}
		r.duration = time.Since(start)
		r.stdout = out.String()
		return r
	}

	// The documented example: one approval, a bounded logcat snapshot.
	bounded := runCaller(example, "full")
	if bounded.exitCode != 0 || !strings.Contains(bounded.stdout, "Pixel_Playbook") || !strings.Contains(bounded.stdout, "PlaybookApp: ready") {
		t.Fatalf("playbook example: exit %d stdout=%q", bounded.exitCode, bounded.stdout)
	}
	n := bounded.noticeObj
	if n.RequestID == "" || n.Code == "" || n.ExpiresAt == "" || !strings.HasPrefix(n.ApproveURL, "device-slot://approve?v=1&host="+card.Data.HostID+"&req="+n.RequestID+"&code=") {
		t.Fatalf("approval event lacks what the playbook posts: %+v", n)
	}
	if st := slotState(daemon, "SER1"); st != "free" {
		t.Fatalf("slot after the bounded example: %s, want free", st)
	}

	// The unbounded stand-in: the same exec with a bare `adb logcat` under
	// `timeout`. The stream never ends on its own; the slot stays leased
	// until the timeout kills it, and exec propagates timeout's exit 124.
	var unbounded playbookRun
	_, terr := exec.LookPath("timeout")
	if terr == nil {
		unboundedArgs := append([]string(nil), example[:len(example)-3]...)
		unboundedArgs = append(unboundedArgs, "sh", "-c", "timeout 3 adb logcat")
		if example[len(example)-3] != "sh" {
			t.Fatalf("example child is not sh -c: %q", example)
		}
		unbounded = runCaller(unboundedArgs, "full")
		ticks := strings.Count(unbounded.stdout, "PlaybookApp: tick")
		if unbounded.exitCode != 124 || !unbounded.leasedStreaming || ticks == 0 || unbounded.duration < 3*time.Second {
			t.Fatalf("unbounded stand-in: exit %d leased-while-streaming %v, %d lines reached the caller, after %v",
				unbounded.exitCode, unbounded.leasedStreaming, ticks, unbounded.duration)
		}
		if st := slotState(daemon, "SER1"); st != "free" {
			t.Fatalf("slot after the timed-out stream: %s, want free", st)
		}
	} else {
		t.Log("timeout not on PATH; unbounded stand-in skipped")
	}
	dev.mu.Lock()
	streamed := dev.streamed
	dev.mu.Unlock()

	if path := os.Getenv("DEVICE_SLOT_PLAYBOOK_TRANSCRIPT"); path != "" {
		writePlaybookTranscript(t, path, playbookTranscript{
			brokerURL: brokerURL, card: shareRaw, example: example, bounded: bounded, unbounded: unbounded,
			unboundedRan: terr == nil, streamed: streamed,
			scrub: []string{hostState, hostHome, callerState, callerHome},
		})
	}
}

func slotState(d *provider.Daemon, serial string) string {
	for _, s := range d.Status(context.Background()).Slots {
		if s.Serial == serial {
			return s.State
		}
	}
	return "absent"
}

func ttyIOFor(stdin string) envelope.Streams {
	return envelope.Streams{In: strings.NewReader(stdin), InTTY: true, OutTTY: true, ErrTTY: true}
}

func runHostApprove(t *testing.T, state, home string, s envelope.Streams, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	s.Out, s.Err = &out, &errOut
	env := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home, "PATH": os.Getenv("PATH")}
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    args,
		Getenv:  func(k string) string { return env[k] },
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		Streams: s,
	})
	return code, out.String(), errOut.String()
}

type playbookTranscript struct {
	brokerURL    string
	card         string
	example      []string
	bounded      playbookRun
	unbounded    playbookRun
	unboundedRan bool
	streamed     int
	scrub        []string
}

func writePlaybookTranscript(t *testing.T, path string, tr playbookTranscript) {
	t.Helper()
	var b strings.Builder
	quote := func(args []string) string {
		out := make([]string, len(args))
		for i, a := range args {
			if strings.ContainsAny(a, " '\"$&") {
				a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
			}
			out[i] = a
		}
		return "device-slot " + strings.Join(out, " ")
	}
	var card bytes.Buffer
	_ = json.Indent(&card, []byte(tr.card), "", "  ")
	fmt.Fprintf(&b, "# Caller playbook run on hermetic fixtures\n\n")
	fmt.Fprintf(&b, "Recorded by `DEVICE_SLOT_PLAYBOOK_TRANSCRIPT=$PWD/docs/evidence/caller-playbook-run.md go test ./internal/cli -run TestCallerPlaybookRunsEndToEnd -count=1`.\n")
	fmt.Fprintf(&b, "The test reads the example command from the embedded `SKILL.md` (`<!-- playbook-example -->`), fills it from the host's `provider share` card (including its `--ttl`), runs the block through `sh` with a recording `device-slot` shim, and runs the argv the shim saw in-process.\n\n")
	fmt.Fprintf(&b, "## Fixtures\n\n")
	fmt.Fprintf(&b, "- Two state roots: a host root (`<host-state>`) and a caller root (`<caller-state>`), each with its own HOME, under `/tmp`.\n")
	fmt.Fprintf(&b, "- Mock broker: the real `device-slot` broker handler on a loopback `httptest` server (`%s`).\n", tr.brokerURL)
	fmt.Fprintf(&b, "- Host: a `provider.Daemon` on the host root, one physical slot `SER1`, executor `cloud-ci` enrolled `trust: shared_uid` through `provider enroll`.\n")
	fmt.Fprintf(&b, "- Fake adb: a fake device on a loopback TCP port behind the host (answers `getprop ro.product.model`, a `logcat -d` snapshot, and an endless `logcat` stream); the caller's child runs the stock `adb` client against the injected `ADB_SERVER_SOCKET`.\n\n")
	fmt.Fprintf(&b, "## 1. Host share card (`device-slot provider share`)\n\n```json\n%s\n```\n\n", card.String())
	fmt.Fprintf(&b, "## 2. Caller: the playbook example\n\n```sh\n%s\n```\n\n", quote(tr.example))
	fmt.Fprintf(&b, "First stderr line (the event the playbook posts to the human):\n\n```json\n%s\n```\n\n", tr.bounded.notice)
	fmt.Fprintf(&b, "## 3. Host: single-step approve with the posted link\n\n")
	fmt.Fprintf(&b, "```sh\ndevice-slot provider approve --url '%s'\n```\n\n", tr.bounded.noticeObj.ApproveURL)
	fmt.Fprintf(&b, "At the terminal the host renders every prompt field on stderr and the owner types `full` (shared full-rights grant). Stdout:\n\n```text\n%s\n```\n\n", tr.bounded.approve)
	fmt.Fprintf(&b, "## 4. Caller result\n\nExit code: %d (elapsed %s). Child stdout:\n\n```text\n%s```\n\nThe slot is `free` again afterwards.\n\n", tr.bounded.exitCode, tr.bounded.duration.Round(100*time.Millisecond), tr.bounded.stdout)
	fmt.Fprintf(&b, "## 5. Unbounded logcat stand-in\n\n")
	if tr.unboundedRan {
		fmt.Fprintf(&b, "The same exec with the child `sh -c 'timeout 3 adb logcat'` (a bare stream bounded only by `timeout`; `timeout` found on PATH). A new request, approved the same way.\n\n")
		fmt.Fprintf(&b, "- The fake device streamed %d lines; %d of them reached the caller's stdout through the relay. The stream never ended on its own.\n", tr.streamed, strings.Count(tr.unbounded.stdout, "PlaybookApp: tick"))
		fmt.Fprintf(&b, "- The host reported `SER1` as `leased` while lines were streaming (observed: %v).\n", tr.unbounded.leasedStreaming)
		fmt.Fprintf(&b, "- `timeout` ended it: exec exited %d (timeout's 124) after %s, and the slot returned to `free`.\n\n", tr.unbounded.exitCode, tr.unbounded.duration.Round(100*time.Millisecond))
		fmt.Fprintf(&b, "Without `timeout`, the stream would hold the relay data path and the lease until the lease TTL. That is why the playbook allows only `adb logcat -d -t <N>` snapshots or a `timeout`-bounded stream.\n")
	} else {
		fmt.Fprintf(&b, "Skipped: `timeout` was not on PATH.\n")
	}
	text := b.String()
	for _, s := range tr.scrub {
		text = strings.ReplaceAll(text, s, "<tmp>")
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}
