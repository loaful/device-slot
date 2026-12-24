package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	// ControlTempPrefix is the owner-private /tmp directory prefix for
	// lease control (`ctl`) and RID reopen AF_UNIX sockets.
	ControlTempPrefix = "ds-ctl-"
	// BorrowControlTempPrefix is the owner-private /tmp directory prefix for
	// caller `borrow --hold` control (`bctl`) AF_UNIX sockets.
	BorrowControlTempPrefix = "ds-bctl-"
	// ControlSocketFilename is the fixed socket filename inside each
	// owner-private `/tmp/ds-*` directory.
	ControlSocketFilename = "c.sock"
	// ControlOwnerFilename is the 0600 marker inside `/tmp/ds-*` binding that
	// temp dir to one exact lease or rid so spoofed pointers can never redirect
	// dialing or cleanup onto another active control socket.
	ControlOwnerFilename = "id"

	maxControlPointerBytes = 1024
	maxControlOwnerBytes   = 128
	maxControlUnixPath     = 103
)

// ErrControlSocketMissing reports that a valid control pointer file exists,
// but its referenced `/tmp/ds-*` socket directory or `c.sock` is already gone.
var ErrControlSocketMissing = errors.New("control socket target missing")

// ControlPointer maps a stateDir lookup entry (`<stateDir>/{ctl,bctl}/<id>.json`)
// to an owner-private short AF_UNIX socket under `/tmp/ds-*/c.sock` so macOS's
// 103-byte sun_path limit is never hit regardless of stateDir or leaseID length.
type ControlPointer struct {
	Socket  string `json:"socket"`
	LeaseID string `json:"lease_id,omitempty"`
	RID     string `json:"rid,omitempty"`
}

// BorrowControlDir returns <stateDir>/bctl.
func BorrowControlDir(stateDir string) string { return filepath.Join(stateDir, "bctl") }

// LegacyBorrowControlSocket returns the pre-v0.7.1 direct socket path
// <stateDir>/bctl/<leaseID>.sock.
func LegacyBorrowControlSocket(stateDir, leaseID string) string {
	return filepath.Join(BorrowControlDir(stateDir), leaseID+".sock")
}

// LeaseControlPointerFile returns <stateDir>/ctl/<leaseID>.json.
func LeaseControlPointerFile(stateDir, leaseID string) string {
	return filepath.Join(ControlSocketDir(stateDir), leaseID+".json")
}

// RIDReopenPointerFile returns <stateDir>/ctl/r-<rid>.json.
func RIDReopenPointerFile(stateDir, rid string) string {
	return filepath.Join(ControlSocketDir(stateDir), "r-"+rid+".json")
}

// BorrowControlPointerFile returns <stateDir>/bctl/<leaseID>.json.
func BorrowControlPointerFile(stateDir, leaseID string) string {
	return filepath.Join(BorrowControlDir(stateDir), leaseID+".json")
}

// ControlOwnerTagLease returns the owner-binding marker stored in `/tmp/ds-ctl-*/id` for a lease control server.
func ControlOwnerTagLease(leaseID string) string { return "lease:" + leaseID }

// ControlOwnerTagRID returns the owner-binding marker stored in `/tmp/ds-ctl-*/id` for a RID reopen server.
func ControlOwnerTagRID(rid string) string { return "rid:" + rid }

// ControlOwnerTagBorrow returns the owner-binding marker stored in `/tmp/ds-bctl-*/id` for a borrow control server.
func ControlOwnerTagBorrow(leaseID string) string { return "bctl:" + leaseID }

func ownerTagFor(wantLeaseID, wantRID, tempPrefix string) string {
	if wantRID != "" {
		return ControlOwnerTagRID(wantRID)
	}
	if tempPrefix == BorrowControlTempPrefix {
		return ControlOwnerTagBorrow(wantLeaseID)
	}
	return ControlOwnerTagLease(wantLeaseID)
}

func isOwnedByCurrentUID(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Geteuid()
}

