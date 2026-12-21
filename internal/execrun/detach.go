package execrun

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

// Detached is a started detached worker the launcher may still join or kill
// during its bounded startup handshake.
type Detached struct {
	cmd *exec.Cmd
}

// PID is the worker's process id.
func (d *Detached) PID() int { return d.cmd.Process.Pid }

// Kill sends SIGKILL to the worker's whole session (it leads its own).
func (d *Detached) Kill() {
	_ = unix.Kill(-d.cmd.Process.Pid, unix.SIGKILL)
	_ = d.cmd.Process.Kill()
}

// Wait joins the worker and reports its exit status.
func (d *Detached) Wait() error { return d.cmd.Wait() }

// Release lets the launcher exit without joining a worker that keeps
// running on its own.
func (d *Detached) Release() error { return d.cmd.Process.Release() }

// SpawnDetached starts exe with the fixed argv (argv[0] included) and env as
// a detached worker: no shell, its own session (Setsid), stdin/stdout/stderr
// on /dev/null, no context tied to the launcher, and no inherited descriptor
// beyond stdio, so a caller capturing the launcher's stdout ($(...),
// subprocess capture) sees EOF as soon as the launcher exits. Every
// descriptor >= 3 of the launcher is marked close-on-exec first, because
// fork/exec does not close inherited non-CLOEXEC descriptors.
func SpawnDetached(exe string, argv, env []string) (*Detached, error) {
	if exe == "" || len(argv) == 0 {
		return nil, envelope.New(envelope.CodeInternal, "detached worker requires an executable and argv")
	}
	// A nil Env would make os/exec inherit the real process environment,
	// bypassing the environment internal/cli resolved (and, in tests, the
	// hermetic state dir).
	if env == nil {
		return nil, envelope.New(envelope.CodeInternal, "detached worker requires an explicit environment")
	}
	if err := markInheritedCloexec(); err != nil {
		return nil, err
	}
	cmd := &exec.Cmd{
		Path:        exe,
		Args:        argv,
		Env:         env,
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
		// Stdin, Stdout, Stderr nil: os/exec connects each to os.DevNull.
	}
	if err := cmd.Start(); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "start detached worker: %v", err)
	}
	return &Detached{cmd: cmd}, nil
}

// markInheritedCloexec sets FD_CLOEXEC on every open descriptor >= 3. It
// fails closed: a descriptor it cannot see could hold a caller's stdout pipe
// open past the launcher's exit.
func markInheritedCloexec() error {
	dir := "/dev/fd"
	if runtime.GOOS == "linux" {
		dir = "/proc/self/fd"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "list open descriptors: %v", err)
	}
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil || fd < 3 {
			continue
		}
		syscall.CloseOnExec(fd)
	}
	return nil
}

// MarkCloexecAbove3 is what a detached worker runs on entry, before any
// discovery, so its own children (adb, xcrun, xcodebuild) inherit nothing it
// was handed.
func MarkCloexecAbove3() error { return markInheritedCloexec() }
