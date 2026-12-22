package lend_test

import (
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
)

// Lease teardown parks the slot after the layer that failed the cleanup did:
// the marker must keep that layer's reason, once, and gain the lease's
// platform metadata.
func TestTeardownKeepsTheOriginalCleanupFailure(t *testing.T) {
	const cause = "device USB-CD-1 reconnected on upstream adb transport 9 (expected approved transport 4)"
	const teardown = "device cleanup unconfirmed during lend teardown"
	dir := t.TempDir()
	now := time.Now()
	if err := store.WriteCleanupPending(dir, "USB-CD-1", cause, now); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := lend.MarkCleanupPending(dir, "USB-CD-1", "android", "physical", "sl-cd", 3, teardown, now, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	recs, err := store.ReadCleanupPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := recs["USB-CD-1"]
	if !strings.Contains(rec.Detail, cause) || strings.Count(rec.Detail, teardown) != 1 {
		t.Fatalf("detail = %q, want the original cause and one teardown note", rec.Detail)
	}
	if rec.Platform != "android" || rec.Kind != "physical" || !rec.Remote {
		t.Fatalf("marker lost its lease metadata: %+v", rec)
	}
}
