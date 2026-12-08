package slot

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/store"
)

const reverseVerifyTimeout = 3 * time.Second

// computeLeaseExpiry computes one single authoritative integer-second expiry
// instant shared by LeaseRecord.ExpiresEpoch, LeaseRecord.ExpiresAt,
// LeaseResult.ExpiresEpoch, store.IsLeaseAlive, and HostBridge.ExpiresAt (S2).
// Sub-second TTLs round up to the next whole second so the grant never expires
// prematurely and pool/bridge never disagree on the deadline.
func computeLeaseExpiry(now time.Time, ttl time.Duration) (ttlSec int, expiresEpoch int64, expiresISO string) {
	if ttl < MinTTL {
		ttl = MinTTL
	}
	ttlSec = int(ttl / time.Second)
	if ttlSec < 1 {
		ttlSec = 1
	}
	exact := now.Add(ttl)
	expSec := exact.Unix()
	if exact.Nanosecond() > 0 {
		expSec++
	}
	if expSec <= now.Unix() {
		expSec = now.Unix() + 1
	}
	return ttlSec, expSec, time.Unix(expSec, 0).UTC().Format(time.RFC3339)
}

func (m *Manager) revokeScopedIncumbent(ctx context.Context, stateDir string, rec store.LeaseRecord, reason envelope.Code) error {
	if m.RevokeScoped == nil {
		return envelope.New(
			envelope.CodeResourceLocked,
			"live scoped lease %s (fence %d) cannot be revoked without a scoped barrier coordinator",
			rec.LeaseID, rec.Fence,
		)
	}
	return m.RevokeScoped(ctx, stateDir, rec, reason)
}

func (m *Manager) verifyReverseClean(ctx context.Context, serial string) error {
	if m.VerifyReverseClean == nil {
		return envelope.New(
			envelope.CodeCleanupPending,
			"slot %s is parked as cleanup_pending and reverse read-back verification is unavailable",
			serial,
		)
	}
	vctx, cancel := context.WithTimeout(ctx, reverseVerifyTimeout)
	defer cancel()
	return m.VerifyReverseClean(vctx, serial)
}

func (m *Manager) verifyScreenClean(ctx context.Context, serial string, entries []store.ScreenJournalRecord, dryRun bool) error {
	if len(entries) == 0 {
		return nil
	}
	if m.VerifyScreenClean == nil {
		return envelope.New(
			envelope.CodeCleanupPending,
			"slot %s has unreconciled screen journal(s) and screen cleanup verification is unavailable",
			serial,
		)
	}
	vctx, cancel := context.WithTimeout(ctx, reverseVerifyTimeout)
	defer cancel()
	return m.VerifyScreenClean(vctx, serial, entries, dryRun)
}

func screenJournalsEqual(a, b []store.ScreenJournalRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].LeaseID != b[i].LeaseID || a[i].Fence != b[i].Fence || a[i].SCID != b[i].SCID || a[i].JarPath != b[i].JarPath {
			return false
		}
	}
	return true
}

