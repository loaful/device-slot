package slot

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

// UnparkOptions configures Manager.Unpark.
type UnparkOptions struct {
	Serial string
	DryRun bool
}

// UnparkResult is returned by `device-slot unpark <slot>`.
type UnparkResult struct {
	Slot              string `json:"slot"`
	Serial            string `json:"serial"`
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
}

func isSlotHeldByLiveLease(rec store.LeaseRecord, hasRaw bool, now time.Time, pidAlive func(int) bool) bool {
	if !hasRaw {
		return false
	}
	return store.IsLeaseAlive(rec, now, pidAlive) || (rec.Scoped && store.IsLeasePIDAlive(rec, pidAlive))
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
	return unparkSnapshot{
		hasMarker:        hasMarker,
		markerRec:        markerRec,
		hasRaw:           hasRaw,
		rawLease:         rawRec,
		hasScreenJournal: len(sjRecs) > 0,
		screenJournals:   sjRecs,
	}, nil
}

// Unpark verifies via upstream `reverse:list-forward` that zero lingering
// reverse mappings remain on serial, then clears both the explicit
// cleanup_pending marker and any dead/parked reverse-bearing lease record
// under pool.lock while preserving the persisted per-slot fence.
//
// Like auto-reconciliation, Unpark refuses to clear a live lease (or any
// marker while a live holder owns the slot) and re-verifies the pre-check
// snapshot under pool.lock so a marker written after verifyReverseClean ran is
// never cleared.
func (m *Manager) Unpark(ctx context.Context, env RuntimeEnv, opts UnparkOptions) (UnparkResult, error) {
	if why := sanitize.Check(sanitize.ID, opts.Serial); why != "" {
		return UnparkResult{}, envelope.New(envelope.CodeInvalidInput, "slot %q %s", opts.Serial, why)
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
		// Healthy unparked live lease: return an idempotent no-op BEFORE any
		// device-side verification/cleanup so an active screen session is never disturbed.
		return UnparkResult{
			Slot:          opts.Serial,
			Serial:        opts.Serial,
			VerifiedClean: true,
			DryRun:        opts.DryRun,
		}, nil
	}

	// Step 2: run upstream reverse and screen cleanup verification outside
	// pool.lock so ADB I/O never blocks other slots. In --dry-run mode, screen
	// verification is strictly read-only (zero kill, zero rm on device).
	if err := m.verifyReverseClean(ctx, opts.Serial); err != nil {
		return UnparkResult{}, err
	}
	if err := m.verifyScreenClean(ctx, opts.Serial, preSnap.screenJournals, opts.DryRun); err != nil {
		return UnparkResult{}, err
	}

	res := UnparkResult{
		Slot:          opts.Serial,
		Serial:        opts.Serial,
		VerifiedClean: true,
		DryRun:        opts.DryRun,
	}

	// Step 3: re-read under lock and verify neither a live holder nor a newer
	// parking event appeared while verifyReverseClean ran.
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
	if markerChanged || rawChanged || sjChanged {
		return UnparkResult{}, envelope.New(
			envelope.CodeCleanupPending,
			"cleanup_pending state for slot %s changed while verification was running; retry unpark",
			opts.Serial,
		).WithRetryable(true)
	}

	clearLease := curSnap.hasRaw && (curSnap.rawLease.CleanupPending || store.HasPendingReverseCleanup(curSnap.rawLease))

	if opts.DryRun {
		res.ClearedMarker = curSnap.hasMarker
		res.ClearedStaleLease = clearLease
		res.WasParked = res.ClearedMarker || res.ClearedStaleLease || preSnap.hasScreenJournal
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
		_ = os.Remove(store.LeaseControlSocket(env.StateDir, curSnap.rawLease.LeaseID))
		res.ClearedStaleLease = true
	}

	res.WasParked = res.ClearedMarker || res.ClearedStaleLease || preSnap.hasScreenJournal
	res.Changed = res.WasParked
	return res, nil
}
