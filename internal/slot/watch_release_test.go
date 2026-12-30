package slot

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

func TestReleaseGenerationPreserveCleanupRevokesAttachedWatch(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	pid := os.Getpid()
	const serial = "USB-PRESERVE-1"

	parent := store.LeaseRecord{
		LeaseID:      "sl-parent-preserve",
		Serial:       serial,
		Slot:         serial,
		Platform:     "android",
		Kind:         "physical",
		Owner:        "agent-1",
		Principal:    "agent-1",
		PID:          &pid,
		Fence:        1,
		Transport:    "local",
		Profile:      "full",
		Scoped:       true,
		CreatedAt:    now.Format(time.RFC3339),
		TTLSec:       600,
		ExpiresEpoch: now.Add(10 * time.Minute).Unix(),
		ExpiresAt:    now.Add(10 * time.Minute).Format(time.RFC3339),
	}
	if err := store.WriteLeaseAtomic(stateDir, serial, parent); err != nil {
		t.Fatal(err)
	}

	watch := store.WatchRecord{
		LeaseRecord: store.LeaseRecord{
			LeaseID:      "sl-watch-preserve",
			Serial:       serial,
			Slot:         serial,
			Platform:     "android",
			Kind:         "physical",
			Owner:        "lend:offer",
			Principal:    "remote-unverified",
			PID:          &pid,
			Fence:        2,
			Transport:    store.LendTransport,
			Profile:      "screen",
			Scoped:       true,
			Lend:         &store.LendLeaseMeta{Rights: "view", Phase: store.LendPhaseActive},
			CreatedAt:    now.Format(time.RFC3339),
			TTLSec:       300,
			ExpiresEpoch: now.Add(5 * time.Minute).Unix(),
			ExpiresAt:    now.Add(5 * time.Minute).Format(time.RFC3339),
		},
		ParentLeaseID: parent.LeaseID,
		ParentFence:   parent.Fence,
		ParentOwner:   parent.Owner,
	}
	if err := store.WriteWatchAtomic(stateDir, serial, watch); err != nil {
		t.Fatal(err)
	}

	var revokedCalls atomic.Int32
	var revokedLease string
	var revokedFence uint64
	mgr := &Manager{
		Proc: &fakeProc{alive: map[int]bool{pid: true}},
		RevokeScoped: func(_ context.Context, _ string, rec store.LeaseRecord, _ envelope.Code) error {
			revokedCalls.Add(1)
			revokedLease = rec.LeaseID
			revokedFence = rec.Fence
			return nil
		},
		Now: func() time.Time { return now },
	}

	// preserveRecordForCleanup=true MUST still synchronously revoke and delete the
	// attached watch-along while keeping the parent record parked on disk.
	if err := mgr.ReleaseGenerationWithOptions(context.Background(), stateDir, serial, parent.LeaseID, parent.Fence, true); err != nil {
		t.Fatalf("ReleaseGenerationWithOptions(preserve=true): %v", err)
	}
	if revokedCalls.Load() != 1 || revokedLease != watch.LeaseID || revokedFence != watch.Fence {
		t.Fatalf("expected watch revocation (%s, %d) once, got calls=%d lease=%q fence=%d",
			watch.LeaseID, watch.Fence, revokedCalls.Load(), revokedLease, revokedFence)
	}
	if _, ok, err := store.ReadWatchRaw(stateDir, serial); err != nil || ok {
		t.Fatalf("watch sidecar should be deleted even when parent is preserved for cleanup, ok=%v err=%v", ok, err)
	}
	gotParent, ok, err := store.ReadLeaseRaw(stateDir, serial)
	if err != nil || !ok || gotParent.LeaseID != parent.LeaseID || gotParent.Fence != parent.Fence {
		t.Fatalf("parent lease record should remain preserved on disk: ok=%v err=%v rec=%+v", ok, err, gotParent)
	}
}
