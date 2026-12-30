// Package store owns durable local state under the state root: config JSON
// loading, atomic lease records, persisted monotonic per-slot fences (fsync'd
// before any grant), and stale lease/socket-dir reaping.
package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const socketDirMarker = ".device-slot-socket"

// SlotConfig describes one statically configured Android or iOS slot entry
// loaded from config.json.
type SlotConfig struct {
	Platform    string
	Serial      string
	Role        string
	Kind        string
	AVD         string
	DeviceSet   string
	UDID        string
	Label       string
	OfflineHint string
	Backend     string
	Transport   string
}

// ReverseTargetRecord records one host-owned reverse mapping registered on the
// device by a scoped lease so crash recovery (SIGKILL) and failed-marker writes
// never forget a device-side cleanup obligation (spec §5.3).
type ReverseTargetRecord struct {
	Port     uint16 `json:"port"`
	SockPath string `json:"sock_path"`
}

// ScreenJournalRecord is the write-ahead record persisted before any device
// side effect for a host-managed scrcpy-server screen session (v0.5.0 spec
// §3.2 step 2). Teardown and reconciliation match exact (scid, jar_path) —
// never bare PIDs — and delete this entry only after device-side absence is
// confirmed.
type ScreenJournalRecord struct {
	LeaseID   string `json:"lease_id"`
	Fence     uint64 `json:"fence"`
	SCID      string `json:"scid"`
	JarPath   string `json:"jar_path"`
	StartedAt string `json:"started_at"`
	PID       int    `json:"pid,omitempty"`
}

