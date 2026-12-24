//go:build !darwin

package ios

func running(pid int) bool { return pidAlive(pid) }
