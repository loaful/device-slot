package ioscap

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// ArchiveFormatTar is an uncompressed tar containing a single .app directory.
	ArchiveFormatTar = "tar"
	// ArchiveFormatTarGz is a gzip-compressed tar containing a single .app directory.
	ArchiveFormatTarGz = "tar.gz"
	// ArchiveFormatIPA is a zip (.ipa) archive containing Payload/<App>.app.
	ArchiveFormatIPA = "ipa"

	maxArchiveEntries = 50000
	maxSymlinkHops    = 32
)

// StagedApp holds the extracted, validated .app bundle path and its 0700
// staging directory. Always call Cleanup() after install completes or revokes.
type StagedApp struct {
	StageDir string
	AppPath  string
}

// Cleanup deletes the per-install staging directory.
func (s *StagedApp) Cleanup() {
	if s != nil && s.StageDir != "" {
		_ = os.RemoveAll(s.StageDir)
	}
}

// StageInstallArchive streams an install archive (.app tar/tar.gz or .ipa zip)
// capped at maxBytes (default MaxInstallArchiveBytes) into a fresh 0700 dir
// under parentDir, validates EVERY entry type and path confinement BEFORE any
// os.OpenRoot write (rejecting device nodes, FIFOs, sockets, hard links,
// absolute paths, `..`, and escaping symlinks — v1.0.0 spec §4.2), extracts
// strictly through os.OpenRoot, and locates the single staged .app directory.
func StageInstallArchive(parentDir, format string, r io.Reader, maxBytes int64) (*StagedApp, error) {
	if parentDir == "" || !filepath.IsAbs(parentDir) {
		return nil, envelope.New(envelope.CodeInternal, "staging requires an absolute 0700 parent directory")
	}
	if maxBytes <= 0 {
		maxBytes = MaxInstallArchiveBytes
	}
	switch format {
	case ArchiveFormatTar, ArchiveFormatTarGz, ArchiveFormatIPA:
	default:
		return nil, envelope.New(envelope.CodeInvalidInput, "unsupported install archive format %q (expected tar, tar.gz, or ipa)", format)
	}

	stageDir, err := os.MkdirTemp(parentDir, "stage-*")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create install staging dir: %v", err)
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, envelope.New(envelope.CodeInternal, "chmod install staging dir: %v", err)
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = os.RemoveAll(stageDir)
		}
	}()

	// Spool the raw stream to a temporary archive file under stageDir (0600) so
	// we can perform a full pre-extraction validation pass over EVERY entry
	// BEFORE writing a single entry through os.OpenRoot (spec §4.2).
	rawArchivePath := filepath.Join(stageDir, ".incoming.archive")
	rawFile, err := os.OpenFile(rawArchivePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create spool archive: %v", err)
	}
	n, copyErr := io.Copy(rawFile, io.LimitReader(r, maxBytes+1))
	if copyErr != nil {
		_ = rawFile.Close()
		return nil, envelope.New(envelope.CodeInternal, "read install archive stream: %v", copyErr)
	}
	if n > maxBytes {
		_ = rawFile.Close()
		return nil, envelope.New(envelope.CodeInvalidInput, "install archive exceeds %d byte cap", maxBytes)
	}
	if _, err := rawFile.Seek(0, io.SeekStart); err != nil {
		_ = rawFile.Close()
		return nil, envelope.New(envelope.CodeInternal, "rewind spool archive: %v", err)
	}

	extractDir := filepath.Join(stageDir, "extract")
	if err := os.Mkdir(extractDir, 0o700); err != nil {
		_ = rawFile.Close()
		return nil, envelope.New(envelope.CodeInternal, "create extract dir: %v", err)
	}

	var extractErr error
	switch format {
	case ArchiveFormatTar:
		extractErr = validateAndExtractTar(rawFile, false, extractDir, maxBytes)
	case ArchiveFormatTarGz:
		extractErr = validateAndExtractTar(rawFile, true, extractDir, maxBytes)
	case ArchiveFormatIPA:
		extractErr = validateAndExtractZip(rawFile, n, extractDir, maxBytes)
	}
	_ = rawFile.Close()
	_ = os.Remove(rawArchivePath)
	if extractErr != nil {
		return nil, extractErr
	}

	appRel, err := locateStagedAppBundle(extractDir, format)
	if err != nil {
		return nil, err
	}
	cleanupOnErr = false
	return &StagedApp{
		StageDir: stageDir,
		AppPath:  filepath.Join(extractDir, filepath.FromSlash(appRel)),
	}, nil
}

