package slot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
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

func writeTestWDAJournal(t *testing.T, stateDir string, rec ios.WDARunnerJournal) string {
	t.Helper()
	dir := ios.WDARunnerJournalDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "wda-"+rec.LeaseID+"-1.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestManagerUnparkIOSRoutesWithoutADBAndPreservesFence(t *testing.T) {
	stateDir := t.TempDir()
	home := t.TempDir()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	simSet := filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices")

	fenceBefore, err := store.BumpFence(stateDir, simUDID, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCleanupPendingWithMeta(stateDir, simUDID, string(PlatformIOS), string(KindSimulator), true, "simctl shutdown failed", now); err != nil {
		t.Fatal(err)
	}
	deadPID := 999999
	if err := store.WriteLeaseAtomic(stateDir, simUDID, store.LeaseRecord{
		LeaseID:        "sl-ios-dead",
		Serial:         simUDID,
		Platform:       string(PlatformIOS),
		Kind:           string(KindSimulator),
		DeviceSet:      simSet,
		Owner:          "lend-worker",
		PID:            &deadPID,
		Fence:          fenceBefore,
		CleanupPending: true,
		CleanupDetail:  "simctl shutdown failed",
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
	forbidADB := func(context.Context, string) error {
		t.Fatal("VerifyReverseClean must NEVER be called for an iOS slot")
		return nil
	}
	forbidAndroidScreen := func(context.Context, string, []store.ScreenJournalRecord, bool) error {
		t.Fatal("VerifyScreenClean must NEVER be called for an iOS slot")
		return nil
	}

	// 1. Nil VerifyIOSClean fails closed without calling ADB or deleting marker.
	nilMgr := &Manager{
		Proc:               &fakeProc{self: 100, alive: map[int]bool{100: true}},
		Now:                func() time.Time { return now },
		VerifyReverseClean: forbidADB,
		VerifyScreenClean:  forbidAndroidScreen,
	}
	if _, err := nilMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: simUDID}); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Unpark with nil VerifyIOSClean = %v, want cleanup_pending", err)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
		t.Fatalf("marker removed despite nil VerifyIOSClean: %v", err)
	}

	// 2. Failing VerifyIOSClean leaves marker intact.
	dirtyMgr := &Manager{
		Proc:               &fakeProc{self: 100, alive: map[int]bool{100: true}},
		Now:                func() time.Time { return now },
		VerifyReverseClean: forbidADB,
		VerifyScreenClean:  forbidAndroidScreen,
		VerifyIOSClean: func(_ context.Context, check IOSCleanupCheck) error {
			if check.Serial != simUDID || !check.HasMarker || !check.HasRaw || check.RawLease.DeviceSet != simSet {
				t.Fatalf("unexpected IOSCleanupCheck: %+v", check)
			}
			return envelope.New(envelope.CodeCleanupPending, "simulator still booted")
		},
	}
	if _, err := dirtyMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: simUDID}); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Unpark while iOS dirty = %v, want cleanup_pending", err)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
		t.Fatalf("marker removed despite failed VerifyIOSClean: %v", err)
	}

	// 3. Dry-run passes DryRun=true and leaves marker and dead lease on disk.
	var sawDry []bool
	cleanMgr := &Manager{
		IOS: &fakeIOS{simsBySet: map[string]map[string]ios.SimulatorInfo{
			simSet: {simUDID: {UDID: simUDID, Name: "iPhone 17 Pro", State: "Booted", Available: true, DeviceSet: simSet}},
		}},
		Proc:               &fakeProc{self: 100, alive: map[int]bool{100: true}},
		Now:                func() time.Time { return now },
		VerifyReverseClean: forbidADB,
		VerifyScreenClean:  forbidAndroidScreen,
		VerifyIOSClean: func(_ context.Context, check IOSCleanupCheck) error {
			sawDry = append(sawDry, check.DryRun)
			return nil
		},
	}
	dryRes, err := cleanMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: simUDID, DryRun: true})
	if err != nil {
		t.Fatalf("Unpark dry-run: %v", err)
	}
	if !dryRes.WasParked || !dryRes.VerifiedClean || !dryRes.ClearedMarker || !dryRes.ClearedStaleLease || !dryRes.Changed || !dryRes.DryRun || dryRes.Platform != string(PlatformIOS) {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
		t.Fatalf("dry-run removed cleanup_pending marker: %v", err)
	}

	// 4. Real unpark clears marker and dead lease while preserving fence.
	res, err := cleanMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: simUDID})
	if err != nil {
		t.Fatalf("Unpark: %v", err)
	}
	if !res.WasParked || !res.VerifiedClean || !res.ClearedMarker || !res.ClearedStaleLease || !res.Changed || res.DryRun || res.Platform != string(PlatformIOS) {
		t.Fatalf("unexpected unpark result: %+v", res)
	}
	if len(sawDry) != 2 || !sawDry[0] || sawDry[1] {
		t.Fatalf("VerifyIOSClean DryRun calls = %v, want [true false]", sawDry)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker still exists after Unpark: %v", err)
	}
	if _, ok, err := store.ReadLeaseRaw(stateDir, simUDID); err != nil || ok {
		t.Fatalf("dead parked iOS lease still exists after Unpark: ok=%v err=%v", ok, err)
	}
	fenceAfter, err := store.ReadFence(stateDir, simUDID)
	if err != nil || fenceAfter != fenceBefore {
		t.Fatalf("fence = (%d, %v), want preserved %d", fenceAfter, err, fenceBefore)
	}

	// 5. Healthy live iOS lease with active matching WDA journal returns
	//    idempotent no-op without calling VerifyIOSClean or disturbing state.
	leaseRes, err := cleanMgr.Acquire(context.Background(), rt, AcquireOptions{
		Platform: PlatformIOS,
		Serial:   simUDID,
		Owner:    "ios-holder",
	})
	if err != nil {
		t.Fatalf("Acquire iOS after unpark: %v", err)
	}
	jpath := writeTestWDAJournal(t, stateDir, ios.WDARunnerJournal{
		LeaseID:     leaseRes.LeaseID,
		Fence:       leaseRes.Fence,
		IsSimulator: true,
		UDID:        simUDID,
		DeviceSet:   simSet,
		BundleID:    ios.DefaultWDARunnerBundleID,
		HostPID:     100,
	})
	cleanMgr.VerifyIOSClean = func(context.Context, IOSCleanupCheck) error {
		t.Fatal("Unpark must NOT touch WDA runner of a healthy live iOS lease")
		return nil
	}
	idempRes, err := cleanMgr.Unpark(context.Background(), rt, UnparkOptions{Serial: simUDID})
	if err != nil {
		t.Fatalf("idempotent Unpark on live iOS lease: %v", err)
	}
	if idempRes.WasParked || idempRes.Changed {
		t.Fatalf("expected unchanged unpark on live healthy iOS slot, got %+v", idempRes)
	}
	if _, err := os.Stat(jpath); err != nil {
		t.Fatalf("active WDA journal was disturbed: %v", err)
	}
}