// LendLeaseMeta records non-secret click-to-lend metadata on a pool LeaseRecord
// so `lend status` and `lend stop` read live lends directly from pool lease
// files without changing v1's schema or writing any secret to disk (spec §5).
type LendLeaseMeta struct {
	Rights   string `json:"rights"`
	CallerFP string `json:"caller_fp"`
	Broker   string `json:"broker"`
	Model    string `json:"model,omitempty"`
	// Phase is set on a `lend offer` lease: offered until a valid claim
	// activates it, then active. Empty on a consent-granted lend.
	Phase string `json:"phase,omitempty"`
	// FallbackReason records the immutable commit-time closed-enum direct-path
	// fallback reason once the lend is active (zero secrets), so `lend status`
	// can surface live fallback diagnostics without storing a stale path copy.
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// Lend offer lease phases (LendLeaseMeta.Phase).
const (
	LendPhaseOffered = "offered"
	LendPhaseActive  = "active"
)

// LeaseRecord is the persisted JSON shape at <stateDir>/leases/<serial>.json.
type LeaseRecord struct {
	LeaseID         string                `json:"lease_id"`
	Serial          string                `json:"serial"`
	Slot            string                `json:"slot,omitempty"`
	Platform        string                `json:"platform,omitempty"`
	Role            string                `json:"role,omitempty"`
	Kind            string                `json:"kind,omitempty"`
	DeviceSet       string                `json:"device_set,omitempty"`
	UDID            string                `json:"udid,omitempty"`
	Owner           string                `json:"owner"`
	Principal       string                `json:"principal,omitempty"`
	PID             *int                  `json:"pid"`
	Fence           uint64                `json:"fence"`
	ReplacedLeaseID string                `json:"replaced_lease_id,omitempty"`
	Transport       string                `json:"transport,omitempty"`
	Profile         string                `json:"profile,omitempty"`
	Scoped          bool                  `json:"scoped,omitempty"`
	LeaseBooted     bool                  `json:"lease_booted,omitempty"`
	Lend            *LendLeaseMeta        `json:"lend,omitempty"`
	ReverseTargets  []ReverseTargetRecord `json:"reverse_targets,omitempty"`
	CleanupPending  bool                  `json:"cleanup_pending,omitempty"`
	CleanupDetail   string                `json:"cleanup_detail,omitempty"`
	CreatedAt       string                `json:"created_at"`
	TTLSec          int                   `json:"ttl_sec"`
	ExpiresEpoch    int64                 `json:"expires_epoch"`
	ExpiresAt       string                `json:"expires_at"`
}

// FenceRecord is the persisted per-slot monotonic counter at
// <stateDir>/fences/<serial>.json. It intentionally outlives lease release and
// reaping so a restart never reissues a lower fence (spec §4, §8.2).
type FenceRecord struct {
	Slot      string `json:"slot"`
	Fence     uint64 `json:"fence"`
	UpdatedAt string `json:"updated_at"`
}

// CleanupPendingRecord marks a slot whose device-side reverse cleanup could not
// be confirmed via `reverse:list-forward` (spec §5.3). Parked slots stay
// unavailable for leasing until cleanup is confirmed and the marker is cleared.
const (
	// CleanupReasonWDA identifies a cleanup_pending marker created solely due
	// to unconfirmed WebDriverAgent runner termination/reap so confirmed later
	// WDA orphan cleanup can retire ONLY matching WDA markers (S3-6).
	CleanupReasonWDA       = "wda_cleanup"
	WDACleanupDetailPrefix = "wda_cleanup_unconfirmed: "
)

type CleanupPendingRecord struct {
	Slot      string `json:"slot"`
	Platform  string `json:"platform,omitempty"`
	Kind      string `json:"kind,omitempty"`
	DeviceSet string `json:"device_set,omitempty"`
	Remote    bool   `json:"remote,omitempty"`
	Reason    string `json:"reason,omitempty"`
	LeaseID   string `json:"lease_id,omitempty"`
	Fence     uint64 `json:"fence,omitempty"`
	Detail    string `json:"detail"`
	UpdatedAt string `json:"updated_at"`
}

// LeasesDir returns <stateDir>/leases.
//
//go:noinline
func LeasesDir(stateDir string) string { return filepath.Join(stateDir, "leases") }

// FencesDir returns <stateDir>/fences.
//
//go:noinline
func FencesDir(stateDir string) string { return filepath.Join(stateDir, "fences") }

// CleanupPendingDir returns <stateDir>/cleanup_pending.
//
//go:noinline
func CleanupPendingDir(stateDir string) string { return filepath.Join(stateDir, "cleanup_pending") }

// ScreenJournalsDir returns <stateDir>/screen_journals.
//
//go:noinline
func ScreenJournalsDir(stateDir string) string { return filepath.Join(stateDir, "screen_journals") }

// ScreenJournalFile returns <stateDir>/screen_journals/<serial>.json.
func ScreenJournalFile(stateDir, serial string) string {
	return filepath.Join(ScreenJournalsDir(stateDir), serial+".json")
}

// RevSocketDir returns <stateDir>/rev.
//
//go:noinline
func RevSocketDir(stateDir string) string { return filepath.Join(stateDir, "rev") }

// ControlSocketDir returns <stateDir>/ctl.
//
//go:noinline
func ControlSocketDir(stateDir string) string { return filepath.Join(stateDir, "ctl") }

// LeaseFile returns <stateDir>/leases/<serial>.json.
//
//go:noinline
func LeaseFile(stateDir, serial string) string {
	return filepath.Join(LeasesDir(stateDir), serial+".json")
}

// FenceFile returns <stateDir>/fences/<serial>.json.
//
//go:noinline
func FenceFile(stateDir, serial string) string {
	return filepath.Join(FencesDir(stateDir), serial+".json")
}

// CleanupPendingFile returns <stateDir>/cleanup_pending/<serial>.json.
//
//go:noinline
func CleanupPendingFile(stateDir, serial string) string {
	return filepath.Join(CleanupPendingDir(stateDir), serial+".json")
}

// LeaseSocketDir returns the per-lease socket directory <stateDir>/leases/<leaseID>.
func LeaseSocketDir(stateDir, leaseID string) string {
	return filepath.Join(LeasesDir(stateDir), leaseID)
}

// ConfigPath resolves the optional slot pool config JSON file path.
func ConfigPath(getenv func(string) string, home string) string {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if raw := strings.TrimSpace(getenv("DEVICE_SLOT_CONFIG")); raw != "" {
		return expandPath(raw, home)
	}
	cfgRoot := strings.TrimSpace(getenv("XDG_CONFIG_HOME"))
	if cfgRoot != "" {
		cfgRoot = expandPath(cfgRoot, home)
	} else if home != "" {
		cfgRoot = filepath.Join(home, ".config")
	} else {
		return ""
	}
	return filepath.Join(cfgRoot, "device-slot", "config.json")
}

// LoadConfigSlots reads and strictly validates a slot pool JSON config file.
// Returns (nil, false, nil) when path does not exist (falling back to
// autodiscovery). Malformed or invalid config fails loudly with exit 2
// invalid_input and never falls back.
func LoadConfigSlots(path string) ([]SlotConfig, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, envelope.New(envelope.CodeInvalidInput, "failed to stat config %s: %v", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, true, envelope.New(envelope.CodeInvalidInput, "config path is not a regular file: %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, true, envelope.New(envelope.CodeInvalidInput, "failed to read config %s: %v", path, err)
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, true, envelope.New(envelope.CodeInvalidInput, "failed to parse config %s: %v", path, err)
	}
	rawSlots, ok := doc["slots"]
	if !ok {
		return nil, true, envelope.New(envelope.CodeInvalidInput, "config %s must be a JSON object with a 'slots' array", path)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(rawSlots, &entries); err != nil || entries == nil {
		return nil, true, envelope.New(envelope.CodeInvalidInput, "config %s 'slots' field must be an array", path)
	}

	slots := make([]SlotConfig, 0, len(entries))
	seen := map[string]bool{}
	for idx, rawEntry := range entries {
		prefix := fmt.Sprintf("config.slots[%d]", idx)
		var entry map[string]any
		if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s must be a JSON object", prefix)
		}
		rawSerial, ok := entry["serial"].(string)
		if !ok {
			if rawID, okID := entry["id"].(string); okID {
				rawSerial = rawID
				ok = true
			}
		}
		if !ok {
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.serial must be a string", prefix)
		}
		if why := sanitize.Check(sanitize.ID, rawSerial); why != "" {
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.serial %s", prefix, why)
		}
		if seen[rawSerial] {
			return nil, true, envelope.New(envelope.CodeInvalidInput, "duplicate slot serial %q in %s", rawSerial, path)
		}
		seen[rawSerial] = true

		var deviceSet string
		switch v := entry["device_set"].(type) {
		case nil:
		case string:
			if v != "" {
				if strings.TrimSpace(v) == "" {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.device_set path cannot be whitespace-only", prefix)
				}
				if why := sanitize.Check(sanitize.Path, v); why != "" {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.device_set %s", prefix, why)
				}
				deviceSet = v
			}
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.device_set must be a string or null", prefix)
		}

		var rawKind string
		hasKind := false
		switch v := entry["kind"].(type) {
		case nil:
		case string:
			rawKind = v
			hasKind = true
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.kind must be a string", prefix)
		}

		var platform string
		switch v := entry["platform"].(type) {
		case nil:
			if rawKind == "simulator" || deviceSet != "" {
				platform = "ios"
			} else {
				platform = "android"
			}
		case string:
			if why := sanitize.Check(sanitize.Platform, v); why != "" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.platform %s", prefix, why)
			}
			platform = v
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.platform must be 'android' or 'ios'", prefix)
		}

		var kind string
		switch platform {
		case "android":
			if !hasKind {
				if strings.HasPrefix(rawSerial, "emulator-") {
					kind = "emulator"
				} else {
					kind = "physical"
				}
			} else if rawKind != "emulator" && rawKind != "physical" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.kind must be 'emulator' or 'physical' for platform 'android', got %q", prefix, rawKind)
			} else {
				kind = rawKind
			}
			if deviceSet != "" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.device_set is only valid for iOS simulator slots", prefix)
			}
		case "ios":
			if strings.EqualFold(rawSerial, "booted") {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.serial cannot be 'booted'; specify an explicit simulator UDID or devicectl identifier", prefix)
			}
			if !hasKind {
				if deviceSet != "" {
					kind = "simulator"
				} else {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.kind must be 'simulator' or 'physical' for platform 'ios'", prefix)
				}
			} else if rawKind != "simulator" && rawKind != "physical" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.kind must be 'simulator' or 'physical' for platform 'ios', got %q", prefix, rawKind)
			} else {
				kind = rawKind
			}
			if kind != "simulator" && deviceSet != "" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.device_set is only valid for iOS simulator slots", prefix)
			}
		}

		var role string
		switch v := entry["role"].(type) {
		case nil:
			if kind == "emulator" || kind == "simulator" {
				role = "phone"
			} else {
				role = "physical"
			}
		case string:
			if why := sanitize.Check(sanitize.ID, v); why != "" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.role %s", prefix, why)
			}
			role = v
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.role must be a string", prefix)
		}

		var avd string
		switch v := entry["avd"].(type) {
		case nil:
		case string:
			if v != "" {
				if why := sanitize.CheckSingleLine(v, 128); why != "" {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.avd %s", prefix, why)
				}
				avd = v
			}
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.avd must be a string or null", prefix)
		}

		var udid string
		switch v := entry["udid"].(type) {
		case nil:
		case string:
			if v != "" {
				if why := sanitize.Check(sanitize.ID, v); why != "" {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.udid %s", prefix, why)
				}
				if strings.EqualFold(v, "booted") {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.udid cannot be 'booted'", prefix)
				}
				udid = v
			}
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.udid must be a string or null", prefix)
		}

		var transport string
		switch v := entry["transport"].(type) {
		case nil:
			transport = "local"
		case string:
			if v != "local" && v != "remote" {
				return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.transport must be 'local' or 'remote', got %q", prefix, v)
			}
			transport = v
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.transport must be 'local' or 'remote'", prefix)
		}

		var label string
		switch v := entry["label"].(type) {
		case nil:
			if avd != "" {
				label = avd
			} else {
				label = rawSerial
			}
		case string:
			if v == "" {
				if avd != "" {
					label = avd
				} else {
					label = rawSerial
				}
			} else {
				if why := sanitize.CheckSingleLine(v, 256); why != "" {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.label %s", prefix, why)
				}
				label = v
			}
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.label must be a string", prefix)
		}

		var offlineHint string
		switch v := entry["offline_hint"].(type) {
		case nil:
		case string:
			if v != "" {
				if why := sanitize.CheckSingleLine(v, 512); why != "" {
					return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.offline_hint %s", prefix, why)
				}
				offlineHint = v
			}
		default:
			return nil, true, envelope.New(envelope.CodeInvalidInput, "%s.offline_hint must be a string or null", prefix)
		}

		slots = append(slots, SlotConfig{
			Platform:    platform,
			Serial:      rawSerial,
			Role:        role,
			Kind:        kind,
			AVD:         avd,
			DeviceSet:   deviceSet,
			UDID:        udid,
			Label:       label,
			OfflineHint: offlineHint,
			Backend:     backendForConfig(platform, kind, rawSerial),
			Transport:   transport,
		})
	}
	return slots, true, nil
}