// validateArchiveEntryPath validates a single tar/zip entry name. Directories
// may end with a trailing slash; the returned clean path is slash-separated
// and strictly relative with no `..` or leading `/`.
func validateArchiveEntryPath(raw string, isDir bool) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", envelope.New(envelope.CodeInvalidInput, "archive entry has invalid path")
	}
	trimmed := raw
	if isDir {
		trimmed = strings.TrimSuffix(trimmed, "/")
	}
	// Strip benign leading "./" prefix emitted by standard tar tools while still
	// rejecting absolute paths and ".." segments.
	for strings.HasPrefix(trimmed, "./") {
		trimmed = strings.TrimPrefix(trimmed, "./")
	}
	if trimmed == "" || trimmed == "." {
		if isDir {
			return ".", nil
		}
		return "", envelope.New(envelope.CodeInvalidInput, "archive entry has empty path")
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", envelope.New(envelope.CodeInvalidInput, "archive entry %q must not be absolute", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", envelope.New(envelope.CodeInvalidInput, "archive entry %q must not contain '..'", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", envelope.New(envelope.CodeInvalidInput, "archive entry %q escapes archive root", raw)
	}
	if cleaned == "." && !isDir {
		return "", envelope.New(envelope.CodeInvalidInput, "archive entry %q is invalid", raw)
	}
	return cleaned, nil
}

func validateSymlinkTarget(entryPath, linkName string) error {
	if linkName == "" || strings.ContainsRune(linkName, 0) || strings.ContainsRune(linkName, '\\') {
		return envelope.New(envelope.CodeInvalidInput, "archive symlink %q has invalid target", entryPath)
	}
	if strings.HasPrefix(linkName, "/") || filepath.IsAbs(linkName) {
		return envelope.New(envelope.CodeInvalidInput, "archive symlink %q target must be relative", entryPath)
	}
	return nil
}

// validateRelativeSymlink verifies that symlink linkName placed at entryPath
// inside the archive root is strictly relative and resolves inside root.
func validateRelativeSymlink(entryPath, linkName string) error {
	if err := validateSymlinkTarget(entryPath, linkName); err != nil {
		return err
	}
	baseDir := path.Dir(entryPath)
	if baseDir == "." {
		baseDir = ""
	}
	resolved := path.Clean(path.Join(baseDir, linkName))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return envelope.New(envelope.CodeInvalidInput, "archive symlink %q escapes staging root", entryPath)
	}
	return nil
}

