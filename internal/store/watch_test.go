package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWatchRecordLifecycleReapingAndCleanupPending(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	parentPID := os.Getpid()
	watchPID := 99991
	watchAlive := true
	pidAlive := func(pid int) bool {
		if pid == parentPID {
			return true
		}
		if pid == watchPID {
			return watchAlive
		}
		return false
	}

	parent := LeaseRecord{
		LeaseID:      "sl-parent-1",
		Serial:       "USB-WATCH-1",
		Slot:         "USB-WATCH-1",
		Platform:     "android",
		Kind:         "physical",
		Owner:        "agent-1",
		Principal:    "agent-1",
		PID:          &parentPID,
		Fence:        1,
		Transport:    "local",
		Profile:      "full",
		CreatedAt:    now.Format(time.RFC3339),
		TTLSec:       600,
		ExpiresEpoch: now.Add(10 * time.Minute).Unix(),
		ExpiresAt:    now.Add(10 * time.Minute).Format(time.RFC3339),
	}
	if err := WriteLeaseAtomic(stateDir, parent.Serial, parent); err != nil {
		t.Fatal(err)
	}

	watch := WatchRecord{
		LeaseRecord: LeaseRecord{
			LeaseID:      "sl-watch-1",
			Serial:       parent.Serial,
			Slot:         parent.Serial,
			Platform:     "android",
			Kind:         "physical",
			Owner:        "lend:offer",
			Principal:    "remote-unverified",
			PID:          &watchPID,
			Fence:        2,
			Transport:    LendTransport,
			Profile:      "screen",
			Scoped:       true,
			Lend:         &LendLeaseMeta{Rights: "view", Phase: LendPhaseOffered, Broker: "https://relay.example.com/slot"},
			CreatedAt:    now.Format(time.RFC3339),
			TTLSec:       300,
			ExpiresEpoch: now.Add(5 * time.Minute).Unix(),
			ExpiresAt:    now.Add(5 * time.Minute).Format(time.RFC3339),
		},
		ParentLeaseID: parent.LeaseID,
		ParentFence:   parent.Fence,
		ParentOwner:   parent.Owner,
	}
	if err := WriteWatchAtomic(stateDir, parent.Serial, watch); err != nil {
		t.Fatal(err)
	}

	// Create a control socket pointer for the live watch and a screen journal owned by it.
	if err := WriteControlPointerAtomic(ControlSocketDir(stateDir), watch.LeaseID+".json", ControlPointer{Socket: "/tmp/ds-ctl-fake/c.sock"}); err != nil {
		t.Fatal(err)
	}
	if err := RecordScreenJournal(stateDir, parent.Serial, ScreenJournalRecord{
		LeaseID:   watch.LeaseID,
		Fence:     watch.Fence,
		SCID:      "01020304",
		JarPath:   "/data/local/tmp/scrcpy-01020304.jar",
		StartedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Live watch keeps its control socket and its screen journal is NOT flagged as cleanup_pending.
	live, err := ReadAndReapLeases(stateDir, now, pidAlive, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := live[parent.Serial]; !ok {
		t.Fatalf("expected parent lease to stay live")
	}
	ctlPtrPath := filepath.Join(ControlSocketDir(stateDir), watch.LeaseID+".json")
	if _, err := os.Stat(ctlPtrPath); err != nil {
		t.Fatalf("ReadAndReapLeases reaped live watch control pointer %s: %v", ctlPtrPath, err)
	}
	effCP, err := ReadEffectiveCleanupPending(stateDir, now, pidAlive)
	if err != nil {
		t.Fatal(err)
	}
	if _, parked := effCP[parent.Serial]; parked {
		t.Fatalf("live watch screen journal was falsely parked as cleanup_pending: %+v", effCP[parent.Serial])
	}

	// 1b. If parent is marked cleanup_pending, IsWatchAlive immediately becomes false.
	parkedParent := parent
	parkedParent.CleanupPending = true
	if IsWatchAlive(watch, parkedParent, true, now, pidAlive) {
		t.Fatalf("IsWatchAlive must be false when parent lease is marked cleanup_pending")
	}

	// 2. If parent expires while watch PID is still alive, ReadExpiredLiveScopedLeases surfaces the watch.
	afterParentExp := now.Add(11 * time.Minute)
	expScoped, err := ReadExpiredLiveScopedLeases(stateDir, afterParentExp, pidAlive)
	if err != nil {
		t.Fatal(err)
	}
	foundWatch := false
	for _, r := range expScoped {
		if r.LeaseID == watch.LeaseID && r.Fence == watch.Fence {
			foundWatch = true
		}
	}
	if !foundWatch {
		t.Fatalf("expected ReadExpiredLiveScopedLeases to surface orphaned live-PID watch, got %+v", expScoped)
	}

	// 3. When watch PID dies while parent stays alive, ReadAndReapLeases reaps ONLY the watch,
	// records lend_reaped/worker_lost history, keeps parent untouched, and the uncleaned screen
	// journal now parks cleanup_pending.
	watchAlive = false
	live, err = ReadAndReapLeases(stateDir, now, pidAlive, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := live[parent.Serial]; !ok {
		t.Fatalf("expected parent lease to remain live after watch reap")
	}
	if _, ok, err := ReadWatchRaw(stateDir, parent.Serial); err != nil || ok {
		t.Fatalf("expected dead watch file to be reaped, ok=%v err=%v", ok, err)
	}
	histRaw, err := os.ReadFile(LendHistoryPath(stateDir))
	if err != nil || !strings.Contains(string(histRaw), LendCauseWorkerLost) {
		t.Fatalf("expected worker_lost history after watch reap, err=%v raw=%q", err, string(histRaw))
	}
	effCP, err = ReadEffectiveCleanupPending(stateDir, now, pidAlive)
	if err != nil {
		t.Fatal(err)
	}
	if _, parked := effCP[parent.Serial]; !parked {
		t.Fatalf("expected dead watch's uncleaned screen journal to park cleanup_pending")
	}
	_ = filepath.Join(stateDir, "watches")
}
