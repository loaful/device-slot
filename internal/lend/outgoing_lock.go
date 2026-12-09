package lend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lock"
)

const outgoingDispatchLockFilename = "dispatch.lock"

// OutgoingOfferDir returns <stateDir>/lend/outgoing, which holds advisory
// outgoing-offer locks strictly separated from owner-side rid-*.lock and
// dispatch.lock files so legitimate owner double-click reopen is untouched.
func OutgoingOfferDir(stateDir string) string {
	return filepath.Join(LendDir(stateDir), "outgoing")
}

// OutgoingOfferLockDigest returns a domain-separated SHA-256 hex digest of rid
// so neither the raw rid nor any invitation secret appears in filenames or
// lock-file contents.
func OutgoingOfferLockDigest(rid string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "device-slot-outgoing-offer-v1\x00")
	_, _ = io.WriteString(h, rid)
	return hex.EncodeToString(h.Sum(nil))
}

// OutgoingOfferLockFilename returns the digest-keyed advisory lock filename
// inside OutgoingOfferDir.
func OutgoingOfferLockFilename(rid string) string {
	return "offer-" + OutgoingOfferLockDigest(rid) + ".lock"
}

// AcquireOutgoingOfferLock acquires an advisory exclusive flock keyed by the
// SHA-256 digest of rid under <stateDir>/lend/outgoing before `borrow` exposes
// the lend link, and returns an idempotent cleanup closure to hold for the
// `borrow` process lifetime. The lock file is 0600 and holds zero bytes (no
// secrets).
func AcquireOutgoingOfferLock(ctx context.Context, stateDir, rid string) (func(), error) {
	if stateDir == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "outgoing offer lock requires stateDir")
	}
	if !v2RIDRe.MatchString(rid) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid lend invitation rid")
	}
	dir := OutgoingOfferDir(stateDir)
	dispatch, err := lock.AcquireNamed(ctx, dir, outgoingDispatchLockFilename, lock.DefaultTimeout)
	if err != nil {
		return nil, err
	}
	lockFile := OutgoingOfferLockFilename(rid)
	handle, err := lock.TryAcquireNamed(dir, lockFile, fmt.Sprintf("outgoing lend offer %s is already active in this state root", OutgoingOfferLockDigest(rid)[:16]))
	_ = dispatch.Release()
	if err != nil {
		return nil, err
	}
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			d, derr := lock.AcquireNamed(context.Background(), dir, outgoingDispatchLockFilename, lock.DefaultTimeout)
			if derr == nil {
				// Unlink only while holding outgoing/dispatch.lock so no
				// concurrent probe or starter races an unlinked inode.
				_ = os.Remove(filepath.Join(dir, lockFile))
				_ = handle.Release()
				_ = d.Release()
				return
			}
			// Reacquiring dispatch.lock failed: release flock without unlinking
			// so the inode stays stable; a stale file without a live flock is
			// ignored by IsOutgoingOfferActive.
			_ = handle.Release()
		})
	}, nil
}

// IsOutgoingOfferActive reports whether a live `borrow` process in stateDir
// currently holds the advisory outgoing-offer flock for rid. It serializes
// against AcquireOutgoingOfferLock cleanup via a shared flock on
// outgoing/dispatch.lock when present, checks the live flock (LOCK_SH|LOCK_NB)
// rather than file presence so stale files after a hard kill never
// false-positive, and never creates directories or files.
func IsOutgoingOfferActive(stateDir, rid string) (bool, error) {
	if stateDir == "" || !v2RIDRe.MatchString(rid) {
		return false, nil
	}
	dir := OutgoingOfferDir(stateDir)
	dispatchPath := filepath.Join(dir, outgoingDispatchLockFilename)
	if dfi, derr := os.Lstat(dispatchPath); derr == nil && dfi.Mode()&os.ModeSymlink == 0 && dfi.Mode().IsRegular() {
		df, oerr := os.Open(dispatchPath)
		if oerr == nil {
			defer df.Close()
			for {
				ferr := unix.Flock(int(df.Fd()), unix.LOCK_SH)
				if ferr == nil {
					defer func() { _ = unix.Flock(int(df.Fd()), unix.LOCK_UN) }()
					break
				}
				if errors.Is(ferr, unix.EINTR) {
					continue
				}
				return false, envelope.New(envelope.CodeInternal, "lock outgoing dispatch %s: %v", dispatchPath, ferr)
			}
		} else if !errors.Is(oerr, os.ErrNotExist) {
			return false, envelope.New(envelope.CodeInternal, "open outgoing dispatch %s: %v", dispatchPath, oerr)
		}
	} else if derr != nil && !errors.Is(derr, os.ErrNotExist) {
		return false, envelope.New(envelope.CodeInternal, "stat outgoing dispatch %s: %v", dispatchPath, derr)
	}

	lockPath := filepath.Join(dir, OutgoingOfferLockFilename(rid))
	fi, err := os.Lstat(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "stat outgoing offer lock %s: %v", lockPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false, nil
	}
	f, err := os.Open(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "open outgoing offer lock %s: %v", lockPath, err)
	}
	defer f.Close()

	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
			return false, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
			return true, nil
		}
		return false, envelope.New(envelope.CodeInternal, "probe outgoing offer lock %s: %v", lockPath, err)
	}
}

// CheckNotOwnInvitation refuses `lend accept` when a live `borrow` in the same
// state root owns the outgoing offer for rid, returning CodeLendOwnInvitation
// before any broker dial so the rid stays waiting on the broker.
func CheckNotOwnInvitation(stateDir, rid string) error {
	active, err := IsOutgoingOfferActive(stateDir, rid)
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	return envelope.New(
		envelope.CodeLendOwnInvitation,
		"this invitation was created by a running borrow in this state root; send the link to the phone owner instead",
	).WithHint("这是你创建的邀请，请发给手机持有人 — send the lend link to the phone owner instead of opening it yourself")
}
