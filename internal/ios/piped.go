package ios

import (
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/sanitize"
)

// pipedStderr is how much of the end of a process's stderr is kept.
const pipedStderr = 2 << 10

// Piped is a process that runs beside a screen and is talked to over its stdin
// and stdout, in a process group of its own. What it starts ends with it only
// when Close or the tracker ends it: once it is reaped, its group's number may be
// another's.
type Piped struct {
	Stdin  io.WriteCloser
	Stdout *os.File // a deadline ends a read

	cmd     *exec.Cmd
	proc    *trackedProc
	closing sync.Once

	mu   sync.Mutex
	tail []byte
}

// StartPiped starts path with args as a process of t, whose Abort kills it, and
// refuses once t has ended. env is added to this process's own.
func StartPiped(t *ProcessTracker, path string, args, env []string) (*Piped, error) {
	cmd := exec.Command(path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mergeChildEnv(cmd, nil, env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, outW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	p := &Piped{Stdin: stdin, Stdout: out, cmd: cmd, proc: &trackedProc{done: make(chan struct{})}}
	cmd.Stdout, cmd.Stderr = outW, (*pipedTail)(p)
	cmd.WaitDelay = 100 * time.Millisecond // a child may hold its stderr

	t.mu.Lock()
	if t.stopped {
		err = t.stoppedErrLocked()
	} else if err = cmd.Start(); err == nil {
		p.proc.pgid = cmd.Process.Pid
		t.active[p.proc] = struct{}{}
	}
	t.mu.Unlock()
	_ = outW.Close()
	if err != nil {
		_ = stdin.Close()
		_ = out.Close()
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		t.mu.Lock()
		delete(t.active, p.proc)
		t.mu.Unlock()
		close(p.proc.done)
	}()
	return p, nil
}

// Done is closed when the process has ended.
func (p *Piped) Done() <-chan struct{} { return p.proc.done }

// Signal sends sig to the process itself, and nothing once it is known to have
// ended (os.Process.Signal, with the instant that go.dev/issue/13987 leaves).
func (p *Piped) Signal(sig os.Signal) { _ = p.cmd.Process.Signal(sig) }

// Close kills the process with its group and returns when it is gone. A read of
// Stdout that waits ends. It may be called again.
func (p *Piped) Close() {
	p.closing.Do(func() {
		select {
		case <-p.proc.done: // its pid may be another's by now
		default:
			killProcessGroup(p.proc.pgid)
		}
		<-p.proc.done
		_ = p.Stdin.Close()
		_ = p.Stdout.Close()
	})
	<-p.proc.done
}

// Stderr is the end of what the process said, for the Host's audit log. It may
// miss the last words before Done.
func (p *Piped) Stderr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return sanitize.Strip(string(p.tail))
}

type pipedTail Piped

func (p *pipedTail) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tail = append(p.tail, b...)
	if over := len(p.tail) - pipedStderr; over > 0 {
		p.tail = append(p.tail[:0], p.tail[over:]...)
	}
	return len(b), nil
}
