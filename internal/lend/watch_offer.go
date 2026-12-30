package lend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// AttachLeaseTarget attaches a screen-only remote watch-along offer to an
// active local slot lease owned by the same principal (4th topology).
type AttachLeaseTarget struct {
	LeaseID string
	Owner   string
}

// ValidateWatchAttachRights enforces that local-lease watch-alongs only grant
// screen-only rights (view or interact) with a screen stream so exclusive ADB /
// iOS CLI control remains solely with the parent local lease.
func ValidateWatchAttachRights(rights Rights, requireScreen bool) error {
	if !requireScreen || (rights != RightsView && rights != RightsInteract) {
		return envelope.New(
			envelope.CodeInvalidInput,
			"local-lease watch-along (--lease) supports only --rights view or --rights interact with screen enabled",
		)
	}
	return nil
}

// mergeLiveWithWatches overlays active watch-alongs onto the live lease map for
// virtual-device mutex evaluation so other slots see a live watch-along as an
// active remote lend (M2) while preserving every slot's kind (M1).
func mergeLiveWithWatches(live map[string]store.LeaseRecord, watches map[string]store.WatchRecord) map[string]store.LeaseRecord {
	if len(watches) == 0 {
		return live
	}
	merged := make(map[string]store.LeaseRecord, len(live)+len(watches))
	for k, v := range live {
		merged[k] = v
	}
	for s, w := range watches {
		merged[s] = w.LeaseRecord
	}
	return merged
}

func findParentLease(stateDir, leaseID string, live map[string]store.LeaseRecord) (store.LeaseRecord, error) {
	for _, rec := range live {
		if rec.LeaseID == leaseID {
			return rec, nil
		}
	}
	// Distinguish an expired local lease from an unknown lease id.
	ldir := store.LeasesDir(stateDir)
	if entries, err := os.ReadDir(ldir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.Type()&os.ModeSymlink != 0 || e.IsDir() || !strings.HasSuffix(name, ".json") {
				continue
			}
			serial := strings.TrimSuffix(name, ".json")
			if sanitize.Check(sanitize.ID, serial) != "" {
				continue
			}
			raw, rerr := os.ReadFile(filepath.Join(ldir, name))
			if rerr != nil {
				continue
			}
			var rec store.LeaseRecord
			if json.Unmarshal(raw, &rec) == nil && rec.LeaseID == leaseID {
				return store.LeaseRecord{}, envelope.New(envelope.CodeLeaseExpired, "local lease %s has expired or its bound process exited", leaseID)
			}
		}
	}
	return store.LeaseRecord{}, envelope.New(envelope.CodeNotFound, "no active local lease with lease_id %s", leaseID)
}

func validateParentLeaseForWatch(
	parent store.LeaseRecord,
	target AttachLeaseTarget,
	sel OfferSelector,
	effCleanup map[string]store.CleanupPendingRecord,
	expScoped []store.LeaseRecord,
	live map[string]store.LeaseRecord,
	watches map[string]store.WatchRecord,
) error {
	if IsRemoteLease(parent) {
		return envelope.New(envelope.CodeInvalidInput, "lease %s is a remote lend lease; --lease watch-along attaches only to a local slot lease", target.LeaseID)
	}
	id := RedactedDeviceID(parent.Platform, parent.Serial)
	if parent.Owner != target.Owner {
		return envelope.New(envelope.CodeHeldByOther, "lease %s on slot %s is held by %q, not %q", target.LeaseID, id, parent.Owner, target.Owner)
	}
	if sel.Device != "" && sel.Device != parent.Serial && sel.Device != id {
		return envelope.New(envelope.CodeInvalidInput, "--device %q does not match local lease %s (%s)", sel.Device, target.LeaseID, id)
	}
	if sel.Platform != "" && !sel.Platform.Matches(parent.Platform) {
		return envelope.New(envelope.CodeInvalidInput, "--platform %q does not match local lease %s (%s)", sel.Platform, target.LeaseID, parent.Platform)
	}
	if sel.Kind != "" && !sel.Kind.Matches(parent.Kind) {
		return envelope.New(envelope.CodeInvalidInput, "--kind %q does not match local lease %s (%s)", sel.Kind, target.LeaseID, parent.Kind)
	}
	if cp, parked := effCleanup[parent.Serial]; parked {
		return envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", id, cp.Detail)
	}
	for _, e := range expScoped {
		if e.Serial == parent.Serial {
			return envelope.New(envelope.CodeResourceLocked, "slot %s has a pending revocation barrier (%s)", id, e.LeaseID)
		}
	}
	if curWatch, busy := watches[parent.Serial]; busy {
		return envelope.New(envelope.CodeResourceLocked, "slot %s already has an active watch-along (%s)", id, curWatch.LeaseID)
	}
	merged := mergeLiveWithWatches(live, watches)
	others := make(map[string]store.LeaseRecord, len(merged))
	for k, v := range merged {
		if k != parent.Serial {
			others[k] = v
		}
	}
	var otherExp []store.LeaseRecord
	for _, e := range expScoped {
		if e.Serial != parent.Serial {
			otherExp = append(otherExp, e)
		}
	}
	if blocked, _ := CheckVirtualDeviceMutex(parent.Serial, parent.Kind, others, effCleanup, otherExp); blocked {
		return VirtualMutexError()
	}
	return nil
}

