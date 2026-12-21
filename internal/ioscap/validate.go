// Package ioscap implements the Layer 3 iOS capability driver (cap/ios and
// cap/info) over a Layer 2 session.Dispatcher, staged-archive entry-type
// validation before os.OpenRoot extraction, and the Caller-side 0600 AF_UNIX
// ios.sock bridge. It never imports internal/ios or os/exec and never opens any
// TCP/UDP/HTTP listener (enforced by internal/archtest).
package ioscap

import (
	"path"
	"regexp"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	// MaxInstallArchiveBytes is the 2 GiB streaming cap for .app tar / .ipa
	// install uploads (v1.0.0 spec §4.2).
	MaxInstallArchiveBytes int64 = 2 << 30
	// MaxPushFileBytes caps a single file upload via `ios push`.
	MaxPushFileBytes int64 = 256 << 20
	// MaxPullFileBytes caps a single file download via `ios pull`.
	MaxPullFileBytes int64 = 256 << 20
	// MaxScreenshotBytes caps a captured PNG screenshot payload.
	MaxScreenshotBytes int64 = 32 << 20
	// MaxLogsBytes caps bounded simulator log streams.
	MaxLogsBytes int64 = 4 << 20
	// MaxRPCHeaderBytes caps one length-prefixed JSON RPC header frame.
	MaxRPCHeaderBytes = 64 * 1024
	// StreamChunkBytes is the chunk size for binary stream frames.
	StreamChunkBytes = 32 * 1024

	maxBundleIDLen        = 255
	maxChildEnvVars       = 64
	maxChildEnvValueBytes = 4096
)

var (
	bundleIDRe    = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	childEnvKeyRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
)

// ValidateBundleID checks that bundleID is a valid reverse-DNS bundle
// identifier and denies Apple system bundles (com.apple.*) and WDA runner
// bundles (v1.0.0 spec §4.2).
func ValidateBundleID(bundleID string) error {
	if bundleID == "" || len(bundleID) > maxBundleIDLen || !bundleIDRe.MatchString(bundleID) {
		return envelope.New(envelope.CodeInvalidInput, "invalid reverse-DNS bundle identifier")
	}
	low := strings.ToLower(bundleID)
	if strings.HasPrefix(low, "com.apple.") {
		return envelope.New(envelope.CodeGuardRefused, "system bundle %q is denied", bundleID)
	}
	if strings.Contains(low, "webdriveragentrunner") ||
		strings.HasPrefix(low, "com.loaful.device-slot.wda.") ||
		strings.HasSuffix(low, ".xctrunner") {
		return envelope.New(envelope.CodeGuardRefused, "WDA runner bundle %q is denied", bundleID)
	}
	return nil
}

// ValidateEnv enforces spec §4.2 launch env rules: keys match
// ^[A-Z_][A-Z0-9_]{0,63}$, DYLD_* is denied, and values contain no NUL bytes.
func ValidateEnv(env map[string]string) error {
	if len(env) > maxChildEnvVars {
		return envelope.New(envelope.CodeInvalidInput, "too many environment variables (max %d)", maxChildEnvVars)
	}
	for k, v := range env {
		if !childEnvKeyRe.MatchString(k) {
			return envelope.New(envelope.CodeInvalidInput, "invalid env key %q", sanitize.Strip(k))
		}
		if strings.HasPrefix(k, "DYLD_") {
			return envelope.New(envelope.CodeGuardRefused, "DYLD_* environment variables are denied")
		}
		if len(v) > maxChildEnvValueBytes || strings.ContainsRune(v, 0) {
			return envelope.New(envelope.CodeInvalidInput, "invalid env value for %q", k)
		}
	}
	return nil
}

// ValidateRelPath validates a clean relative path inside an app data container
// or archive (no leading /, no .., no NUL, no backslashes).
func ValidateRelPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid relative path")
	}
	if strings.HasPrefix(raw, "/") {
		return "", envelope.New(envelope.CodeInvalidInput, "path must be relative")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", envelope.New(envelope.CodeInvalidInput, "path cannot contain '..'")
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid relative path")
	}
	return cleaned, nil
}

// downloadLimitForOp returns the hard response-stream byte ceiling for a
// streaming cap/ios operation, or 0 for console launch streams bounded by
// process lifetime / context cancellation.
func downloadLimitForOp(op string) int64 {
	switch op {
	case OpScreenshot:
		return MaxScreenshotBytes
	case OpLogs:
		return MaxLogsBytes
	case OpPull:
		return MaxPullFileBytes
	default:
		return 0
	}
}
