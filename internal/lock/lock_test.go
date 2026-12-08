package lock

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

func TestAcquireMutualExclusionAndTimeout(t *testing.T) {
	dir := t.TempDir()
	h1, err := Acquire(context.Background(), dir, time.Second)
	if err != nil {
		t.Fatalf("first Acquire failed: %v", err)
	}

	// Second concurrent acquire must time out with retryable resource_locked.
	_, err = Acquire(context.Background(), dir, 80*time.Millisecond)
	if err == nil {
		t.Fatal("expected second Acquire to fail while lock held")
	}
	e := envelope.As(err)
	if e.Code != envelope.CodeResourceLocked || e.ExitStatus() != 5 || !e.Retryable {
		t.Fatalf("got %+v, want retryable resource_locked/5", e)
	}

	// Releasing h1 unblocks a waiting acquirer.
	done := make(chan error, 1)
	go func() {
		h2, err := Acquire(context.Background(), dir, time.Second)
		if err == nil {
			_ = h2.Release()
		}
		done <- err
	}()
	time.Sleep(40 * time.Millisecond)
	if err := h1.Release(); err != nil {
		t.Fatalf("release h1: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("waiting Acquire failed after release: %v", err)
	}
}

func TestAcquireIfExistsCreatesNothing(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "nonexistent-state")
	h, err := AcquireIfExists(context.Background(), stateDir, time.Second)
	if err != nil {
		t.Fatalf("AcquireIfExists failed: %v", err)
	}
	if err := h.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("AcquireIfExists created stateDir: %v", err)
	}
}

func TestAcquireExclusiveIfExistsBlocksOnSharedLock(t *testing.T) {
	stateDir := t.TempDir()
	// Absent lock file -> exists=false, creates nothing.
	h, exists, err := AcquireExclusiveIfExists(context.Background(), stateDir, 50*time.Millisecond)
	if err != nil || exists {
		t.Fatalf("absent lock: exists=%v err=%v", exists, err)
	}
	_ = h.Release()

	// Create pool.lock, then take a shared lock via AcquireIfExists.
	hInit, err := Acquire(context.Background(), stateDir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = hInit.Release()

	hShared, err := AcquireIfExists(context.Background(), stateDir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer hShared.Release()

	// AcquireExclusiveIfExists MUST block/fail while LOCK_SH is held (S2-2).
	if _, _, err := AcquireExclusiveIfExists(context.Background(), stateDir, 80*time.Millisecond); err == nil {
		t.Fatal("AcquireExclusiveIfExists succeeded while LOCK_SH was held")
	} else if envelope.As(err).Code != envelope.CodeResourceLocked {
		t.Fatalf("got %v, want resource_locked", err)
	}
}

func TestTryAcquireNamedMutualExclusionAndNeverUnlinks(t *testing.T) {
	stateDir := t.TempDir()
	h1, err := TryAcquireNamed(stateDir, "named.lock", "busy")
	if err != nil {
		t.Fatalf("first TryAcquireNamed: %v", err)
	}
	lockPath := filepath.Join(stateDir, "named.lock")
	fiBefore, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("stat named.lock: %v", err)
	}

	// Second concurrent TryAcquireNamed fails immediately with resource_locked.
	if h2, err := TryAcquireNamed(stateDir, "named.lock", "busy"); err == nil {
		_ = h2.Release()
		t.Fatalf("second TryAcquireNamed unexpectedly succeeded")
	} else if envelope.As(err).Code != envelope.CodeResourceLocked {
		t.Fatalf("second TryAcquireNamed err = %v, want resource_locked", err)
	}

	if err := h1.Release(); err != nil {
		t.Fatalf("release h1: %v", err)
	}
	// Lock file MUST stay on disk with the exact same inode after Release.
	fiAfter, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("named.lock was unlinked on Release: %v", err)
	}
	if !os.SameFile(fiBefore, fiAfter) {
		t.Fatalf("named.lock inode changed across Release")
	}

	// After Release, another TryAcquireNamed acquires the same inode cleanly.
	h3, err := TryAcquireNamed(stateDir, "named.lock", "busy")
	if err != nil {
		t.Fatalf("re-acquire named.lock: %v", err)
	}
	_ = h3.Release()
}