// WriteControlOwnerMarker writes the 0600 owner-binding marker inside a freshly
// created `/tmp/ds-*` directory.
func WriteControlOwnerMarker(tmpDir, ownerTag string) error {
	if ownerTag == "" || len(ownerTag) > maxControlOwnerBytes {
		return envelope.New(envelope.CodeInvalidInput, "invalid control owner tag")
	}
	markerPath := filepath.Join(tmpDir, ControlOwnerFilename)
	f, err := os.OpenFile(markerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "create control owner marker %s: %v", markerPath, err)
	}
	if _, err := f.WriteString(ownerTag); err != nil {
		_ = f.Close()
		_ = os.Remove(markerPath)
		return envelope.New(envelope.CodeInternal, "write control owner marker %s: %v", markerPath, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(markerPath)
		return envelope.New(envelope.CodeInternal, "chmod control owner marker %s: %v", markerPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(markerPath)
		return envelope.New(envelope.CodeInternal, "close control owner marker %s: %v", markerPath, err)
	}
	return nil
}

func verifyControlOwnerMarker(tmpDir, wantOwnerTag string) error {
	markerPath := filepath.Join(tmpDir, ControlOwnerFilename)
	mfi, err := os.Lstat(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrControlSocketMissing
		}
		return envelope.New(envelope.CodeInternal, "stat control owner marker %s: %v", markerPath, err)
	}
	if mfi.Mode()&os.ModeSymlink != 0 || !mfi.Mode().IsRegular() || !isOwnedByCurrentUID(mfi) || mfi.Mode().Perm() != 0o600 {
		return envelope.New(envelope.CodeInvalidInput, "control owner marker %s failed ownership or permission check", markerPath)
	}
	f, err := os.OpenFile(markerPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return envelope.New(envelope.CodeInvalidInput, "control owner marker %s must not be a symlink", markerPath)
		}
		return err
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil || !ffi.Mode().IsRegular() || !isOwnedByCurrentUID(ffi) || ffi.Mode().Perm() != 0o600 || ffi.Size() <= 0 || ffi.Size() > maxControlOwnerBytes {
		return envelope.New(envelope.CodeInvalidInput, "control owner marker %s failed verification", markerPath)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxControlOwnerBytes+1))
	if err != nil || string(raw) != wantOwnerTag {
		return envelope.New(envelope.CodeInvalidInput, "control owner marker %s mismatch", markerPath)
	}
	return nil
}

// ValidateControlTempSocketPath verifies sockPath has the exact canonical form
// `/tmp/<tempPrefix><rand>/c.sock` and fits within macOS's 103-byte sun_path
// limit. It returns the parent `/tmp/<tempPrefix><rand>` directory path.
func ValidateControlTempSocketPath(sockPath, tempPrefix string) (string, error) {
	if sockPath == "" || tempPrefix == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket path is empty")
	}
	if len(sockPath) > maxControlUnixPath {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket path %q exceeds %d bytes", sockPath, maxControlUnixPath)
	}
	if filepath.Clean(sockPath) != sockPath {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket path %q must be canonical", sockPath)
	}
	if filepath.Base(sockPath) != ControlSocketFilename {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket path %q must end in %s", sockPath, ControlSocketFilename)
	}
	tmpDir := filepath.Dir(sockPath)
	if filepath.Dir(tmpDir) != "/tmp" {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket dir %q must live directly under /tmp", tmpDir)
	}
	dirBase := filepath.Base(tmpDir)
	if !strings.HasPrefix(dirBase, tempPrefix) {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket dir %q must start with %s", tmpDir, tempPrefix)
	}
	randPart := strings.TrimPrefix(dirBase, tempPrefix)
	if len(randPart) == 0 || len(randPart) > 64 {
		return "", envelope.New(envelope.CodeInvalidInput, "control socket dir %q has invalid suffix", tmpDir)
	}
	for i := 0; i < len(randPart); i++ {
		c := randPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_') {
			return "", envelope.New(envelope.CodeInvalidInput, "control socket dir %q contains invalid characters", tmpDir)
		}
	}
	return tmpDir, nil
}

func validateControlPointerDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return envelope.New(envelope.CodeInvalidInput, "control pointer dir %s must be a real directory", dir)
	}
	if !isOwnedByCurrentUID(fi) {
		return envelope.New(envelope.CodeInvalidInput, "control pointer dir %s is not owned by current user", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		return envelope.New(envelope.CodeInvalidInput, "control pointer dir %s has mode %04o, want 0700", dir, fi.Mode().Perm())
	}
	return nil
}

// openValidatedControlRoot verifies dir is a real 0700 non-symlink directory
// owned by the current UID and returns an *os.Root confined to that directory.
func openValidatedControlRoot(dir string) (*os.Root, error) {
	if err := validateControlPointerDir(dir); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	// Re-check dir after opening root to narrow any symlink-swap window.
	if err := validateControlPointerDir(dir); err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

func readValidatedControlPointerInRoot(root *os.Root, dir, filename, wantLeaseID, wantRID, tempPrefix string) (sockPath, tmpDir string, err error) {
	ptrPath := filepath.Join(dir, filename)
	pfi, err := root.Lstat(filename)
	if err != nil {
		return "", "", err
	}
	if pfi.Mode()&os.ModeSymlink != 0 || !pfi.Mode().IsRegular() {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s must be a regular non-symlink file", ptrPath)
	}
	if !isOwnedByCurrentUID(pfi) {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s is not owned by current user", ptrPath)
	}
	if pfi.Mode().Perm() != 0o600 {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s has mode %04o, want 0600", ptrPath, pfi.Mode().Perm())
	}
	if pfi.Size() <= 0 || pfi.Size() > maxControlPointerBytes {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s has invalid size %d", ptrPath, pfi.Size())
	}

	f, err := root.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s must not be a symlink", ptrPath)
		}
		return "", "", err
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil {
		return "", "", envelope.New(envelope.CodeInternal, "stat opened control pointer %s: %v", ptrPath, err)
	}
	if !ffi.Mode().IsRegular() || !isOwnedByCurrentUID(ffi) || ffi.Mode().Perm() != 0o600 || ffi.Size() <= 0 || ffi.Size() > maxControlPointerBytes {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s failed ownership or permission check", ptrPath)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxControlPointerBytes+1))
	if err != nil {
		return "", "", envelope.New(envelope.CodeInternal, "read control pointer %s: %v", ptrPath, err)
	}
	if len(raw) == 0 || len(raw) > maxControlPointerBytes {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s exceeds size limit", ptrPath)
	}

	var ptr ControlPointer
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ptr); err != nil {
		return "", "", envelope.New(envelope.CodeInvalidInput, "malformed control pointer %s: %v", ptrPath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return "", "", envelope.New(envelope.CodeInvalidInput, "trailing data in control pointer %s", ptrPath)
	}

	if wantLeaseID != "" {
		if ptr.LeaseID != wantLeaseID || ptr.RID != "" {
			return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s lease_id mismatch", ptrPath)
		}
	} else if wantRID != "" {
		if ptr.RID != wantRID || ptr.LeaseID != "" {
			return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer %s rid mismatch", ptrPath)
		}
	} else {
		return "", "", envelope.New(envelope.CodeInvalidInput, "control pointer lookup requires lease_id or rid")
	}

	tmpDir, err = ValidateControlTempSocketPath(ptr.Socket, tempPrefix)
	if err != nil {
		return "", "", err
	}
	return ptr.Socket, tmpDir, nil
}

// ValidateControlSocketTarget checks that tmpDir is a 0700 non-symlink directory
// owned by the current UID, contains a 0600 owner marker matching wantOwnerTag,
// and sockPath is a 0600 non-symlink Unix socket owned by the current UID.
func ValidateControlSocketTarget(tmpDir, sockPath, tempPrefix, wantOwnerTag string) error {
	expectedDir, err := ValidateControlTempSocketPath(sockPath, tempPrefix)
	if err != nil {
		return err
	}
	if expectedDir != tmpDir {
		return envelope.New(envelope.CodeInvalidInput, "control socket dir mismatch")
	}
	dfi, err := os.Lstat(tmpDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrControlSocketMissing
		}
		return envelope.New(envelope.CodeInternal, "stat control socket dir %s: %v", tmpDir, err)
	}
	if dfi.Mode()&os.ModeSymlink != 0 || !dfi.IsDir() {
		return envelope.New(envelope.CodeInvalidInput, "control socket dir %s must be a real directory", tmpDir)
	}
	if !isOwnedByCurrentUID(dfi) {
		return envelope.New(envelope.CodeInvalidInput, "control socket dir %s is not owned by current user", tmpDir)
	}
	if dfi.Mode().Perm() != 0o700 {
		return envelope.New(envelope.CodeInvalidInput, "control socket dir %s has mode %04o, want 0700", tmpDir, dfi.Mode().Perm())
	}
	if wantOwnerTag != "" {
		if err := verifyControlOwnerMarker(tmpDir, wantOwnerTag); err != nil {
			return err
		}
	}
	sfi, err := os.Lstat(sockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrControlSocketMissing
		}
		return envelope.New(envelope.CodeInternal, "stat control socket %s: %v", sockPath, err)
	}
	if sfi.Mode()&os.ModeSymlink != 0 || sfi.Mode()&os.ModeSocket == 0 {
		return envelope.New(envelope.CodeInvalidInput, "control socket %s must be a non-symlink unix socket", sockPath)
	}
	if !isOwnedByCurrentUID(sfi) {
		return envelope.New(envelope.CodeInvalidInput, "control socket %s is not owned by current user", sockPath)
	}
	if sfi.Mode().Perm() != 0o600 {
		return envelope.New(envelope.CodeInvalidInput, "control socket %s has mode %04o, want 0600", sockPath, sfi.Mode().Perm())
	}
	return nil
}

