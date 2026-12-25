package upgrade

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// PinnedWDAVersion is the pinned appium/WebDriverAgent release tag verified
	// against Xcode 27.0 / iOS 27.0 simulator in v1.0.0 Goal 02 Slice 1.
	PinnedWDAVersion = "v16.15.3"
	// PinnedWDAURL is the third-party GitHub source archive for PinnedWDAVersion.
	// This download is opt-in under `lend setup --ios` (never the device-slot
	// Releases feed and never routed through Process.Releases; spec §5).
	PinnedWDAURL = "https://github.com/appium/WebDriverAgent/archive/refs/tags/v16.15.3.tar.gz"
	// PinnedWDASHA256 is the compiled-in SHA-256 hex digest of PinnedWDAURL.
	PinnedWDASHA256 = "a232b9faaa47e33d5348dea362910a772ebf6f3b405d2a680ba9d488e30266e5"

	// WDAProvenanceFilename records verified pinned-archive provenance inside
	// the extracted pinned WDA source cache so unverified local trees can never
	// masquerade as a verified pinned cache hit (S3-2).
	WDAProvenanceFilename = ".device-slot-wda-provenance.json"

	maxPinnedArchiveBytes = 128 << 20 // 128 MiB compressed archive cap
	maxWDAExtractedBytes  = 512 << 20 // 512 MiB extracted tree cap
	maxWDAArchiveEntries  = 20000
	maxWDASymlinkHops     = 32
	pinnedDownloadTimeout = 5 * time.Minute
)

type wdaSourceProvenance struct {
	URL        string `json:"url"`
	ArchiveSHA string `json:"archive_sha256"`
	TreeSHA256 string `json:"tree_sha256"`
}

// PinnedFetchConfig is the opt-in download of one third-party archive that is
// pinned by its SHA-256 (v1.0.0 spec §5): WebDriverAgent's source, or idb's
// release with sim-video.
type PinnedFetchConfig struct {
	URL            string       // defaults to the pinned URL
	ExpectedSHA256 string       // defaults to the pinned digest
	DestDir        string       // where the source tree, or sim-video, goes
	Client         *http.Client // optional HTTP client (tests inject TLS/loopback client)
	UserAgent      string
	// AllowLoopbackHTTP permits plain http:// ONLY for literal loopback hosts
	// (127.0.0.1 / ::1) in unit tests; production always requires https://.
	AllowLoopbackHTTP bool
}

// FetchAndExtractWDAArchive downloads the pinned WebDriverAgent .tar.gz archive
// (fetchPinned) and extracts it root-confined via os.OpenRoot into cfg.DestDir.
// Returns the path to the directory containing WebDriverAgent.xcodeproj.
func FetchAndExtractWDAArchive(ctx context.Context, cfg PinnedFetchConfig) (string, error) {
	cfg.URL = cmp.Or(strings.TrimSpace(cfg.URL), PinnedWDAURL)
	cfg.ExpectedSHA256 = cmp.Or(strings.TrimSpace(cfg.ExpectedSHA256), PinnedWDASHA256)
	var dir string
	err := fetchPinned(ctx, cfg, "WDA", "pass --wda-project <local-dir-or-tar.gz> for zero-network WDA preparation", func(tarball string) (err error) {
		dir, err = extractWDATarGzToDir(tarball, cfg.DestDir, &wdaSourceProvenance{
			URL:        cfg.URL,
			ArchiveSHA: strings.ToLower(cfg.ExpectedSHA256),
		})
		return err
	})
	return dir, err
}

