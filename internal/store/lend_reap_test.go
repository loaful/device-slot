package store

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func deadLendRecord(serial, platform string, pid int) LeaseRecord {
	return LeaseRecord{
		LeaseID: "sl-reap-1", Serial: serial, Slot: serial, Platform: platform, Kind: "simulator",
		Owner: "lend:offer", PID: &pid, Fence: 9, Transport: LendTransport, Scoped: true,
		Lend:      &LendLeaseMeta{Rights: "interact", Broker: "https://relay.example.com/slot", Phase: LendPhaseOffered},
		CreatedAt: "2026-12-21T00:00:00Z", TTLSec: 900, ExpiresEpoch: time.Now().Add(time.Hour).Unix(),
		ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
}

// TestReaperRecordsADeadLendWorker: a mutating reap of a lend lease whose
// worker died appends `lend_reaped` audit and a `worker_lost` history entry
// before removing the file, keeps the fence, and never writes the raw UDID.
func TestReaperRecordsADeadLendWorker(t *testing.T) {
	stateDir := t.TempDir()
	udid := "6F1B2C3D-0000-4000-8000-00000000ABCD"
	if _, err := BumpFence(stateDir, udid, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := WriteLeaseAtomic(stateDir, udid, deadLendRecord(udid, "ios", 4242)); err != nil {
		t.Fatal(err)
	}
	dead := func(int) bool { return false }

	// A read-only pass records nothing and removes nothing.
	if _, err := ReadAndReapLeases(stateDir, time.Now(), dead, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(LendHistoryPath(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("read-only reap wrote history: %v", err)
	}

	if _, err := ReadAndReapLeases(stateDir, time.Now(), dead, true); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ReadLeaseRaw(stateDir, udid); ok {
		t.Fatal("dead lend lease not reaped")
	}
	fence, err := ReadFence(stateDir, udid)
	if err != nil || fence != 1 {
		t.Fatalf("fence after reap = %d, %v", fence, err)
	}
	hist, err := os.ReadFile(LendHistoryPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(hist))), &h); err != nil {
		t.Fatal(err)
	}
	if h["cause"] != LendCauseWorkerLost || h["lease_id"] != "sl-reap-1" || h["fence"] != float64(9) || h["serial"] != RedactedDeviceID("ios", udid) {
		t.Fatalf("history = %v", h)
	}
	audit, err := os.ReadFile(AuditLogPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(audit), `"event":"lend_reaped"`) {
		t.Fatalf("audit = %s", audit)
	}
	for name, raw := range map[string][]byte{"history": hist, "audit": audit} {
		if strings.Contains(string(raw), udid) {
			t.Fatalf("%s carries the raw UDID", name)
		}
	}

	// A second reap records nothing more.
	if _, err := ReadAndReapLeases(stateDir, time.Now(), dead, true); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(LendHistoryPath(stateDir))
	if string(again) != string(hist) {
		t.Fatal("reaper recorded the same worker twice")
	}
}

// TestReaperLeavesNonLendLeasesUnrecorded: only lend leases get a recovery
// record; a dead local lease is reaped as before.
func TestReaperLeavesNonLendLeasesUnrecorded(t *testing.T) {
	stateDir := t.TempDir()
	rec := deadLendRecord("emulator-5554", "android", 4242)
	rec.Transport, rec.Lend = "", nil
	if err := WriteLeaseAtomic(stateDir, "emulator-5554", rec); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAndReapLeases(stateDir, time.Now(), func(int) bool { return false }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(LendHistoryPath(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("non-lend reap wrote history: %v", err)
	}
}

// TestShareEraLeaseIsClassifiedByItsLendMetadata: `device-slot share` wrote
// Transport "share" records that always carried Lend metadata. With "share"
// gone from the remote-transport sets, such a record is still remote through
// that metadata, so its cleanup never reads as a local slot's.
func TestShareEraLeaseIsClassifiedByItsLendMetadata(t *testing.T) {
	stateDir := t.TempDir()
	rec := deadLendRecord("USB-SHARE-1", "android", 4242)
	rec.Transport = "share"
	rec.Owner = "share-operator"
	rec.CleanupPending = true
	rec.CleanupDetail = "unconfirmed reverse cleanup"
	if err := WriteLeaseAtomic(stateDir, "USB-SHARE-1", rec); err != nil {
		t.Fatal(err)
	}
	got, err := ReadEffectiveCleanupPending(stateDir, time.Now(), func(int) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if cp, ok := got["USB-SHARE-1"]; !ok || !cp.Remote {
		t.Fatalf("share-era cleanup record = %+v (ok %v), want remote", cp, ok)
	}
}
