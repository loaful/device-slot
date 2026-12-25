package ios

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

// A piped process answers on its pipes, and neither it nor a child of it is left
// after Close or after the end of its tracker, which starts no other.
func TestPipedProcessEndsWithItsGroup(t *testing.T) {
	t.Parallel()
	for _, abort := range []bool{false, true} {
		tr := NewProcessTracker()
		p, err := StartPiped(tr, "/bin/sh", []string{"-c", `echo "$GREETING" >&2; sleep 60 & echo $!; while read -r l; do echo "got $l"; done; sleep 60`}, []string{"GREETING=hi"})
		if err != nil {
			t.Fatal(err)
		}
		out := bufio.NewScanner(p.Stdout)
		out.Scan()
		_, _ = io.WriteString(p.Stdin, "a line\n")
		if !out.Scan() || out.Text() != "got a line" {
			t.Fatalf("answer %q, %v", out.Text(), out.Err())
		}
		read := make(chan bool)
		go func() { read <- out.Scan() }()

		at := time.Now()
		if abort {
			_ = tr.Abort(envelope.CodePreempted)
		} else {
			p.Close()
		}
		if took := time.Since(at); took > 300*time.Millisecond {
			t.Errorf("abort %v: it took %v", abort, took)
		}
		select {
		case <-p.Done():
		default:
			t.Errorf("abort %v: the process still runs", abort)
		}
		if <-read {
			t.Errorf("abort %v: a read went on", abort)
		}
		for end := time.Now().Add(2 * time.Second); unix.Kill(-p.proc.pgid, 0) == nil; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("abort %v: a child outlived the process", abort)
			}
		}
		p.Close()
		p.Close()
		if !strings.Contains(p.Stderr(), "hi") {
			t.Errorf("stderr %q", p.Stderr())
		}
		if _, err := StartPiped(tr, "/bin/sh", []string{"-c", "exit"}, nil); abort != (err != nil) {
			t.Errorf("abort %v: another start: %v", abort, err)
		}
	}
}
