// Package proc inspects local OS process liveness and ancestor PIDs so leases
// bound to a process auto-reap when their owner exits.
package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Inspector queries local process liveness and identity.
type Inspector interface {
	Alive(pid int) bool
	AncestorPID() int
	SelfPID() int
}

// OS implements Inspector against the host operating system.
type OS struct {
	PathEnv string
}

// Alive reports whether pid currently exists on the local host via kill(pid, 0).
func (OS) Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

// SelfPID returns the current process id.
func (OS) SelfPID() int {
	return os.Getpid()
}

var (
	agentNames = map[string]bool{
		"claude": true,
		"codex":  true,
		"agy":    true,
		"pi":     true,
	}
	shellNames = map[string]bool{
		"-fish": true, "fish": true,
		"-zsh": true, "zsh": true,
		"-bash": true, "bash": true,
		"-sh": true, "sh": true,
	}
)

// AncestorPID walks parent processes so agent/terminal leases survive short
// subshell tool invocations, matching adb-slot's ancestor PID rule.
func (o OS) AncestorPID() int {
	ppid := os.Getppid()
	shellCandidate := 0
	visited := map[int]bool{}
	cur := ppid
	psBin := findPS(o.PathEnv)
	for range 16 {
		if cur <= 1 || visited[cur] {
			break
		}
		visited[cur] = true
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		out, err := exec.CommandContext(ctx, psBin, "-o", "ppid=,comm=", "-p", strconv.Itoa(cur)).Output()
		cancel()
		if err != nil {
			break
		}
		trimmed := strings.TrimSpace(string(out))
		if trimmed == "" {
			break
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			break
		}
		parent, err := strconv.Atoi(fields[0])
		if err != nil {
			break
		}
		comm := filepath.Base(strings.Join(fields[1:], " "))
		if agentNames[comm] {
			return cur
		}
		if shellNames[comm] && shellCandidate == 0 {
			shellCandidate = cur
		}
		cur = parent
	}
	if shellCandidate != 0 {
		return shellCandidate
	}
	return ppid
}

func findPS(pathEnv string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "ps")
		if isExecutableFile(cand) {
			return cand
		}
	}
	for _, cand := range []string{"/bin/ps", "/usr/bin/ps"} {
		if isExecutableFile(cand) {
			return cand
		}
	}
	return "/bin/ps"
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}