// resolveLegacyDirectSocket checks a pre-v0.7.1 direct socket entry inside an
// already-validated root directory so an upgraded CLI can still control live
// workers started by an older binary.
func resolveLegacyDirectSocket(root *os.Root, dir, legacyName string) (string, error) {
	if legacyName == "" {
		return "", os.ErrNotExist
	}
	sfi, err := root.Lstat(legacyName)
	if err != nil {
		return "", err
	}
	full := filepath.Join(dir, legacyName)
	if sfi.Mode()&os.ModeSymlink != 0 || sfi.Mode()&os.ModeSocket == 0 {
		return "", envelope.New(envelope.CodeInvalidInput, "legacy control path %s must be a non-symlink unix socket", full)
	}
	if !isOwnedByCurrentUID(sfi) {
		return "", envelope.New(envelope.CodeInvalidInput, "legacy control socket %s is not owned by current user", full)
	}
	if sfi.Mode().Perm() != 0o600 {
		return "", envelope.New(envelope.CodeInvalidInput, "legacy control socket %s has mode %04o, want 0600", full, sfi.Mode().Perm())
	}
	return full, nil
}

// ResolveControlPointer validates dir, ptrPath, JSON contents, expected ID,
// temp socket path, temp dir permissions/ownership/owner marker, and socket
// permissions/ownership. When ptrPath is absent (os.ErrNotExist) and
// legacyName is non-empty, it falls back to validating that legacy direct socket.
func ResolveControlPointer(dir, ptrPath, legacyName, wantLeaseID, wantRID, tempPrefix string) (string, error) {
	root, err := openValidatedControlRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	sockPath, tmpDir, err := readValidatedControlPointerInRoot(root, dir, filepath.Base(ptrPath), wantLeaseID, wantRID, tempPrefix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && legacyName != "" {
			if legacyPath, lerr := resolveLegacyDirectSocket(root, dir, legacyName); lerr == nil {
				return legacyPath, nil
			} else if !errors.Is(lerr, os.ErrNotExist) {
				return "", lerr
			}
		}
		return "", err
	}
	if err := ValidateControlSocketTarget(tmpDir, sockPath, tempPrefix, ownerTagFor(wantLeaseID, wantRID, tempPrefix)); err != nil {
		return "", err
	}
	return sockPath, nil
}

