package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/skill"
	"github.com/loaful/device-slot/internal/upgrade/upgradetest"
)

// ptyDriver runs argv with stdin as given and a pseudo-terminal as its
// controlling terminal, stdout, and stderr. Each step waits for a text to
// appear after the previous one, then types. It prints {"exit", "out"}.
const ptyDriver = `
import fcntl, json, os, pty, select, signal, subprocess, sys, termios, time

spec = json.load(sys.stdin)
master, slave = pty.openpty()

def attach():
    signal.signal(signal.SIGINT, signal.SIG_DFL)
    os.setsid()
    fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

script = open(spec["script"], "rb")
captured = open(spec["capture"], "wb") if spec["capture"] else slave
proc = subprocess.Popen(spec["argv"], stdin=subprocess.PIPE, stdout=captured, stderr=captured,
                        env=spec["env"], close_fds=True, preexec_fn=attach)
os.close(slave)
proc.stdin.write(script.read())
proc.stdin.close()

out, seen, steps = b"", 0, list(spec["steps"] or [])
deadline = time.time() + 30
while time.time() < deadline:
    ready, _, _ = select.select([master], [], [], 0.05)
    if ready:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            chunk = b""
        if not chunk:
            break
        out += chunk
    elif proc.poll() is not None:
        break
    while steps:
        at = out.find(steps[0][0].encode(), seen)
        if at < 0:
            break
        seen = at + len(steps[0][0].encode())
        # Type like a person: bash 3.2 misses a Ctrl-C that arrives in the
        # moment between showing the question and waiting for the answer.
        time.sleep(0.2)
        os.write(master, steps.pop(0)[1].encode())
if proc.poll() is None:
    try:
        proc.wait(timeout=max(0.1, deadline - time.time()))
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()
        out += b"\n[killed: still waiting]"
if steps:
    out += b"\n[never asked: " + steps[0][0].encode() + b"]"
print(json.dumps({"exit": proc.returncode, "out": out.decode("utf-8", "replace").replace("\r\n", "\n")}))
`

const (
	skillQuestion  = "Install the device-slot skill for coding agents? [Y/n] "
	brokerQuestion = "Broker URL (press Enter to skip): "
	brokerCommand  = "run: device-slot lend setup --broker <url>"
)