// resolveArchivePath resolves symlink start component-by-component over the
// complete archive symlink table so intermediate symlink directories cannot
// bounce resolution outside the staging root or form cycles.
func resolveArchivePath(start string, symlinks map[string]string) error {
	target, ok := symlinks[start]
	if !ok {
		return nil
	}
	if err := validateSymlinkTarget(start, target); err != nil {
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
				return envelope.New(envelope.CodeInvalidInput, "archive symlink chain at %q escapes staging root", start)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, seg)
		candidate := strings.Join(stack, "/")
		if linkTarget, isLink := symlinks[candidate]; isLink {
			hops++
			if hops > maxSymlinkHops {
				return envelope.New(envelope.CodeInvalidInput, "archive symlink cycle or excessive indirection at %q", start)
			}
			if err := validateSymlinkTarget(candidate, linkTarget); err != nil {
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

// validateSymlinkChains resolves all symlinks component-by-component against
// the archive's complete symlink map to reject escapes or cycles.
func validateSymlinkChains(symlinks map[string]string) error {
	if len(symlinks) == 0 {
		return nil
	}
	starts := make([]string, 0, len(symlinks))
	for start := range symlinks {
		starts = append(starts, start)
	}
	sort.Strings(starts)
	for _, start := range starts {
		if err := resolveArchivePath(start, symlinks); err != nil {
			return err
		}
	}
	return nil
}

// checkNoSymlinkAncestor rejects writing a file/dir/symlink beneath an existing
// symlink prefix so a tar/zip cannot plant a symlink dir and write through it.
func checkNoSymlinkAncestor(cleanPath string, symlinks map[string]string) error {
	parts := strings.Split(cleanPath, "/")
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		if _, isLink := symlinks[prefix]; isLink {
			return envelope.New(envelope.CodeInvalidInput, "archive entry %q traverses symlink ancestor %q", cleanPath, prefix)
		}
	}
	return nil
}

func tarStreamCap(maxBytes int64, maxEntries int) int64 {
	overhead := int64(maxEntries)*4096 + 64*1024
	if maxBytes >= math.MaxInt64-overhead-1 {
		return math.MaxInt64 - 1
	}
	return maxBytes + overhead
}

func validateAndExtractTar(f *os.File, gz bool, extractDir string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = MaxInstallArchiveBytes
	}
	streamCap := tarStreamCap(maxBytes, maxArchiveEntries)
	openTar := func() (*tar.Reader, *io.LimitedReader, func(), error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, nil, nil, envelope.New(envelope.CodeInternal, "seek archive: %v", err)
		}
		if !gz {
			return tar.NewReader(f), nil, func() {}, nil
		}
		gr, err := gzip.NewReader(f)
		if err != nil {
			return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "open gzip tar archive: %v", err)
		}
		lr := &io.LimitedReader{R: gr, N: streamCap + 1}
		return tar.NewReader(lr), lr, func() { _ = gr.Close() }, nil
	}

	// Pass 1: STRICT pre-write validation of EVERY archive entry BEFORE opening
	// os.OpenRoot or touching the filesystem (spec §4.2).
	tr, lr1, closePass1, err := openTar()
	if err != nil {
		return err
	}
	seenPaths := map[string]bool{}
	var allPaths []string
	symlinks := map[string]string{}
	recordPath := func(cleanPath string) error {
		if cleanPath == "." {
			return nil
		}
		if seenPaths[cleanPath] {
			return envelope.New(envelope.CodeInvalidInput, "archive contains duplicate entry %q", cleanPath)
		}
		seenPaths[cleanPath] = true
		allPaths = append(allPaths, cleanPath)
		return nil
	}
	var totalBytes int64
	headers := 0
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if lr1 != nil && lr1.N == 0 {
				closePass1()
				return envelope.New(envelope.CodeInvalidInput, "archive uncompressed stream exceeds %d byte cap", maxBytes)
			}
			break
		}
		if err != nil {
			closePass1()
			if lr1 != nil && lr1.N == 0 {
				return envelope.New(envelope.CodeInvalidInput, "archive uncompressed stream exceeds %d byte cap", maxBytes)
			}
			return envelope.New(envelope.CodeInvalidInput, "read tar archive header: %v", err)
		}
		headers++
		if headers > maxArchiveEntries {
			closePass1()
			return envelope.New(envelope.CodeInvalidInput, "archive exceeds maximum entry count (%d)", maxArchiveEntries)
		}
		// Ignore benign PAX global/extended metadata headers (handled internally
		// by archive/tar, though TypeXGlobalHeader can surface).
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		entries++
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			cleanPath, perr := validateArchiveEntryPath(hdr.Name, false)
			if perr != nil {
				closePass1()
				return perr
			}
			if err := recordPath(cleanPath); err != nil {
				closePass1()
				return err
			}
			if hdr.Size < 0 {
				closePass1()
				return envelope.New(envelope.CodeInvalidInput, "archive entry %q has negative size", cleanPath)
			}
			if hdr.Size > maxBytes || totalBytes > maxBytes-hdr.Size {
				closePass1()
				return envelope.New(envelope.CodeInvalidInput, "archive uncompressed size exceeds %d byte cap", maxBytes)
			}
			totalBytes += hdr.Size
		case tar.TypeDir:
			cleanPath, perr := validateArchiveEntryPath(hdr.Name, true)
			if perr != nil {
				closePass1()
				return perr
			}
			if err := recordPath(cleanPath); err != nil {
				closePass1()
				return err
			}
		case tar.TypeSymlink:
			cleanPath, perr := validateArchiveEntryPath(hdr.Name, false)
			if perr != nil {
				closePass1()
				return perr
			}
			if err := recordPath(cleanPath); err != nil {
				closePass1()
				return err
			}
			if err := validateRelativeSymlink(cleanPath, hdr.Linkname); err != nil {
				closePass1()
				return err
			}
			symlinks[cleanPath] = hdr.Linkname
		case tar.TypeLink:
			closePass1()
			return envelope.New(envelope.CodeInvalidInput, "archive hard link entry %q is rejected", hdr.Name)
		case tar.TypeChar, tar.TypeBlock:
			closePass1()
			return envelope.New(envelope.CodeInvalidInput, "archive device node entry %q is rejected", hdr.Name)
		case tar.TypeFifo:
			closePass1()
			return envelope.New(envelope.CodeInvalidInput, "archive FIFO entry %q is rejected", hdr.Name)
		default:
			closePass1()
			return envelope.New(envelope.CodeInvalidInput, "archive unsupported entry type %q for %q is rejected", string(hdr.Typeflag), hdr.Name)
		}
	}
	closePass1()
	if entries == 0 {
		return envelope.New(envelope.CodeInvalidInput, "install archive is empty")
	}
	for _, p := range allPaths {
		if err := checkNoSymlinkAncestor(p, symlinks); err != nil {
			return err
		}
	}
	if err := validateSymlinkChains(symlinks); err != nil {
		return err
	}

	// Pass 2: Extract validated entries strictly through os.OpenRoot.
	root, err := os.OpenRoot(extractDir)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "open staging root: %v", err)
	}
	defer root.Close()

	tr2, lr2, closePass2, err := openTar()
	if err != nil {
		return err
	}
	defer closePass2()

	var writtenBytes int64
	for {
		hdr, err := tr2.Next()
		if errors.Is(err, io.EOF) {
			if lr2 != nil && lr2.N == 0 {
				return envelope.New(envelope.CodeInvalidInput, "archive uncompressed stream exceeds %d byte cap", maxBytes)
			}
			break
		}
		if err != nil {
			if lr2 != nil && lr2.N == 0 {
				return envelope.New(envelope.CodeInvalidInput, "archive uncompressed stream exceeds %d byte cap", maxBytes)
			}
			return envelope.New(envelope.CodeInvalidInput, "extract tar header: %v", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			cleanPath, err := validateArchiveEntryPath(hdr.Name, true)
			if err != nil {
				return err
			}
			if cleanPath != "." {
				if err := root.MkdirAll(cleanPath, 0o755); err != nil {
					return envelope.New(envelope.CodeInvalidInput, "extract dir %q: %v", cleanPath, err)
				}
			}
		case tar.TypeReg, tar.TypeRegA:
			cleanPath, err := validateArchiveEntryPath(hdr.Name, false)
			if err != nil {
				return err
			}
			if parent := path.Dir(cleanPath); parent != "." && parent != "" {
				if err := root.MkdirAll(parent, 0o755); err != nil {
					return envelope.New(envelope.CodeInvalidInput, "extract parent dir for %q: %v", cleanPath, err)
				}
			}
			perm := fs.FileMode(hdr.Mode) & 0o755
			if perm&0o600 == 0 {
				perm |= 0o644
			}
			outF, err := root.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return envelope.New(envelope.CodeInvalidInput, "create staged file %q: %v", cleanPath, err)
			}
			rem := maxBytes - writtenBytes
			n, cerr := io.Copy(outF, io.LimitReader(tr2, rem+1))
			closeErr := outF.Close()
			writtenBytes += n
			if cerr != nil {
				if lr2 != nil && lr2.N == 0 {
					return envelope.New(envelope.CodeInvalidInput, "archive uncompressed stream exceeds %d byte cap", maxBytes)
				}
				return envelope.New(envelope.CodeInternal, "write staged file %q: %v", cleanPath, errors.Join(cerr, closeErr))
			}
			if closeErr != nil {
				return envelope.New(envelope.CodeInternal, "write staged file %q: %v", cleanPath, closeErr)
			}
			if writtenBytes > maxBytes {
				return envelope.New(envelope.CodeInvalidInput, "extracted bytes exceed %d byte cap", maxBytes)
			}
		case tar.TypeSymlink:
			cleanPath, err := validateArchiveEntryPath(hdr.Name, false)
			if err != nil {
				return err
			}
			if parent := path.Dir(cleanPath); parent != "." && parent != "" {
				if err := root.MkdirAll(parent, 0o755); err != nil {
					return envelope.New(envelope.CodeInvalidInput, "extract symlink parent for %q: %v", cleanPath, err)
				}
			}
			if err := root.Symlink(hdr.Linkname, cleanPath); err != nil {
				return envelope.New(envelope.CodeInvalidInput, "create staged symlink %q: %v", cleanPath, err)
			}
		}
	}
	return nil
}

