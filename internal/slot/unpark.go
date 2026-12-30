package slot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

// UnparkOptions configures Manager.Unpark.
type UnparkOptions struct {
	Serial    string
	DeviceSet string
	DryRun    bool
}

// UnparkResult is returned by `device-slot unpark <slot>`.
type UnparkResult struct {
	Slot              string `json:"slot"`
	Serial            string `json:"serial"`
	Platform          string `json:"platform,omitempty"`
	WasParked         bool   `json:"was_parked"`
	VerifiedClean     bool   `json:"verified_clean"`
	ClearedMarker     bool   `json:"cleared_marker,omitempty"`
	ClearedStaleLease bool   `json:"cleared_stale_lease,omitempty"`
	Changed           bool   `json:"changed"`
	DryRun            bool   `json:"dry_run,omitempty"`
}

type unparkSnapshot struct {
	hasMarker        bool
	markerRec        store.CleanupPendingRecord
	hasRaw           bool
	rawLease         store.LeaseRecord
	hasScreenJournal bool
	screenJournals   []store.ScreenJournalRecord
	wdaJournals      []ios.WDARunnerJournal
}

func isIOSParked(snap unparkSnapshot, deviceSet string) bool {
	if snap.hasMarker {
		if snap.markerRec.Platform == string(PlatformIOS) ||
			snap.markerRec.Kind == string(KindSimulator) ||
			snap.markerRec.Reason == store.CleanupReasonWDA {
			return true
		}
	}
	if snap.hasRaw {
		if snap.rawLease.Platform == string(PlatformIOS) ||
			snap.rawLease.Kind == string(KindSimulator) {
			return true
		}
	}
	if len(snap.wdaJournals) > 0 {
		return true
	}
	return deviceSet != ""
}

func readWDAJournalsForSerial(stateDir, serial string) ([]ios.WDARunnerJournal, error) {
	if stateDir == "" {
		return nil, nil
	}
	dir := ios.WDARunnerJournalDir(stateDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read WDA runner journal dir %s: %v", dir, err)
	}
	var out []ios.WDARunnerJournal
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, ent.Name())
		fi, serr := os.Lstat(p)
		if serr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 16*1024 {
			continue
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		var rec ios.WDARunnerJournal
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if rec.UDID == serial {
			out = append(out, rec)
		}
	}
	return out, nil
}

// hasNewWDAJournal reports whether cur contains any WDA runner journal
// generation (LeaseID, Fence) that was not present in prev. A journal removed
// by confirmed orphan reaping during verification is expected and not flagged.
func hasNewWDAJournal(cur, prev []ios.WDARunnerJournal) bool {
	if len(cur) == 0 {
		return false
	}
	type key struct {
		leaseID string
		fence   uint64
	}
	seen := make(map[key]bool, len(prev))
	for _, r := range prev {
		seen[key{leaseID: r.LeaseID, fence: r.Fence}] = true
	}
	for _, r := range cur {
		if !seen[key{leaseID: r.LeaseID, fence: r.Fence}] {
			return true
		}
	}
	return false
}

func isSlotHeldByLiveLease(rec store.LeaseRecord, hasRaw bool, now time.Time, pidAlive func(int) bool) bool {
	if !hasRaw {
		return false
	}
	return store.IsLeaseAlive(rec, now, pidAlive) || (rec.Scoped && store.IsLeasePIDAlive(rec, pidAlive))
}

func withUnparkDiagHint(err error, stateDir, serial string) error {
	if err == nil || stateDir == "" || serial == "" {
		return err
	}
	ae := envelope.As(err)
	cleanupPath := store.CleanupPendingFile(stateDir, serial)
	auditPath := store.AuditLogPath(stateDir)
	if strings.Contains(ae.Hint, cleanupPath) && strings.Contains(ae.Hint, auditPath) {
		return ae
	}
	diag := fmt.Sprintf("inspect %s and %s before retrying unpark", cleanupPath, auditPath)
	if ae.Hint == "" {
		ae.WithHint(diag)
	} else {
		ae.WithHint(ae.Hint + "; " + diag)
	}
	return ae
}

