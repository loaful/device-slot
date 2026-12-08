//go:build !darwin && !linux

package cli

func disableTTYEcho(int) (func(), bool) {
	return func() {}, false
}