func backendForConfig(platform, kind, serial string) string {
	if platform == "ios" {
		if kind == "simulator" {
			return "sim:" + serial
		}
		return "devicectl:" + serial
	}
	if kind == "emulator" {
		if port, ok := strings.CutPrefix(serial, "emulator-"); ok && port != "" {
			return "emu:" + port
		}
		return "emu:" + serial
	}
	return "usb:" + serial
}

// ReadFence returns the persisted monotonic fence for serial, or 0 if no fence
// file exists yet. A corrupt, symlinked, or unreadable fence file is an
// explicit internal error so a fence can never silently reset backward.
func ReadFence(stateDir, serial string) (uint64, error) {
	path := FenceFile(stateDir, serial)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, envelope.New(envelope.CodeInternal, "stat fence %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return 0, envelope.New(envelope.CodeInternal, "invalid non-regular fence path %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, envelope.New(envelope.CodeInternal, "read fence %s: %v", path, err)
	}
	var rec FenceRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return 0, envelope.New(envelope.CodeInternal, "corrupt fence record %s: %v", path, err)
	}
	if rec.Slot != serial || rec.Fence == 0 {
		return 0, envelope.New(envelope.CodeInternal, "invalid fence record %s (slot=%q fence=%d)", path, rec.Slot, rec.Fence)
	}
	return rec.Fence, nil
}

// NextFence computes max(cur, floor)+1 with overflow protection so a maximal
// persisted uint64 fence never wraps to 0.
func NextFence(cur, floor uint64) (uint64, error) {
	base := max(cur, floor)
	if base == math.MaxUint64 {
		return 0, envelope.New(envelope.CodeInternal, "per-slot fence counter exhausted at uint64 max")
	}
	return base + 1, nil
}

// BumpFence increments serial's persisted fence above max(persisted, floor),
// fsyncing the record and its directory before returning. Callers MUST hold
// pool.lock exclusively when calling BumpFence.
func BumpFence(stateDir, serial string, floor uint64, now time.Time) (uint64, error) {
	cur, err := ReadFence(stateDir, serial)
	if err != nil {
		return 0, err
	}
	next, err := NextFence(cur, floor)
	if err != nil {
		return 0, err
	}
	rec := FenceRecord{
		Slot:      serial,
		Fence:     next,
		UpdatedAt: now.UTC().Format(time.RFC3339),
	}
	if err := writeJSONAtomic(FencesDir(stateDir), serial+".json", rec); err != nil {
		return 0, envelope.New(envelope.CodeInternal, "persist fence for %s: %v", serial, err)
	}
	return next, nil
}

