package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// AuditEntry is one append-only JSONL record persisted to audit.jsonl (0600).
type AuditEntry struct {
	Timestamp               string   `json:"ts"`
	Event                   string   `json:"event"`
	HostID                  string   `json:"host_id"`
	Approver                string   `json:"approver,omitempty"`
	CallerLabel             string   `json:"caller_label,omitempty"`
	RequestKeyFingerprint   string   `json:"request_key_fp,omitempty"`
	Executor                string   `json:"executor,omitempty"`
	TrustMode               string   `json:"trust_mode,omitempty"`
	Audience                string   `json:"audience,omitempty"`
	Slot                    string   `json:"slot,omitempty"`
	Platform                string   `json:"platform,omitempty"`
	DeviceKind              string   `json:"device_kind,omitempty"`
	Codec                   string   `json:"codec,omitempty"`
	WDA                     string   `json:"wda,omitempty"`
	LeaseID                 string   `json:"lease_id,omitempty"`
	Fence                   uint64   `json:"fence,omitempty"`
	Profile                 string   `json:"profile,omitempty"`
	ReplacedLeaseID         string   `json:"replaced_lease_id,omitempty"`
	ReplacedFence           uint64   `json:"replaced_fence,omitempty"`
	EffectiveRights         []string `json:"effective_rights,omitempty"`
	DeviceActionAttribution string   `json:"device_action_attribution"`
	Detail                  string   `json:"detail,omitempty"`
}

var auditMu sync.Mutex

// AuditLogPath returns <stateDir>/audit.jsonl.
func AuditLogPath(stateDir string) string { return filepath.Join(stateDir, "audit.jsonl") }

// AppendAudit appends one JSONL audit entry to <stateDir>/audit.jsonl (0600)
// and fsyncs the file before returning.
func AppendAudit(stateDir string, entry AuditEntry, now func() time.Time) error {
	if stateDir == "" {
		return envelope.New(envelope.CodeInvalidInput, "audit log requires non-empty stateDir")
	}
	if now == nil {
		now = time.Now
	}
	auditMu.Lock()
	defer auditMu.Unlock()
	if entry.Timestamp == "" {
		entry.Timestamp = now().UTC().Format(time.RFC3339)
	}
	if entry.DeviceActionAttribution == "" {
		entry.DeviceActionAttribution = "none"
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	f, err := os.OpenFile(AuditLogPath(stateDir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ReadAudit reads all persisted audit entries from <stateDir>/audit.jsonl in append order.
func ReadAudit(stateDir string) ([]AuditEntry, error) {
	if stateDir == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "audit log requires non-empty stateDir")
	}
	raw, err := os.ReadFile(AuditLogPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read audit log: %v", err)
	}
	var out []AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, envelope.New(envelope.CodeInternal, "parse audit entry: %v", err)
		}
		out = append(out, e)
	}
	return out, nil
}