// ResolveLeaseControlSocket resolves and validates the active AF_UNIX control
// socket for leaseID under <stateDir>/ctl/<leaseID>.json (falling back to
// legacy <leaseID>.sock only when the .json pointer does not exist).
func ResolveLeaseControlSocket(stateDir, leaseID string) (string, error) {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid lease id %q", leaseID)
	}
	return ResolveControlPointer(
		ControlSocketDir(stateDir),
		LeaseControlPointerFile(stateDir, leaseID),
		leaseID+".sock",
		leaseID,
		"",
		ControlTempPrefix,
	)
}

// ResolveRIDReopenSocket resolves and validates the active AF_UNIX RID reopen
// socket for rid under <stateDir>/ctl/r-<rid>.json (falling back to legacy
// RIDReopenSocket only when the .json pointer does not exist).
func ResolveRIDReopenSocket(stateDir, rid string) (string, error) {
	if !isValidControlRIDHex(rid) {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid rid %q", rid)
	}
	return ResolveControlPointer(
		ControlSocketDir(stateDir),
		RIDReopenPointerFile(stateDir, rid),
		filepath.Base(RIDReopenSocket(stateDir, rid)),
		"",
		rid,
		ControlTempPrefix,
	)
}

// ResolveBorrowControlSocket resolves and validates the active AF_UNIX borrow
// control socket for leaseID under <stateDir>/bctl/<leaseID>.json (falling back
// to legacy <leaseID>.sock only when the .json pointer does not exist).
func ResolveBorrowControlSocket(stateDir, leaseID string) (string, error) {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid borrow lease id %q", leaseID)
	}
	return ResolveControlPointer(
		BorrowControlDir(stateDir),
		BorrowControlPointerFile(stateDir, leaseID),
		leaseID+".sock",
		leaseID,
		"",
		BorrowControlTempPrefix,
	)
}

func isValidControlRIDHex(rid string) bool {
	if len(rid) != 32 {
		return false
	}
	for i := 0; i < len(rid); i++ {
		c := rid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// RemoveValidatedControlTempDir safely removes a validated owner-private
// `/tmp/<tempPrefix><rand>` directory and its `c.sock` + `id` marker ONLY when
// `id` matches wantOwnerTag. It never unlinks arbitrary files or another
// generation's live socket.
func RemoveValidatedControlTempDir(tmpDir, tempPrefix, wantOwnerTag string) {
	if wantOwnerTag == "" {
		return
	}
	sockPath := filepath.Join(tmpDir, ControlSocketFilename)
	expectedDir, err := ValidateControlTempSocketPath(sockPath, tempPrefix)
	if err != nil || expectedDir != tmpDir {
		return
	}
	dfi, err := os.Lstat(tmpDir)
	if err != nil || dfi.Mode()&os.ModeSymlink != 0 || !dfi.IsDir() || !isOwnedByCurrentUID(dfi) || dfi.Mode().Perm() != 0o700 {
		return
	}
	if err := verifyControlOwnerMarker(tmpDir, wantOwnerTag); err != nil {
		return
	}
	if sfi, err := os.Lstat(sockPath); err == nil {
		if sfi.Mode()&os.ModeSymlink == 0 && sfi.Mode()&os.ModeSocket != 0 && isOwnedByCurrentUID(sfi) {
			_ = os.Remove(sockPath)
		}
	}
	_ = os.Remove(filepath.Join(tmpDir, ControlOwnerFilename))
	_ = os.Remove(tmpDir)
}

// CleanupControlTempDir removes our own freshly created `/tmp/ds-*` temp dir
// (`c.sock`, `id`, and empty `tmpDir`).
func CleanupControlTempDir(tmpDir, sockPath string) {
	if sockPath != "" {
		_ = os.Remove(sockPath)
	}
	if tmpDir != "" {
		_ = os.Remove(filepath.Join(tmpDir, ControlOwnerFilename))
		_ = os.Remove(tmpDir)
	}
}

func ensureControlPointerDir(dir string) error {
	if fi, lerr := os.Lstat(dir); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return envelope.New(envelope.CodeInvalidInput, "control pointer dir %s must be a real directory", dir)
		}
		if !isOwnedByCurrentUID(fi) {
			return envelope.New(envelope.CodeInvalidInput, "control pointer dir %s is not owned by current user", dir)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "stat control pointer dir %s: %v", dir, lerr)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create control pointer dir %s: %v", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "chmod control pointer dir %s: %v", dir, err)
	}
	return validateControlPointerDir(dir)
}

