package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

// WatchRecord persists one subordinate remote screen watch-along attached to
// an active local slot lease under <stateDir>/watches/<serial>.json. The
// primary local lease stays untouched in <stateDir>/leases/<serial>.json.
type WatchRecord struct {
	LeaseRecord
	ParentLeaseID string `json:"parent_lease_id"`
	ParentFence   uint64 `json:"parent_fence"`
	ParentOwner   string `json:"parent_owner"`
}

// WatchesDir returns <stateDir>/watches.
func WatchesDir(stateDir string) string { return filepath.Join(stateDir, "watches") }

// WatchFile returns <stateDir>/watches/<serial>.json after validating serial.
func WatchFile(stateDir, serial string) (string, error) {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "watch serial %q %s", serial, why)
	}
	return filepath.Join(WatchesDir(stateDir), serial+".json"), nil
}

// ReadWatchRaw reads <stateDir>/watches/<serial>.json directly without
// filtering by expiry or liveness.
func ReadWatchRaw(stateDir, serial string) (WatchRecord, bool, error) {
	path, err := WatchFile(stateDir, serial)
	if err != nil {
		return WatchRecord{}, false, err
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return WatchRecord{}, false, nil
	}
	if err != nil {
		return WatchRecord{}, false, envelope.New(envelope.CodeInternal, "stat watch %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return WatchRecord{}, false, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return WatchRecord{}, false, nil
	}
	if err != nil {
		return WatchRecord{}, false, envelope.New(envelope.CodeInternal, "read watch %s: %v", path, err)
	}
	var rec WatchRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Serial != serial {
		return WatchRecord{}, false, nil
	}
	return rec, true, nil
}

// WriteWatchAtomic durably persists <stateDir>/watches/<serial>.json (0600).
func WriteWatchAtomic(stateDir, serial string, rec WatchRecord) error {
	if _, err := WatchFile(stateDir, serial); err != nil {
		return err
	}
	if err := writeJSONAtomic(WatchesDir(stateDir), serial+".json", rec); err != nil {
		return envelope.New(envelope.CodeInternal, "write watch for %s: %v", serial, err)
	}
	return nil
}

// DeleteWatch removes <stateDir>/watches/<serial>.json without touching leases
// or persisted fences.
func DeleteWatch(stateDir, serial string) error {
	path, err := WatchFile(stateDir, serial)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "delete watch %s: %v", path, err)
	}
	_ = syncDir(WatchesDir(stateDir))
	return nil
}

// IsWatchAlive reports whether w is live AND its parent local lease matches
// (ParentLeaseID, ParentFence, ParentOwner) and is still live.
func IsWatchAlive(w WatchRecord, parent LeaseRecord, hasParent bool, now time.Time, pidAlive func(int) bool) bool {
	if !hasParent || w.ParentLeaseID == "" || w.ParentFence == 0 || w.ParentOwner == "" {
		return false
	}
	if parent.CleanupPending {
		return false
	}
	if !IsLeaseAlive(w.LeaseRecord, now, pidAlive) {
		return false
	}
	if !IsLeaseAlive(parent, now, pidAlive) {
		return false
	}
	return parent.LeaseID == w.ParentLeaseID &&
		parent.Fence == w.ParentFence &&
		parent.Owner == w.ParentOwner
}

// ReadAndReapWatches loads live watch-alongs from <stateDir>/watches/*.json
// validated against liveLeases. When mutate is true, expired, orphaned,
// dead-PID, or corrupt watch files are removed (recording lend_reaped history
// for dead lend workers).
func ReadAndReapWatches(stateDir string, liveLeases map[string]LeaseRecord, now time.Time, pidAlive func(int) bool, mutate bool) (map[string]WatchRecord, error) {
	return readAndReapWatchesInto(stateDir, liveLeases, now, pidAlive, mutate, nil)
}

func readAndReapWatchesInto(stateDir string, liveLeases map[string]LeaseRecord, now time.Time, pidAlive func(int) bool, mutate bool, liveIDs map[string]bool) (map[string]WatchRecord, error) {
	wdir := WatchesDir(stateDir)
	entries, err := os.ReadDir(wdir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]WatchRecord{}, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read watches dir %s: %v", wdir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	live := map[string]WatchRecord{}
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		serial := strings.TrimSuffix(name, ".json")
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		fullPath := filepath.Join(wdir, name)
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			if mutate && !errors.Is(err, os.ErrNotExist) {
				_ = os.Remove(fullPath)
			}
			continue
		}
		var rec WatchRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Serial != serial {
			if mutate {
				_ = os.Remove(fullPath)
			}
			continue
		}
		parent, hasParent := liveLeases[serial]
		if IsWatchAlive(rec, parent, hasParent, now, pidAlive) {
			live[serial] = rec
			if liveIDs != nil && rec.LeaseID != "" {
				liveIDs[rec.LeaseID] = true
			}
		} else if rec.Scoped && IsLeasePIDAlive(rec.LeaseRecord, pidAlive) {
			// An orphaned/expired watch whose worker process is still alive
			// keeps its control socket until its revocation barrier completes.
			if liveIDs != nil && rec.LeaseID != "" {
				liveIDs[rec.LeaseID] = true
			}
		} else if mutate {
			if rec.Transport == LendTransport {
				if err := recordReapedLend(stateDir, rec.LeaseRecord, now); err != nil {
					continue
				}
			}
			_ = os.Remove(fullPath)
		}
	}
	return live, nil
}
