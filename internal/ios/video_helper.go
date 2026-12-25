package ios

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

// The video helper makes H.264 of WebDriverAgent's JPEGs with the Mac's own
// encoder, which Go reaches only with cgo. videohelper/main.swift describes what
// is said on its pipes; internal/ioshost talks to it.
//
//go:embed videohelper/main.swift
var videoHelperSource []byte

const videoHelperBuildTimeout = 5 * time.Minute

// videoHelperPath names the helper after its source, so that another version of
// device-slot never runs it.
func videoHelperPath(stateDir string) string {
	sum := sha256.Sum256(videoHelperSource)
	return filepath.Join(stateDir, "ios", "video-helper-"+hex.EncodeToString(sum[:8]))
}

// FindVideoHelper returns the video helper that BuildVideoHelper made for this
// version of device-slot, or "".
func FindVideoHelper(stateDir string) string {
	if strings.TrimSpace(stateDir) == "" {
		return ""
	}
	path := videoHelperPath(stateDir)
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return ""
	}
	return path
}

// BuildVideoHelper compiles the video helper with the swiftc that xcrun finds
// and returns its path. One that is there already stays until the new one takes
// its place.
func (r Runner) BuildVideoHelper(ctx context.Context, getenv func(string) string, stateDir string) (string, error) {
	xcrun, err := r.FindXcrun(getenv)
	if err != nil {
		return "", err
	}
	path := videoHelperPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", envelope.New(envelope.CodeInternal, "create the video helper's directory: %v", err)
	}
	stage, err := os.MkdirTemp(filepath.Dir(path), ".video-helper-*")
	if err != nil {
		return "", envelope.New(envelope.CodeInternal, "stage the video helper: %v", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	src, bin := filepath.Join(stage, "main.swift"), filepath.Join(stage, "video-helper")
	if err := os.WriteFile(src, videoHelperSource, 0o600); err != nil {
		return "", envelope.New(envelope.CodeInternal, "stage the video helper: %v", err)
	}

	ctx, cancel := context.WithTimeout(ctx, videoHelperBuildTimeout)
	defer cancel()
	var out bytes.Buffer
	err = runTracked(ctx, nil, xcrun, []string{"--sdk", "macosx", "swiftc", "-O", "-swift-version", "5", "-o", bin, src}, r.baseEnv(), nil, nil, &out)
	if ctx.Err() == context.DeadlineExceeded {
		return "", envelope.New(envelope.CodeInternal, "swiftc timed out after %s", videoHelperBuildTimeout)
	}
	if err != nil {
		detail := strings.TrimSpace(sanitize.Strip(out.String()))
		if len(detail) > 600 {
			detail = detail[len(detail)-600:]
		}
		return "", envelope.New(envelope.CodeInternal, "swiftc: %v: %s", err, detail)
	}
	if err := os.Chmod(bin, 0o700); err != nil {
		return "", envelope.New(envelope.CodeInternal, "swiftc made no video helper: %v", err)
	}
	if err := os.Rename(bin, path); err != nil {
		return "", envelope.New(envelope.CodeInternal, "put the video helper in place: %v", err)
	}
	return path, nil
}
