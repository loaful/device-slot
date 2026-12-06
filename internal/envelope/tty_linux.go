//go:build linux

package envelope

import "golang.org/x/sys/unix"

const ioctlReadTermios = unix.TCGETS

// isTerminal is isatty: the termios ioctl succeeds only on a terminal, so
// /dev/null (a character device) is correctly not one.
func isTerminal(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), ioctlReadTermios)
	return err == nil
}
