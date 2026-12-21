package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBorrowRequestRecordRoundTripAndPrune(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	old := BorrowRequestRecord{RequestID: "br-00000000000000aa", PID: 10, CreatedUnix: now.Add(-48 * time.Hour).Unix(), Outcome: BorrowOutcomeReleased, EndedUnix: now.Add(-25 * time.Hour).Unix()}
	if err := WriteBorrowRequest(dir, old, now.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	cur := BorrowRequestRecord{RequestID: "br-00000000000000bb", PID: 11, CreatedUnix: now.Unix()}
	if err := WriteBorrowRequest(dir, cur, now); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ReadBorrowRequest(dir, old.RequestID); ok {
		t.Fatal("a record ended past the retention survived")
	}
	got, ok, err := ReadBorrowRequest(dir, cur.RequestID)
	if err != nil || !ok || got.PID != 11 || got.Version != BorrowRequestVersion || got.Outcome != "" {
		t.Fatalf("read = %+v %v %v", got, ok, err)
	}
	fi, _ := os.Stat(filepath.Join(BorrowRequestsDir(dir), cur.RequestID+".json"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode().Perm())
	}
	if _, _, err := ReadBorrowRequest(dir, "sl-0123"); err == nil {
		t.Fatal("a lease-shaped id was accepted")
	}
	if err := WriteBorrowRequest(dir, BorrowRequestRecord{RequestID: cur.RequestID, Outcome: "maybe"}, now); err == nil {
		t.Fatal("an unknown outcome was written")
	}
	if err := os.WriteFile(filepath.Join(BorrowRequestsDir(dir), cur.RequestID+".json"), []byte(`{"version":1,"request_id":"br-00000000000000bb","pid":1,"created_unix":1,"rid":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadBorrowRequest(dir, cur.RequestID); err == nil {
		t.Fatal("a record with an unknown field was accepted")
	}
}
