// Package lock provides non-blocking flock(2) mutual exclusion on pool.lock
// under the device-slot state directory, polled with a bounded timeout.
// Read-only callers use AcquireIfExists so previews and read-only queries never
// create state directories or lock files.
package lock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

// DefaultTimeout is how long commands wait for pool.lock before failing with
// retryable resource_locked.
const DefaultTimeout = 3 * time.Second

// RetryAfterMS is the retry hint attached to resource_locked errors.
const RetryAfterMS = 250

const pollInterval = 25 * time.Millisecond

// Handle represents a held flock. Release is idempotent.
type Handle struct {
	f    *os.File
	once sync.Once
}

// Release unlocks and closes the underlying file descriptor.
func (h *Handle) Release() error {
	if h == nil {
		return nil
	}
	var err error
	h.once.Do(func() {
		if h.f != nil {
			_ = unix.Flock(int(h.f.Fd()), unix.LOCK_UN)
			err = h.f.Close()
			h.f = nil
		}
	})
	return err
}

// ServeLockPath returns <stateDir>/serve.lock, the lifetime single-instance
// flock for pool-mode `provider serve` (never unlinked so concurrent starters
// always synchronize on the same inode).
func ServeLockPath(stateDir string) string {
	return filepath.Join(stateDir, "serve.lock")
}

// TryAcquireServe takes a non-blocking lifetime exclusive flock on
// <stateDir>/serve.lock without ever unlinking it. If another live `provider
// serve` already holds the lock, it returns CodeResourceLocked immediately.
func TryAcquireServe(stateDir string) (*Handle, error) {
	return TryAcquireNamed(stateDir, "serve.lock", "another provider serve instance is already running for this state directory")
}

// TryAcquireNamed takes a non-blocking exclusive flock on
// <stateDir>/<filename>, creating stateDir (0700) and the lock file (0600) as
// needed. The file is never unlinked on Release so flock serialization stays
// inode-stable across concurrent starters.
func TryAcquireNamed(stateDir, filename, busyMsg string) (*Handle, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create state dir %s: %v", stateDir, err)
	}
	lockPath := filepath.Join(stateDir, filename)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open lock %s: %v", lockPath, err)
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &Handle{f: f}, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
			if busyMsg == "" {
				busyMsg = "lock is already held by another process"
			}
			return nil, envelope.New(envelope.CodeResourceLocked, "%s", busyMsg).
				WithDetails(map[string]any{"lock": lockPath})
		}
		return nil, envelope.New(envelope.CodeInternal, "flock %s: %v", lockPath, err)
	}
}

// AcquireNamed takes an exclusive flock on <dir>/<filename>, polling up to
// timeout, creating dir (0700) and the lock file (0600) as needed.
func AcquireNamed(ctx context.Context, dir, filename string, timeout time.Duration) (*Handle, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create lock dir %s: %v", dir, err)
	}
	lockPath := filepath.Join(dir, filename)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open lock %s: %v", lockPath, err)
	}
	if err := pollFlock(ctx, f, lockPath, unix.LOCK_EX, timeout); err != nil {
		return nil, err
	}
	return &Handle{f: f}, nil
}

// Acquire takes an exclusive non-blocking flock on <stateDir>/pool.lock,
// creating stateDir (0700) and pool.lock (0600) as needed.
func Acquire(ctx context.Context, stateDir string, timeout time.Duration) (*Handle, error) {
	return AcquireNamed(ctx, stateDir, "pool.lock", timeout)
}

// AcquireIfExists takes a shared flock on <stateDir>/pool.lock only if the
// lock file already exists. It creates neither stateDir nor pool.lock, making
// it safe for pure read-only inspection and dry-run previews. Callers MUST NOT
// mutate state under AcquireIfExists.
func AcquireIfExists(ctx context.Context, stateDir string, timeout time.Duration) (*Handle, error) {
	lockPath := filepath.Join(stateDir, "pool.lock")
	f, err := os.Open(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return &Handle{}, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open lock %s: %v", lockPath, err)
	}
	if err := pollFlock(ctx, f, lockPath, unix.LOCK_SH, timeout); err != nil {
		return nil, err
	}
	return &Handle{f: f}, nil
}

// AcquireExclusiveIfExists takes an exclusive flock on <stateDir>/pool.lock
// only if the lock file already exists, without creating stateDir or pool.lock.
// It returns exists=false when pool.lock does not exist.
func AcquireExclusiveIfExists(ctx context.Context, stateDir string, timeout time.Duration) (*Handle, bool, error) {
	lockPath := filepath.Join(stateDir, "pool.lock")
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return &Handle{}, false, nil
	}
	if err != nil {
		return nil, false, envelope.New(envelope.CodeInternal, "open lock %s: %v", lockPath, err)
	}
	if err := pollFlock(ctx, f, lockPath, unix.LOCK_EX, timeout); err != nil {
		return nil, false, err
	}
	return &Handle{f: f}, true, nil
}

func pollFlock(ctx context.Context, f *os.File, path string, mode int, timeout time.Duration) error {
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		err := unix.Flock(int(f.Fd()), mode|unix.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EACCES):
			_ = f.Close()
			return envelope.New(envelope.CodeInternal, "flock %s: %v", path, err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = f.Close()
			waited := time.Since(start)
			return envelope.New(
				envelope.CodeResourceLocked,
				"slot pool lock busy after %.1fs",
				timeout.Seconds(),
			).WithHint("retry after retry_after_ms or wait for the concurrent holder to finish").
				WithDetails(map[string]any{
					"lock":           path,
					"waited_ms":      waited.Milliseconds(),
					"retry_after_ms": RetryAfterMS,
				})
		}
		waitStep := min(pollInterval, remaining)
		timer := time.NewTimer(waitStep)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return envelope.New(envelope.CodeResourceLocked, "cancelled while waiting for pool lock: %v", ctx.Err())
		case <-timer.C:
		}
	}
}
