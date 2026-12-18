package ios

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

type trackedProc struct {
	pgid int
	done chan struct{}
}

// ProcessTracker tracks every child process group started for one lease so
// session.Gate's Owner Stop barrier can SIGKILL every process group and join
// cmd.Wait() before Abort returns (v1.0.0 spec §4.2).
type ProcessTracker struct {
	mu      sync.Mutex
	stopped bool
	reason  envelope.Code
	active  map[*trackedProc]struct{}
}

// NewProcessTracker returns an empty process-group tracker ready to register as
// a session.Gate sink.
func NewProcessTracker() *ProcessTracker {
	return &ProcessTracker{
		active: make(map[*trackedProc]struct{}),
	}
}

// Stopped reports whether Abort has sealed this tracker.
func (t *ProcessTracker) Stopped() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

func (t *ProcessTracker) stoppedErrLocked() error {
	code := t.reason
	if code == "" {
		code = envelope.CodePreempted
	}
	return envelope.New(code, "access revoked")
}

// Abort seals the tracker so no new child process can start, sends SIGKILL to
// every tracked process group (-pgid), and joins cmd.Wait() for every started
// child before returning. Safe to call multiple times concurrently.
func (t *ProcessTracker) Abort(reason envelope.Code) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	if !t.stopped {
		t.stopped = true
		t.reason = reason
	}
	procs := make([]*trackedProc, 0, len(t.active))
	for p := range t.active {
		procs = append(procs, p)
	}
	t.mu.Unlock()

	for _, p := range procs {
		killProcessGroup(p.pgid)
	}
	for _, p := range procs {
		<-p.done
	}
	return nil
}

func killProcessGroup(pgid int) {
	if pgid <= 1 {
		return
	}
	_ = unix.Kill(-pgid, unix.SIGKILL)
	_ = unix.Kill(pgid, unix.SIGKILL)
}

func mergeChildEnv(cmd *exec.Cmd, baseEnv, extraEnv []string) {
	var env []string
	if len(baseEnv) > 0 {
		env = append(env, baseEnv...)
	} else {
		env = append(env, cmd.Environ()...)
	}
	// Always scrub ambient SIMCTL_CHILD_* from the host environment so only
	// validated per-call caller variables reach simctl children.
	filtered := env[:0]
	for _, kv := range env {
		if len(kv) >= len("SIMCTL_CHILD_") && kv[:len("SIMCTL_CHILD_")] == "SIMCTL_CHILD_" {
			continue
		}
		filtered = append(filtered, kv)
	}
	if len(extraEnv) > 0 {
		filtered = append(filtered, extraEnv...)
	}
	cmd.Env = filtered
}

// runTracked executes name with args in its own process group (Setpgid: true),
// tracked by t when non-nil. It passes explicit os.Pipe file descriptors as
// cmd.Stdout/cmd.Stderr so cmd.Wait() only waits for the child process to exit
// and cannot hang if an external XPC daemon (such as CoreSimulator's
// launchd_sim spawned via `simctl spawn`) keeps the write end of a pipe open
// after SIGKILL.
func runTracked(
	ctx context.Context,
	t *ProcessTracker,
	name string,
	args []string,
	baseEnv []string,
	extraEnv []string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	return runTrackedWithSignal(ctx, t, name, args, baseEnv, extraEnv, stdout, stderr, false)
}

// runTrackedWithSignal is like runTracked, and when gracefulSIGINT is true, a
// normal ctx cancellation/deadline first sends SIGINT to the process group
// (allowing `simctl spawn` to forward termination to the spawned process inside
// launchd_sim cleanly) before escalating to SIGKILL after 150 ms. Owner Stop
// (t.Abort) always sends immediate SIGKILL.
func runTrackedWithSignal(
	ctx context.Context,
	t *ProcessTracker,
	name string,
	args []string,
	baseEnv []string,
	extraEnv []string,
	stdout io.Writer,
	stderr io.Writer,
	gracefulSIGINT bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return err
	}

	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mergeChildEnv(cmd, baseEnv, extraEnv)
	cmd.Stdout = outW
	cmd.Stderr = errW

	var tp *trackedProc
	if t != nil {
		t.mu.Lock()
		if t.stopped {
			err := t.stoppedErrLocked()
			t.mu.Unlock()
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return err
		}
		if err := cmd.Start(); err != nil {
			t.mu.Unlock()
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return err
		}
		tp = &trackedProc{
			pgid: cmd.Process.Pid,
			done: make(chan struct{}),
		}
		t.active[tp] = struct{}{}
		t.mu.Unlock()
	} else {
		if err := cmd.Start(); err != nil {
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return err
		}
		tp = &trackedProc{
			pgid: cmd.Process.Pid,
			done: make(chan struct{}),
		}
	}
	// Close parent copies of write ends immediately so EOF triggers when the
	// child exits.
	_ = outW.Close()
	_ = errW.Close()

	var copyWG sync.WaitGroup
	copyDone := make(chan struct{})
	outDst := stdout
	if outDst == nil {
		outDst = io.Discard
	}
	errDst := stderr
	if errDst == nil {
		errDst = io.Discard
	}
	copyWG.Add(2)
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(outDst, outR)
	}()
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(errDst, errR)
	}()
	go func() {
		copyWG.Wait()
		close(copyDone)
	}()

	waitDone := make(chan struct{})
	stopWatch := context.AfterFunc(ctx, func() {
		if gracefulSIGINT && (t == nil || !t.Stopped()) {
			_ = unix.Kill(-tp.pgid, unix.SIGINT)
			select {
			case <-waitDone:
				return
			case <-time.After(150 * time.Millisecond):
			}
		}
		killProcessGroup(tp.pgid)
	})

	waitErr := cmd.Wait()
	close(waitDone)
	stopWatch()
	killProcessGroup(tp.pgid)

	stopped := t != nil && t.Stopped()
	if stopped || ctx.Err() != nil {
		// Unblock pipe readers immediately even if an external daemon (like
		// CoreSimulator's launchd_sim) inherited a write FD.
		_ = outR.Close()
		_ = errR.Close()
		<-copyDone
	} else {
		// Normal completion: allow buffered pipe bytes to drain cleanly, bounded
		// in case a background descendant kept a pipe FD open.
		select {
		case <-copyDone:
			_ = outR.Close()
			_ = errR.Close()
		case <-time.After(250 * time.Millisecond):
			_ = outR.Close()
			_ = errR.Close()
			<-copyDone
		}
	}

	if t != nil {
		t.mu.Lock()
		delete(t.active, tp)
		stopped = t.stopped
		var stopErr error
		if stopped {
			stopErr = t.stoppedErrLocked()
		}
		t.mu.Unlock()
		close(tp.done)
		if stopped {
			return stopErr
		}
	} else {
		close(tp.done)
	}
	return waitErr
}

