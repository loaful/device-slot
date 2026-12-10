//go:build linux

package store

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

// VerifyUnixPeerUID verifies via SO_PEERCRED that the connected AF_UNIX
// peer process runs under the current effective UID.
func VerifyUnixPeerUID(fd int) error {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "read unix peer credentials: %v", err)
	}
	if int(cred.Uid) != os.Geteuid() {
		return envelope.New(envelope.CodeInvalidInput, "unix control socket peer uid %d does not match current user", cred.Uid)
	}
	return nil
}