// reconcileBeforeAcquire performs two serialized pre-grant reconciliations
// WITHOUT holding pool.lock across IPC or ADB network I/O (S2, S3, S5):
//  1. For any expired scoped candidate whose holder PID is still alive, invokes
//     its live revocation barrier and clears its record only once the barrier
//     and reverse cleanup succeed.
//  2. For any online, unleased parked candidate, probes `reverse:list-forward`
//     on that exact serial and clears its parked marker (and dead dirty lease)
//     ONLY if the read-back confirms zero reverse mappings remain.
func (m *Manager) reconcileBeforeAcquire(
	ctx context.Context,
	env RuntimeEnv,
	snap poolSnapshot,
	candidates []SlotSpec,
) error {
	if len(candidates) == 0 {
		return nil
	}
	candSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		candSet[c.Serial] = true
	}

	// Step 1: discover expired live-PID scoped leases for candidates (brief shared lock).
	h, err := lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	now := m.now()
	expiredScoped, err := store.ReadExpiredLiveScopedLeases(env.StateDir, now, m.pidAlive)
	_ = h.Release()
	if err != nil {
		return err
	}
	for _, rec := range expiredScoped {
		if !candSet[rec.Serial] {
			continue
		}
		revErr := m.revokeScopedIncumbent(ctx, env.StateDir, rec, envelope.CodeLeaseExpired)

		eh, lerr := lock.Acquire(ctx, env.StateDir, m.lockTimeout())
		if lerr != nil {
			return lerr
		}
		cur, ok, rerr := store.ReadLeaseRaw(env.StateDir, rec.Serial)
		if rerr == nil && ok && cur.LeaseID == rec.LeaseID && cur.Fence == rec.Fence {
			if revErr == nil {
				_ = store.DeleteLease(env.StateDir, rec.Serial)
				_ = store.RemoveLeaseSocketDir(env.StateDir, rec.LeaseID)
				_ = os.Remove(store.LeaseControlSocket(env.StateDir, rec.LeaseID))
			} else if envelope.As(revErr).Code == envelope.CodeCleanupPending {
				_ = store.WriteCleanupPending(env.StateDir, rec.Serial, revErr.Error(), m.now())
				_ = store.MarkLeaseCleanupPending(env.StateDir, rec.Serial, rec.LeaseID, rec.Fence, revErr.Error())
			}
		}
		_ = eh.Release()
	}

	// Step 2: check online, unleased parked candidates for clean device read-back (S5).
	h2, err := lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	now = m.now()
	live, liveErr := store.ReadAndReapLeases(env.StateDir, now, m.pidAlive, false)
	parked, parkErr := store.ReadEffectiveCleanupPending(env.StateDir, now, m.pidAlive)
	type parkedSnapshot struct {
		serial         string
		cpRec          store.CleanupPendingRecord
		rawLease       store.LeaseRecord
		hasRaw         bool
		hasMarker      bool
		screenJournals []store.ScreenJournalRecord
	}
	var toVerify []parkedSnapshot
	if liveErr == nil && parkErr == nil {
		markers, _ := store.ReadCleanupPending(env.StateDir)
		for _, c := range candidates {
			st, ok := snap.Live[c.Serial]
			if !ok || !st.Online {
				continue
			}
			if _, isLive := live[c.Serial]; isLive {
				continue
			}
			cp, isParked := parked[c.Serial]
			if !isParked {
				continue
			}
			rawRec, hasRaw, _ := store.ReadLeaseRaw(env.StateDir, c.Serial)
			if hasRaw && rawRec.Scoped && store.IsLeasePIDAlive(rawRec, m.pidAlive) {
				// Still owned by an unreachable live scoped process; do not clear.
				continue
			}
			sj, sjErr := store.ReadScreenJournalsForSerial(env.StateDir, c.Serial)
			if sjErr != nil {
				continue
			}
			_, hasMarker := markers[c.Serial]
			toVerify = append(toVerify, parkedSnapshot{
				serial:         c.Serial,
				cpRec:          cp,
				rawLease:       rawRec,
				hasRaw:         hasRaw,
				hasMarker:      hasMarker,
				screenJournals: sj,
			})
		}
	}
	_ = h2.Release()
	if liveErr != nil {
		return liveErr
	}
	if parkErr != nil {
		return parkErr
	}

	for _, snapItem := range toVerify {
		if err := m.verifyReverseClean(ctx, snapItem.serial); err != nil {
			continue
		}
		if err := m.verifyScreenClean(ctx, snapItem.serial, snapItem.screenJournals, false); err != nil {
			continue
		}
		eh, lerr := lock.Acquire(ctx, env.StateDir, m.lockTimeout())
		if lerr != nil {
			return lerr
		}
		// Re-verify under pool.lock that the slot is still unleased and no newer
		// parking event or screen journal replaced the snapshot while verification ran.
		curNow := m.now()
		curLive, _ := store.ReadAndReapLeases(env.StateDir, curNow, m.pidAlive, false)
		if _, isLive := curLive[snapItem.serial]; !isLive {
			curMarkers, _ := store.ReadCleanupPending(env.StateDir)
			markerRec, stillMarked := curMarkers[snapItem.serial]
			curRaw, stillRaw, _ := store.ReadLeaseRaw(env.StateDir, snapItem.serial)
			curSJ, curSJErr := store.ReadScreenJournalsForSerial(env.StateDir, snapItem.serial)

			markerMatches := !stillMarked || (snapItem.hasMarker && markerRec.UpdatedAt == snapItem.cpRec.UpdatedAt && markerRec.Detail == snapItem.cpRec.Detail)
			rawMatches := !stillRaw || (snapItem.hasRaw && curRaw.LeaseID == snapItem.rawLease.LeaseID && curRaw.Fence == snapItem.rawLease.Fence && !store.IsLeaseAlive(curRaw, curNow, m.pidAlive))
			sjMatches := curSJErr == nil && screenJournalsEqual(curSJ, snapItem.screenJournals)
			if markerMatches && rawMatches && sjMatches {
				if stillMarked {
					if delErr := store.DeleteCleanupPending(env.StateDir, snapItem.serial); delErr != nil {
						_ = eh.Release()
						return delErr
					}
				}
				for _, rec := range snapItem.screenJournals {
					if delErr := store.RemoveScreenJournalEntry(env.StateDir, snapItem.serial, rec.LeaseID, rec.Fence, rec.SCID); delErr != nil {
						_ = eh.Release()
						return delErr
					}
				}
				if stillRaw {
					if delErr := store.DeleteLease(env.StateDir, snapItem.serial); delErr != nil {
						_ = eh.Release()
						return delErr
					}
					_ = store.RemoveLeaseSocketDir(env.StateDir, curRaw.LeaseID)
					_ = os.RemoveAll(filepath.Join(store.RevSocketDir(env.StateDir), curRaw.LeaseID))
					_ = os.Remove(store.LeaseControlSocket(env.StateDir, curRaw.LeaseID))
				}
			}
		}
		_ = eh.Release()
	}
	return nil
}