func validateAndExtractZip(f *os.File, size int64, extractDir string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = MaxInstallArchiveBytes
	}
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return envelope.New(envelope.CodeInvalidInput, "open ipa/zip archive: %v", err)
	}
	if len(zr.File) == 0 {
		return envelope.New(envelope.CodeInvalidInput, "ipa archive is empty")
	}
	if len(zr.File) > maxArchiveEntries {
		return envelope.New(envelope.CodeInvalidInput, "ipa archive exceeds maximum entry count (%d)", maxArchiveEntries)
	}

	// Pass 1: STRICT pre-write entry-type and path validation BEFORE os.OpenRoot.
	seenPaths := map[string]bool{}
	var allPaths []string
	symlinks := map[string]string{}
	var totalBytes int64
	for _, zf := range zr.File {
		mode := zf.Mode()
		// Reject device nodes, char devices, FIFOs, sockets, and irregular files.
		if mode&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket|os.ModeIrregular) != 0 {
			return envelope.New(envelope.CodeInvalidInput, "ipa entry %q has forbidden special file mode %v", zf.Name, mode)
		}
		isDir := zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/")
		isSymlink := mode&os.ModeSymlink != 0
		if isDir && isSymlink {
			return envelope.New(envelope.CodeInvalidInput, "ipa entry %q cannot be both dir and symlink", zf.Name)
		}
		cleanPath, perr := validateArchiveEntryPath(zf.Name, isDir)
		if perr != nil {
			return perr
		}
		if cleanPath != "." {
			if seenPaths[cleanPath] {
				return envelope.New(envelope.CodeInvalidInput, "archive contains duplicate entry %q", cleanPath)
			}
			seenPaths[cleanPath] = true
			allPaths = append(allPaths, cleanPath)
		}
		if isSymlink {
			rc, err := zf.Open()
			if err != nil {
				return envelope.New(envelope.CodeInvalidInput, "read ipa symlink %q: %v", cleanPath, err)
			}
			linkBytes, rerr := io.ReadAll(io.LimitReader(rc, 4097))
			_ = rc.Close()
			if rerr != nil || len(linkBytes) > 4096 {
				return envelope.New(envelope.CodeInvalidInput, "invalid ipa symlink target for %q", cleanPath)
			}
			linkTarget := string(linkBytes)
			if err := validateRelativeSymlink(cleanPath, linkTarget); err != nil {
				return err
			}
			symlinks[cleanPath] = linkTarget
			continue
		}
		if !isDir {
			if zf.UncompressedSize64 > uint64(maxBytes) {
				return envelope.New(envelope.CodeInvalidInput, "ipa entry %q exceeds size cap", cleanPath)
			}
			sz := int64(zf.UncompressedSize64)
			if totalBytes > maxBytes-sz {
				return envelope.New(envelope.CodeInvalidInput, "ipa uncompressed size exceeds %d byte cap", maxBytes)
			}
			totalBytes += sz
		}
	}
	for _, p := range allPaths {
		if err := checkNoSymlinkAncestor(p, symlinks); err != nil {
			return err
		}
	}
	if err := validateSymlinkChains(symlinks); err != nil {
		return err
	}

	// Pass 2: Extract strictly through os.OpenRoot.
	root, err := os.OpenRoot(extractDir)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "open staging root: %v", err)
	}
	defer root.Close()

	var writtenBytes int64
	for _, zf := range zr.File {
		mode := zf.Mode()
		isDir := zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/")
		isSymlink := mode&os.ModeSymlink != 0
		cleanPath, err := validateArchiveEntryPath(zf.Name, isDir)
		if err != nil {
			return err
		}
		if isDir {
			if cleanPath != "." {
				if err := root.MkdirAll(cleanPath, 0o755); err != nil {
					return envelope.New(envelope.CodeInvalidInput, "extract ipa dir %q: %v", cleanPath, err)
				}
			}
			continue
		}
		if parent := path.Dir(cleanPath); parent != "." && parent != "" {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return envelope.New(envelope.CodeInvalidInput, "extract ipa parent for %q: %v", cleanPath, err)
			}
		}
		if isSymlink {
			if err := root.Symlink(symlinks[cleanPath], cleanPath); err != nil {
				return envelope.New(envelope.CodeInvalidInput, "create ipa symlink %q: %v", cleanPath, err)
			}
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return envelope.New(envelope.CodeInvalidInput, "open ipa entry %q: %v", cleanPath, err)
		}
		perm := mode.Perm() & 0o755
		if perm&0o600 == 0 {
			perm |= 0o644
		}
		outF, err := root.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			_ = rc.Close()
			return envelope.New(envelope.CodeInvalidInput, "create ipa file %q: %v", cleanPath, err)
		}
		rem := maxBytes - writtenBytes
		n, cerr := io.Copy(outF, io.LimitReader(rc, rem+1))
		closeErr := errors.Join(outF.Close(), rc.Close())
		writtenBytes += n
		if cerr != nil || closeErr != nil {
			return envelope.New(envelope.CodeInternal, "extract ipa file %q: %v", cleanPath, errors.Join(cerr, closeErr))
		}
		if writtenBytes > maxBytes {
			return envelope.New(envelope.CodeInvalidInput, "ipa extracted bytes exceed %d byte cap", maxBytes)
		}
	}
	return nil
}