// fetchPinned downloads the archive of cfg over https (with https-only
// redirects) beside cfg.DestDir, verifies its SHA-256 and hands it to use, after
// which it is gone. what names it in errors.
func fetchPinned(ctx context.Context, cfg PinnedFetchConfig, what, hint string, use func(tarball string) error) error {
	if strings.TrimSpace(cfg.DestDir) == "" {
		return envelope.New(envelope.CodeInvalidInput, "%s destination directory is required", what)
	}
	wantDigest := strings.ToLower(cfg.ExpectedSHA256)
	if b, err := hex.DecodeString(wantDigest); err != nil || len(b) != sha256.Size {
		return verification("compiled %s SHA-256 digest is malformed", what)
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" {
		return envelope.New(envelope.CodeInvalidInput, "invalid %s archive URL", what)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !cfg.AllowLoopbackHTTP || !isLoopbackHost(u.Hostname()) {
			return verification("refusing non-https %s archive URL scheme %q", what, u.Scheme)
		}
	default:
		return verification("refusing unsupported %s archive URL scheme %q", what, u.Scheme)
	}

	parentDir := filepath.Dir(filepath.Clean(cfg.DestDir))
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create %s parent dir: %v", what, err)
	}

	workDir, err := os.MkdirTemp(parentDir, ".fetch-*")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "create %s fetch scratch dir: %v", what, err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	if err := os.Chmod(workDir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "chmod %s fetch scratch dir: %v", what, err)
	}

	dlCtx, cancel := context.WithTimeout(ctx, pinnedDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return unreachable("build %s archive request: %v", what, err)
	}
	req.Header.Set("Accept", "application/octet-stream")
	if cfg.UserAgent != "" {
		req.Header.Set("User-Agent", cfg.UserAgent)
	}
	client := http.Client{CheckRedirect: sameSchemeRedirects}
	if cfg.Client != nil {
		client.Transport = cfg.Client.Transport
		client.Timeout = cfg.Client.Timeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return envelope.New(envelope.CodeReleaseUnreachable, "download %s archive: %v", what, err).
			WithHint("pass --wda-project <local-dir-or-tar.gz> for zero-network WDA preparation")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return envelope.New(envelope.CodeReleaseUnreachable, "download %s archive: HTTP %d", what, resp.StatusCode).
			WithHint("pass --wda-project <local-dir-or-tar.gz> for zero-network WDA preparation")
	}

	tarballPath := filepath.Join(workDir, "archive.tar.gz")
	tf, err := os.OpenFile(tarballPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "create %s archive temp file: %v", what, err)
	}
	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tf, hasher), io.LimitReader(resp.Body, maxPinnedArchiveBytes+1))
	closeErr := tf.Close()
	if copyErr != nil {
		return envelope.New(envelope.CodeReleaseUnreachable, "read %s archive: %v", what, copyErr)
	}
	if closeErr != nil {
		return envelope.New(envelope.CodeInternal, "close %s archive temp file: %v", what, closeErr)
	}
	if n > maxPinnedArchiveBytes {
		return verification("%s archive exceeds %d-byte size limit", what, maxPinnedArchiveBytes)
	}
	gotDigest := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotDigest), []byte(wantDigest)) != 1 {
		return envelope.New(
			envelope.CodeReleaseVerificationFailed,
			"%s archive SHA-256 %s does not match pinned digest %s", what, gotDigest, wantDigest,
		).WithHint("nothing was extracted; " + hint)
	}

	return use(tarballPath)
}

// IsVerifiedWDASource reports whether dir holds an intact WebDriverAgent source
// tree previously extracted and SHA-256 verified by FetchAndExtractWDAArchive
// for the exact expectedURL and expectedSHA256 (S3-2).
func IsVerifiedWDASource(dir, expectedURL, expectedSHA256 string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	if strings.TrimSpace(expectedURL) == "" {
		expectedURL = PinnedWDAURL
	}
	wantDigest := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if wantDigest == "" {
		wantDigest = PinnedWDASHA256
	}
	if xfi, err := os.Stat(filepath.Join(dir, "WebDriverAgent.xcodeproj")); err != nil || !xfi.IsDir() {
		return false
	}
	provPath := filepath.Join(dir, WDAProvenanceFilename)
	fi, err := os.Lstat(provPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 8192 {
		return false
	}
	raw, err := os.ReadFile(provPath)
	if err != nil {
		return false
	}
	var prov wdaSourceProvenance
	if err := json.Unmarshal(raw, &prov); err != nil {
		return false
	}
	if prov.URL != expectedURL {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(prov.ArchiveSHA)), []byte(wantDigest)) != 1 {
		return false
	}
	if len(prov.TreeSHA256) != sha256.Size*2 {
		return false
	}
	liveTreeSHA, err := computeWDATreeSHA256(dir)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(liveTreeSHA), []byte(strings.ToLower(prov.TreeSHA256))) == 1
}

