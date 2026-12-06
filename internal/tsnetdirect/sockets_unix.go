//go:build unix

package tsnetdirect

import (
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"sort"
	"strconv"

	"golang.org/x/sys/unix"
)

// inspectProcessSockets queries the host kernel directly for every bound UDP
// socket and every listening TCP socket held by the current process (using
// /dev/fd on Darwin and /proc/self/fd on Linux with getsockname(2) and
// SO_ACCEPTCONN — zero os/exec, CGO_ENABLED=0 safe). When the OS FD inventory
// is unreadable, ok is false and tcpListeners is -1 so callers do not confuse
// an unavailable measurement with a verified zero.
func inspectProcessSockets() (udpSockets []string, tcpListeners int, ok bool) {
	fdDir := "/proc/self/fd"
	if runtime.GOOS == "darwin" || runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" || runtime.GOOS == "netbsd" {
		fdDir = "/dev/fd"
	}
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, -1, false
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil || fd < 0 {
			continue
		}
		sockType, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
		if err != nil {
			continue
		}
		sa, err := unix.Getsockname(fd)
		if err != nil {
			continue
		}
		switch addr := sa.(type) {
		case *unix.SockaddrInet4:
			switch sockType {
			case unix.SOCK_DGRAM:
				if addr.Port <= 0 {
					continue
				}
				host := "*"
				ip := netip.AddrFrom4(addr.Addr)
				if !ip.IsUnspecified() {
					host = ip.String()
				}
				label := fmt.Sprintf("udp4:%s:%d", host, addr.Port)
				if !seen[label] {
					seen[label] = true
					udpSockets = append(udpSockets, label)
				}
			case unix.SOCK_STREAM:
				if acc, aerr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); aerr == nil && acc != 0 {
					tcpListeners++
				}
			}
		case *unix.SockaddrInet6:
			switch sockType {
			case unix.SOCK_DGRAM:
				if addr.Port <= 0 {
					continue
				}
				host := "*"
				ip := netip.AddrFrom16(addr.Addr)
				if !ip.IsUnspecified() {
					host = "[" + ip.String() + "]"
				}
				label := fmt.Sprintf("udp6:%s:%d", host, addr.Port)
				if !seen[label] {
					seen[label] = true
					udpSockets = append(udpSockets, label)
				}
			case unix.SOCK_STREAM:
				if acc, aerr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); aerr == nil && acc != 0 {
					tcpListeners++
				}
			}
		}
	}
	sort.Strings(udpSockets)
	return udpSockets, tcpListeners, true
}
