package upgrade

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// PinnedSimVideoURL is the release of facebook/idb (MIT) whose sim-video makes
	// the picture of a simulator. Like WebDriverAgent's source it is fetched by
	// `lend setup --ios` alone, and nothing else of the archive is kept.
	PinnedSimVideoURL = "https://github.com/facebook/idb/releases/download/v1.8.0/idb-companion.macos-arm64.tar.gz"
	// PinnedSimVideoSHA256 is the digest of that archive.
	PinnedSimVideoSHA256 = "0c6712efea15926e163160bce2295c02a01dd26b2e488089536e2f18028c4c3a"

	simVideoName = "sim-video"
)

// FetchSimVideo downloads the pinned archive (fetchPinned) and puts its
// sim-video into cfg.DestDir, in one step once it is whole and verified.
func FetchSimVideo(ctx context.Context, cfg PinnedFetchConfig) error {
	cfg.URL = cmp.Or(strings.TrimSpace(cfg.URL), PinnedSimVideoURL)
	cfg.ExpectedSHA256 = cmp.Or(strings.TrimSpace(cfg.ExpectedSHA256), PinnedSimVideoSHA256)
	hint := "without sim-video the picture of a simulator is WebDriverAgent's MJPEG; pass --wda-project <local-dir-or-tar.gz> to set up without network"
	return fetchPinned(ctx, cfg, simVideoName, hint, func(tarball string) error {
		staged := filepath.Join(filepath.Dir(tarball), simVideoName)
		// The digest vouches for the archive, and only this one name is read.
		if err := extractFile(tarball, simVideoName, staged, func(string) error { return nil }); err != nil {
			return err
		}
		if err := os.MkdirAll(cfg.DestDir, 0o700); err != nil {
			return envelope.New(envelope.CodeInternal, "create sim-video dir: %v", err)
		}
		if err := os.Rename(staged, filepath.Join(cfg.DestDir, simVideoName)); err != nil {
			return envelope.New(envelope.CodeInternal, "install sim-video: %v", err)
		}
		return nil
	})
}
