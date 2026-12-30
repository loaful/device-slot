package screen

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

// deviceJar is the screen server's jar on the device of one lease. It is
// pushed once and serves every server of the lease; what is on the device is
// read back and verified before each launch. Its journal entry is written
// before the push, so crash recovery removes a jar that its owner did not.
type deviceJar struct {
	bridge   *adbbridge.HostBridge
	stateDir string
	now      func() time.Time
	timeout  time.Duration // of the removal
	rec      store.ScreenJournalRecord

	users sync.WaitGroup // servers that are not confirmed gone

	mu        sync.Mutex
	closed    bool
	journaled bool
	pushed    bool // the device may have it, or a part of it
}

// newDeviceJar names a jar after id, eight hex digits. It does nothing on the
// device yet.
func newDeviceJar(b *adbbridge.HostBridge, stateDir, id string, now func() time.Time, timeout time.Duration) *deviceJar {
	if now == nil {
		now = time.Now
	}
	if timeout <= 0 {
		timeout = DefaultTeardownTimeout
	}
	meta := b.LeaseInfo()
	return &deviceJar{
		bridge: b, stateDir: stateDir, now: now, timeout: timeout,
		rec: store.ScreenJournalRecord{
			LeaseID: meta.LeaseID, Fence: meta.Fence, SCID: id, JarPath: JarPathFor(meta.Fence, id),
			StartedAt: now().UTC().Format(time.RFC3339),
		},
	}
}

func (j *deviceJar) path() string { return j.rec.JarPath }

// acquire keeps the jar on the device until the release that belongs to it.
func (j *deviceJar) acquire() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return errScreenClosed
	}
	j.users.Add(1)
	return nil
}

func (j *deviceJar) release() { j.users.Done() }

// record writes the journal entry, which has to come before the push.
func (j *deviceJar) record() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.journaled || j.stateDir == "" {
		return nil
	}
	if err := store.RecordScreenJournal(j.stateDir, j.bridge.LeaseInfo().Serial, j.rec); err != nil {
		return err
	}
	j.journaled = true
	return nil
}

// verified puts the jar on the device, or proves that the one there is still
// the one that was pushed. One that is gone or altered is pushed again.
func (j *deviceJar) verified(ctx context.Context) error {
	if err := j.record(); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pushed {
		digest := sha256.New()
		n, err := syncRecvFile(ctx, j.bridge, j.path(), PinnedJarSize, digest)
		if err == nil && verifyJarSizeAndDigest(n, digest.Sum(nil)) == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := j.bridge.CheckActive(); err != nil {
			return err
		}
	}
	jar, err := VerifyEmbeddedJar()
	if err != nil {
		return err
	}
	mutated, err := pushAndVerifyJar(ctx, j.bridge, j.path(), jar)
	j.pushed = j.pushed || mutated
	return err
}

// touched reports that the device may have the jar, or a part of it.
func (j *deviceJar) touched() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.pushed
}

// remove takes the jar off the device and drops its journal entry, or parks
// the slot as cleanup_pending. A jar that never reached the device only has
// its entry dropped: an unreachable device is no reason to park the slot. It
// waits for the servers that use the jar, and no server starts from it any more.
func (j *deviceJar) remove() error {
	j.mu.Lock()
	j.closed = true
	j.mu.Unlock()
	j.users.Wait()
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.pushed && !j.journaled {
		return nil
	}
	if j.pushed {
		if err := cleanOrPark(j.bridge, j.stateDir, j.now, func(ctx context.Context) error {
			return VerifyAndCleanEntry(ctx, j.bridge.RunCleanupShell, j.rec, j.timeout)
		}, j.timeout); err != nil {
			return err
		}
	}
	if err := retireOrPark(j.bridge, j.stateDir, j.now, j.rec); err != nil {
		return err
	}
	j.pushed, j.journaled = false, false
	return nil
}

// cleanOrPark runs a device cleanup, and parks the slot when the device does
// not confirm it. The journal entry then stays.
func cleanOrPark(b *adbbridge.HostBridge, stateDir string, now func() time.Time, clean func(context.Context) error, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := clean(ctx)
	if err == nil {
		return nil
	}
	if perr := parkScreen(b, stateDir, now, err.Error()); perr != nil {
		return withScreenDiagHint(envelope.New(envelope.CodeCleanupPending, "%s (persist cleanup_pending: %v)", err.Error(), perr), stateDir, b.LeaseInfo().Serial)
	}
	return withScreenDiagHint(err, stateDir, b.LeaseInfo().Serial)
}

// retireOrPark drops a journal entry whose cleanup is confirmed, and parks the
// slot when it cannot.
func retireOrPark(b *adbbridge.HostBridge, stateDir string, now func() time.Time, rec store.ScreenJournalRecord) error {
	if stateDir == "" {
		return nil
	}
	serial := b.LeaseInfo().Serial
	rerr := store.RemoveScreenJournalEntry(stateDir, serial, rec.LeaseID, rec.Fence, rec.SCID)
	if rerr == nil {
		return nil
	}
	if perr := parkScreen(b, stateDir, now, "remove screen journal: "+rerr.Error()); perr != nil {
		return withScreenDiagHint(envelope.New(envelope.CodeCleanupPending, "remove screen journal for %s: %v (persist cleanup_pending: %v)", serial, rerr, perr), stateDir, serial)
	}
	return withScreenDiagHint(envelope.New(envelope.CodeCleanupPending, "remove screen journal for %s: %v", serial, rerr), stateDir, serial)
}

func parkScreen(b *adbbridge.HostBridge, stateDir string, now func() time.Time, detail string) error {
	var persistErr error
	if stateDir != "" {
		persistErr = store.WriteCleanupPending(stateDir, b.LeaseInfo().Serial, detail, now())
	}
	_ = b.MarkCleanupPending(detail)
	return persistErr
}
