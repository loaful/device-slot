//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package envelope

import "golang.org/x/sys/unix"

const ioctlReadTermios = unix.TIOCGETA

// isTerminal is isatty: the termios ioctl succeeds only on a terminal, so
// /dev/null (a character device) is correctly not one.
func isTerminal(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), ioctlReadTermios)
	return err == nil
}
