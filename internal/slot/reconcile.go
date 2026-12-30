package slot

import (
	"context"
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

const (
	reverseVerifyTimeout = 3 * time.Second
	iosVerifyTimeout     = 30 * time.Second
)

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

func (m *Manager) verifyIOSClean(ctx context.Context, check IOSCleanupCheck) error {
	if m.VerifyIOSClean == nil {
		return envelope.New(
			envelope.CodeCleanupPending,
			"iOS cleanup verifier unavailable for slot %s",
			check.Serial,
		)
	}
	vctx, cancel := context.WithTimeout(ctx, iosVerifyTimeout)
	defer cancel()
	return m.VerifyIOSClean(vctx, check)
}

func isIOSWDACleanupOnly(marker store.CleanupPendingRecord, hasMarker bool, raw store.LeaseRecord, hasRaw bool) bool {
	if hasMarker {
		return marker.Reason == store.CleanupReasonWDA
	}
	if hasRaw && raw.CleanupPending {
		return strings.HasPrefix(raw.CleanupDetail, store.WDACleanupDetailPrefix)
	}
	return false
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
// WITHOUT holding pool.lock across IPC, ADB, or xcrun I/O (S2, S3, S5):
//  1. For any expired scoped candidate whose holder PID is still alive, invokes
//     its live revocation barrier and clears its record only once the barrier
//     and cleanup succeed.
//  2. For any online, unleased parked candidate, verifies device-side cleanup
//     (Android: `reverse:list-forward` + scrcpy journals; iOS: VerifyIOSClean)
//     and clears its parked marker (and dead dirty lease) ONLY if verification
//     confirms clean state and no newer parking event replaced the snapshot.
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
				_ = store.RemoveLeaseControlSocket(env.StateDir, rec.LeaseID)
			} else if envelope.As(revErr).Code == envelope.CodeCleanupPending {
				_ = markCleanupPendingForLeaseLocked(env.StateDir, cur, envelope.As(revErr).Message, m.now())
			}
		} else if curW, okW, werr := store.ReadWatchRaw(env.StateDir, rec.Serial); werr == nil && okW && curW.LeaseID == rec.LeaseID && curW.Fence == rec.Fence {
			if revErr == nil {
				_ = store.DeleteWatch(env.StateDir, rec.Serial)
				_ = store.RemoveLeaseSocketDir(env.StateDir, rec.LeaseID)
				_ = store.RemoveLeaseControlSocket(env.StateDir, rec.LeaseID)
			} else if envelope.As(revErr).Code == envelope.CodeCleanupPending {
				_ = markCleanupPendingForLeaseLocked(env.StateDir, curW.LeaseRecord, envelope.As(revErr).Message, m.now())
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
		isIOS          bool
		kind           string
		deviceSet      string
		cpRec          store.CleanupPendingRecord
		rawLease       store.LeaseRecord
		hasRaw         bool
		hasMarker      bool
		screenJournals []store.ScreenJournalRecord
		wdaJournals    []ios.WDARunnerJournal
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
			wdaRecs, wdaErr := readWDAJournalsForSerial(env.StateDir, c.Serial)
			if wdaErr != nil {
				continue
			}
			_, hasMarker := markers[c.Serial]
			devSet := c.DeviceSet
			if devSet == "" {
				devSet = st.DeviceSet
			}
			itemIsIOS := c.Platform == PlatformIOS ||
				cp.Platform == string(PlatformIOS) ||
				cp.Kind == string(KindSimulator) ||
				cp.Reason == store.CleanupReasonWDA ||
				(hasRaw && (rawRec.Platform == string(PlatformIOS) || rawRec.Kind == string(KindSimulator))) ||
				len(wdaRecs) > 0
			kind := cp.Kind
			if kind == "" {
				kind = c.Kind
			}
			if kind == "" && hasRaw {
				kind = rawRec.Kind
			}
			toVerify = append(toVerify, parkedSnapshot{
				serial:         c.Serial,
				isIOS:          itemIsIOS,
				kind:           kind,
				deviceSet:      devSet,
				cpRec:          cp,
				rawLease:       rawRec,
				hasRaw:         hasRaw,
				hasMarker:      hasMarker,
				screenJournals: sj,
				wdaJournals:    wdaRecs,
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
		shutDownSim := false
		if snapItem.isIOS {
			if err := m.verifyIOSClean(ctx, IOSCleanupCheck{
				StateDir:  env.StateDir,
				Serial:    snapItem.serial,
				DeviceSet: snapItem.deviceSet,
				Marker:    snapItem.cpRec,
				HasMarker: snapItem.hasMarker,
				RawLease:  snapItem.rawLease,
				HasRaw:    snapItem.hasRaw,
				DryRun:    false,
			}); err != nil {
				continue
			}
			if snapItem.kind == string(KindSimulator) && !isIOSWDACleanupOnly(snapItem.cpRec, snapItem.hasMarker, snapItem.rawLease, snapItem.hasRaw) {
				shutDownSim = true
			}
		} else {
			if err := m.verifyReverseClean(ctx, snapItem.serial); err != nil {
				continue
			}
			if err := m.verifyScreenClean(ctx, snapItem.serial, snapItem.screenJournals, false); err != nil {
				continue
			}
		}
		eh, lerr := lock.Acquire(ctx, env.StateDir, m.lockTimeout())
		if lerr != nil {
			return lerr
		}
		// Re-verify under pool.lock that the slot is still unleased and no newer
		// parking event or journal replaced the snapshot while verification ran.
		curNow := m.now()
		curLive, _ := store.ReadAndReapLeases(env.StateDir, curNow, m.pidAlive, false)
		if _, isLive := curLive[snapItem.serial]; !isLive {
			curMarkers, _ := store.ReadCleanupPending(env.StateDir)
			markerRec, stillMarked := curMarkers[snapItem.serial]
			curRaw, stillRaw, _ := store.ReadLeaseRaw(env.StateDir, snapItem.serial)
			curSJ, curSJErr := store.ReadScreenJournalsForSerial(env.StateDir, snapItem.serial)
			curWDA, curWDAErr := readWDAJournalsForSerial(env.StateDir, snapItem.serial)

			markerMatches := !stillMarked || (snapItem.hasMarker && markerRec.UpdatedAt == snapItem.cpRec.UpdatedAt && markerRec.Detail == snapItem.cpRec.Detail)
			rawMatches := !stillRaw || (snapItem.hasRaw && curRaw.LeaseID == snapItem.rawLease.LeaseID && curRaw.Fence == snapItem.rawLease.Fence && !store.IsLeaseAlive(curRaw, curNow, m.pidAlive))
			sjMatches := curSJErr == nil && screenJournalsEqual(curSJ, snapItem.screenJournals)
			wdaMatches := curWDAErr == nil && !hasNewWDAJournal(curWDA, snapItem.wdaJournals)
			if markerMatches && rawMatches && sjMatches && wdaMatches {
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
					_ = store.RemoveLeaseControlSocket(env.StateDir, curRaw.LeaseID)
				}
				if shutDownSim {
					// VerifyIOSClean confirmed the simulator is now Shutdown;
					// refresh the in-memory live view so tryAcquireOnce does not
					// grant a local lease on a simulator we just shut down.
					if st, ok := snap.Live[snapItem.serial]; ok {
						st.Online = false
						st.DeviceState = "shutdown"
						st.Absent = AbsentShutdown
						snap.Live[snapItem.serial] = st
					}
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
// Platform, Kind, Reason (for WDA markers), LeaseID, and Fence are preserved
// from the active lease record so iOS markers remain recoverable via unpark
// and visible to the M1 virtual-device mutex even after lease removal.
// If writing cleanup_pending/<serial>.json fails, that persistence error is
// returned explicitly so callers never lose it (S4).
// The session that ends and the release that ended it both come here. Once the
// session has parked the slot and given up its lease record, its marker stands:
// whoever comes later no longer finds what the marker has to say.
func (m *Manager) MarkCleanupPendingForLease(ctx context.Context, stateDir, serial, leaseID string, fence uint64, detail string) error {
	h, err := lock.Acquire(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	defer h.Release()
	rec, ok, _ := store.ReadLeaseRaw(stateDir, serial)
	if !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		parked, err := store.ReadCleanupPending(stateDir)
		if err != nil {
			return err
		}
		if cp, ok := parked[serial]; ok && cp.LeaseID == leaseID && cp.Fence == fence {
			return nil
		}
		rec = store.LeaseRecord{
			Serial:  serial,
			LeaseID: leaseID,
			Fence:   fence,
		}
	}
	return markCleanupPendingForLeaseLocked(stateDir, rec, detail, m.now())
}

func markCleanupPendingForLeaseLocked(stateDir string, rec store.LeaseRecord, detail string, now time.Time) error {
	reason := ""
	cleanDetail := strings.TrimSpace(sanitize.Strip(detail))
	if strings.HasPrefix(cleanDetail, store.WDACleanupDetailPrefix) {
		reason = store.CleanupReasonWDA
	}
	fileErr := store.WriteCleanupPendingRecord(stateDir, store.CleanupPendingRecord{
		Slot:      rec.Serial,
		Platform:  rec.Platform,
		Kind:      rec.Kind,
		Remote:    rec.Lend != nil || rec.Transport == "lend" || rec.Transport == "remote",
		Reason:    reason,
		LeaseID:   rec.LeaseID,
		Fence:     rec.Fence,
		Detail:    detail,
		UpdatedAt: now.UTC().Format(time.RFC3339),
	})
	leaseErr := store.MarkLeaseCleanupPending(stateDir, rec.Serial, rec.LeaseID, rec.Fence, detail)
	if fileErr != nil {
		return fileErr
	}
	return leaseErr
}