func clampWatchDurations(parent store.LeaseRecord, now time.Time, reqWindow, reqTTL time.Duration) (effWindow, effTTL time.Duration, err error) {
	parentExp := time.Unix(parent.ExpiresEpoch, 0).UTC()
	rem := parentExp.Sub(now).Truncate(time.Second)
	if rem < MinLeaseTTL {
		return 0, 0, envelope.New(
			envelope.CodeLeaseExpired,
			"local lease %s has only %s remaining (minimum %s); renew it before attaching a watch-along",
			parent.LeaseID, max(rem, 0), MinLeaseTTL,
		).WithNextAction("device-slot renew --ttl 30m")
	}
	effWindow = min(reqWindow, rem)
	effTTL = min(reqTTL, rem)
	if effWindow < MinClaimWindow {
		effWindow = MinClaimWindow
	}
	if effTTL < MinLeaseTTL {
		effTTL = MinLeaseTTL
	}
	return effWindow, effTTL, nil
}

// PreviewWatchOfferDevice validates a `--lease` watch-along without reserving,
// mutating pool state, or dialing the broker. Returns the matched device and
// clamped (claimWindow, ttl).
func PreviewWatchOfferDevice(
	ctx context.Context,
	wc WorkerConfig,
	target AttachLeaseTarget,
	sel OfferSelector,
	rights Rights,
	requireScreen bool,
	reqWindow, reqTTL time.Duration,
) (DeviceOption, time.Duration, time.Duration, error) {
	if err := ValidateWatchAttachRights(rights, requireScreen); err != nil {
		return DeviceOption{}, 0, 0, err
	}
	if target.LeaseID == "" || target.Owner == "" {
		return DeviceOption{}, 0, 0, envelope.New(envelope.CodeInvalidInput, "watch-along requires non-empty lease_id and owner")
	}
	h, err := lock.AcquireIfExists(ctx, wc.StateDir, wc.poolLockTimeout())
	if err != nil {
		return DeviceOption{}, 0, 0, err
	}
	now := wc.now().UTC()
	live, err := store.ReadAndReapLeases(wc.StateDir, now, wc.pidAlive, false)
	if err != nil {
		_ = h.Release()
		return DeviceOption{}, 0, 0, err
	}
	watches, err := store.ReadAndReapWatches(wc.StateDir, live, now, wc.pidAlive, false)
	if err != nil {
		_ = h.Release()
		return DeviceOption{}, 0, 0, err
	}
	effCleanup, err := store.ReadEffectiveCleanupPending(wc.StateDir, now, wc.pidAlive)
	if err != nil {
		_ = h.Release()
		return DeviceOption{}, 0, 0, err
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(wc.StateDir, now, wc.pidAlive)
	if err != nil {
		_ = h.Release()
		return DeviceOption{}, 0, 0, err
	}
	_ = h.Release()

	parent, err := findParentLease(wc.StateDir, target.LeaseID, live)
	if err != nil {
		return DeviceOption{}, 0, 0, err
	}
	if err := validateParentLeaseForWatch(parent, target, sel, effCleanup, expScoped, live, watches); err != nil {
		return DeviceOption{}, 0, 0, err
	}
	effWindow, effTTL, err := clampWatchDurations(parent, now, reqWindow, reqTTL)
	if err != nil {
		return DeviceOption{}, 0, 0, err
	}

	devices, err := wc.DiscoverDevices(ctx, PlatformFilter(parent.Platform))
	if err != nil {
		return DeviceOption{}, 0, 0, err
	}
	var chosen *DeviceOption
	for i := range devices {
		if devices[i].Serial == parent.Serial {
			chosen = &devices[i]
			break
		}
	}
	if chosen == nil {
		return DeviceOption{}, 0, 0, envelope.New(envelope.CodeSlotOffline, "leased device %s is no longer attached", RedactedDeviceID(parent.Platform, parent.Serial))
	}
	if chosen.RequiresBoot {
		return DeviceOption{}, 0, 0, envelope.New(envelope.CodeSlotOffline, "simulator %s is not booted; boot it with `device-slot lease --boot` before attaching a watch-along", RedactedDeviceID(parent.Platform, parent.Serial))
	}
	plat := chosen.EffectivePlatform()
	if _, err := verifyDeviceIdentity(chosen, plat, chosen.EffectiveDeviceKind(), deviceIdentity{
		serial:         chosen.Serial,
		deviceSet:      parent.DeviceSet,
		wdaEligibility: chosen.WDAEligibility,
	}); err != nil {
		return DeviceOption{}, 0, 0, mapOfferReserveError(err)
	}
	wdaEligible := plat == tunnel.PlatformAndroid || chosen.WDAEligibility == hostcap.WDAEligible
	if _, err := rights.CapabilitiesFor(plat, wdaEligible, requireScreen); err != nil {
		return DeviceOption{}, 0, 0, mapOfferReserveError(err)
	}
	return *chosen, effWindow, effTTL, nil
}

// reserveWatchSlotInPool attaches a subordinate watch-along sidecar under
// <stateDir>/watches/<serial>.json without mutating leases/<serial>.json.
func reserveWatchSlotInPool(
	ctx context.Context,
	r reserveRequest,
	target AttachLeaseTarget,
	sel OfferSelector,
	reqWindow, reqTTL time.Duration,
) (reservedGrant, string, time.Duration, time.Duration, error) {
	h, err := lock.Acquire(ctx, r.stateDir, r.lockTimeout)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	poolReleased := false
	releasePoolLock := func() {
		if !poolReleased {
			poolReleased = true
			_ = h.Release()
		}
	}
	defer releasePoolLock()

	now := r.nowFn().UTC()
	live, err := store.ReadAndReapLeases(r.stateDir, now, r.pidAlive, true)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	watches, err := store.ReadAndReapWatches(r.stateDir, live, now, r.pidAlive, false)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	effCleanup, err := store.ReadEffectiveCleanupPending(r.stateDir, now, r.pidAlive)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(r.stateDir, now, r.pidAlive)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}

	parent, err := findParentLease(r.stateDir, target.LeaseID, live)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	if err := validateParentLeaseForWatch(parent, target, sel, effCleanup, expScoped, live, watches); err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	effWindow, effTTL, err := clampWatchDurations(parent, now, reqWindow, reqTTL)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, defaultPhoneVerifyTimeout)
	freshDevices, derr := r.discover(verifyCtx, PlatformFilter(parent.Platform))
	verifyCancel()
	if derr != nil {
		return reservedGrant{}, "", 0, 0, derr
	}
	var chosen *DeviceOption
	for i := range freshDevices {
		if freshDevices[i].Serial == parent.Serial {
			chosen = &freshDevices[i]
			break
		}
	}
	if chosen == nil {
		return reservedGrant{}, "", 0, 0, envelope.New(envelope.CodeSlotOffline, "leased device %s is no longer attached", RedactedDeviceID(parent.Platform, parent.Serial))
	}
	if chosen.RequiresBoot {
		return reservedGrant{}, "", 0, 0, envelope.New(envelope.CodeSlotOffline, "simulator %s is not booted; boot it with `device-slot lease --boot` before attaching a watch-along", RedactedDeviceID(parent.Platform, parent.Serial))
	}

	plat := chosen.EffectivePlatform()
	kind := chosen.EffectiveDeviceKind()
	if !tunnel.ValidPlatformDeviceKind(plat, kind) {
		return reservedGrant{}, "", 0, 0, envelope.New(envelope.CodeCapabilityUnsupported, "selected device has unsupported platform/kind")
	}
	observedTID, err := verifyDeviceIdentity(chosen, plat, kind, deviceIdentity{
		serial:         parent.Serial,
		deviceSet:      parent.DeviceSet,
		wdaEligibility: chosen.WDAEligibility,
	})
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	wdaEligible := plat == tunnel.PlatformAndroid || chosen.WDAEligibility == hostcap.WDAEligible
	caps, cerr := r.rights.CapabilitiesFor(plat, wdaEligible, r.requireScreen)
	if cerr != nil {
		return reservedGrant{}, "", 0, 0, cerr
	}

	leaseID, err := store.NewLeaseID()
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	grantNow := r.nowFn().UTC()
	winSec := int(effWindow / time.Second)
	expiresWall := time.Unix(grantNow.Unix()+int64(winSec), 0).UTC()
	leaseDL := tunnel.NewDualDeadline(leaseID, expiresWall, effWindow, r.nowFn, r.nowMono)

	// Strictly monotonic fence above parent.Fence without mutating leases/<serial>.json.
	fence, err := store.BumpFence(r.stateDir, parent.Serial, parent.Fence, grantNow)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}
	ctlSrv, err := r.startControl(r.stateDir, leaseID, fence, r.onRevoke)
	if err != nil {
		return reservedGrant{}, "", 0, 0, err
	}

	model := chosen.DisplayName()
	propsCopy := make(map[string]string, len(chosen.Props))
	for k, v := range chosen.Props {
		propsCopy[k] = v
	}
	pid := r.selfPID
	udid := ""
	if plat == tunnel.PlatformIOS {
		udid = parent.Serial
	}
	wrec := store.WatchRecord{
		LeaseRecord: store.LeaseRecord{
			LeaseID:      leaseID,
			Serial:       parent.Serial,
			Slot:         parent.Serial,
			Platform:     plat,
			Kind:         kind,
			DeviceSet:    chosen.DeviceSet,
			UDID:         udid,
			Owner:        offerOwner,
			Principal:    tunnel.UnverifiedRemoteCallerLabel,
			PID:          &pid,
			Fence:        fence,
			Transport:    store.LendTransport,
			Profile:      string(caps.Profile),
			Scoped:       true,
			Lend:         &store.LendLeaseMeta{Rights: string(r.rights), Broker: r.brokerURL, Model: model, Phase: store.LendPhaseOffered},
			CreatedAt:    grantNow.Format(time.RFC3339),
			TTLSec:       winSec,
			ExpiresEpoch: expiresWall.Unix(),
			ExpiresAt:    expiresWall.Format(time.RFC3339),
		},
		ParentLeaseID: parent.LeaseID,
		ParentFence:   parent.Fence,
		ParentOwner:   parent.Owner,
	}
	if err := store.WriteWatchAtomic(r.stateDir, parent.Serial, wrec); err != nil {
		if cur, ok, rerr := store.ReadWatchRaw(r.stateDir, parent.Serial); rerr == nil && ok && cur.LeaseID == leaseID && cur.Fence == fence {
			_ = store.DeleteWatch(r.stateDir, parent.Serial)
		}
		releasePoolLock()
		_ = ctlSrv.Close()
		return reservedGrant{}, "", 0, 0, err
	}
	return reservedGrant{
		leaseID:        leaseID,
		fence:          fence,
		platform:       plat,
		deviceKind:     kind,
		caps:           caps,
		wdaEligibility: chosen.WDAEligibility,
		deviceSet:      chosen.DeviceSet,
		coreDeviceID:   chosen.CoreDeviceID,
		requiresBoot:   false, // watch-along never boots or shuts down the parent's simulator
		startedAt:      grantNow,
		expiresWall:    expiresWall,
		leaseDL:        leaseDL,
		ctlSrv:         ctlSrv,
		model:          model,
		transportID:    observedTID,
		deviceProps:    propsCopy,
		attachedWatch:  true,
		parentLeaseID:  parent.LeaseID,
		parentFence:    parent.Fence,
		parentOwner:    parent.Owner,
	}, parent.Serial, effWindow, effTTL, nil
}