// PrepareControlPointerBind validates or creates dir (0700 owned by current UID)
// and handles any pre-existing pointer file at ptrPath:
//   - Symlinks, non-regular files, or foreign-owned files fail closed.
//   - A valid pointer whose socket is NOT confirmed dead (probeDead returns false
//     for live sockets or transient errors like timeout) fails closed with
//     CodeResourceLocked.
//   - A stale valid pointer whose socket is missing or confirmed dead (ECONNREFUSED/
//     ENOENT) has its owner-matched /tmp temp dir and pointer cleaned.
//   - A corrupt/spoofed regular pointer file owned by the current UID is unlinked
//     WITHOUT touching or dialing any path written inside it.
func PrepareControlPointerBind(dir, ptrPath, wantLeaseID, wantRID, tempPrefix string, probeDead func(sockPath string) bool) error {
	if err := ensureControlPointerDir(dir); err != nil {
		return err
	}
	root, err := openValidatedControlRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	filename := filepath.Base(ptrPath)
	fi, lerr := root.Lstat(filename)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil
	}
	if lerr != nil {
		return envelope.New(envelope.CodeInternal, "stat control pointer %s: %v", ptrPath, lerr)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return envelope.New(envelope.CodeInvalidInput, "control pointer %s must be a regular non-symlink file", ptrPath)
	}
	if !isOwnedByCurrentUID(fi) {
		return envelope.New(envelope.CodeInvalidInput, "control pointer %s is not owned by current user", ptrPath)
	}

	wantTag := ownerTagFor(wantLeaseID, wantRID, tempPrefix)
	if oldSock, oldTmpDir, perr := readValidatedControlPointerInRoot(root, dir, filename, wantLeaseID, wantRID, tempPrefix); perr == nil {
		terr := ValidateControlSocketTarget(oldTmpDir, oldSock, tempPrefix, wantTag)
		switch {
		case terr == nil:
			if probeDead == nil || !probeDead(oldSock) {
				return envelope.New(envelope.CodeResourceLocked, "control socket %s is already active", oldSock)
			}
			RemoveValidatedControlTempDir(oldTmpDir, tempPrefix, wantTag)
		case errors.Is(terr, ErrControlSocketMissing):
			RemoveValidatedControlTempDir(oldTmpDir, tempPrefix, wantTag)
		default:
			// Target failed security validation (e.g. mismatched owner marker);
			// never touch or unlink the target directory.
		}
	}
	if err := root.Remove(filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "remove stale control pointer %s: %v", ptrPath, err)
	}
	return nil
}

// WriteControlPointerAtomic atomically writes a 0600 JSON control pointer file
// inside dir. If a concurrent Close() removed an empty dir between prepare and
// publish, dir is safely recreated and re-validated before writing. It does not
// wait for the disk: the socket it names is gone after a power loss, and the
// pointer is written while somebody waits for the lease.
func WriteControlPointerAtomic(dir, filename string, ptr ControlPointer) error {
	for attempt := 0; attempt < 2; attempt++ {
		if err := ensureControlPointerDir(dir); err != nil {
			return err
		}
		err := replaceJSON(dir, filename, ptr, func(*os.File) error { return nil })
		if err == nil {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) && attempt == 0 {
			continue
		}
		return envelope.New(envelope.CodeInternal, "write control pointer %s: %v", filepath.Join(dir, filename), err)
	}
	return envelope.New(envelope.CodeInternal, "write control pointer %s failed", filepath.Join(dir, filename))
}