// ExtractWDATarGzToDir extracts a local .tar.gz archive root-confined via
// os.OpenRoot into a fresh staging directory, locates the WebDriverAgent
// project root (unwrapping a single top-level directory if present), and swaps
// it atomically into destDir without writing pinned-fetch provenance.
func ExtractWDATarGzToDir(tarballPath, destDir string) (string, error) {
	return extractWDATarGzToDir(tarballPath, destDir, nil)
}

func extractWDATarGzToDir(tarballPath, destDir string, prov *wdaSourceProvenance) (string, error) {
	destDir = filepath.Clean(destDir)
	parentDir := filepath.Dir(destDir)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return "", envelope.New(envelope.CodeInternal, "create WDA parent dir: %v", err)
	}
	stageDir, err := os.MkdirTemp(parentDir, ".wda-extract-*")
	if err != nil {
		return "", envelope.New(envelope.CodeInternal, "create WDA extract staging dir: %v", err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return "", envelope.New(envelope.CodeInternal, "chmod WDA extract staging dir: %v", err)
	}

	if err := ExtractTarGzRootConfined(tarballPath, stageDir); err != nil {
		return "", err
	}

	// Unwrap single top-level directory (e.g. WebDriverAgent-16.15.3/) when it
	// contains WebDriverAgent.xcodeproj.
	srcRoot := stageDir
	if _, serr := os.Stat(filepath.Join(stageDir, "WebDriverAgent.xcodeproj")); serr != nil {
		entries, rerr := os.ReadDir(stageDir)
		if rerr != nil {
			return "", envelope.New(envelope.CodeInternal, "inspect extracted WDA archive: %v", rerr)
		}
		var dirs []string
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, e.Name())
			}
		}
		if len(dirs) == 1 {
			cand := filepath.Join(stageDir, dirs[0])
			if _, serr := os.Stat(filepath.Join(cand, "WebDriverAgent.xcodeproj")); serr == nil {
				srcRoot = cand
			}
		}
	}
	if _, serr := os.Stat(filepath.Join(srcRoot, "WebDriverAgent.xcodeproj")); serr != nil {
		return "", envelope.New(envelope.CodeReleaseVerificationFailed, "extracted WDA archive does not contain WebDriverAgent.xcodeproj")
	}

	// Remove any archive-supplied provenance file so an untrusted archive can
	// never forge pinned provenance, then stamp verified provenance only when
	// called from FetchAndExtractWDAArchive.
	_ = os.Remove(filepath.Join(srcRoot, WDAProvenanceFilename))
	if prov != nil {
		treeSHA, terr := computeWDATreeSHA256(srcRoot)
		if terr != nil {
			return "", envelope.New(envelope.CodeInternal, "hash extracted WDA tree: %v", terr)
		}
		rec := *prov
		rec.TreeSHA256 = treeSHA
		raw, merr := json.Marshal(rec)
		if merr != nil {
			return "", envelope.New(envelope.CodeInternal, "marshal WDA provenance: %v", merr)
		}
		if werr := os.WriteFile(filepath.Join(srcRoot, WDAProvenanceFilename), raw, 0o600); werr != nil {
			return "", envelope.New(envelope.CodeInternal, "write WDA provenance: %v", werr)
		}
	}

	// Atomically move srcRoot into destDir (backup old destDir if present so
	// failure restores cleanly).
	var backupDir string
	if _, err := os.Lstat(destDir); err == nil {
		backupDir = filepath.Join(parentDir, fmt.Sprintf(".wda-prev-%d", time.Now().UnixNano()))
		if err := os.Rename(destDir, backupDir); err != nil {
			return "", envelope.New(envelope.CodeInternal, "rotate previous WDA source dir: %v", err)
		}
	}
	if err := os.Rename(srcRoot, destDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, destDir)
		}
		return "", envelope.New(envelope.CodeInternal, "install extracted WDA source dir: %v", err)
	}
	if srcRoot == stageDir {
		cleanupStage = false
	}
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return destDir, nil
}

