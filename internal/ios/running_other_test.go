//go:build !darwin

package ios

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
)

// running says whether pid can still do something, as it does on macOS: a
// zombie cannot, nor can a process that has been killed and only has to end,
// and yet kill(pid, 0) finds them both.
func running(pid int) bool {
	// In this order: a SIGKILL that is no longer pending has begun the end.
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return pidAlive(pid)
	}
	for _, set := range []string{"SigPnd:", "ShdPnd:"} {
		if _, rest, ok := bytes.Cut(status, []byte("\n"+set+"\t")); ok {
			mask, _, _ := bytes.Cut(rest, []byte("\n"))
			if pending, err := strconv.ParseUint(string(mask), 16, 64); err == nil && pending&(1<<(9-1)) != 0 {
				return false
			}
		}
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return pidAlive(pid)
	}
	// "pid (name) state ppid pgrp session tty tpgid flags ...", where the name
	// may hold anything.
	f := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(f) < 7 {
		return pidAlive(pid)
	}
	const exiting = 0x4 // PF_EXITING
	flags, _ := strconv.ParseUint(string(f[6]), 10, 64)
	return f[0][0] != 'Z' && f[0][0] != 'X' && flags&exiting == 0
}