func TestReconcileBeforeAcquireIOSParkedSlot(t *testing.T) {
	simUDID := "699D1DCF-8ECF-4648-9A72-D900FBBBF77D"
	now := time.Date(2026, 12, 21, 12, 30, 0, 0, time.UTC)

	t.Run("wda_only_reconciles_and_allows_acquire", func(t *testing.T) {
		stateDir := t.TempDir()
		home := t.TempDir()
		simSet := filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices")
		if err := store.WriteCleanupPendingRecord(stateDir, store.CleanupPendingRecord{
			Slot:      simUDID,
			Platform:  string(PlatformIOS),
			Kind:      string(KindSimulator),
			Reason:    store.CleanupReasonWDA,
			LeaseID:   "sl-old",
			Fence:     1,
			Detail:    store.WDACleanupDetailPrefix + "runner reap failed",
			UpdatedAt: now.Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
		var verified bool
		mgr := &Manager{
			IOS: &fakeIOS{simsBySet: map[string]map[string]ios.SimulatorInfo{
				simSet: {simUDID: {UDID: simUDID, Name: "iPhone 17", State: "Booted", Available: true, DeviceSet: simSet}},
			}},
			Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
			Now:  func() time.Time { return now },
			VerifyReverseClean: func(context.Context, string) error {
				t.Fatal("ADB reverse verify must not run for iOS")
				return nil
			},
			VerifyIOSClean: func(_ context.Context, check IOSCleanupCheck) error {
				verified = true
				if check.DryRun || check.Serial != simUDID || check.Marker.Reason != store.CleanupReasonWDA {
					t.Fatalf("unexpected check: %+v", check)
				}
				return nil
			},
		}
		rt := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: home, Getenv: func(string) string { return "" }}
		leaseRes, err := mgr.Acquire(context.Background(), rt, AcquireOptions{Platform: PlatformIOS, Serial: simUDID, Owner: "local-dev"})
		if err != nil {
			t.Fatalf("Acquire after WDA reconcile: %v", err)
		}
		if !verified || leaseRes.Serial != simUDID {
			t.Fatalf("verified=%v lease=%+v", verified, leaseRes)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); !os.IsNotExist(err) {
			t.Fatalf("WDA marker not cleared during reconcile: %v", err)
		}
	})

	t.Run("shutdown_reconcile_clears_marker_without_leasing_shutdown_sim", func(t *testing.T) {
		stateDir := t.TempDir()
		home := t.TempDir()
		simSet := filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices")
		if err := store.WriteCleanupPendingWithMeta(stateDir, simUDID, string(PlatformIOS), string(KindSimulator), true, "simctl shutdown failed", now); err != nil {
			t.Fatal(err)
		}
		mgr := &Manager{
			IOS: &fakeIOS{simsBySet: map[string]map[string]ios.SimulatorInfo{
				simSet: {simUDID: {UDID: simUDID, Name: "iPhone 17", State: "Booted", Available: true, DeviceSet: simSet}},
			}},
			Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
			Now:  func() time.Time { return now },
			VerifyReverseClean: func(context.Context, string) error {
				t.Fatal("ADB reverse verify must not run for iOS")
				return nil
			},
			VerifyIOSClean: func(_ context.Context, check IOSCleanupCheck) error {
				return nil
			},
		}
		rt := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: home, Getenv: func(string) string { return "" }}
		if _, err := mgr.Acquire(context.Background(), rt, AcquireOptions{Platform: PlatformIOS, Serial: simUDID, Owner: "local-dev"}); envelope.As(err).Code != envelope.CodeSlotOffline {
			t.Fatalf("Acquire after simulator shutdown reconcile = %v, want slot_offline", err)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); !os.IsNotExist(err) {
			t.Fatalf("simulator shutdown marker was not cleared: %v", err)
		}
	})

	t.Run("verify_failure_and_mid_verify_replacement_keep_marker", func(t *testing.T) {
		stateDir := t.TempDir()
		home := t.TempDir()
		simSet := filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices")
		if err := store.WriteCleanupPendingWithMeta(stateDir, simUDID, string(PlatformIOS), string(KindSimulator), true, "initial issue", now); err != nil {
			t.Fatal(err)
		}
		rt := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: home, Getenv: func(string) string { return "" }}

		// Failure leaves parked.
		failMgr := &Manager{
			IOS: &fakeIOS{simsBySet: map[string]map[string]ios.SimulatorInfo{
				simSet: {simUDID: {UDID: simUDID, Name: "iPhone 17", State: "Booted", Available: true, DeviceSet: simSet}},
			}},
			Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
			Now:  func() time.Time { return now },
			VerifyIOSClean: func(context.Context, IOSCleanupCheck) error {
				return envelope.New(envelope.CodeCleanupPending, "xcrun timed out")
			},
		}
		if _, err := failMgr.Acquire(context.Background(), rt, AcquireOptions{Platform: PlatformIOS, Serial: simUDID, Owner: "local-dev"}); envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("Acquire with failing VerifyIOSClean = %v, want cleanup_pending", err)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
			t.Fatalf("marker deleted on VerifyIOSClean failure: %v", err)
		}

		// Mid-verify marker replacement must NOT be cleared.
		raceMgr := &Manager{
			IOS: &fakeIOS{simsBySet: map[string]map[string]ios.SimulatorInfo{
				simSet: {simUDID: {UDID: simUDID, Name: "iPhone 17", State: "Booted", Available: true, DeviceSet: simSet}},
			}},
			Proc: &fakeProc{self: 100, alive: map[int]bool{100: true}},
			Now:  func() time.Time { return now },
			VerifyIOSClean: func(context.Context, IOSCleanupCheck) error {
				return store.WriteCleanupPendingWithMeta(stateDir, simUDID, string(PlatformIOS), string(KindSimulator), true, "newer issue", now.Add(5*time.Second))
			},
		}
		if _, err := raceMgr.Acquire(context.Background(), rt, AcquireOptions{Platform: PlatformIOS, Serial: simUDID, Owner: "local-dev"}); envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("Acquire after mid-verify marker replacement = %v, want cleanup_pending", err)
		}
		markers, err := store.ReadCleanupPending(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if m, ok := markers[simUDID]; !ok || m.Detail != "newer issue" {
			t.Fatalf("newer marker lost or altered: %+v", markers)
		}
	})
}