func computeWDATreeSHA256(rootDir string) (string, error) {
	type entry struct {
		rel  string
		mode fs.FileMode
	}
	var list []entry
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || rel == WDAProvenanceFilename {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		list = append(list, entry{rel: rel, mode: info.Mode()})
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].rel < list[j].rel })
	h := sha256.New()
	for _, e := range list {
		full := filepath.Join(rootDir, filepath.FromSlash(e.rel))
		switch {
		case e.mode.IsDir():
			fmt.Fprintf(h, "D %s\n", e.rel)
		case e.mode&os.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(h, "L %s -> %s\n", e.rel, target)
		case e.mode.IsRegular():
			f, err := os.Open(full)
			if err != nil {
				return "", err
			}
			fh := sha256.New()
			_, cerr := io.Copy(fh, f)
			_ = f.Close()
			if cerr != nil {
				return "", cerr
			}
			fmt.Fprintf(h, "F %s %x\n", e.rel, fh.Sum(nil))
		default:
			return "", fmt.Errorf("unexpected file type %v in WDA source tree", e.mode)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func wdaTarStreamCap(maxExtracted int64, maxEntries int) int64 {
	overhead := int64(maxEntries)*4096 + 64*1024
	if maxExtracted >= math.MaxInt64-overhead-1 {
		return math.MaxInt64 - 1
	}
	return maxExtracted + overhead
}

func openLimitedWDATar(tarballPath string, streamCap int64) (*tar.Reader, *io.LimitedReader, func(), error) {
	f, err := os.Open(tarballPath)
	if err != nil {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "open WDA archive %s: %v", filepath.Base(tarballPath), err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, verification("WDA archive is not valid gzip: %v", err)
	}
	lr := &io.LimitedReader{R: gz, N: streamCap + 1}
	cleanup := func() {
		_ = gz.Close()
		_ = f.Close()
	}
	return tar.NewReader(lr), lr, cleanup, nil
}

// ExtractTarGzRootConfined extracts a .tar.gz strictly inside destDir using
// os.OpenRoot, validating EVERY entry BEFORE writing:
//   - regular files, directories, and relative symlinks resolving inside root only;
//   - device nodes, FIFOs, sockets, hard links, absolute paths, and `..` escapes
//     are rejected before any write occurs.
func ExtractTarGzRootConfined(tarballPath, destDir string) error {
	// Pass 1: validate EVERY archive entry before touching destDir.
	if err := validateWDATarGz(tarballPath); err != nil {
		return err
	}

	streamCap := wdaTarStreamCap(maxWDAExtractedBytes, maxWDAArchiveEntries)
	tr, lr, cleanup, err := openLimitedWDATar(tarballPath, streamCap)
	if err != nil {
		return err
	}
	defer cleanup()

	root, err := os.OpenRoot(destDir)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "open root %s: %v", destDir, err)
	}
	defer root.Close()

	var totalBytes int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if lr.N == 0 {
				return verification("WDA archive uncompressed stream exceeds limit (%d bytes)", maxWDAExtractedBytes)
			}
			break
		}
		if err != nil {
			if lr.N == 0 {
				return verification("WDA archive uncompressed stream exceeds limit (%d bytes)", maxWDAExtractedBytes)
			}
			return verification("read WDA tar archive: %v", err)
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		rel, err := cleanConfinedTarPath(hdr.Name)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := mkdirAllRoot(root, rel); err != nil {
				return envelope.New(envelope.CodeInternal, "create extracted dir %s: %v", rel, err)
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxWDAExtractedBytes || totalBytes > maxWDAExtractedBytes-hdr.Size {
				return verification("WDA archive exceeds extracted size limit (%d bytes)", maxWDAExtractedBytes)
			}
			if dir := path.Dir(rel); dir != "." {
				if err := mkdirAllRoot(root, dir); err != nil {
					return envelope.New(envelope.CodeInternal, "create parent dir for %s: %v", rel, err)
				}
			}
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm == 0 {
				perm = 0o644
			}
			// Never preserve setuid/setgid/sticky bits.
			perm &^= 0o7000
			// Ensure owner read/write so later cleanup & xcodebuild work.
			perm |= 0o600
			out, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
			if err != nil {
				return envelope.New(envelope.CodeInternal, "create extracted file %s: %v", rel, err)
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, hdr.Size+1))
			closeErr := out.Close()
			if copyErr != nil {
				if lr.N == 0 {
					return verification("WDA archive uncompressed stream exceeds limit (%d bytes)", maxWDAExtractedBytes)
				}
				return verification("extract file %s: %v", rel, errors.Join(copyErr, closeErr))
			}
			if closeErr != nil {
				return verification("extract file %s: %v", rel, closeErr)
			}
			if n != hdr.Size {
				return verification("extract file %s: truncated or oversized entry", rel)
			}
			totalBytes += n
			if totalBytes > maxWDAExtractedBytes {
				return verification("WDA archive exceeds extracted size limit (%d bytes)", maxWDAExtractedBytes)
			}
		case tar.TypeSymlink:
			if dir := path.Dir(rel); dir != "." {
				if err := mkdirAllRoot(root, dir); err != nil {
					return envelope.New(envelope.CodeInternal, "create symlink parent %s: %v", rel, err)
				}
			}
			if err := root.Symlink(hdr.Linkname, rel); err != nil {
				return envelope.New(envelope.CodeInternal, "create symlink %s: %v", rel, err)
			}
		default:
			return verification("unsupported tar entry type %q for %s", hdr.Typeflag, rel)
		}
	}
	return nil
}

