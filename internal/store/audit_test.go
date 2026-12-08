package store

import (
	"os"
	"testing"
	"time"
)

func TestAuditAppendAndRead(t *testing.T) {
	dir := t.TempDir()
	fixed := func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) }

	got, err := ReadAudit(dir)
	if err != nil {
		t.Fatalf("ReadAudit empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 entries, got %d", len(got))
	}

	if err := AppendAudit(dir, AuditEntry{
		Event:   "lend_granted",
		HostID:  "lend-local",
		Slot:    "USB01",
		LeaseID: "sl-abc",
		Fence:   3,
	}, fixed); err != nil {
		t.Fatalf("AppendAudit: %v", err)
	}

	fi, err := os.Stat(AuditLogPath(dir))
	if err != nil {
		t.Fatalf("stat audit.jsonl: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("audit.jsonl mode = %o, want 0600", fi.Mode().Perm())
	}

	got, err = ReadAudit(dir)
	if err != nil {
		t.Fatalf("ReadAudit: %v", err)
	}
	if len(got) != 1 || got[0].Event != "lend_granted" || got[0].Timestamp != "2026-12-08T12:00:00Z" || got[0].DeviceActionAttribution != "none" {
		t.Fatalf("unexpected audit entries: %+v", got)
	}
}
