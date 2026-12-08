//go:build darwin

package cli

import (
	"sync"

	"golang.org/x/sys/unix"
)

// disableTTYEcho clears ECHO on fd (while preserving ICANON and ISIG so line
// editing and Ctrl-C still work) and returns an idempotent restore function
// that restores the exact prior termios state.
func disableTTYEcho(fd int) (func(), bool) {
	orig, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return func() {}, false
	}
	noEcho := *orig
	noEcho.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETA, &noEcho); err != nil {
		return func() {}, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.IoctlSetTermios(fd, unix.TIOCSETA, orig)
		})
	}, true
}
