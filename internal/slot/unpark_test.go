package slot

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

func TestManagerUnparkVerifiesCleanClearsMarkersAndPreservesFence(t *testing.T) {
	stateDir := t.TempDir()
	home := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Seed a monotonic fence, cleanup_pending marker, and a dead reverse-bearing lease.
	fenceBefore, err := store.BumpFence(stateDir, "USB01", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCleanupPending(stateDir, "USB01", "lingering reverse tcp:8080", now); err != nil {
		t.Fatal(err)
	}
	deadPID := 999999
	if err := store.WriteLeaseAtomic(stateDir, "USB01", store.LeaseRecord{
		LeaseID:        "sl-dead01",
		Serial:         "USB01",
		Owner:          "old-owner",
		PID:            &deadPID,
		Fence:          fenceBefore,
		CleanupPending: true,
		CleanupDetail:  "lingering reverse tcp:8080",
		ReverseTargets: []store.ReverseTargetRecord{{Port: 8080, SockPath: "/tmp/old.sock"}},
		CreatedAt:      now.Add(-10 * time.Minute).Format(time.RFC3339),
		TTLSec:         60,
		ExpiresEpoch:   now.Add(-9 * time.Minute).Unix(),
		ExpiresAt:      now.Add(-9 * time.Minute).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeEnv{
		Program:  "device-slot",
		StateDir: stateDir,
		Home:     home,
		Getenv:   func(string) string { return "" },
	}

	// 1. Fails closed when device still has lingering reverse mappings.
	dirtyMgr := &Manager{
		ADB:  &fakeADB{devices: map[string]adb.DeviceInfo{"USB01": {Serial: "USB01", State: "device"}}},
		Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
		Now:  func() time.Time { return now },
		VerifyReverseClean: func(context.Context, string) error {
			return envelope.New(envelope.CodeCleanupPending, "reverse tcp:8080 still present")
		},
	}
	if _, err := dirtyMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB01"}); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Unpark while reverse dirty = %v, want cleanup_pending", err)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, "USB01")); err != nil {
		t.Fatalf("cleanup_pending marker was removed despite failed verification: %v", err)
	}

	// 2. Dry-run previews unpark without mutating disk.
	cleanMgr := &Manager{
		ADB:  &fakeADB{devices: map[string]adb.DeviceInfo{"USB01": {Serial: "USB01", State: "device"}}},
		Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
		Now:  func() time.Time { return now },
		VerifyReverseClean: func(context.Context, string) error {
			return nil
		},
	}
	dryRes, err := cleanMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB01", DryRun: true})
	if err != nil {
		t.Fatalf("Unpark dry-run: %v", err)
	}
	if !dryRes.WasParked || !dryRes.VerifiedClean || !dryRes.ClearedMarker || !dryRes.ClearedStaleLease || !dryRes.Changed || !dryRes.DryRun {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, "USB01")); err != nil {
		t.Fatalf("dry-run removed cleanup_pending marker: %v", err)
	}

	// 3. Real unpark clears both marker and dead parked lease while preserving fence.
	res, err := cleanMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB01"})
	if err != nil {
		t.Fatalf("Unpark: %v", err)
	}
	if !res.WasParked || !res.VerifiedClean || !res.ClearedMarker || !res.ClearedStaleLease || !res.Changed || res.DryRun {
		t.Fatalf("unexpected unpark result: %+v", res)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, "USB01")); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker still exists after Unpark: %v", err)
	}
	if _, ok, err := store.ReadLeaseRaw(stateDir, "USB01"); err != nil || ok {
		t.Fatalf("dead parked lease still exists after Unpark: ok=%v err=%v", ok, err)
	}
	fenceAfter, err := store.ReadFence(stateDir, "USB01")
	if err != nil || fenceAfter != fenceBefore {
		t.Fatalf("fence = (%d, %v), want preserved %d", fenceAfter, err, fenceBefore)
	}

	// 4. Subsequent Acquire succeeds with strictly higher fence.
	leaseRes, err := cleanMgr.Acquire(context.Background(), rt, AcquireOptions{Serial: "USB01", Owner: "fresh-owner"})
	if err != nil {
		t.Fatalf("Acquire after Unpark: %v", err)
	}
	if leaseRes.Fence <= fenceBefore {
		t.Fatalf("fence after unpark did not increase: before=%d after=%d", fenceBefore, leaseRes.Fence)
	}

	// 5. Idempotent unpark on an unparked slot with a live lease (even with an
	//    active screen serve journal) does NOT call VerifyScreenClean or disturb the lease.
	if err := store.RecordScreenJournal(stateDir, "USB01", store.ScreenJournalRecord{
		LeaseID:   leaseRes.LeaseID,
		Fence:     leaseRes.Fence,
		SCID:      "12345678",
		JarPath:   "/data/local/tmp/ds-screen-2-12345678.jar",
		StartedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	cleanMgr.VerifyScreenClean = func(ctx context.Context, serial string, entries []store.ScreenJournalRecord, dryRun bool) error {
		t.Fatalf("Unpark must NOT touch device screen session of a healthy live lease")
		return nil
	}
	idempRes, err := cleanMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB01"})
	if err != nil {
		t.Fatalf("idempotent Unpark: %v", err)
	}
	if idempRes.WasParked || idempRes.Changed {
		t.Fatalf("expected unchanged unpark on live healthy slot, got %+v", idempRes)
	}
	if rec, ok, err := store.ReadLeaseRaw(stateDir, "USB01"); err != nil || !ok || rec.LeaseID != leaseRes.LeaseID {
		t.Fatalf("Unpark disturbed live healthy lease: rec=%+v ok=%v err=%v", rec, ok, err)
	}
	if recs, err := store.ReadScreenJournalsForSerial(stateDir, "USB01"); err != nil || len(recs) != 1 {
		t.Fatalf("Unpark disturbed active screen journal: recs=%+v err=%v", recs, err)
	}
}

func TestUnparkRefusesLiveScopedHolderWithCleanupPending(t *testing.T) {
	stateDir := t.TempDir()
	home := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	livePID := 4242
	if _, err := store.BumpFence(stateDir, "USB02", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCleanupPending(stateDir, "USB02", "ambiguous reverse during live exec", now); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLeaseAtomic(stateDir, "USB02", store.LeaseRecord{
		LeaseID:        "sl-live-scoped",
		Serial:         "USB02",
		Owner:          "scoped-holder",
		PID:            &livePID,
		Scoped:         true,
		Fence:          1,
		CleanupPending: true,
		CleanupDetail:  "ambiguous reverse during live exec",
		ReverseTargets: []store.ReverseTargetRecord{{Port: 8081, SockPath: "/tmp/live.sock"}},
		CreatedAt:      now.Add(-1 * time.Minute).Format(time.RFC3339),
		TTLSec:         600,
		ExpiresEpoch:   now.Add(9 * time.Minute).Unix(),
		ExpiresAt:      now.Add(9 * time.Minute).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	rt := RuntimeEnv{
		Program:  "device-slot",
		StateDir: stateDir,
		Home:     home,
		Getenv:   func(string) string { return "" },
	}
	mgr := &Manager{
		ADB:  &fakeADB{devices: map[string]adb.DeviceInfo{"USB02": {Serial: "USB02", State: "device"}}},
		Proc: &fakeProc{self: 100, alive: map[int]bool{100: true, livePID: true}},
		Now:  func() time.Time { return now },
		VerifyReverseClean: func(context.Context, string) error {
			return nil
		},
	}

	// Both dry-run and real unpark must refuse while the scoped holder is alive.
	for _, dry := range []bool{true, false} {
		_, err := mgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB02", DryRun: dry})
		if envelope.As(err).Code != envelope.CodeHeldByOther {
			t.Fatalf("Unpark(dry=%v) on live scoped holder = %v, want held_by_other", dry, err)
		}
	}
	// Live lease record and marker must remain completely intact.
	rec, ok, err := store.ReadLeaseRaw(stateDir, "USB02")
	if err != nil || !ok || rec.LeaseID != "sl-live-scoped" || !rec.CleanupPending {
		t.Fatalf("live scoped lease was disturbed: rec=%+v ok=%v err=%v", rec, ok, err)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, "USB02")); err != nil {
		t.Fatalf("cleanup_pending marker was disturbed while holder alive: %v", err)
	}

	// Even if TTL has already elapsed, a still-alive scoped PID must also be refused.
	mgr.Now = func() time.Time { return now.Add(20 * time.Minute) }
	if _, err := mgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB02"}); envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("Unpark on expired-TTL live scoped PID = %v, want held_by_other", err)
	}
	if _, ok, err := store.ReadLeaseRaw(stateDir, "USB02"); err != nil || !ok {
		t.Fatalf("live scoped PID lease was deleted: ok=%v err=%v", ok, err)
	}
}

func TestUnparkRefusesMarkerUpdatedDuringVerify(t *testing.T) {
	stateDir := t.TempDir()
	home := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	if err := store.WriteCleanupPending(stateDir, "USB03", "old reverse issue", now); err != nil {
		t.Fatal(err)
	}
	rt := RuntimeEnv{
		Program:  "device-slot",
		StateDir: stateDir,
		Home:     home,
		Getenv:   func(string) string { return "" },
	}
	mgr := &Manager{
		ADB:  &fakeADB{devices: map[string]adb.DeviceInfo{"USB03": {Serial: "USB03", State: "device"}}},
		Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
		Now:  func() time.Time { return now },
		VerifyReverseClean: func(context.Context, string) error {
			// Simulate a newer parking event written while reverse verification was running.
			return store.WriteCleanupPending(stateDir, "USB03", "new reverse issue", now.Add(5*time.Second))
		},
	}

	_, err := mgr.Unpark(context.Background(), rt, UnparkOptions{Serial: "USB03"})
	if envelope.As(err).Code != envelope.CodeCleanupPending || !envelope.As(err).Retryable {
		t.Fatalf("Unpark after concurrent marker update = %v, want retryable cleanup_pending", err)
	}
	markers, merr := store.ReadCleanupPending(stateDir)
	if merr != nil {
		t.Fatal(merr)
	}
	if m, ok := markers["USB03"]; !ok || m.Detail != "new reverse issue" {
		t.Fatalf("newer cleanup_pending marker was lost or altered: %+v", markers)
	}
}
