package lend_test

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestReapedLendReadsAsHistory pins the store-written `worker_lost` line to
// the lend.HistoryEntry shape `lend status` reads.
func TestReapedLendReadsAsHistory(t *testing.T) {
	stateDir := t.TempDir()
	pid := 4242
	exp := time.Now().Add(time.Hour).UTC()
	if err := store.WriteLeaseAtomic(stateDir, "emulator-5554", store.LeaseRecord{
		LeaseID: "sl-reap-2", Serial: "emulator-5554", Platform: "android", Kind: "emulator", Owner: "lend:offer",
		PID: &pid, Fence: 4, Transport: store.LendTransport, Scoped: true,
		Lend:      &store.LendLeaseMeta{Rights: "view", Broker: "https://relay.example.com/slot", Model: "Pixel", Phase: store.LendPhaseActive, CallerFP: "c0ffee"},
		CreatedAt: "2026-12-21T00:00:00Z", TTLSec: 900, ExpiresEpoch: exp.Unix(), ExpiresAt: exp.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadAndReapLeases(stateDir, time.Now(), func(int) bool { return false }, true); err != nil {
		t.Fatal(err)
	}
	hist, err := lend.ReadRecentHistory(stateDir, 5)
	if err != nil || len(hist) != 1 {
		t.Fatalf("history = %v, %v", hist, err)
	}
	h := hist[0]
	if h.Cause != lend.CauseWorkerLost || h.LeaseID != "sl-reap-2" || h.Fence != 4 || h.Rights != lend.RightsView ||
		h.CallerFP != "c0ffee" || h.Model != "Pixel" || h.DeviceKind != "emulator" || h.EndedAt == "" {
		t.Fatalf("history entry = %+v", h)
	}
}

func TestRedactedDeviceIDIsUnchanged(t *testing.T) {
	udid := "00008110-000A1B2C3D4E5F60"
	want := "ios-" + tunnel.KeyFingerprint([]byte("ios-udid\x00"+udid))
	if got := lend.RedactedDeviceID(tunnel.PlatformIOS, udid); got != want {
		t.Fatalf("RedactedDeviceID = %s, want %s", got, want)
	}
	if got := lend.RedactedDeviceID(tunnel.PlatformAndroid, "emulator-5554"); got != "emulator-5554" {
		t.Fatalf("android id = %s", got)
	}
}

// TestShareEraLeaseIsRemote: a leftover Transport "share" record carries Lend
// metadata, so the virtual-device mutex still counts it as remote.
func TestShareEraLeaseIsRemote(t *testing.T) {
	rec := store.LeaseRecord{Transport: "share", Lend: &store.LendLeaseMeta{Rights: "interact"}}
	if !lend.IsRemoteLease(rec) {
		t.Fatal("a share-era record with Lend metadata is not remote")
	}
	if lend.IsRemoteLease(store.LeaseRecord{Transport: "share"}) {
		t.Fatal(`bare Transport "share" is still special-cased`)
	}
}
