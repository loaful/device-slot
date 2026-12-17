package lend

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// CloseReport and PathAttribution alias tunnel types so packages such as
// internal/lendui can surface the zero-secret termination summary and two-sided
// path attribution without importing internal/tunnel directly.
type (
	CloseReport     = tunnel.CloseReport
	PathAttribution = tunnel.PathAttribution
)

const (
	// DefaultHistoryLimit caps how many recent ended lends `lend status` returns.
	DefaultHistoryLimit = 20

	// Closed terminal causes recorded when a lend ends (spec §5.6).
	CauseCallerReleased      = string(tunnel.CauseCallerReleased)
	CauseOwnerRevoked        = string(tunnel.CauseOwnerRevoked)
	CauseExpired             = string(tunnel.CauseExpired)
	CauseLivenessLost        = string(tunnel.CauseLivenessLost)
	CausePathNegotiationLost = string(tunnel.CausePathNegotiationLost)
	CauseTransportError      = string(tunnel.CauseTransportError)
	CauseBrokerClosed        = string(tunnel.CauseBrokerClosed)
	CauseInterrupted         = string(tunnel.CauseInterrupted)
)

// HistoryEntry is one non-secret terminal record appended to
// <stateDir>/lend/history.jsonl (0600) so `lend status` and the lend page can
// display recent ended lends after the ephemeral worker exits.
type HistoryEntry struct {
	Timestamp         string           `json:"ts"`
	LeaseID           string           `json:"lease_id"`
	Platform          string           `json:"platform,omitempty"`
	DeviceKind        string           `json:"device_kind,omitempty"`
	Codec             string           `json:"codec,omitempty"`
	WDA               string           `json:"wda,omitempty"`
	Serial            string           `json:"serial"`
	Model             string           `json:"model,omitempty"`
	Fence             uint64           `json:"fence"`
	Rights            Rights           `json:"rights"`
	CallerFP          string           `json:"caller_fp"`
	Broker            string           `json:"broker"`
	Path              string           `json:"path,omitempty"`
	Cause             string           `json:"cause"`
	Detail            string           `json:"detail,omitempty"`
	CloseReport       *CloseReport     `json:"close_report,omitempty"`
	OwnerAttribution  *PathAttribution `json:"owner_attribution,omitempty"`
	CallerAttribution *PathAttribution `json:"caller_attribution,omitempty"`
	// Link is the lease's final zero-secret link status (v0.9.0 spec §11):
	// the last serving path and epoch, and how many reconnects and switches
	// the lease went through.
	Link      *LinkStatus `json:"link,omitempty"`
	StartedAt string      `json:"started_at"`
	EndedAt   string      `json:"ended_at"`
	ExpiresAt string      `json:"expires_at"`
}

// AppendHistory atomically appends one non-secret terminal lend record to
// <stateDir>/lend/history.jsonl (0600) and fsyncs it.
func AppendHistory(stateDir string, entry HistoryEntry) error {
	if stateDir == "" {
		return envelope.New(envelope.CodeInvalidInput, "lend history requires stateDir")
	}
	if entry.Timestamp == "" {
		entry.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	entry.Detail = strings.TrimSpace(sanitize.Strip(entry.Detail))
	if entry.CloseReport != nil {
		cp := entry.CloseReport.Sanitized()
		entry.CloseReport = &cp
	}
	if entry.OwnerAttribution != nil {
		cp := entry.OwnerAttribution.Sanitized()
		entry.OwnerAttribution = &cp
	}
	if entry.Link != nil {
		cp := entry.Link.Sanitized()
		entry.Link = &cp
	}
	if entry.CallerAttribution != nil {
		cp := entry.CallerAttribution.Sanitized()
		entry.CallerAttribution = &cp
	}
	dir := LendDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create lend history dir %s: %v", dir, err)
	}
	path := HistoryPath(stateDir)
	if fi, serr := os.Lstat(path); serr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return envelope.New(envelope.CodeInternal, "lend history %s is not a regular file", path)
		}
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "marshal lend history: %v", err)
	}
	raw = append(raw, '\n')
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

// ReadRecentHistory reads up to limit most recent terminal lend records from
// <stateDir>/lend/history.jsonl (newest first) without creating any files.
func ReadRecentHistory(stateDir string, limit int) ([]HistoryEntry, error) {
	if stateDir == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}
	path := HistoryPath(stateDir)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "stat lend history %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, envelope.New(envelope.CodeInternal, "lend history %s is not a regular file", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read lend history %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var all []HistoryEntry
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e HistoryEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		all = append(all, e)
	}
	if len(all) == 0 {
		return nil, nil
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	// Reverse to newest-first for operator readability.
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	return all, nil
}