// CountFences counts valid persisted fence files without mutating disk.
func CountFences(stateDir string) (int, error) {
	entries, err := os.ReadDir(FencesDir(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, envelope.New(envelope.CodeInternal, "read fences dir: %v", err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			n++
		}
	}
	return n, nil
}

// HasPendingReverseCleanup reports whether rec carries an unconfirmed reverse
// cleanup obligation that must not be silently reaped into free.
//
//go:noinline
func HasPendingReverseCleanup(rec LeaseRecord) bool {
	return rec.CleanupPending || len(rec.ReverseTargets) > 0
}

// IsLeaseExpired reports whether rec's persisted authoritative deadline has passed.
func IsLeaseExpired(rec LeaseRecord, now time.Time) bool {
	return rec.ExpiresEpoch <= now.Unix()
}

// IsLeasePIDAlive reports whether rec's bound PID is currently alive (or true if unbound).
//
//go:noinline
func IsLeasePIDAlive(rec LeaseRecord, pidAlive func(int) bool) bool {
	if rec.PID == nil {
		return true
	}
	return *rec.PID > 0 && pidAlive != nil && pidAlive(*rec.PID)
}

// IsLeaseAlive checks TTL expiry and bound-PID liveness against now.
func IsLeaseAlive(rec LeaseRecord, now time.Time, pidAlive func(int) bool) bool {
	if IsLeaseExpired(rec, now) {
		return false
	}
	return IsLeasePIDAlive(rec, pidAlive)
}

// CreateLeaseSocketDir creates a tool-owned per-lease socket directory at
// <stateDir>/leases/<leaseID> (0700) with a marker file so stale-dir cleanup
// only ever removes directories created by device-slot.
func CreateLeaseSocketDir(stateDir, leaseID string) (string, error) {
	if sanitize.Check(sanitize.ID, leaseID) != "" || !strings.HasPrefix(leaseID, "sl-") {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid lease socket directory id %q", leaseID)
	}
	dir := LeaseSocketDir(stateDir, leaseID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", envelope.New(envelope.CodeInternal, "create lease socket dir %s: %v", dir, err)
	}
	marker := filepath.Join(dir, socketDirMarker)
	if err := os.WriteFile(marker, []byte(leaseID+"\n"), 0o600); err != nil {
		return "", envelope.New(envelope.CodeInternal, "write lease socket marker %s: %v", marker, err)
	}
	return dir, nil
}

// IsOwnedLeaseSocketDir reports whether dir is a real (non-symlink) directory
// named sl-* containing device-slot's ownership marker file.
func IsOwnedLeaseSocketDir(dir string) bool {
	base := filepath.Base(dir)
	if !strings.HasPrefix(base, "sl-") || sanitize.Check(sanitize.ID, base) != "" {
		return false
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	mfi, err := os.Lstat(filepath.Join(dir, socketDirMarker))
	return err == nil && mfi.Mode()&os.ModeSymlink == 0 && mfi.Mode().IsRegular()
}

// ReadAndReapLeases loads live leases from <stateDir>/leases/*.json. When
// mutate is true, expired, dead-PID, or corrupt lease files and orphaned
// tool-owned lease socket directories are removed (persisted fences and
// unrecognized directories are never touched).
func ReadAndReapLeases(stateDir string, now time.Time, pidAlive func(int) bool, mutate bool) (map[string]LeaseRecord, error) {
	ldir := LeasesDir(stateDir)
	entries, err := os.ReadDir(ldir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]LeaseRecord{}, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read leases dir %s: %v", ldir, err)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	live := map[string]LeaseRecord{}
	liveIDs := map[string]bool{}
	var ownedSocketDirs []string

	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if e.IsDir() {
			if IsOwnedLeaseSocketDir(filepath.Join(ldir, name)) {
				ownedSocketDirs = append(ownedSocketDirs, name)
			}
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		serial := strings.TrimSuffix(name, ".json")
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		fullPath := filepath.Join(ldir, name)
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			if mutate && !errors.Is(err, os.ErrNotExist) {
				_ = os.Remove(fullPath)
			}
			continue
		}
		var rec LeaseRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Serial != serial {
			if mutate {
				_ = os.Remove(fullPath)
			}
			continue
		}
		if IsLeaseAlive(rec, now, pidAlive) {
			live[serial] = rec
			if rec.LeaseID != "" {
				liveIDs[rec.LeaseID] = true
			}
		} else if HasPendingReverseCleanup(rec) {
			// Never silently reap a dead/expired lease that still holds a durable
			// reverse cleanup obligation (S3, S4); preserve it until device
			// read-back confirms zero reverse mappings remain.
			if rec.LeaseID != "" {
				liveIDs[rec.LeaseID] = true
			}
		} else if rec.Scoped && IsLeasePIDAlive(rec, pidAlive) {
			// An expired scoped lease whose holder process is still alive must
			// complete its synchronous revocation barrier before its lease file
			// and socket dir are reaped (S2).
			if rec.LeaseID != "" {
				liveIDs[rec.LeaseID] = true
			}
		} else if mutate {
			// A dead lend worker leaves its recovery record before its lease
			// goes; if that record cannot be written, keep the file so the
			// next mutating reap retries (spec §4.4).
			if rec.Transport == LendTransport {
				if err := recordReapedLend(stateDir, rec, now); err != nil {
					continue
				}
			}
			_ = os.Remove(fullPath)
		}
	}

	if _, err := readAndReapWatchesInto(stateDir, live, now, pidAlive, mutate, liveIDs); err != nil {
		return nil, err
	}

	if mutate {
		for _, dirName := range ownedSocketDirs {
			if !liveIDs[dirName] {
				_ = RemoveLeaseSocketDir(stateDir, dirName)
			}
		}
		reapOrphanRevSocketDirs(stateDir, liveIDs)
		reapOrphanControlSockets(stateDir, liveIDs)
	}
	return live, nil
}

// ReadExpiredLiveScopedLeases returns expired scoped lease records whose bound
// process is still alive so the caller can invoke their live revocation barrier
// before allowing slot reuse (S2).
func ReadExpiredLiveScopedLeases(stateDir string, now time.Time, pidAlive func(int) bool) ([]LeaseRecord, error) {
	ldir := LeasesDir(stateDir)
	entries, err := os.ReadDir(ldir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read leases dir %s: %v", ldir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out []LeaseRecord
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		serial := strings.TrimSuffix(name, ".json")
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		rec, ok, err := ReadLeaseRaw(stateDir, serial)
		if err != nil || !ok {
			continue
		}
		if rec.Scoped && IsLeaseExpired(rec, now) && IsLeasePIDAlive(rec, pidAlive) {
			out = append(out, rec)
		}
	}
	// Also surface expired or parent-orphaned watch-alongs whose worker PID is
	// still alive so callers run their synchronous revocation barrier before
	// reusing the slot.
	wdir := WatchesDir(stateDir)
	if wEntries, werr := os.ReadDir(wdir); werr == nil {
		sort.Slice(wEntries, func(i, j int) bool { return wEntries[i].Name() < wEntries[j].Name() })
		for _, e := range wEntries {
			name := e.Name()
			if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
				continue
			}
			serial := strings.TrimSuffix(name, ".json")
			if sanitize.Check(sanitize.ID, serial) != "" {
				continue
			}
			wrec, ok, err := ReadWatchRaw(stateDir, serial)
			if err != nil || !ok {
				continue
			}
			parent, hasParent, _ := ReadLeaseRaw(stateDir, serial)
			if wrec.Scoped && IsLeasePIDAlive(wrec.LeaseRecord, pidAlive) && !IsWatchAlive(wrec, parent, hasParent, now, pidAlive) {
				out = append(out, wrec.LeaseRecord)
			}
		}
	}
	return out, nil
}

