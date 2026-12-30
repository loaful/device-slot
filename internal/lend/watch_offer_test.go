package lend_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func seedLocalParentLease(t *testing.T, stateDir, serial, platform, kind, owner string, ttl time.Duration) store.LeaseRecord {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	fence, err := store.BumpFence(stateDir, serial, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	leaseID, err := store.NewLeaseID()
	if err != nil {
		t.Fatal(err)
	}
	rec := store.LeaseRecord{
		LeaseID:      leaseID,
		Serial:       serial,
		Slot:         serial,
		Platform:     platform,
		Kind:         kind,
		Owner:        owner,
		Principal:    owner,
		PID:          &pid,
		Fence:        fence,
		Transport:    "local",
		Profile:      "full",
		CreatedAt:    now.Format(time.RFC3339),
		TTLSec:       int(ttl / time.Second),
		ExpiresEpoch: now.Add(ttl).Unix(),
		ExpiresAt:    now.Add(ttl).Format(time.RFC3339),
	}
	if err := store.WriteLeaseAtomic(stateDir, serial, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestWatchOfferAttachClaimAndStopKeepsParentLease(t *testing.T) {
	h := newOfferHarness(t)
	parent := seedLocalParentLease(t, h.stateDir, offerSerial, tunnel.PlatformAndroid, tunnel.DeviceKindPhysical, "agent-owner", 10*time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := h.config(lend.OfferTerms{
		Rights:        lend.RightsView,
		Platform:      tunnel.PlatformAndroid,
		DeviceKind:    tunnel.DeviceKindPhysical,
		RequireScreen: true,
		TTL:           5 * time.Minute,
	}, 2*time.Minute)
	cfg.Selector = lend.OfferSelector{}
	cfg.AttachLease = &lend.AttachLeaseTarget{LeaseID: parent.LeaseID, Owner: "agent-owner"}

	run := h.start(ctx, cfg, true)
	var ready lend.OfferReady
	select {
	case ready = <-run.ready:
	case <-run.done:
		t.Fatalf("watch offer failed before ready: %v", run.err)
	case <-ctx.Done():
		t.Fatal("timeout waiting for watch offer ready")
	}

	if ready.AttachedLeaseID != parent.LeaseID {
		t.Fatalf("AttachedLeaseID = %q, want %q", ready.AttachedLeaseID, parent.LeaseID)
	}
	if ready.Fence <= parent.Fence {
		t.Fatalf("watch fence %d should exceed parent fence %d", ready.Fence, parent.Fence)
	}

	// Parent lease record in leases/<serial>.json MUST remain completely untouched.
	gotParent, ok, err := store.ReadLeaseRaw(h.stateDir, offerSerial)
	if err != nil || !ok {
		t.Fatalf("parent lease missing: ok=%v err=%v", ok, err)
	}
	if gotParent.LeaseID != parent.LeaseID || gotParent.Fence != parent.Fence || gotParent.Owner != parent.Owner {
		t.Fatalf("parent lease was mutated: got %+v want %+v", gotParent, parent)
	}

	// Watch sidecar exists in watches/<serial>.json in phase offered.
	wrec, ok, err := store.ReadWatchRaw(h.stateDir, offerSerial)
	if err != nil || !ok {
		t.Fatalf("watch record missing: ok=%v err=%v", ok, err)
	}
	if wrec.LeaseID != ready.LeaseID || wrec.ParentLeaseID != parent.LeaseID || wrec.Lend.Phase != store.LendPhaseOffered {
		t.Fatalf("unexpected watch record: %+v", wrec)
	}

	// Claim the watch-along over the test broker.
	offer, err := lend.ParseClaimURL(ready.ClaimURL)
	if err != nil {
		t.Fatalf("ParseClaimURL: %v", err)
	}
	ws, err := lend.DialClaim(ctx, offer, []string{h.brokerURL}, h.now(), nil)
	if err != nil {
		t.Fatalf("DialClaim: %v", err)
	}
	defer ws.CloseNow()
	cr, _, err := lend.NewClaimRequest(offer, lend.TransportRelay, false, h.now())
	if err != nil {
		t.Fatalf("NewClaimRequest: %v", err)
	}
	cl, err := lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, ws), offer, cr, lend.ClaimBootstrapOptions{})
	if err != nil {
		t.Fatalf("RunClaimBootstrap watch-along: %v", err)
	}
	defer cl.Signaling.Close()

	if cl.Grant.Ticket.Capabilities.Profile != tunnel.ProfileScreen {
		t.Fatalf("watch-along ticket profile = %q, want screen", cl.Grant.Ticket.Capabilities.Profile)
	}
	if !cl.Grant.Ticket.Capabilities.AllowScreen || cl.Grant.Ticket.Capabilities.AllowScreenInput {
		t.Fatalf("view watch-along capabilities = %+v", cl.Grant.Ticket.Capabilities)
	}

	// Watch transitioned to active while parent stayed untouched.
	wrec, ok, err = store.ReadWatchRaw(h.stateDir, offerSerial)
	if err != nil || !ok || wrec.Lend.Phase != store.LendPhaseActive {
		t.Fatalf("expected active watch record after claim: ok=%v err=%v rec=%+v", ok, err, wrec)
	}

	// Stop the watch-along via its control revoke callback; parent must survive!
	h.revokeMu.Lock()
	rev := h.revoke
	h.revokeMu.Unlock()
	if err := rev(envelope.CodePreempted); err != nil {
		t.Fatalf("revoke watch: %v", err)
	}
	select {
	case <-run.done:
	case <-ctx.Done():
		t.Fatal("timeout waiting for watch worker exit after stop")
	}

	if _, ok, _ := store.ReadWatchRaw(h.stateDir, offerSerial); ok {
		t.Fatalf("watch record should be deleted after stop")
	}
	gotParent, ok, err = store.ReadLeaseRaw(h.stateDir, offerSerial)
	if err != nil || !ok || gotParent.LeaseID != parent.LeaseID || gotParent.Fence != parent.Fence {
		t.Fatalf("parent lease did not survive watch stop: ok=%v err=%v rec=%+v", ok, err, gotParent)
	}
}

func TestWatchOfferExclusivityRightsClampingAndMutex(t *testing.T) {
	h := newOfferHarness(t)
	h.devices = func() []lend.DeviceOption {
		return []lend.DeviceOption{
			{Serial: offerSerial, State: "device", Model: "Pixel_9", TransportID: 7},
			{Serial: "emulator-5554", State: "device", Model: "Emu", DeviceKind: tunnel.DeviceKindEmulator, TransportID: 8},
		}
	}
	parent := seedLocalParentLease(t, h.stateDir, offerSerial, tunnel.PlatformAndroid, tunnel.DeviceKindPhysical, "agent-owner", 90*time.Second)

	wc := h.config(lend.OfferTerms{Rights: lend.RightsView, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, RequireScreen: true, TTL: time.Minute}, time.Minute).WorkerConfig

	// 1. Different principal is refused with held_by_other (slot exclusivity intact).
	_, _, _, err := lend.PreviewWatchOfferDevice(context.Background(), wc, lend.AttachLeaseTarget{
		LeaseID: parent.LeaseID,
		Owner:   "other-agent",
	}, lend.OfferSelector{}, lend.RightsView, true, 5*time.Minute, 15*time.Minute)
	if err == nil || envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("other principal err = %v, want held_by_other", err)
	}

	// 2. Disallowed rights (debug, info) are refused with invalid_input.
	for _, r := range []lend.Rights{lend.RightsDebug, lend.RightsInfo} {
		_, _, _, err := lend.PreviewWatchOfferDevice(context.Background(), wc, lend.AttachLeaseTarget{
			LeaseID: parent.LeaseID,
			Owner:   "agent-owner",
		}, lend.OfferSelector{}, r, true, time.Minute, time.Minute)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("rights=%s err = %v, want invalid_input", r, err)
		}
	}

	// 3. Same principal succeeds and clamps both claim window and TTL to parent remaining time (<= 90s).
	_, effWin, effTTL, err := lend.PreviewWatchOfferDevice(context.Background(), wc, lend.AttachLeaseTarget{
		LeaseID: parent.LeaseID,
		Owner:   "agent-owner",
	}, lend.OfferSelector{}, lend.RightsInteract, true, 5*time.Minute, 15*time.Minute)
	if err != nil {
		t.Fatalf("PreviewWatchOfferDevice same principal: %v", err)
	}
	if effWin > 90*time.Second || effTTL > 90*time.Second {
		t.Fatalf("expected watch window/ttl clamped <= 90s, got win=%s ttl=%s", effWin, effTTL)
	}

	// 4. Start live watch on physical USB-OFFER-1:
	//    - a second concurrent watch on the same slot fails with resource_locked;
	//    - a normal remote lend on virtual emulator-5554 is blocked by M2 virtual-device mutex!
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := h.config(lend.OfferTerms{
		Rights:        lend.RightsView,
		Platform:      tunnel.PlatformAndroid,
		DeviceKind:    tunnel.DeviceKindPhysical,
		RequireScreen: true,
		TTL:           15 * time.Minute,
	}, 5*time.Minute)
	cfg.Selector = lend.OfferSelector{}
	cfg.AttachLease = &lend.AttachLeaseTarget{LeaseID: parent.LeaseID, Owner: "agent-owner"}
	run := h.start(ctx, cfg, true)
	select {
	case <-run.ready:
	case <-run.done:
		t.Fatalf("watch failed before ready: %v", run.err)
	case <-ctx.Done():
		t.Fatal("timeout waiting for watch ready")
	}

	_, _, _, dupErr := lend.PreviewWatchOfferDevice(ctx, wc, lend.AttachLeaseTarget{
		LeaseID: parent.LeaseID,
		Owner:   "agent-owner",
	}, lend.OfferSelector{}, lend.RightsView, true, time.Minute, time.Minute)
	if dupErr == nil || envelope.As(dupErr).Code != envelope.CodeResourceLocked {
		t.Fatalf("second concurrent watch err = %v, want resource_locked", dupErr)
	}

	_, emuErr := lend.PreviewOfferDevice(ctx, wc, lend.OfferSelector{Device: "emulator-5554"}, lend.RightsInteract, true)
	if emuErr == nil || !lend.IsVirtualMutexError(emuErr) {
		t.Fatalf("remote virtual lend during active watch err = %v, want virtual_device_exclusive", emuErr)
	}

	cancel()
	<-run.done
}

