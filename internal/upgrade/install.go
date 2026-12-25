package upgrade

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// ChecksumsName is the manifest scripts/dist.sh publishes next to the tarballs.
	ChecksumsName = "SHA256SUMS"
	// BinaryName is the executable inside each release tarball.
	BinaryName = "device-slot"

	maxChecksumsBytes = 64 << 10
	maxTarballBytes   = 256 << 20
	downloadTimeout   = 10 * time.Minute
)

// AssetURL is the download URL of one file of release tag.
func (s *Source) AssetURL(tag, name string) string {
	return s.releasesURL() + "/download/" + tag + "/" + name
}

// sameSchemeRedirects refuses a redirect that leaves https for http and caps
// the chain, so a release download (which GitHub redirects to its object
// store) cannot be silently downgraded.
func sameSchemeRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %s", req.URL.Scheme)
	}
	return nil
}

// get fetches u and returns at most limit bytes of its body.
func (s *Source) get(ctx context.Context, u string, limit int64, accept string) ([]byte, error) {
	resp, err := s.open(ctx, u, accept)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, unreachable("reading %s: %v", u, err)
	}
	if int64(len(body)) > limit {
		return nil, unreachable("%s is larger than %d bytes", u, limit)
	}
	return body, nil
}

// open issues a GET, following redirects under sameSchemeRedirects, and
// returns the response when its status is 200.
func (s *Source) open(ctx context.Context, u, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, unreachable("bad release URL %s: %v", u, err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if s.UserAgent != "" {
		req.Header.Set("User-Agent", s.UserAgent)
	}
	client := http.Client{CheckRedirect: sameSchemeRedirects}
	if s.Client != nil {
		client.Transport, client.Timeout = s.Client.Transport, s.Client.Timeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, unreachable("GET %s: %v", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, unreachable("GET %s: HTTP %d", u, resp.StatusCode)
	}
	return resp, nil
}

// Download fetches the tarball of release tag for goos/goarch into workDir,
// verifies its SHA-256 against the release's SHA256SUMS, and extracts the
// device-slot executable to a new file in workDir, returning its path. Nothing
// outside workDir is written, and no archive entry name is ever used as a path.
func (s *Source) Download(ctx context.Context, tag, goos, goarch, workDir string) (string, error) {
	if !releaseTag.MatchString(tag) {
		return "", verification("refusing to download unexpected release tag %q", tag)
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	asset := AssetName(tag, goos, goarch)

	sums, err := s.get(ctx, s.AssetURL(tag, ChecksumsName), maxChecksumsBytes, "")
	if err != nil {
		return "", err
	}
	want, err := checksumFor(sums, asset)
	if err != nil {
		return "", err
	}

	tarball := filepath.Join(workDir, asset)
	got, err := s.fetchTo(ctx, s.AssetURL(tag, asset), tarball)
	if err != nil {
		return "", err
	}
	if got != want {
		return "", verification("%s: SHA-256 %s does not match %s entry %s", asset, got, ChecksumsName, want)
	}

	bin := filepath.Join(workDir, BinaryName+".new")
	if err := extractBinary(tarball, strings.TrimSuffix(asset, ".tar.gz"), bin); err != nil {
		return "", err
	}
	return bin, nil
}

// checksumFor finds asset's digest in a `shasum -a 256` manifest.
func checksumFor(manifest []byte, asset string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(manifest))
	found := ""
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != asset {
			continue
		}
		digest := strings.ToLower(fields[0])
		if b, err := hex.DecodeString(digest); err != nil || len(b) != sha256.Size {
			return "", verification("%s lists a malformed digest for %s", ChecksumsName, asset)
		}
		if found != "" && found != digest {
			return "", verification("%s lists %s twice with different digests", ChecksumsName, asset)
		}
		found = digest
	}
	if found == "" {
		return "", verification("%s has no entry for %s (no build for this platform?)", ChecksumsName, asset)
	}
	return found, nil
}

// fetchTo streams u into a new file at dst and returns its SHA-256.
func (s *Source) fetchTo(ctx context.Context, u, dst string) (string, error) {
	resp, err := s.open(ctx, u, "application/octet-stream")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", replaceFailed("creating %s: %v", dst, err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxTarballBytes+1))
	if err != nil {
		return "", unreachable("downloading %s: %v", u, err)
	}
	if n > maxTarballBytes {
		return "", verification("%s is larger than %d bytes", u, maxTarballBytes)
	}
	if err := f.Close(); err != nil {
		return "", replaceFailed("writing %s: %v", dst, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractBinary copies the one regular file <pkg>/device-slot out of the
// tarball into dst (mode 0755). Every entry name must stay inside <pkg>/; an
// absolute, parent-relative, or foreign entry fails the whole archive, and a
// failed archive leaves no dst behind.
func extractBinary(tarball, pkg, dst string) error {
	return extractFile(tarball, pkg+"/"+BinaryName, dst, func(name string) error { return safeEntry(name, pkg) })
}

// extractFile copies the one regular file want out of the tarball into dst (mode
// 0755). Every entry name goes through check, and none is ever used as a path.
func extractFile(tarball, want, dst string, check func(name string) error) (err error) {
	defer func() {
		if err != nil {
			_ = os.Remove(dst)
		}
	}()
	f, err := os.Open(tarball)
	if err != nil {
		return replaceFailed("opening %s: %v", tarball, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return verification("%s is not a gzip archive: %v", filepath.Base(tarball), err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	extracted := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return verification("reading %s: %v", filepath.Base(tarball), err)
		}
		if err := check(hdr.Name); err != nil {
			return err
		}
		if path.Clean(hdr.Name) != want {
			continue
		}
		if extracted {
			return verification("archive holds %s more than once", want)
		}
		if hdr.Typeflag != tar.TypeReg {
			return verification("archive entry %s is not a regular file", want)
		}
		if hdr.Size <= 0 || hdr.Size > maxTarballBytes {
			return verification("archive entry %s has an implausible size %d", want, hdr.Size)
		}
		if err := writeExecutable(dst, io.LimitReader(tr, hdr.Size)); err != nil {
			return err
		}
		extracted = true
	}
	if !extracted {
		return verification("archive has no %s", want)
	}
	return nil
}

// safeEntry refuses an entry name that could address anything outside pkg/.
func safeEntry(name, pkg string) error {
	clean := path.Clean(name)
	inside := clean == pkg || strings.HasPrefix(clean, pkg+"/")
	unsafe := name == "" || strings.ContainsRune(name, 0) || strings.Contains(name, `\`) ||
		path.IsAbs(name) || !inside
	for _, part := range strings.Split(name, "/") {
		unsafe = unsafe || part == ".."
	}
	if unsafe {
		return verification("unsafe archive entry %q", name)
	}
	return nil
}

func writeExecutable(dst string, r io.Reader) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return replaceFailed("creating %s: %v", dst, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return verification("extracting %s: %v", filepath.Base(dst), err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return replaceFailed("syncing %s: %v", dst, err)
	}
	if err := out.Close(); err != nil {
		return replaceFailed("writing %s: %v", dst, err)
	}
	return os.Chmod(dst, 0o755)
}

// Replace atomically swaps the executable at target for newBin (which must sit
// in workDir, on target's filesystem) and runs verify on the swapped-in
// target. When the swap or verify fails, the previous binary is restored. Only
// when that restore itself fails is keepWorkDir true: workDir then holds the
// sole copy of the previous binary, and the error names it.
func Replace(target, newBin, workDir string, verify func(path string) error) (keepWorkDir bool, err error) {
	info, err := os.Lstat(target)
	if err != nil {
		return false, replaceFailed("reading %s: %v", target, err)
	}
	if !info.Mode().IsRegular() {
		return false, replaceFailed("%s is not a regular file", target)
	}
	if err := os.Chmod(newBin, info.Mode().Perm()); err != nil {
		return false, replaceFailed("setting mode on %s: %v", newBin, err)
	}
	backup := filepath.Join(workDir, BinaryName+".prev")
	if err := backupFile(target, backup, info.Mode().Perm()); err != nil {
		return false, replaceFailed("backing up %s: %v", target, err)
	}
	if err := os.Rename(newBin, target); err != nil {
		return false, replaceFailed("replacing %s: %v (the previous binary is unchanged)", target, err)
	}
	if verify == nil {
		return false, nil
	}
	verr := verify(target)
	if verr == nil {
		return false, nil
	}
	if rerr := os.Rename(backup, target); rerr != nil {
		return true, replaceFailed("the new %s failed its check (%v) and restoring the previous binary from %s failed: %v", target, verr, backup, rerr).
			WithHint("copy " + backup + " back to " + target + " by hand")
	}
	return false, replaceFailed("the new %s failed its check and the previous binary was restored: %v", target, verr)
}

// backupFile hard-links src to dst, or copies it when the filesystem refuses
// hard links.
func backupFile(src, dst string, perm os.FileMode) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func verification(format string, a ...any) *envelope.Error {
	return envelope.New(envelope.CodeReleaseVerificationFailed, format, a...).
		WithHint("nothing was replaced; the release assets of " + Repo + " may be incomplete or tampered with")
}

func replaceFailed(format string, a ...any) *envelope.Error {
	return envelope.New(envelope.CodeUpgradeFailed, "%s", fmt.Sprintf(format, a...))
}

// LockDir takes a non-blocking exclusive flock(2) on the install directory so
// one upgrade at a time backs up, swaps, verifies, and rolls back a binary in
// it; a concurrent upgrade fails with resource_locked instead of undoing the
// other's result. The lock is on the directory itself, so no lock file is
// left beside the binary.
func LockDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, replaceFailed("opening %s: %v", dir, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, envelope.New(envelope.CodeResourceLocked, "another device-slot upgrade is replacing a binary in %s", dir)
		}
		return nil, replaceFailed("locking %s: %v", dir, err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

// HomebrewLinkedPaths are the stable links `brew upgrade` repoints at the new
// keg for a binary inside <prefix>/Cellar/device-slot/<version>/: the
// formula's opt link, then the prefix bin link. The keg path itself names one
// version forever, so it is never evidence of what is installed now.
func HomebrewLinkedPaths(kegBinary string) []string {
	parts := strings.Split(filepath.ToSlash(kegBinary), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "Cellar") && strings.EqualFold(parts[i+1], "device-slot") {
			prefix := filepath.FromSlash(strings.Join(parts[:i], "/"))
			if prefix == "" {
				prefix = string(filepath.Separator)
			}
			return []string{
				filepath.Join(prefix, "opt", "device-slot", "bin", BinaryName),
				filepath.Join(prefix, "bin", BinaryName),
			}
		}
	}
	return nil
}