// RemoveControlPointerIfMatches removes filename inside validated dir ONLY if
// it is a regular non-symlink file owned by the current UID whose JSON socket
// equals wantSock, then removes dir if empty.
func RemoveControlPointerIfMatches(dir, ptrPath, wantSock string) {
	root, err := openValidatedControlRoot(dir)
	if err != nil {
		return
	}
	filename := filepath.Base(ptrPath)
	if fi, serr := root.Lstat(filename); serr == nil && fi.Mode()&os.ModeSymlink == 0 && fi.Mode().IsRegular() && isOwnedByCurrentUID(fi) {
		if f, oerr := root.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW, 0); oerr == nil {
			raw, rerr := io.ReadAll(io.LimitReader(f, maxControlPointerBytes+1))
			_ = f.Close()
			if rerr == nil && len(raw) <= maxControlPointerBytes {
				var ptr ControlPointer
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if dec.Decode(&ptr) == nil && ptr.Socket == wantSock {
					_ = root.Remove(filename)
				}
			}
		}
	}
	_ = root.Close()
	if validateControlPointerDir(dir) == nil {
		_ = os.Remove(dir)
	}
}

// RemoveLeaseControlSocket removes the control pointer file inside validated
// <stateDir>/ctl (and, only if valid and owner-marker-verified under
// /tmp/ds-ctl-*, its temp dir + socket) plus any legacy <leaseID>.sock for
// leaseID, then removes <stateDir>/ctl if empty. Never follows symlinks at
// <stateDir>/ctl or on child entries.
func RemoveLeaseControlSocket(stateDir, leaseID string) error {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil
	}
	cdir := ControlSocketDir(stateDir)
	root, err := openValidatedControlRoot(cdir)
	if err != nil {
		return nil
	}
	ptrName := leaseID + ".json"
	if fi, serr := root.Lstat(ptrName); serr == nil && fi.Mode()&os.ModeSymlink == 0 && fi.Mode().IsRegular() && isOwnedByCurrentUID(fi) {
		if _, tmpDir, perr := readValidatedControlPointerInRoot(root, cdir, ptrName, leaseID, "", ControlTempPrefix); perr == nil {
			RemoveValidatedControlTempDir(tmpDir, ControlTempPrefix, ControlOwnerTagLease(leaseID))
		}
		_ = root.Remove(ptrName)
	}
	legacyName := leaseID + ".sock"
	if fi, serr := root.Lstat(legacyName); serr == nil && fi.Mode()&os.ModeSymlink == 0 && fi.Mode()&os.ModeSocket != 0 && isOwnedByCurrentUID(fi) {
		_ = root.Remove(legacyName)
	}
	_ = root.Close()
	if validateControlPointerDir(cdir) == nil {
		_ = os.Remove(cdir)
	}
	return nil
}

// SweepStaleControlPointers opportunistically cleans confirmed-dead pointers in
// dir (used for `bctl/*.json` and `ctl/r-*.json` after SIGKILL where no pool
// lease file tracks liveness). Only pointers whose validated, owner-matched
// target is missing or confirmed dead via probeDead (ECONNREFUSED/ENOENT) are
// removed; live sockets and spoofed targets are never touched.
func SweepStaleControlPointers(dir, skipFilename, namePrefix, tempPrefix string, isRID bool, probeDead func(sockPath string) bool) {
	if probeDead == nil {
		return
	}
	root, err := openValidatedControlRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if name == skipFilename || e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		if namePrefix != "" && !strings.HasPrefix(name, namePrefix) {
			continue
		}
		stem := strings.TrimSuffix(strings.TrimPrefix(name, namePrefix), ".json")
		var wantLease, wantRID string
		if isRID {
			if !isValidControlRIDHex(stem) {
				continue
			}
			wantRID = stem
		} else {
			if sanitize.Check(sanitize.ID, stem) != "" {
				continue
			}
			wantLease = stem
		}
		sockPath, tmpDir, perr := readValidatedControlPointerInRoot(root, dir, name, wantLease, wantRID, tempPrefix)
		if perr != nil {
			continue
		}
		wantTag := ownerTagFor(wantLease, wantRID, tempPrefix)
		terr := ValidateControlSocketTarget(tmpDir, sockPath, tempPrefix, wantTag)
		switch {
		case errors.Is(terr, ErrControlSocketMissing):
			RemoveValidatedControlTempDir(tmpDir, tempPrefix, wantTag)
			_ = root.Remove(name)
		case terr == nil:
			if probeDead(sockPath) {
				RemoveValidatedControlTempDir(tmpDir, tempPrefix, wantTag)
				_ = root.Remove(name)
			}
		}
	}
}