func validateWDATarGz(tarballPath string) error {
	return validateWDATarGzWithLimits(tarballPath, maxWDAExtractedBytes, maxWDAArchiveEntries)
}

func validateWDATarGzWithLimits(tarballPath string, maxExtracted int64, maxEntries int) error {
	streamCap := wdaTarStreamCap(maxExtracted, maxEntries)
	tr, lr, cleanup, err := openLimitedWDATar(tarballPath, streamCap)
	if err != nil {
		return err
	}
	defer cleanup()

	seenPaths := map[string]bool{}
	var allPaths []string
	symlinks := map[string]string{}
	var (
		entries    int
		totalBytes int64
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if lr.N == 0 {
				return verification("WDA archive uncompressed stream exceeds limit (%d bytes)", maxExtracted)
			}
			break
		}
		if err != nil {
			if lr.N == 0 {
				return verification("WDA archive uncompressed stream exceeds limit (%d bytes)", maxExtracted)
			}
			return verification("read WDA tar archive: %v", err)
		}
		entries++
		if entries > maxEntries {
			return verification("WDA archive exceeds %d entries", maxEntries)
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		rel, err := cleanConfinedTarPath(hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if rel != "." {
				if seenPaths[rel] {
					return verification("WDA archive contains duplicate entry %q", rel)
				}
				seenPaths[rel] = true
				allPaths = append(allPaths, rel)
			}
		case tar.TypeReg:
			if rel == "." {
				return verification("unsafe WDA archive path %q", hdr.Name)
			}
			if seenPaths[rel] {
				return verification("WDA archive contains duplicate entry %q", rel)
			}
			seenPaths[rel] = true
			allPaths = append(allPaths, rel)
			if hdr.Size < 0 {
				return verification("invalid file size %d for %s", hdr.Size, rel)
			}
			if hdr.Size > maxExtracted || totalBytes > maxExtracted-hdr.Size {
				return verification("WDA archive exceeds extracted size limit (%d bytes)", maxExtracted)
			}
			totalBytes += hdr.Size
		case tar.TypeSymlink:
			if rel == "." {
				return verification("unsafe WDA archive symlink path %q", hdr.Name)
			}
			if seenPaths[rel] {
				return verification("WDA archive contains duplicate entry %q", rel)
			}
			seenPaths[rel] = true
			allPaths = append(allPaths, rel)
			if err := validateConfinedSymlink(rel, hdr.Linkname); err != nil {
				return err
			}
			symlinks[rel] = hdr.Linkname
		case tar.TypeLink:
			return verification("WDA archive contains disallowed hard link %q", rel)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return verification("WDA archive contains disallowed special entry %q (type %q)", rel, hdr.Typeflag)
		default:
			return verification("WDA archive contains unsupported entry type %q for %q", hdr.Typeflag, rel)
		}
	}
	for _, p := range allPaths {
		if err := checkNoWDASymlinkAncestor(p, symlinks); err != nil {
			return err
		}
	}
	if err := validateWDASymlinkChains(symlinks); err != nil {
		return err
	}
	return nil
}

