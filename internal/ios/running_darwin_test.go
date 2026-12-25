package ios

import "golang.org/x/sys/unix"

// running says whether pid can still do something. A process that the kernel is
// already taking down cannot, and yet kill(pid, 0) finds it until its parent has
// collected it: for a grandchild that is launchd, a moment after Stop returned.
func running(pid int) bool {
	const pWExit, sZomb = 0x2000, 5 // P_WEXIT and SZOMB of <sys/proc.h>
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return pidAlive(pid)
	}
	return k.Proc.P_flag&pWExit == 0 && k.Proc.P_stat != sZomb
}
