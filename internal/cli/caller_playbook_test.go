package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/skill"
)

// playbookExample runs the Caller playbook's example block from the embedded
// SKILL.md through a POSIX shell, with <placeholders> replaced from vars and
// $VARs from env, and returns the argv a recording device-slot shim got. The
// block must invoke device-slot exactly once and exit 0, so a broken line
// continuation or quote fails here.
func playbookExample(t *testing.T, vars, env map[string]string) []string {
	t.Helper()
	const marker = "<!-- playbook-example -->"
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
	// --json before the verb keeps the approval event one JSON line.
	if len(words) < 2 || words[0] != "--json" || words[1] != "exec" {
		t.Fatalf("playbook example does not run device-slot --json exec: %q", words)
	}
	return words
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

// TestCallerPlaybookRunsEndToEnd runs the SKILL.md Caller playbook on
// hermetic fixtures: a host state root and a caller state root, a real broker
// on loopback, a host daemon over a fake device, and the stock adb client.
// With DEVICE_SLOT_PLAYBOOK_TRANSCRIPT set it writes the transcript there.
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

	// Caller playbook step 3, with the card's values.
	example := playbookExample(t, map[string]string{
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