func reapOrphanControlSockets(stateDir string, liveIDs map[string]bool) {
	cdir := ControlSocketDir(stateDir)
	if validateControlPointerDir(cdir) != nil {
		return
	}
	entries, err := os.ReadDir(cdir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || e.IsDir() {
			continue
		}
		leaseID, ok := strings.CutSuffix(name, ".json")
		if !ok || !strings.HasPrefix(leaseID, "sl-") || sanitize.Check(sanitize.ID, leaseID) != "" {
			continue
		}
		if liveIDs[leaseID] {
			continue
		}
		_ = RemoveLeaseControlSocket(stateDir, leaseID)
	}
	if validateControlPointerDir(cdir) == nil {
		_ = os.Remove(cdir)
	}
}

// ReadEffectiveCleanupPending returns the union of persisted cleanup_pending
// markers and durable reverse cleanup obligations embedded in lease records
// (covering both SIGKILL'd reverse-bearing leases and failed marker writes,
// S3/S4/S6). Read-only: never mutates disk.
func ReadEffectiveCleanupPending(stateDir string, now time.Time, pidAlive func(int) bool) (map[string]CleanupPendingRecord, error) {
	out, err := ReadCleanupPending(stateDir)
	if err != nil {
		return nil, err
	}
	ldir := LeasesDir(stateDir)
	entries, err := os.ReadDir(ldir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, envelope.New(envelope.CodeInternal, "read leases dir %s: %v", ldir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		serial := strings.TrimSuffix(name, ".json")
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		rec, ok, rerr := ReadLeaseRaw(stateDir, serial)
		if rerr != nil || !ok {
			continue
		}
		if rec.CleanupPending {
			isRemote := rec.Lend != nil || rec.Transport == "lend" || rec.Transport == "remote"
			if cur, exists := out[serial]; !exists {
				detail := rec.CleanupDetail
				if detail == "" {
					detail = fmt.Sprintf("unconfirmed reverse cleanup from lease %s", rec.LeaseID)
				}
				out[serial] = CleanupPendingRecord{
					Slot:      serial,
					Platform:  rec.Platform,
					Kind:      rec.Kind,
					Remote:    isRemote,
					Detail:    detail,
					UpdatedAt: rec.CreatedAt,
				}
			} else {
				if cur.Platform == "" {
					cur.Platform = rec.Platform
				}
				if cur.Kind == "" {
					cur.Kind = rec.Kind
				}
				if isRemote {
					cur.Remote = true
				}
				out[serial] = cur
			}
			continue
		}
		if !IsLeaseAlive(rec, now, pidAlive) && len(rec.ReverseTargets) > 0 {
			isRemote := rec.Lend != nil || rec.Transport == "lend" || rec.Transport == "remote"
			if cur, exists := out[serial]; !exists {
				ports := make([]string, 0, len(rec.ReverseTargets))
				for _, t := range rec.ReverseTargets {
					ports = append(ports, fmt.Sprintf("tcp:%d", t.Port))
				}
				out[serial] = CleanupPendingRecord{
					Slot:      serial,
					Platform:  rec.Platform,
					Kind:      rec.Kind,
					Remote:    isRemote,
					Detail:    fmt.Sprintf("unreconciled reverse mapping(s) %s from terminated lease %s", strings.Join(ports, ","), rec.LeaseID),
					UpdatedAt: rec.CreatedAt,
				}
			} else {
				if cur.Platform == "" {
					cur.Platform = rec.Platform
				}
				if cur.Kind == "" {
					cur.Kind = rec.Kind
				}
				if isRemote {
					cur.Remote = true
				}
				out[serial] = cur
			}
		}
	}

	// Also inspect write-ahead screen journals: any entry whose owning lease is
	// not currently alive (or any corrupt journal file) parks the slot as
	// cleanup_pending until device-side absence is confirmed (v0.5.0 spec §3.2).
	sjDir := ScreenJournalsDir(stateDir)
	sjEntries, sjErr := os.ReadDir(sjDir)
	if sjErr != nil && !errors.Is(sjErr, os.ErrNotExist) {
		return nil, envelope.New(envelope.CodeInternal, "read screen_journals dir %s: %v", sjDir, sjErr)
	}
	for _, e := range sjEntries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		serial := strings.TrimSuffix(name, ".json")
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		if _, exists := out[serial]; exists {
			continue
		}
		recs, rerr := ReadScreenJournalsForSerial(stateDir, serial)
		if rerr != nil {
			out[serial] = CleanupPendingRecord{
				Slot:   serial,
				Detail: fmt.Sprintf("corrupt screen journal: %v", rerr),
			}
			continue
		}
		if len(recs) == 0 {
			continue
		}
		liveRec, hasLease, _ := ReadLeaseRaw(stateDir, serial)
		leaseAlive := hasLease && IsLeaseAlive(liveRec, now, pidAlive)
		liveWatch, hasWatch, _ := ReadWatchRaw(stateDir, serial)
		watchAlive := hasWatch && IsWatchAlive(liveWatch, liveRec, hasLease, now, pidAlive)
		var stale []string
		updatedAt := ""
		for _, r := range recs {
			if leaseAlive && r.LeaseID == liveRec.LeaseID && r.Fence == liveRec.Fence {
				continue
			}
			if watchAlive && r.LeaseID == liveWatch.LeaseID && r.Fence == liveWatch.Fence {
				continue
			}
			stale = append(stale, r.SCID)
			if updatedAt == "" {
				updatedAt = r.StartedAt
			}
		}
		if len(stale) > 0 {
			out[serial] = CleanupPendingRecord{
				Slot:      serial,
				Detail:    fmt.Sprintf("unreconciled screen session(s) scid=%s awaiting device cleanup", strings.Join(stale, ",")),
				UpdatedAt: updatedAt,
			}
		}
	}
	return out, nil
}