func TestWatchOfferAutoRevokesWhenParentLeaseDeleted(t *testing.T) {
	h := newOfferHarness(t)
	parent := seedLocalParentLease(t, h.stateDir, offerSerial, tunnel.PlatformAndroid, tunnel.DeviceKindPhysical, "agent-owner", 10*time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := h.config(lend.OfferTerms{
		Rights:        lend.RightsView,
		Platform:      tunnel.PlatformAndroid,
		DeviceKind:    tunnel.DeviceKindPhysical,
		RequireScreen: true,
		TTL:           5 * time.Minute,
	}, 2*time.Minute)
	cfg.Selector = lend.OfferSelector{}
	cfg.AttachLease = &lend.AttachLeaseTarget{LeaseID: parent.LeaseID, Owner: "agent-owner"}

	run := h.start(ctx, cfg, true)
	select {
	case <-run.ready:
	case <-run.done:
		t.Fatalf("watch offer failed before ready: %v", run.err)
	case <-ctx.Done():
		t.Fatal("timeout")
	}

	// Simulate parent local lease being released/removed out-of-band.
	if err := store.DeleteLease(h.stateDir, offerSerial); err != nil {
		t.Fatal(err)
	}

	select {
	case <-run.done:
	case <-time.After(3 * time.Second):
		t.Fatal("watch worker did not auto-revoke when parent lease disappeared")
	}
	if _, ok, _ := store.ReadWatchRaw(h.stateDir, offerSerial); ok {
		t.Fatalf("watch record should be cleaned up after parent disappearance")
	}
}