// RecordReverseTarget durably persists target on the active lease record under
// pool.lock before the host bridge registers any reverse rule on the device (S3, S4).
func (m *Manager) RecordReverseTarget(ctx context.Context, stateDir, serial, leaseID string, fence uint64, target store.ReverseTargetRecord) error {
	h, err := lock.Acquire(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	defer h.Release()
	return store.RecordLeaseReverseTarget(stateDir, serial, leaseID, fence, target)
}

// RemoveReverseTarget removes a confirmed-deleted reverse target from the
// active lease record under pool.lock.
func (m *Manager) RemoveReverseTarget(ctx context.Context, stateDir, serial, leaseID string, fence uint64, port uint16) error {
	h, err := lock.Acquire(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	defer h.Release()
	return store.RemoveLeaseReverseTarget(stateDir, serial, leaseID, fence, port)
}

// MarkCleanupPendingForLease atomically persists cleanup_pending/<serial>.json
// AND marks CleanupPending=true on the active lease record as a durable fallback.
// If writing cleanup_pending/<serial>.json fails, that persistence error is
// returned explicitly so callers never lose it (S4).
func (m *Manager) MarkCleanupPendingForLease(ctx context.Context, stateDir, serial, leaseID string, fence uint64, detail string) error {
	h, err := lock.Acquire(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	defer h.Release()
	fileErr := store.WriteCleanupPending(stateDir, serial, detail, m.now())
	leaseErr := store.MarkLeaseCleanupPending(stateDir, serial, leaseID, fence, detail)
	if fileErr != nil {
		return fileErr
	}
	return leaseErr
}