var screenJournalMu sync.Mutex

// RecordScreenJournal durably persists one write-ahead screen session record
// under <stateDir>/screen_journals/<serial>.json (0600, atomic+fsync) before
// any device side effect occurs (v0.5.0 spec §3.2 step 2).
func RecordScreenJournal(stateDir, serial string, rec ScreenJournalRecord) error {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "screen journal serial %q %s", serial, why)
	}
	if rec.LeaseID == "" || rec.Fence == 0 || rec.SCID == "" || rec.JarPath == "" {
		return envelope.New(envelope.CodeInvalidInput, "screen journal record requires lease_id, fence, scid, and jar_path")
	}
	screenJournalMu.Lock()
	defer screenJournalMu.Unlock()
	existing, err := ReadScreenJournalsForSerial(stateDir, serial)
	if err != nil {
		return err
	}
	updated := false
	for i := range existing {
		if existing[i].LeaseID == rec.LeaseID && existing[i].Fence == rec.Fence && existing[i].SCID == rec.SCID {
			existing[i] = rec
			updated = true
			break
		}
	}
	if !updated {
		existing = append(existing, rec)
	}
	if err := writeJSONAtomic(ScreenJournalsDir(stateDir), serial+".json", existing); err != nil {
		return envelope.New(envelope.CodeInternal, "persist screen journal for %s: %v", serial, err)
	}
	return nil
}

// UpdateScreenJournalPID records the diagnostic server PID observed from the
// launch wrapper without weakening exact (scid, jar_path) teardown matching.
func UpdateScreenJournalPID(stateDir, serial, leaseID string, fence uint64, scid string, pid int) error {
	if pid <= 0 {
		return nil
	}
	screenJournalMu.Lock()
	defer screenJournalMu.Unlock()
	existing, err := ReadScreenJournalsForSerial(stateDir, serial)
	if err != nil || len(existing) == 0 {
		return err
	}
	changed := false
	for i := range existing {
		if existing[i].LeaseID == leaseID && existing[i].Fence == fence && existing[i].SCID == scid {
			existing[i].PID = pid
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	if err := writeJSONAtomic(ScreenJournalsDir(stateDir), serial+".json", existing); err != nil {
		return envelope.New(envelope.CodeInternal, "update screen journal pid for %s: %v", serial, err)
	}
	return nil
}

// ReadScreenJournalsForSerial reads persisted write-ahead screen journal
// records for serial. Returns (nil, nil) if none exist; corrupt files fail loud.
func ReadScreenJournalsForSerial(stateDir, serial string) ([]ScreenJournalRecord, error) {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "screen journal serial %q %s", serial, why)
	}
	path := ScreenJournalFile(stateDir, serial)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "stat screen journal %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, envelope.New(envelope.CodeCleanupPending, "screen journal %s is not a regular file", path)
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read screen journal %s: %v", path, err)
	}
	var recs []ScreenJournalRecord
	if err := json.Unmarshal(raw, &recs); err != nil {
		return nil, envelope.New(envelope.CodeCleanupPending, "corrupt screen journal %s: %v", path, err)
	}
	return recs, nil
}

// RemoveScreenJournalEntry removes one confirmed-clean screen session entry
// from <stateDir>/screen_journals/<serial>.json, deleting the file if empty.
func RemoveScreenJournalEntry(stateDir, serial, leaseID string, fence uint64, scid string) error {
	screenJournalMu.Lock()
	defer screenJournalMu.Unlock()
	existing, err := ReadScreenJournalsForSerial(stateDir, serial)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return nil
	}
	next := make([]ScreenJournalRecord, 0, len(existing))
	for _, r := range existing {
		if r.LeaseID == leaseID && r.Fence == fence && r.SCID == scid {
			continue
		}
		next = append(next, r)
	}
	if len(next) == 0 {
		return DeleteScreenJournalsForSerial(stateDir, serial)
	}
	if err := writeJSONAtomic(ScreenJournalsDir(stateDir), serial+".json", next); err != nil {
		return envelope.New(envelope.CodeInternal, "update screen journal for %s: %v", serial, err)
	}
	return nil
}

// DeleteScreenJournalsForSerial deletes <stateDir>/screen_journals/<serial>.json.
func DeleteScreenJournalsForSerial(stateDir, serial string) error {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "screen journal serial %q %s", serial, why)
	}
	path := ScreenJournalFile(stateDir, serial)
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "remove screen journal %s: %v", path, err)
	}
	_ = syncDir(ScreenJournalsDir(stateDir))
	return nil
}