// testInstallScriptAsks covers the questions of install.sh: who is asked,
// what each answer does, and that nobody else is kept waiting.
func testInstallScriptAsks(t *testing.T, scriptPath string, env func(t *testing.T, home, releases string, extra ...string) []string) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("the pseudo-terminal cases need python3: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	release := func(t *testing.T, mode string) string {
		return upgradetest.Serve(t, upgradetest.Release{
			Tag: "v2.3.0", GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
			Binary: "#!/bin/sh\n" + cli.AsCLIEnv + "=" + mode + " exec '" + self + "' \"$@\"\n",
		}).URL
	}

	type step [2]string // wait for the first, type the second
	type session struct {
		home, state, releases string
		shell                 string
		captured              bool // stdout and stderr go to a file, not the terminal
		extraEnv              []string
	}
	newSession := func(t *testing.T) *session {
		home := t.TempDir()
		return &session{home: home, state: filepath.Join(home, ".device-slot"), releases: release(t, "1"), shell: "/bin/sh"}
	}
	// run pipes the script to a shell at a new terminal.
	run := func(t *testing.T, s *session, steps []step, args ...string) (int, string) {
		t.Helper()
		capture := ""
		if s.captured {
			capture = filepath.Join(t.TempDir(), "captured")
		}
		environ := map[string]string{}
		for _, kv := range env(t, s.home, s.releases, s.extraEnv...) {
			k, v, _ := strings.Cut(kv, "=")
			environ[k] = v
		}
		spec, err := json.Marshal(map[string]any{
			"argv": append([]string{s.shell, "-s", "--"}, args...), "script": scriptPath,
			"env": environ, "steps": steps, "capture": capture,
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(python, "-I", "-c", ptyDriver)
		cmd.Stdin = bytes.NewReader(spec)
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("pty driver: %v\n%s", err, raw)
		}
		var res struct {
			Exit int    `json:"exit"`
			Out  string `json:"out"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if s.captured {
			got, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			res.Out += string(got)
		}
		return res.Exit, res.Out
	}
	saved := func(t *testing.T, s *session) []string {
		t.Helper()
		cfg, _, err := lend.LoadConfig(s.state)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Brokers
	}
	hasSkill := func(s *session) bool {
		_, err := os.Stat(filepath.Join(s.home, ".agents", "skills", skill.Name, "SKILL.md"))
		return err == nil
	}
	// check compares the whole outcome of one run.
	type outcome struct {
		skill   bool
		brokers []string
		asked   []string
		last    string // the last line of the output contains it
	}
	check := func(t *testing.T, s *session, exit int, out string, want outcome) {
		t.Helper()
		var asked []string
		for rest := out; ; {
			i, j := strings.Index(rest, skillQuestion), strings.Index(rest, brokerQuestion)
			if i >= 0 && (j < 0 || i < j) {
				asked, rest = append(asked, "skill"), rest[i+len(skillQuestion):]
			} else if j >= 0 {
				asked, rest = append(asked, "broker"), rest[j+len(brokerQuestion):]
			} else {
				break
			}
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if exit != 0 || hasSkill(s) != want.skill || !slices.Equal(saved(t, s), want.brokers) ||
			!slices.Equal(asked, want.asked) || !strings.Contains(lines[len(lines)-1], want.last) {
			t.Errorf("exit %d, skill %v, brokers %q, asked %q; want %+v\n%s", exit, hasSkill(s), saved(t, s), asked, want, out)
		}
	}
	const url = "https://relay.example.com/slot"
	both := []string{"skill", "broker"}

	t.Run("yes_and_a_broker_then_a_rerun_asks_nothing", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		exit, out := run(t, s, []step{{skillQuestion, "y\n"}, {brokerQuestion, " " + url + "/ \n"}})
		check(t, s, exit, out, outcome{skill: true, brokers: []string{url}, asked: both, last: "Broker: saved"})

		stale := filepath.Join(s.home, ".agents", "skills", skill.Name, "SKILL.md")
		if err := os.WriteFile(stale, []byte("from an older release"), 0o644); err != nil {
			t.Fatal(err)
		}
		exit, out = run(t, s, nil)
		check(t, s, exit, out, outcome{skill: true, brokers: []string{url}, last: "Broker: already saved"})
		if got, _ := os.ReadFile(stale); string(got) != skill.Doc {
			t.Errorf("the rerun did not update the installed skill")
		}
	})
	t.Run("default_skill_and_a_skipped_broker", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		// The installer does not read the variable: it still asks.
		s.extraEnv = []string{"DEVICE_SLOT_BROKER=https://variable.example.com/slot"}
		exit, out := run(t, s, []step{{skillQuestion, "\n"}, {brokerQuestion, "\n"}})
		check(t, s, exit, out, outcome{skill: true, asked: both, last: brokerCommand})
	})
	t.Run("no_skill_and_a_mistyped_broker", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		exit, out := run(t, s, []step{
			{skillQuestion, "what\n"}, {skillQuestion, "N\n"},
			{brokerQuestion, "relay.example.com/slot\n"}, {"Not saved: ", ""},
			{brokerQuestion, "http://relay.example.com/slot\n"}, {"Not saved: ", ""},
			{brokerQuestion, url + "\n"},
		})
		check(t, s, exit, out, outcome{brokers: []string{url}, asked: []string{"skill", "skill", "broker", "broker", "broker"}, last: "Broker: saved"})
		if !strings.Contains(out, "device-slot skill install)") {
			t.Errorf("a declined skill does not say how to install it later:\n%s", out)
		}
	})
	t.Run("giving_up_on_the_broker_keeps_the_install", func(t *testing.T) {
		if testing.Short() {
			t.Skip("takes 23 s")
		}
		t.Parallel()
		for _, shell := range []string{"/bin/sh", "/bin/dash", "/bin/bash"} {
			if _, err := os.Stat(shell); err != nil {
				continue
			}
			for name, key := range map[string]string{"ctrl-c": "\x03", "ctrl-d": "\x04"} {
				s := newSession(t)
				s.shell = shell
				exit, out := run(t, s, []step{{skillQuestion, "\n"}, {brokerQuestion, key}})
				t.Logf("%s, %s", shell, name)
				check(t, s, exit, out, outcome{skill: true, asked: both, last: brokerCommand})
			}
		}
	})
	t.Run("an_option_answers_its_question", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		exit, out := run(t, s, []step{{brokerQuestion, "\n"}}, "--no-skill")
		check(t, s, exit, out, outcome{asked: []string{"broker"}, last: brokerCommand})

		s = newSession(t)
		exit, out = run(t, s, []step{{brokerQuestion, "\n"}}, "--install-skill")
		check(t, s, exit, out, outcome{skill: true, asked: []string{"broker"}, last: brokerCommand})

		s = newSession(t)
		dir := filepath.Join(s.home, "skills")
		exit, out = run(t, s, nil, "--skill-dir", dir, "--broker", url)
		check(t, s, exit, out, outcome{brokers: []string{url}, last: "Broker: saved"})
		if _, err := os.Stat(filepath.Join(dir, skill.Name, "SKILL.md")); err != nil {
			t.Error(err)
		}
	})
	t.Run("nobody_to_ask", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		exit, out := run(t, s, nil, "--no-input")
		check(t, s, exit, out, outcome{skill: false, last: brokerCommand})
		if _, err := os.Stat(filepath.Join(s.home, ".claude")); !os.IsNotExist(err) {
			t.Errorf("--no-input default must not touch ~/.claude: %v", err)
		}

		// Explicit opt-ins install the skill even under --no-input.
		s = newSession(t)
		exit, out = run(t, s, nil, "--no-input", "--install-skill")
		check(t, s, exit, out, outcome{skill: true, last: brokerCommand})

		s = newSession(t)
		dir := filepath.Join(s.home, "custom-skills")
		exit, out = run(t, s, nil, "--no-input", "--skill-dir", dir)
		check(t, s, exit, out, outcome{skill: false, last: brokerCommand})
		if _, err := os.Stat(filepath.Join(dir, skill.Name, "SKILL.md")); err != nil {
			t.Errorf("--no-input --skill-dir did not install into %s: %v", dir, err)
		}

		// An agent's shell can have the user's terminal as its controlling
		// terminal while its output is captured: binary-only by default.
		s = newSession(t)
		s.captured = true
		exit, out = run(t, s, nil)
		check(t, s, exit, out, outcome{skill: false, last: brokerCommand})

		s = newSession(t)
		s.captured = true
		exit, out = run(t, s, nil, "--install-skill")
		check(t, s, exit, out, outcome{skill: true, last: brokerCommand})
	})
	t.Run("saved_without_the_macos_app", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		s.releases = release(t, "broken-mac")
		exit, out := run(t, s, []step{{skillQuestion, "\n"}, {brokerQuestion, url + "\n"}})
		check(t, s, exit, out, outcome{skill: true, brokers: []string{url}, asked: both, last: "Broker: saved"})
		if !strings.Contains(out, "warning: the broker is saved, but") {
			t.Errorf("the failed app is not reported:\n%s", out)
		}
	})
	t.Run("a_refused_broker_option_fails_after_the_install", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		exit, out := run(t, s, []step{{skillQuestion, "\n"}}, "--broker=relay.example.com")
		if exit == 0 || !strings.Contains(out, "but the broker was not saved: broker URL is not") || !hasSkill(s) || len(saved(t, s)) != 0 {
			t.Errorf("exit %d, skill %v, brokers %q\n%s", exit, hasSkill(s), saved(t, s), out)
		}
	})
}