// A release and the session it ends both park the slot when the session cannot
// confirm its cleanup, in either order. The marker keeps what only the lease
// record knew and why the slot is parked, or `unpark` cannot recover it.
func TestAParkedSlotKeepsWhyWhoeverParksItLast(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	const udid = "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	said := envelope.New(envelope.CodeCleanupPending, store.WDACleanupDetailPrefix+"simctl terminate: exit status 1")
	for _, sessionFirst := range []bool{true, false} {
		stateDir, pid := t.TempDir(), 7001
		rec := store.LeaseRecord{
			LeaseID: "sl-1", Serial: udid, Slot: udid, Platform: string(PlatformIOS), Kind: string(KindSimulator),
			Owner: "alice", PID: &pid, Fence: 3, Transport: "local", Profile: "full", Scoped: true,
			CreatedAt: now.Format(time.RFC3339), TTLSec: 600,
			ExpiresEpoch: now.Add(10 * time.Minute).Unix(), ExpiresAt: now.Add(10 * time.Minute).Format(time.RFC3339),
		}
		if err := store.WriteLeaseAtomic(stateDir, udid, rec); err != nil {
			t.Fatal(err)
		}
		mgr := &Manager{ADB: &fakeADB{}, Proc: &fakeProc{alive: map[int]bool{pid: true}}, Now: func() time.Time { return now }}
		session := func() {
			if err := mgr.MarkCleanupPendingForLease(t.Context(), stateDir, udid, rec.LeaseID, rec.Fence, said.Message); err != nil {
				t.Fatal(err)
			}
			if err := mgr.ReleaseGeneration(t.Context(), stateDir, udid, rec.LeaseID, rec.Fence); err != nil {
				t.Fatal(err)
			}
		}
		mgr.RevokeScoped = func(context.Context, string, store.LeaseRecord, envelope.Code) error {
			if sessionFirst {
				session()
			}
			return said
		}
		_, err := mgr.Release(t.Context(), RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()},
			ReleaseOptions{Serial: udid, Owner: "alice", LeaseID: rec.LeaseID, Fence: rec.Fence})
		if envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("release = %v, want cleanup_pending", err)
		}
		if !sessionFirst {
			session()
		}
		cps, err := store.ReadCleanupPending(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if cp := cps[udid]; cp.Platform != rec.Platform || cp.Kind != rec.Kind || cp.Reason != store.CleanupReasonWDA || cp.Detail != said.Message {
			t.Errorf("session first %v: parked as %+v", sessionFirst, cp)
		}
	}
}
