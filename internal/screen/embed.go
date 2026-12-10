// Package screen implements the host-managed Android screen streaming and
// typed input engine backed by the pinned official scrcpy-server v5.0.1 binary
// (v0.5.0 spec §3).
//
// Security invariants enforced here and verified by internal/archtest:
//   - Transitively zero os/exec or process execution.
//   - Zero TCP/UDP/HTTP listeners (AF_UNIX screen.sock only).
//   - All device I/O goes strictly through adbbridge.HostBridge.
//   - Embedded scrcpy-server v5.0.1 bytes are SHA-256 verified before push and
//     verified again on device read-back before launch.
package screen

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// ScrcpyVersion is the exact client/server version string enforced by
	// scrcpy-server v5.0.1 (Options.java parse()).
	ScrcpyVersion = "5.0.1"

	// PinnedJarSize is the exact byte size of official scrcpy-server-v5.0.1.
	PinnedJarSize = 733930

	// PinnedJarSHA256 is the exact SHA-256 hex digest of official
	// scrcpy-server-v5.0.1 matching upstream SHA256SUMS.txt.
	PinnedJarSHA256 = "764eb6f79811d5211fe9df341120882ba9994c7a61b897d7bf3fb662e53bc536"
)

//go:embed assets/scrcpy-server-v5.0.1.gz
var embeddedServerJarGZ string

//go:embed assets/NOTICE
var EmbeddedNotice string

var verifiedEmbeddedJarOnce = sync.OnceValues(func() ([]byte, error) {
	zr, err := gzip.NewReader(strings.NewReader(embeddedServerJarGZ))
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open embedded scrcpy-server jar gzip: %v", err)
	}
	defer zr.Close()
	b, err := io.ReadAll(io.LimitReader(zr, PinnedJarSize+1))
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "decompress embedded scrcpy-server jar: %v", err)
	}
	if err := VerifyJarBytes(b); err != nil {
		return nil, err
	}
	return b, nil
})

// VerifyEmbeddedJar decompresses and verifies the compiled-in scrcpy-server
// v5.0.1 bytes against PinnedJarSize and PinnedJarSHA256 and returns a fresh copy.
func VerifyEmbeddedJar() ([]byte, error) {
	b, err := verifiedEmbeddedJarOnce()
	if err != nil {
		return nil, err
	}
	return bytes.Clone(b), nil
}

// VerifyJarBytes checks that data has the exact pinned size and SHA-256 digest
// of official scrcpy-server-v5.0.1.
func VerifyJarBytes(data []byte) error {
	if len(data) != PinnedJarSize {
		return envelope.New(
			envelope.CodeInternal,
			"scrcpy-server jar size mismatch: got %d bytes, want %d",
			len(data), PinnedJarSize,
		)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != PinnedJarSHA256 {
		return envelope.New(
			envelope.CodeInternal,
			"scrcpy-server jar SHA-256 mismatch: got %s, want %s",
			got, PinnedJarSHA256,
		)
	}
	return nil
}

// JarPathFor returns the generation-unique device temp path for a screen
// session jar on Android.
func JarPathFor(fence uint64, scidHex string) string {
	return fmt.Sprintf("/data/local/tmp/ds-screen-%d-%s.jar", fence, scidHex)
}
