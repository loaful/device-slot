package store

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

func TestFenceMonotonicityAcrossReleasesAndCorruptionDetection(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	f0, err := ReadFence(stateDir, "emulator-5554")
	if err != nil || f0 != 0 {
		t.Fatalf("initial fence = (%d, %v), want (0, nil)", f0, err)
	}
	f1, err := BumpFence(stateDir, "emulator-5554", 0, now)
	if err != nil || f1 != 1 {
		t.Fatalf("first bump = (%d, %v), want 1", f1, err)
	}
	f2, err := BumpFence(stateDir, "emulator-5554", 0, now)
	if err != nil || f2 != 2 {
		t.Fatalf("second bump = (%d, %v), want 2", f2, err)
	}
	// Floor higher than persisted advances above floor.
	f6, err := BumpFence(stateDir, "emulator-5554", 5, now)
	if err != nil || f6 != 6 {
		t.Fatalf("floor bump = (%d, %v), want 6", f6, err)
	}

	// Deleting a lease file must NOT touch the persisted fence.
	if err := WriteLeaseAtomic(stateDir, "emulator-5554", LeaseRecord{
		LeaseID: "sl-1", Serial: "emulator-5554", Owner: "a", Fence: f6,
		ExpiresEpoch: now.Add(time.Hour).Unix(), ExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteLease(stateDir, "emulator-5554"); err != nil {
		t.Fatal(err)
	}
	afterDel, err := ReadFence(stateDir, "emulator-5554")
	if err != nil || afterDel != 6 {
		t.Fatalf("fence after DeleteLease = (%d, %v), want 6", afterDel, err)
	}

	// Corrupt fence file must fail loudly (never silently reset to 0).
	if err := os.WriteFile(FenceFile(stateDir, "emulator-5554"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFence(stateDir, "emulator-5554"); err == nil || envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("corrupt fence got %v, want internal error", err)
	}
	if _, err := BumpFence(stateDir, "emulator-5554", 0, now); err == nil || envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("bump on corrupt fence got %v, want internal error", err)
	}

	// Maximal uint64 fence must refuse wraparound to 0 (S2-7).
	maxJSON := `{"slot":"emulator-5554","fence":` + strconv.FormatUint(math.MaxUint64, 10) + `,"updated_at":"2026-12-05T12:00:00Z"}`
	if err := os.WriteFile(FenceFile(stateDir, "emulator-5554"), []byte(maxJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NextFence(math.MaxUint64, 0); err == nil || envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("NextFence(MaxUint64) got %v, want internal error", err)
	}
	if _, err := BumpFence(stateDir, "emulator-5554", 0, now); err == nil || envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("BumpFence(MaxUint64) got %v, want internal error", err)
	}
	// Original max fence must remain untouched (never overwritten with 0).
	gotMax, err := ReadFence(stateDir, "emulator-5554")
	if err != nil || gotMax != math.MaxUint64 {
		t.Fatalf("fence after overflow refusal = (%d, %v), want MaxUint64", gotMax, err)
	}
}

func TestRemoveLeaseSocketDirHandles0500AndPreservesUnownedDirs(t *testing.T) {
	stateDir := t.TempDir()
	sockDir, err := CreateLeaseSocketDir(stateDir, "sl-test0500")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sockDir, "adb.sock"), []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Lock directory to 0500 as spec §5 / §8.2 describe.
	if err := os.Chmod(sockDir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLeaseSocketDir(stateDir, "sl-test0500"); err != nil {
		t.Fatalf("RemoveLeaseSocketDir failed on 0500 dir: %v", err)
	}
	if _, err := os.Stat(sockDir); !os.IsNotExist(err) {
		t.Fatalf("0500 socket dir still exists after removal: %v", err)
	}

	// Unrecognized directory inside leases/ without marker must NEVER be deleted (S2-4).
	unowned := filepath.Join(LeasesDir(stateDir), "scratch-not-a-lease")
	keepFile := filepath.Join(unowned, "keep.txt")
	if err := os.MkdirAll(unowned, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAndReapLeases(stateDir, time.Now(), func(int) bool { return false }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("ReadAndReapLeases deleted unrecognized directory/file: %v", err)
	}
	if err := RemoveLeaseSocketDir(stateDir, "scratch-not-a-lease"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("RemoveLeaseSocketDir deleted unrecognized directory/file: %v", err)
	}
}

func TestLoadConfigSlotsValidation(t *testing.T) {
	dir := t.TempDir()
	// Non-existent path -> (nil, false, nil)
	slots, exists, err := LoadConfigSlots(filepath.Join(dir, "missing.json"))
	if err != nil || exists || slots != nil {
		t.Fatalf("missing config = (%v, %v, %v)", slots, exists, err)
	}

	// Malformed JSON -> exit 2 invalid_input
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte("{bad"), 0o600)
	if _, _, err := LoadConfigSlots(bad); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("bad JSON got %v, want invalid_input", err)
	}

	// Duplicate serial -> exit 2 invalid_input
	dup := filepath.Join(dir, "dup.json")
	_ = os.WriteFile(dup, []byte(`{"slots":[{"serial":"emulator-5554"},{"serial":"emulator-5554"}]}`), 0o600)
	if _, _, err := LoadConfigSlots(dup); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("duplicate serial got %v, want invalid_input", err)
	}

	// Valid config preserves order and defaults.
	good := filepath.Join(dir, "good.json")
	_ = os.WriteFile(good, []byte(`{"slots":[{"serial":"USB0001"},{"serial":"emulator-5554","role":"fold","avd":"Fold_API_35"}]}`), 0o600)
	slots, exists, err = LoadConfigSlots(good)
	if err != nil || !exists || len(slots) != 2 {
		t.Fatalf("good config = (%+v, %v, %v)", slots, exists, err)
	}
	if slots[0].Serial != "USB0001" || slots[0].Kind != "physical" || slots[0].Role != "physical" {
		t.Fatalf("slot[0] = %+v", slots[0])
	}
	if slots[1].Serial != "emulator-5554" || slots[1].Kind != "emulator" || slots[1].Role != "fold" || slots[1].AVD != "Fold_API_35" {
		t.Fatalf("slot[1] = %+v", slots[1])
	}
}