// RecordLeaseReverseTarget durably appends target to the active lease record
// before device reverse registration so SIGKILL or an unwritable cleanup_pending
// directory never forgets device-side cleanup responsibility (S3, S4).
func RecordLeaseReverseTarget(stateDir, serial, leaseID string, fence uint64, target ReverseTargetRecord) error {
	rec, ok, err := ReadLeaseRaw(stateDir, serial)
	if err != nil {
		return err
	}
	if !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		return envelope.New(envelope.CodeFenceMismatch, "lease %s (fence %d) is no longer active for %s", leaseID, fence, serial)
	}
	for i := range rec.ReverseTargets {
		if rec.ReverseTargets[i].Port == target.Port {
			rec.ReverseTargets[i] = target
			return WriteLeaseAtomic(stateDir, serial, rec)
		}
	}
	rec.ReverseTargets = append(rec.ReverseTargets, target)
	return WriteLeaseAtomic(stateDir, serial, rec)
}

// RemoveLeaseReverseTarget removes a confirmed-deleted reverse target from the
// active lease record (no-op if lease already replaced or removed).
func RemoveLeaseReverseTarget(stateDir, serial, leaseID string, fence uint64, port uint16) error {
	rec, ok, err := ReadLeaseRaw(stateDir, serial)
	if err != nil || !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		return err
	}
	next := rec.ReverseTargets[:0]
	for _, t := range rec.ReverseTargets {
		if t.Port != port {
			next = append(next, t)
		}
	}
	rec.ReverseTargets = next
	return WriteLeaseAtomic(stateDir, serial, rec)
}

// MarkLeaseCleanupPending records CleanupPending=true directly on the active
// lease record as a durable fallback alongside cleanup_pending/<serial>.json (S4).
func MarkLeaseCleanupPending(stateDir, serial, leaseID string, fence uint64, detail string) error {
	rec, ok, err := ReadLeaseRaw(stateDir, serial)
	if err != nil || !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		return err
	}
	rec.CleanupPending = true
	if rec.CleanupDetail == "" {
		rec.CleanupDetail = strings.TrimSpace(sanitize.Strip(detail))
	}
	return WriteLeaseAtomic(stateDir, serial, rec)
}

func reapOrphanRevSocketDirs(stateDir string, liveIDs map[string]bool) {
	rdir := RevSocketDir(stateDir)
	entries, err := os.ReadDir(rdir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		if !strings.HasPrefix(name, "sl-") || sanitize.Check(sanitize.ID, name) != "" {
			continue
		}
		if liveIDs[name] {
			continue
		}
		full := filepath.Join(rdir, name)
		fi, err := os.Lstat(full)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		_ = os.Chmod(full, 0o700)
		_ = os.RemoveAll(full)
	}
}

// WriteCleanupPending atomically parks serial as cleanup_pending on disk (0600).
func WriteCleanupPending(stateDir, serial, detail string, now time.Time) error {
	kind := ""
	if strings.HasPrefix(serial, "emulator-") {
		kind = "emulator"
	}
	return WriteCleanupPendingWithMeta(stateDir, serial, "", kind, false, detail, now)
}

// WriteCleanupPendingRecord atomically persists a structured CleanupPendingRecord
// on disk (0600).
func WriteCleanupPendingRecord(stateDir string, rec CleanupPendingRecord) error {
	if why := sanitize.Check(sanitize.ID, rec.Slot); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "cleanup_pending serial %q %s", rec.Slot, why)
	}
	if rec.Kind == "" && strings.HasPrefix(rec.Slot, "emulator-") {
		rec.Kind = "emulator"
	}
	rec.Detail = strings.TrimSpace(sanitize.Strip(rec.Detail))
	if rec.Detail == "" {
		rec.Detail = "reverse cleanup unconfirmed"
	}
	if rec.UpdatedAt == "" {
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := writeJSONAtomic(CleanupPendingDir(stateDir), rec.Slot+".json", rec); err != nil {
		return envelope.New(envelope.CodeInternal, "persist cleanup_pending for %s: %v", rec.Slot, err)
	}
	return nil
}

// WriteCleanupPendingWithMeta atomically parks serial as cleanup_pending on
// disk (0600) while preserving its platform, device kind, and remote origin
// so the host-wide virtual-device mutex (v1.0.0 spec §3) remains accurate even
// after the lease file is removed.
func WriteCleanupPendingWithMeta(stateDir, serial, platform, kind string, remote bool, detail string, now time.Time) error {
	return WriteCleanupPendingRecord(stateDir, CleanupPendingRecord{
		Slot:      serial,
		Platform:  platform,
		Kind:      kind,
		Remote:    remote,
		Detail:    detail,
		UpdatedAt: now.UTC().Format(time.RFC3339),
	})
}

// ClearMatchingWDACleanupPending retires a WDA-only cleanup_pending marker (and
// any matching stale WDA-parked lease record) after confirmed WDA orphan reap.
// Callers MUST hold pool.lock. It refuses to clear any unrelated cleanup reason
// (such as simulator shutdown or Android reverse cleanup), any newer fence
// (rec.Fence > confirmedFence), or any live active lease (S3-6).
func ClearMatchingWDACleanupPending(stateDir, serial string, confirmedFence uint64, now time.Time, pidAlive func(int) bool) (bool, error) {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return false, envelope.New(envelope.CodeInvalidInput, "cleanup_pending serial %q %s", serial, why)
	}
	if pidAlive == nil {
		pidAlive = func(int) bool { return false }
	}
	cps, err := ReadCleanupPending(stateDir)
	if err != nil {
		return false, err
	}
	cp, hasCP := cps[serial]
	leaseRec, hasLease, lerr := ReadLeaseRaw(stateDir, serial)
	if lerr != nil {
		return false, lerr
	}
	if !hasCP && (!hasLease || !leaseRec.CleanupPending) {
		return false, nil
	}
	if hasCP {
		if cp.Reason != CleanupReasonWDA {
			return false, nil
		}
		if confirmedFence > 0 && cp.Fence > confirmedFence {
			return false, nil
		}
	}
	clearLease := false
	if hasLease {
		if leaseRec.CleanupPending {
			if len(leaseRec.ReverseTargets) > 0 || !strings.HasPrefix(leaseRec.CleanupDetail, WDACleanupDetailPrefix) {
				return false, nil
			}
			if confirmedFence > 0 && leaseRec.Fence > confirmedFence {
				return false, nil
			}
			clearLease = true
		} else if IsLeaseAlive(leaseRec, now, pidAlive) {
			// Active unrelated live lease: never mutate it.
			return false, nil
		}
	}
	if clearLease {
		if err := DeleteLease(stateDir, serial); err != nil {
			return false, err
		}
	}
	if hasCP {
		if err := DeleteCleanupPending(stateDir, serial); err != nil {
			return false, err
		}
	}
	return true, nil
}