func errSlotLiveDuringUnpark(serial string, rec store.LeaseRecord) error {
	return envelope.New(
		envelope.CodeHeldByOther,
		"slot %s is currently leased by %s (lease %s, fence %d); wait for the holder to finish or release it before unparking",
		serial, rec.Owner, rec.LeaseID, rec.Fence,
	).WithDetails(map[string]any{
		"serial":   serial,
		"owner":    rec.Owner,
		"lease_id": rec.LeaseID,
		"fence":    rec.Fence,
	})
}

func (m *Manager) readUnparkSnapshot(stateDir, serial string) (unparkSnapshot, error) {
	markers, err := store.ReadCleanupPending(stateDir)
	if err != nil {
		return unparkSnapshot{}, err
	}
	markerRec, hasMarker := markers[serial]
	rawRec, hasRaw, err := store.ReadLeaseRaw(stateDir, serial)
	if err != nil {
		return unparkSnapshot{}, err
	}
	sjRecs, sjErr := store.ReadScreenJournalsForSerial(stateDir, serial)
	if sjErr != nil {
		return unparkSnapshot{}, sjErr
	}
	wdaRecs, wdaErr := readWDAJournalsForSerial(stateDir, serial)
	if wdaErr != nil {
		return unparkSnapshot{}, wdaErr
	}
	return unparkSnapshot{
		hasMarker:        hasMarker,
		markerRec:        markerRec,
		hasRaw:           hasRaw,
		rawLease:         rawRec,
		hasScreenJournal: len(sjRecs) > 0,
		screenJournals:   sjRecs,
		wdaJournals:      wdaRecs,
	}, nil
}

func (m *Manager) configuredSlotMeta(env RuntimeEnv, serial string) (platform Platform, deviceSet string) {
	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, err := store.LoadConfigSlots(cfgPath)
	if err != nil || !hasCfg {
		return "", ""
	}
	for _, c := range cfgSlots {
		if c.Serial != serial {
			continue
		}
		ds := c.DeviceSet
		if ds != "" {
			if norm, nerr := ios.NormalizePath(ds, env.Home, env.Cwd, "config.device_set"); nerr == nil {
				ds = norm
			}
		}
		return Platform(c.Platform), ds
	}
	return "", ""
}

func (m *Manager) isAutodiscoveredIOSSlot(ctx context.Context, env RuntimeEnv, serial, deviceSet string) (bool, string) {
	if m.IOS == nil {
		return false, ""
	}
	xcrunPath, err := m.IOS.FindXcrun(env.Getenv)
	if err != nil {
		return false, ""
	}
	devSet := deviceSet
	if devSet == "" {
		devSet, _ = ios.ResolveDeviceSet("", env.Getenv, env.Home, env.Cwd)
	}
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if sims, serr := m.IOS.ListSimulators(vctx, xcrunPath, devSet); serr == nil {
		if sim, ok := sims[serial]; ok {
			if sim.DeviceSet != "" {
				return true, sim.DeviceSet
			}
			return true, devSet
		}
	}
	if phys, perr := m.IOS.ListPhysicalDevices(vctx, xcrunPath); perr == nil {
		if _, ok := phys[serial]; ok {
			return true, ""
		}
		for _, p := range phys {
			if p.UDID == serial {
				return true, ""
			}
		}
	}
	return false, ""
}