func locateStagedAppBundle(extractDir, format string) (string, error) {
	if format == ArchiveFormatIPA {
		payloadDir := filepath.Join(extractDir, "Payload")
		fi, err := os.Lstat(payloadDir)
		if err != nil || !fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return "", envelope.New(envelope.CodeInvalidInput, "ipa archive missing Payload/*.app directory")
		}
		ents, err := os.ReadDir(payloadDir)
		if err != nil {
			return "", envelope.New(envelope.CodeInvalidInput, "ipa archive missing Payload/*.app directory")
		}
		var matches []string
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), ".app") {
				continue
			}
			if e.Type()&os.ModeSymlink != 0 {
				return "", envelope.New(envelope.CodeInvalidInput, "ipa archive .app bundle %q must not be a symlink", e.Name())
			}
			if e.IsDir() {
				matches = append(matches, path.Join("Payload", e.Name()))
			}
		}
		if len(matches) != 1 {
			return "", envelope.New(envelope.CodeInvalidInput, "ipa archive must contain exactly one Payload/*.app bundle (found %d)", len(matches))
		}
		return matches[0], nil
	}
	ents, err := os.ReadDir(extractDir)
	if err != nil {
		return "", envelope.New(envelope.CodeInternal, "inspect staged tar root: %v", err)
	}
	var matches []string
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".app") {
			continue
		}
		if e.Type()&os.ModeSymlink != 0 {
			return "", envelope.New(envelope.CodeInvalidInput, "tar archive .app bundle %q must not be a symlink", e.Name())
		}
		if e.IsDir() {
			matches = append(matches, e.Name())
		}
	}
	if len(matches) != 1 {
		return "", envelope.New(envelope.CodeInvalidInput, "tar archive must contain exactly one top-level *.app bundle (found %d)", len(matches))
	}
	return matches[0], nil
}