func TestLoadConfigSlotsIOSValidation(t *testing.T) {
	dir := t.TempDir()
	goodIOS := filepath.Join(dir, "ios.json")
	raw := `{"slots":[
		{"serial":"589C0CBE-9DBE-4537-8961-C899FAAAF66C","platform":"ios","kind":"simulator","device_set":"/tmp/sets/s1","label":"iPhone 17 Pro"},
		{"id":"F1C710A1-81F7-4BAA-8F11-102030405060","platform":"ios","kind":"physical","udid":"00008140-0011223344556677"},
		{"serial":"SIM-REMOTE-1","platform":"ios","kind":"simulator","transport":"remote"}
	]}`
	if err := os.WriteFile(goodIOS, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	slots, exists, err := LoadConfigSlots(goodIOS)
	if err != nil || !exists || len(slots) != 3 {
		t.Fatalf("good iOS config = (%+v, %v, %v)", slots, exists, err)
	}
	if slots[0].Platform != "ios" || slots[0].Kind != "simulator" || slots[0].Role != "phone" || slots[0].Backend != "sim:589C0CBE-9DBE-4537-8961-C899FAAAF66C" || slots[0].DeviceSet != "/tmp/sets/s1" {
		t.Fatalf("ios sim slot = %+v", slots[0])
	}
	if slots[1].Platform != "ios" || slots[1].Kind != "physical" || slots[1].Role != "physical" || slots[1].Backend != "devicectl:F1C710A1-81F7-4BAA-8F11-102030405060" || slots[1].UDID != "00008140-0011223344556677" {
		t.Fatalf("ios phys slot = %+v", slots[1])
	}
	if slots[2].Transport != "remote" {
		t.Fatalf("remote slot = %+v", slots[2])
	}

	badCases := []string{
		`{"slots":[{"serial":"booted","platform":"ios","kind":"simulator"}]}`,
		`{"slots":[{"serial":"SIM-1","platform":"ios","kind":"emulator"}]}`,
		`{"slots":[{"serial":"SIM-1","platform":"android","kind":"simulator"}]}`,
		`{"slots":[{"serial":"PHYS-1","platform":"ios","kind":"physical","device_set":"/tmp/set"}]}`,
		`{"slots":[{"serial":"SIM-1","platform":"ios"}]}`,
		`{"slots":[{"serial":"SIM-1","platform":"ios","kind":"simulator","transport":"p2p"}]}`,
	}
	for i, body := range badCases {
		p := filepath.Join(dir, "bad-"+strconv.Itoa(i)+".json")
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, _, err := LoadConfigSlots(p); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Errorf("bad case %d (%s): got %v, want invalid_input", i, body, err)
		}
	}
}

func TestCleanupPendingPersistenceFailClosedAndOrphanRevReap(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)

	if err := WriteCleanupPending(stateDir, "SERIAL01", "reverse killforward failed", now); err != nil {
		t.Fatalf("WriteCleanupPending: %v", err)
	}
	got, err := ReadCleanupPending(stateDir)
	if err != nil {
		t.Fatalf("ReadCleanupPending: %v", err)
	}
	rec, ok := got["SERIAL01"]
	if !ok || rec.Detail != "reverse killforward failed" {
		t.Fatalf("cleanup_pending record = %+v, ok=%v", rec, ok)
	}

	// Corrupt marker for a valid serial must fail closed (still marked parked).
	if err := os.WriteFile(CleanupPendingFile(stateDir, "SERIAL02"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = ReadCleanupPending(stateDir)
	if err != nil {
		t.Fatalf("ReadCleanupPending with corrupt file: %v", err)
	}
	if _, ok := got["SERIAL02"]; !ok {
		t.Fatalf("corrupt cleanup_pending marker for SERIAL02 was silently dropped")
	}

	if err := DeleteCleanupPending(stateDir, "SERIAL01"); err != nil {
		t.Fatalf("DeleteCleanupPending: %v", err)
	}
	got, err = ReadCleanupPending(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["SERIAL01"]; ok {
		t.Fatalf("SERIAL01 remained after DeleteCleanupPending")
	}

	// Orphan sl-* directory under <stateDir>/rev must be reaped when mutating,
	// while non-lease user directories under rev are untouched.
	orphanRev := filepath.Join(RevSocketDir(stateDir), "sl-deadbeef")
	keepUser := filepath.Join(RevSocketDir(stateDir), "user-dir")
	if err := os.MkdirAll(orphanRev, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keepUser, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(LeasesDir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAndReapLeases(stateDir, now, func(int) bool { return false }, true); err != nil {
		t.Fatalf("ReadAndReapLeases: %v", err)
	}
	if _, err := os.Stat(orphanRev); !os.IsNotExist(err) {
		t.Fatalf("orphan rev dir survived reap: %v", err)
	}
	if _, err := os.Stat(keepUser); err != nil {
		t.Fatalf("unrecognized dir under rev was unexpectedly removed: %v", err)
	}
}