// Unpark verifies device-side cleanup on a parked Android or iOS slot, then
// clears both the explicit cleanup_pending marker and any dead/parked lease
// record under pool.lock while preserving the persisted per-slot fence.
//
// For Android slots, it verifies via upstream `reverse:list-forward` and
// scrcpy screen journal checks. For iOS slots, it routes to VerifyIOSClean
// (WDA orphan journal verification/reap and simulator shutdown confirmation)
// without ever contacting ADB.
//
// Like auto-reconciliation, Unpark refuses to clear a live lease (or any
// marker while a live holder owns the slot) and re-verifies the pre-check
// snapshot under pool.lock so a marker written while verification ran is
// never cleared.
func (m *Manager) Unpark(ctx context.Context, env RuntimeEnv, opts UnparkOptions) (UnparkResult, error) {
	if why := sanitize.Check(sanitize.ID, opts.Serial); why != "" {
		return UnparkResult{}, envelope.New(envelope.CodeInvalidInput, "slot %q %s", opts.Serial, why)
	}
	deviceSet := ""
	if opts.DeviceSet != "" {
		var err error
		deviceSet, err = ios.NormalizePath(opts.DeviceSet, env.Home, env.Cwd, "--device-set")
		if err != nil {
			return UnparkResult{}, err
		}
	}

	// Step 1: capture pre-verify snapshot under LOCK_SH (read-only) and refuse
	// immediately if a live holder (including a live scoped process) currently
	// owns a parked slot.
	sh, err := lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	if err != nil {
		return UnparkResult{}, err
	}
	preSnap, err := m.readUnparkSnapshot(env.StateDir, opts.Serial)
	preNow := m.now()
	if sh != nil {
		_ = sh.Release()
	}
	if err != nil {
		return UnparkResult{}, err
	}
	if isSlotHeldByLiveLease(preSnap.rawLease, preSnap.hasRaw, preNow, m.pidAlive) {
		if preSnap.hasMarker || preSnap.rawLease.CleanupPending {
			return UnparkResult{}, errSlotLiveDuringUnpark(opts.Serial, preSnap.rawLease)
		}
		for _, sj := range preSnap.screenJournals {
			if sj.LeaseID != preSnap.rawLease.LeaseID || sj.Fence != preSnap.rawLease.Fence {
				return UnparkResult{}, errSlotLiveDuringUnpark(opts.Serial, preSnap.rawLease)
			}
		}
		for _, wj := range preSnap.wdaJournals {
			if wj.LeaseID != preSnap.rawLease.LeaseID || wj.Fence != preSnap.rawLease.Fence {
				return UnparkResult{}, errSlotLiveDuringUnpark(opts.Serial, preSnap.rawLease)
			}
		}
		// Healthy unparked live lease: return an idempotent no-op BEFORE any
		// device-side verification/cleanup so an active screen session is never disturbed.
		return UnparkResult{
			Slot:          opts.Serial,
			Serial:        opts.Serial,
			Platform:      preSnap.rawLease.Platform,
			VerifiedClean: true,
			DryRun:        opts.DryRun,
		}, nil
	}

	cfgPlat, cfgDeviceSet := m.configuredSlotMeta(env, opts.Serial)
	if deviceSet == "" {
		deviceSet = cfgDeviceSet
	}
	iosSlot := isIOSParked(preSnap, deviceSet) || cfgPlat == PlatformIOS

	// Step 2: run platform-appropriate cleanup verification outside pool.lock
	// so device I/O never blocks other slots. In --dry-run mode, verification
	// is strictly read-only (zero kills, zero simulator shutdowns, zero rm).
	if iosSlot {
		check := IOSCleanupCheck{
			StateDir:  env.StateDir,
			Serial:    opts.Serial,
			DeviceSet: deviceSet,
			Marker:    preSnap.markerRec,
			HasMarker: preSnap.hasMarker,
			RawLease:  preSnap.rawLease,
			HasRaw:    preSnap.hasRaw,
			DryRun:    opts.DryRun,
		}
		if err := m.verifyIOSClean(ctx, check); err != nil {
			return UnparkResult{}, withUnparkDiagHint(err, env.StateDir, opts.Serial)
		}
	} else {
		revErr := m.verifyReverseClean(ctx, opts.Serial)
		if revErr != nil {
			// For an unparked autodiscovered iOS slot (e.g. idempotent repeat
			// `unpark <udid>` after the marker was cleared), route to iOS
			// verification when xcrun recognizes the serial.
			if !preSnap.hasMarker && !preSnap.hasRaw && !preSnap.hasScreenJournal && m.VerifyIOSClean != nil {
				if isIOS, foundSet := m.isAutodiscoveredIOSSlot(ctx, env, opts.Serial, deviceSet); isIOS {
					iosSlot = true
					check := IOSCleanupCheck{
						StateDir:  env.StateDir,
						Serial:    opts.Serial,
						DeviceSet: foundSet,
						DryRun:    opts.DryRun,
					}
					if err := m.verifyIOSClean(ctx, check); err != nil {
						return UnparkResult{}, withUnparkDiagHint(err, env.StateDir, opts.Serial)
					}
					revErr = nil
				}
			}
			if revErr != nil {
				return UnparkResult{}, withUnparkDiagHint(revErr, env.StateDir, opts.Serial)
			}
		}
		if !iosSlot {
			if err := m.verifyScreenClean(ctx, opts.Serial, preSnap.screenJournals, opts.DryRun); err != nil {
				return UnparkResult{}, withUnparkDiagHint(err, env.StateDir, opts.Serial)
			}
		}
	}

	res := UnparkResult{
		Slot:          opts.Serial,
		Serial:        opts.Serial,
		VerifiedClean: true,
		DryRun:        opts.DryRun,
	}
	if iosSlot {
		res.Platform = string(PlatformIOS)
	}

	// Step 3: re-read under lock and verify neither a live holder nor a newer
	// parking event appeared while verification ran.
	var lh *lock.Handle
	if opts.DryRun {
		lh, err = lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	} else {
		lh, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
	}
	if err != nil {
		return UnparkResult{}, err
	}
	if lh != nil {
		defer func() { _ = lh.Release() }()
	}

	curSnap, err := m.readUnparkSnapshot(env.StateDir, opts.Serial)
	if err != nil {
		return UnparkResult{}, err
	}
	curNow := m.now()

	if isSlotHeldByLiveLease(curSnap.rawLease, curSnap.hasRaw, curNow, m.pidAlive) {
		if curSnap.hasMarker || curSnap.rawLease.CleanupPending {
			return UnparkResult{}, errSlotLiveDuringUnpark(opts.Serial, curSnap.rawLease)
		}
		// Healthy unparked live lease: idempotent no-op without touching the lease.
		return res, nil
	}

	markerChanged := curSnap.hasMarker && (!preSnap.hasMarker ||
		curSnap.markerRec.UpdatedAt != preSnap.markerRec.UpdatedAt ||
		curSnap.markerRec.Detail != preSnap.markerRec.Detail)
	rawChanged := curSnap.hasRaw && (!preSnap.hasRaw ||
		curSnap.rawLease.LeaseID != preSnap.rawLease.LeaseID ||
		curSnap.rawLease.Fence != preSnap.rawLease.Fence)
	sjChanged := !screenJournalsEqual(curSnap.screenJournals, preSnap.screenJournals)
	wdaChanged := hasNewWDAJournal(curSnap.wdaJournals, preSnap.wdaJournals)
	if markerChanged || rawChanged || sjChanged || wdaChanged {
		return UnparkResult{}, withUnparkDiagHint(envelope.New(
			envelope.CodeCleanupPending,
			"cleanup_pending state for slot %s changed while verification was running; retry unpark",
			opts.Serial,
		).WithRetryable(true), env.StateDir, opts.Serial)
	}

	clearLease := curSnap.hasRaw && (curSnap.rawLease.CleanupPending || store.HasPendingReverseCleanup(curSnap.rawLease))
	hadWDAJournal := len(preSnap.wdaJournals) > 0

	if opts.DryRun {
		res.ClearedMarker = curSnap.hasMarker
		res.ClearedStaleLease = clearLease
		res.WasParked = res.ClearedMarker || res.ClearedStaleLease || preSnap.hasScreenJournal || hadWDAJournal
		res.Changed = res.WasParked
		return res, nil
	}

	if curSnap.hasMarker {
		if err := store.DeleteCleanupPending(env.StateDir, opts.Serial); err != nil {
			return UnparkResult{}, err
		}
		res.ClearedMarker = true
	}
	if curSnap.hasScreenJournal {
		for _, rec := range preSnap.screenJournals {
			if err := store.RemoveScreenJournalEntry(env.StateDir, opts.Serial, rec.LeaseID, rec.Fence, rec.SCID); err != nil {
				return UnparkResult{}, err
			}
		}
		res.ClearedMarker = true
	}
	if clearLease {
		if err := store.DeleteLease(env.StateDir, opts.Serial); err != nil {
			return UnparkResult{}, err
		}
		_ = store.RemoveLeaseSocketDir(env.StateDir, curSnap.rawLease.LeaseID)
		_ = os.RemoveAll(filepath.Join(store.RevSocketDir(env.StateDir), curSnap.rawLease.LeaseID))
		_ = store.RemoveLeaseControlSocket(env.StateDir, curSnap.rawLease.LeaseID)
		res.ClearedStaleLease = true
	}

	res.WasParked = res.ClearedMarker || res.ClearedStaleLease || preSnap.hasScreenJournal || hadWDAJournal
	res.Changed = res.WasParked
	return res, nil
}