// activateWatchOffer turns an offered watch-along sidecar into an active remote
// screen watch-along under pool.lock without ever mutating leases/<serial>.json.
// Returns the claim-time TTL clamped to the parent local lease's remaining time.
func activateWatchOffer(ctx context.Context, wc WorkerConfig, serial string, res *reservedGrant, callerFP string, maxTTL time.Duration) (time.Duration, error) {
	h, err := lock.Acquire(ctx, wc.StateDir, wc.poolLockTimeout())
	if err != nil {
		return 0, err
	}
	defer h.Release()

	now := wc.now().UTC()
	wrec, ok, err := store.ReadWatchRaw(wc.StateDir, serial)
	if err != nil {
		return 0, err
	}
	if !ok || wrec.LeaseID != res.leaseID || wrec.Fence != res.fence || wrec.Lend == nil || wrec.Lend.Phase != store.LendPhaseOffered {
		return 0, envelope.New(envelope.CodeSuperseded, "the offered watch-along is no longer this worker's")
	}

	live, err := store.ReadAndReapLeases(wc.StateDir, now, wc.pidAlive, true)
	if err != nil {
		return 0, err
	}
	parent, hasParent := live[serial]
	if !hasParent || parent.LeaseID != res.parentLeaseID || parent.Fence != res.parentFence || parent.Owner != res.parentOwner {
		return 0, envelope.New(envelope.CodeLeaseExpired, "parent local lease %s is no longer active", res.parentLeaseID)
	}
	_, effTTL, err := clampWatchDurations(parent, now, MinClaimWindow, maxTTL)
	if err != nil {
		return 0, err
	}

	effCleanup, err := store.ReadEffectiveCleanupPending(wc.StateDir, now, wc.pidAlive)
	if err != nil {
		return 0, err
	}
	if _, parked := effCleanup[serial]; parked {
		return 0, envelope.New(envelope.CodeCleanupPending, "the watched device is parked as cleanup_pending")
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(wc.StateDir, now, wc.pidAlive)
	if err != nil {
		return 0, err
	}
	watches, err := store.ReadAndReapWatches(wc.StateDir, live, now, wc.pidAlive, false)
	if err != nil {
		return 0, err
	}
	merged := mergeLiveWithWatches(live, watches)
	others := make(map[string]store.LeaseRecord, len(merged))
	for k, v := range merged {
		if k != serial {
			others[k] = v
		}
	}
	var otherExp []store.LeaseRecord
	for _, e := range expScoped {
		if e.Serial != serial {
			otherExp = append(otherExp, e)
		}
	}
	if blocked, _ := CheckVirtualDeviceMutex(serial, res.deviceKind, others, effCleanup, otherExp); blocked {
		return 0, VirtualMutexError()
	}

	vctx, vcancel := context.WithTimeout(ctx, defaultPhoneVerifyTimeout)
	fresh, err := wc.DiscoverDevices(vctx, PlatformFilter(res.platform))
	vcancel()
	if err != nil {
		return 0, err
	}
	var chosen *DeviceOption
	for i := range fresh {
		if fresh[i].Serial == serial {
			chosen = &fresh[i]
			break
		}
	}
	if chosen == nil {
		return 0, envelope.New(envelope.CodeSlotOffline, "the watched device is no longer attached")
	}
	if chosen.RequiresBoot {
		return 0, envelope.New(envelope.CodeSlotOffline, "the watched simulator is no longer booted")
	}
	if chosen.EffectivePlatform() != res.platform || chosen.EffectiveDeviceKind() != res.deviceKind {
		return 0, envelope.New(envelope.CodeSlotOffline, "the watched device changed")
	}
	tid, err := verifyDeviceIdentity(chosen, res.platform, res.deviceKind, deviceIdentity{
		serial: serial, transportID: res.transportID, deviceSet: res.deviceSet,
		coreDeviceID: res.coreDeviceID, wdaEligibility: res.wdaEligibility,
	})
	if err != nil {
		return 0, err
	}

	ttlSec := int(effTTL / time.Second)
	expiresWall := time.Unix(now.Unix()+int64(ttlSec), 0).UTC()
	wrec.Owner = "lend:" + callerFP
	wrec.Lend.CallerFP = callerFP
	wrec.Lend.Phase = store.LendPhaseActive
	wrec.CreatedAt = now.Format(time.RFC3339)
	wrec.TTLSec = ttlSec
	wrec.ExpiresEpoch = expiresWall.Unix()
	wrec.ExpiresAt = expiresWall.Format(time.RFC3339)
	if err := store.WriteWatchAtomic(wc.StateDir, serial, wrec); err != nil {
		return 0, err
	}
	res.transportID = tid
	res.requiresBoot = false
	res.startedAt = now
	res.expiresWall = expiresWall
	res.leaseDL = tunnel.NewDualDeadline(res.leaseID, expiresWall, effTTL, wc.now, wc.NowMono)
	return effTTL, nil
}

const parentLeasePollInterval = 250 * time.Millisecond

// watchParentLease monitors the parent local lease file and invokes onLost as
// soon as the parent expires, is released, or is replaced by another generation.
func watchParentLease(
	ctx context.Context,
	stateDir, serial, parentLeaseID string,
	parentFence uint64,
	parentOwner string,
	nowFn func() time.Time,
	pidAlive func(int) bool,
	onLost func(reason envelope.Code),
) {
	t := time.NewTicker(parentLeasePollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			parent, ok, err := store.ReadLeaseRaw(stateDir, serial)
			if err != nil {
				continue
			}
			now := nowFn()
			if !ok || parent.LeaseID != parentLeaseID || parent.Fence != parentFence || parent.Owner != parentOwner || parent.CleanupPending {
				onLost(envelope.CodePreempted)
				return
			}
			if !store.IsLeaseAlive(parent, now, pidAlive) {
				onLost(envelope.CodeLeaseExpired)
				return
			}
		}
	}
}
