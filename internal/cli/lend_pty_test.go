package cli

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// S2-2 proof: running the real compiled `device-slot lend accept` binary on a
// real PTY MUST disable terminal ECHO before reading the invitation link (so
// secret seed I never appears in PTY output/scrollback) AND restore ECHO on
// every exit path (both invalid link and Ctrl-C interrupt).
func TestLendAcceptRealPTYHidesEchoAndRestoresTermios(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 unavailable for real PTY test: %v", err)
	}
	bin, _ := testBinaries(t)
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	canary := "PTYSECRETSEEDCANARY4291"

	script := `
import fcntl, os, pty, select, signal, subprocess, sys, termios, time

bin_path, state_dir, home_dir, canary, mode = sys.argv[1:6]
master, slave = pty.openpty()
# Ensure ECHO is initially enabled on the PTY slave.
attrs = termios.tcgetattr(slave)
attrs[3] |= termios.ECHO
termios.tcsetattr(slave, termios.TCSANOW, attrs)

def attach_ctty():
    os.setsid()
    fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

env = os.environ.copy()
env["DEVICE_SLOT_STATE_DIR"] = state_dir
env["HOME"] = home_dir
proc = subprocess.Popen(
    [bin_path, "lend", "accept"],
    stdin=slave, stdout=slave, stderr=slave,
    env=env, close_fds=True, preexec_fn=attach_ctty,
)
out = bytearray()
deadline = time.time() + 10.0
sent = False
while time.time() < deadline:
    r, _, _ = select.select([master], [], [], 0.05)
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            break
        if not chunk:
            break
        out.extend(chunk)
        if (not sent) and b"Paste click-to-lend invitation link" in out:
            if mode == "badlink":
                os.write(master, ("device-slot://lend?v=2&i=" + canary + "\n").encode())
            else:
                os.write(master, b"\x03")
            sent = True
    if proc.poll() is not None:
        # Drain any remaining bytes.
        while True:
            r, _, _ = select.select([master], [], [], 0.05)
            if not r:
                break
            try:
                chunk = os.read(master, 4096)
            except OSError:
                break
            if not chunk:
                break
            out.extend(chunk)
        break

rc = proc.wait(timeout=5)
after_attrs = termios.tcgetattr(master)
echo_restored = bool(after_attrs[3] & termios.ECHO)
os.close(master)
os.close(slave)

text = out.decode("utf-8", errors="replace")
if canary in text:
    print("LEAKED_CANARY_IN_PTY_OUTPUT", file=sys.stderr)
    sys.exit(90)
if not echo_restored:
    print("ECHO_NOT_RESTORED", file=sys.stderr)
    sys.exit(91)
if not sent:
    print("PROMPT_NOT_SEEN:" + text, file=sys.stderr)
    sys.exit(92)
print(f"OK rc={rc} echo_restored={echo_restored}")
`
	for _, mode := range []string{"badlink", "sigint"} {
		t.Run(mode, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := exec.Command(py, "-c", script, bin, stateDir, homeDir, canary, mode)
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("PTY check (%s) failed: %v\nstdout=%s\nstderr=%s", mode, err, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), "echo_restored=True") {
				t.Fatalf("unexpected PTY check output: %s", stdout.String())
			}
		})
	}
}
