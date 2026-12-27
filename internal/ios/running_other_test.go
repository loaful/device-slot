//go:build !darwin

package ios

import (
	"bytes"
	"fmt"
	"os"
)

// running says whether pid can still do something, as it does on macOS: a
// zombie cannot, and yet kill(pid, 0) finds it until init has collected it.
func running(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return pidAlive(pid)
	}
	// "pid (name) S ...", where the name may hold anything.
	state := stat[bytes.LastIndexByte(stat, ')')+1:]
	return !bytes.HasPrefix(state, []byte(" Z")) && !bytes.HasPrefix(state, []byte(" X"))
}
