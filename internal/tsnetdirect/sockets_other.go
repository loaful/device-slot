//go:build !unix

package tsnetdirect

func inspectProcessSockets() (udpSockets []string, tcpListeners int, ok bool) {
	return nil, -1, false
}