func validateWDASymlinkTarget(relPath, target string) error {
	if target == "" || strings.ContainsRune(target, 0) || strings.Contains(target, `\`) {
		return verification("unsafe symlink target %q for %s", target, relPath)
	}
	if strings.HasPrefix(target, "/") || path.IsAbs(target) {
		return verification("absolute symlink target %q for %s not allowed", target, relPath)
	}
	return nil
}

func checkNoWDASymlinkAncestor(relPath string, symlinks map[string]string) error {
	parts := strings.Split(relPath, "/")
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		if _, isLink := symlinks[prefix]; isLink {
			return verification("WDA archive entry %q traverses symlink ancestor %q", relPath, prefix)
		}
	}
	return nil
}

func resolveWDASymlink(start string, symlinks map[string]string) error {
	target, ok := symlinks[start]
	if !ok {
		return nil
	}
	if err := validateWDASymlinkTarget(start, target); err != nil {
		return err
	}
	var stack []string
	if baseDir := path.Dir(start); baseDir != "." && baseDir != "" {
		stack = strings.Split(baseDir, "/")
	}
	remaining := strings.Split(target, "/")
	hops := 0
	for len(remaining) > 0 {
		seg := remaining[0]
		remaining = remaining[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(stack) == 0 {
				return verification("WDA archive symlink chain at %q escapes root", start)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, seg)
		candidate := strings.Join(stack, "/")
		if linkTarget, isLink := symlinks[candidate]; isLink {
			hops++
			if hops > maxWDASymlinkHops {
				return verification("WDA archive symlink cycle or excessive indirection at %q", start)
			}
			if err := validateWDASymlinkTarget(candidate, linkTarget); err != nil {
				return err
			}
			stack = stack[:len(stack)-1]
			parts := strings.Split(linkTarget, "/")
			next := make([]string, 0, len(parts)+len(remaining))
			next = append(next, parts...)
			next = append(next, remaining...)
			remaining = next
		}
	}
	return nil
}

func validateWDASymlinkChains(symlinks map[string]string) error {
	if len(symlinks) == 0 {
		return nil
	}
	starts := make([]string, 0, len(symlinks))
	for start := range symlinks {
		starts = append(starts, start)
	}
	sort.Strings(starts)
	for _, start := range starts {
		if err := resolveWDASymlink(start, symlinks); err != nil {
			return err
		}
	}
	return nil
}

func cleanConfinedTarPath(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.Contains(name, `\`) {
		return "", verification("unsafe WDA archive path %q", name)
	}
	if strings.HasPrefix(name, "/") || path.IsAbs(name) {
		return "", verification("absolute WDA archive path %q not allowed", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", verification("parent traversal in WDA archive path %q not allowed", name)
		}
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", verification("unsafe WDA archive path %q", name)
	}
	return clean, nil
}

func validateConfinedSymlink(relPath, target string) error {
	if err := validateWDASymlinkTarget(relPath, target); err != nil {
		return err
	}
	resolved := path.Clean(path.Join(path.Dir(relPath), target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return verification("escaping symlink %s -> %s not allowed", relPath, target)
	}
	return nil
}

func mkdirAllRoot(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			if fi, serr := root.Stat(cur); serr == nil && fi.IsDir() {
				continue
			}
			return err
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