// runTrackedLines executes name with args in its own process group and invokes
// onLine for every stdout/stderr line as it arrives (used for simctl bootstatus
// phase streaming). Uses explicit os.Pipe FDs so pipe readers unblock promptly
// on Abort or ctx cancellation before cmd.Wait() and Abort return.
func runTrackedLines(
	ctx context.Context,
	t *ProcessTracker,
	name string,
	args []string,
	env []string,
	onLine func(line string),
) (stderrText string, err error) {
	return runTrackedLinesWithExtraEnv(ctx, t, name, args, env, nil, onLine)
}

// runTrackedLinesWithExtraEnv is like runTrackedLines and appends validated
// extraEnv entries after scrubbing ambient SIMCTL_CHILD_* from baseEnv.
func runTrackedLinesWithExtraEnv(
	ctx context.Context,
	t *ProcessTracker,
	name string,
	args []string,
	baseEnv []string,
	extraEnv []string,
	onLine func(line string),
) (stderrText string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return "", err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return "", err
	}

	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mergeChildEnv(cmd, baseEnv, extraEnv)
	cmd.Stdout = outW
	cmd.Stderr = errW

	var tp *trackedProc
	if t != nil {
		t.mu.Lock()
		if t.stopped {
			err := t.stoppedErrLocked()
			t.mu.Unlock()
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return "", err
		}
		if err := cmd.Start(); err != nil {
			t.mu.Unlock()
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return "", err
		}
		tp = &trackedProc{
			pgid: cmd.Process.Pid,
			done: make(chan struct{}),
		}
		t.active[tp] = struct{}{}
		t.mu.Unlock()
	} else {
		if err := cmd.Start(); err != nil {
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return "", err
		}
		tp = &trackedProc{
			pgid: cmd.Process.Pid,
			done: make(chan struct{}),
		}
	}
	_ = outW.Close()
	_ = errW.Close()

	stopWatch := context.AfterFunc(ctx, func() {
		killProcessGroup(tp.pgid)
	})

	var (
		errBuf bytes.Buffer
		wg     sync.WaitGroup
		lineMu sync.Mutex
	)
	scanDone := make(chan struct{})
	emit := func(line string) {
		if onLine == nil {
			return
		}
		lineMu.Lock()
		onLine(line)
		lineMu.Unlock()
	}
	scanPipe := func(r io.Reader, recordErr bool) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
		for sc.Scan() {
			line := sc.Text()
			if recordErr && errBuf.Len() < 8*1024 {
				if errBuf.Len() > 0 {
					errBuf.WriteByte('\n')
				}
				errBuf.WriteString(line)
			}
			emit(line)
		}
	}
	wg.Add(2)
	go scanPipe(outR, false)
	go scanPipe(errR, true)
	go func() {
		wg.Wait()
		close(scanDone)
	}()

	waitErr := cmd.Wait()
	stopWatch()
	killProcessGroup(tp.pgid)

	stopped := t != nil && t.Stopped()
	if stopped || ctx.Err() != nil {
		_ = outR.Close()
		_ = errR.Close()
		<-scanDone
	} else {
		select {
		case <-scanDone:
			_ = outR.Close()
			_ = errR.Close()
		case <-time.After(250 * time.Millisecond):
			_ = outR.Close()
			_ = errR.Close()
			<-scanDone
		}
	}

	if t != nil {
		t.mu.Lock()
		delete(t.active, tp)
		stopped = t.stopped
		var stopErr error
		if stopped {
			stopErr = t.stoppedErrLocked()
		}
		t.mu.Unlock()
		close(tp.done)
		if stopped {
			return errBuf.String(), stopErr
		}
	} else {
		close(tp.done)
	}
	if waitErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errBuf.String(), context.DeadlineExceeded
	}
	return errBuf.String(), waitErr
}