// ReadCleanupPending loads parked cleanup_pending slot markers without mutating
// disk. Unreadable or corrupt markers for valid slot serials fail closed by
// keeping the slot marked cleanup_pending.
func ReadCleanupPending(stateDir string) (map[string]CleanupPendingRecord, error) {
	dir := CleanupPendingDir(stateDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]CleanupPendingRecord{}, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read cleanup_pending dir %s: %v", dir, err)
	}
	out := make(map[string]CleanupPendingRecord, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		serial := strings.TrimSuffix(name, ".json")
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		fullPath := filepath.Join(dir, name)
		fi, err := os.Lstat(fullPath)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			out[serial] = CleanupPendingRecord{Slot: serial, Detail: fmt.Sprintf("unreadable cleanup_pending marker: %v", err)}
			continue
		}
		var rec CleanupPendingRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Slot != serial {
			out[serial] = CleanupPendingRecord{Slot: serial, Detail: "corrupt cleanup_pending marker"}
			continue
		}
		out[serial] = rec
	}
	return out, nil
}

// DeleteCleanupPending clears a parked cleanup_pending marker for serial.
func DeleteCleanupPending(stateDir, serial string) error {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "cleanup_pending serial %q %s", serial, why)
	}
	path := CleanupPendingFile(stateDir, serial)
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "remove cleanup_pending %s: %v", path, err)
	}
	_ = syncDir(CleanupPendingDir(stateDir))
	return nil
}

// ListStaleSocketDirs returns tool-owned lease subdirectories in
// <stateDir>/leases that do not belong to any live lease id (read-only).
func ListStaleSocketDirs(stateDir string, liveLeaseIDs map[string]bool) ([]string, error) {
	ldir := LeasesDir(stateDir)
	entries, err := os.ReadDir(ldir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read leases dir %s: %v", ldir, err)
	}
	var stale []string
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		full := filepath.Join(ldir, e.Name())
		if IsOwnedLeaseSocketDir(full) && !liveLeaseIDs[e.Name()] {
			stale = append(stale, full)
		}
	}
	sort.Strings(stale)
	return stale, nil
}

// RemoveLeaseSocketDir makes a potentially 0500 tool-owned per-lease socket
// directory writable before removing it (spec §8.2: macOS cannot unlink inside
// 0500). Unrecognized directories without device-slot's marker are never touched.
func RemoveLeaseSocketDir(stateDir, leaseID string) error {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil
	}
	dir := LeaseSocketDir(stateDir, leaseID)
	if !IsOwnedLeaseSocketDir(dir) {
		return nil
	}
	_ = os.Chmod(dir, 0o700)
	return os.RemoveAll(dir)
}

// ReadLeaseRaw reads <stateDir>/leases/<serial>.json directly without filtering
// by TTL expiry or PID liveness. Returns (zero, false, nil) if the file does
// not exist or is a symlink/malformed record.
func ReadLeaseRaw(stateDir, serial string) (LeaseRecord, bool, error) {
	if sanitize.Check(sanitize.ID, serial) != "" {
		return LeaseRecord{}, false, nil
	}
	path := LeaseFile(stateDir, serial)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return LeaseRecord{}, false, nil
	}
	if err != nil {
		return LeaseRecord{}, false, envelope.New(envelope.CodeInternal, "stat lease %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return LeaseRecord{}, false, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return LeaseRecord{}, false, nil
	}
	if err != nil {
		return LeaseRecord{}, false, envelope.New(envelope.CodeInternal, "read lease %s: %v", path, err)
	}
	var rec LeaseRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Serial != serial {
		return LeaseRecord{}, false, nil
	}
	return rec, true, nil
}

// WriteLeaseAtomic durably persists <stateDir>/leases/<serial>.json (0600).
func WriteLeaseAtomic(stateDir, serial string, rec LeaseRecord) error {
	if err := writeJSONAtomic(LeasesDir(stateDir), serial+".json", rec); err != nil {
		return envelope.New(envelope.CodeInternal, "write lease for %s: %v", serial, err)
	}
	return nil
}

// DeleteLease removes <stateDir>/leases/<serial>.json without touching fences.
func DeleteLease(stateDir, serial string) error {
	path := LeaseFile(stateDir, serial)
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "remove lease %s: %v", path, err)
	}
	_ = syncDir(LeasesDir(stateDir))
	return nil
}

// NewLeaseID generates a unique lease identifier with the native "sl-" prefix.
func NewLeaseID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "generate lease id: %v", err)
	}
	return "sl-" + hex.EncodeToString(b[:]), nil
}

// writeJSONAtomic replaces dir/filename with v. Once it returns, v is there
// after a power loss, too.
func writeJSONAtomic(dir, filename string, v any) error {
	if err := replaceJSON(dir, filename, v, (*os.File).Sync); err != nil {
		return err
	}
	return syncDir(dir)
}

// replaceJSON replaces dir/filename with v in one step: a reader finds the old
// or the new file, whole. sync runs on the new one before it takes the name.
func replaceJSON(dir, filename string, v any, sync func(*os.File) error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, "."+filename+".tmp."+hex.EncodeToString(suffix[:]))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return err
	}
	if err := sync(f); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, filename)); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	_ = d.Close()
	return err
}

func expandPath(p, home string) string {
	if p == "~" && home != "" {
		return home
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}
