package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// LendTransport is LeaseRecord.Transport for a click-to-lend worker's lease.
const LendTransport = "lend"

// LendCauseWorkerLost is the history cause recorded when a lend worker died
// without its own cleanup and the pid-alive reaper removed its lease.
const LendCauseWorkerLost = "worker_lost"

// LendHistoryPath returns <stateDir>/lend/history.jsonl (0600, append-only).
func LendHistoryPath(stateDir string) string {
	return filepath.Join(stateDir, "lend", "history.jsonl")
}

// AppendLendHistoryLine appends one already-sanitized JSON history line to
// <stateDir>/lend/history.jsonl (0600) and fsyncs it. It is the single
// writer of that file; internal/lend owns the entry type.
func AppendLendHistoryLine(stateDir string, raw []byte) error {
	if stateDir == "" {
		return envelope.New(envelope.CodeInvalidInput, "lend history requires stateDir")
	}
	dir := filepath.Dir(LendHistoryPath(stateDir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create lend history dir %s: %v", dir, err)
	}
	path := LendHistoryPath(stateDir)
	if fi, serr := os.Lstat(path); serr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return envelope.New(envelope.CodeInternal, "lend history %s is not a regular file", path)
		}
	}
	raw = append(append([]byte(nil), raw...), '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "open lend history %s: %v", path, err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return envelope.New(envelope.CodeInternal, "write lend history %s: %v", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return envelope.New(envelope.CodeInternal, "sync lend history %s: %v", path, err)
	}
	return f.Close()
}

// RedactedDeviceID returns the non-secret device identifier persisted to
// history.jsonl and audit.jsonl: Android keeps its serial; iOS hashes its raw
// UDID into a stable 16-hex fingerprint so raw UDIDs never reach logs.
func RedactedDeviceID(platform, serial string) string {
	if platform == "ios" && serial != "" {
		sum := sha256.Sum256([]byte("ios-udid\x00" + serial))
		return "ios-" + hex.EncodeToString(sum[:8])
	}
	return serial
}

// reapedLendHistory is the subset of internal/lend.HistoryEntry the reaper
// knows from a lease record (same JSON keys).
type reapedLendHistory struct {
	Timestamp  string `json:"ts"`
	LeaseID    string `json:"lease_id"`
	Platform   string `json:"platform,omitempty"`
	DeviceKind string `json:"device_kind,omitempty"`
	Serial     string `json:"serial"`
	Model      string `json:"model,omitempty"`
	Fence      uint64 `json:"fence"`
	Rights     string `json:"rights"`
	CallerFP   string `json:"caller_fp"`
	Broker     string `json:"broker"`
	Cause      string `json:"cause"`
	Detail     string `json:"detail,omitempty"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at"`
	ExpiresAt  string `json:"expires_at"`
}

// recordReapedLend leaves the recovery record for a lend worker that died
// without cleanup (spec §4.4): audit `lend_reaped` and a `worker_lost`
// history entry, written before the reaper removes the lease file. The fence
// file is never touched.
func recordReapedLend(stateDir string, rec LeaseRecord, now time.Time) error {
	id := RedactedDeviceID(rec.Platform, rec.Serial)
	var meta LendLeaseMeta
	if rec.Lend != nil {
		meta = *rec.Lend
	}
	if err := AppendAudit(stateDir, AuditEntry{
		Event:                   "lend_reaped",
		HostID:                  "lend-local",
		RequestKeyFingerprint:   meta.CallerFP,
		Executor:                LendTransport,
		Slot:                    id,
		Platform:                rec.Platform,
		DeviceKind:              rec.Kind,
		LeaseID:                 rec.LeaseID,
		Fence:                   rec.Fence,
		Profile:                 rec.Profile,
		DeviceActionAttribution: "none",
		Detail:                  LendCauseWorkerLost,
	}, func() time.Time { return now }); err != nil {
		return err
	}
	raw, err := json.Marshal(reapedLendHistory{
		Timestamp:  now.UTC().Format(time.RFC3339),
		LeaseID:    rec.LeaseID,
		Platform:   rec.Platform,
		DeviceKind: rec.Kind,
		Serial:     id,
		Model:      meta.Model,
		Fence:      rec.Fence,
		Rights:     meta.Rights,
		CallerFP:   meta.CallerFP,
		Broker:     meta.Broker,
		Cause:      LendCauseWorkerLost,
		Detail:     "lend worker exited without cleanup; lease reaped",
		StartedAt:  rec.CreatedAt,
		EndedAt:    now.UTC().Format(time.RFC3339),
		ExpiresAt:  rec.ExpiresAt,
	})
	if err != nil {
		return envelope.New(envelope.CodeInternal, "marshal reaped lend history: %v", err)
	}
	return AppendLendHistoryLine(stateDir, raw)
}