// PackAppDirToTar packs a local *.app directory into a clean tar stream rooted
// at filepath.Base(appDir) for Caller-side `device-slot ios install <dir.app>`.
func PackAppDirToTar(appDir string, dst io.Writer) error {
	cleanDir := filepath.Clean(appDir)
	info, err := os.Stat(cleanDir)
	if err != nil || !info.IsDir() || !strings.HasSuffix(filepath.Base(cleanDir), ".app") {
		return envelope.New(envelope.CodeInvalidInput, "expected a .app directory, got %q", appDir)
	}
	baseName := filepath.Base(cleanDir)
	tw := tar.NewWriter(dst)
	err = filepath.WalkDir(cleanDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(cleanDir, p)
		if err != nil {
			return err
		}
		tarName := baseName
		if rel != "." {
			tarName = path.Join(baseName, filepath.ToSlash(rel))
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		mode := fi.Mode()
		switch {
		case mode.IsDir():
			hdr := &tar.Header{
				Name:     tarName + "/",
				Mode:     int64(mode.Perm() & 0o755),
				Typeflag: tar.TypeDir,
			}
			return tw.WriteHeader(hdr)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := validateRelativeSymlink(tarName, target); err != nil {
				return err
			}
			hdr := &tar.Header{
				Name:     tarName,
				Mode:     0o777,
				Typeflag: tar.TypeSymlink,
				Linkname: target,
			}
			return tw.WriteHeader(hdr)
		case mode.IsRegular():
			hdr := &tar.Header{
				Name:     tarName,
				Mode:     int64(mode.Perm() & 0o755),
				Size:     fi.Size(),
				Typeflag: tar.TypeReg,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(tw, f)
			_ = f.Close()
			return cerr
		default:
			return envelope.New(envelope.CodeInvalidInput, "refusing to pack special file %q", tarName)
		}
	})
	if err != nil {
		_ = tw.Close()
		return err
	}
	return tw.Close()
}
