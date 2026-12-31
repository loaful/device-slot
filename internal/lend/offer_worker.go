package lend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Lend offer claim window bounds (est9 ruling P3).
const (
	DefaultClaimWindow = 5 * time.Minute
	MinClaimWindow     = 10 * time.Second
)

// Offer-lifecycle audit events and history causes.
const (
	auditLendOffered      = "lend_offered"
	auditLendOfferExpired = "lend_offer_expired"
	auditLendOfferStopped = "lend_offer_stopped"
	auditLendOfferEnded   = "lend_offer_ended"

	// CauseOfferExpired: the claim window ended with no claim.
	CauseOfferExpired = "offer_expired"
	// CauseOfferUnserved: a claim arrived but the offer could not serve it.
	CauseOfferUnserved = "offer_unserved"
)

const (
	// offerPatience is how long the offer's request to wait at the broker again
	// may go without an answer before another one replaces it: four times as
	// long each time, so that a slow broker gets one through.
	offerPatience    = time.Second
	offerPatienceMax = 20 * time.Second
)

// OfferWorkerConfig configures one `lend offer` worker: the shared lend
// worker policy, the device selector, and the terms the offer freezes.
type OfferWorkerConfig struct {
	WorkerConfig
	BrokerURL   string
	ClaimWindow time.Duration
	Selector    OfferSelector
	Rights      Rights
	// RequireScreen is the offer's screen; false only with info rights.
	RequireScreen bool
	TTL           time.Duration
	// AttachLease, when non-nil, attaches this offer as a screen-only remote
	// watch-along to an active local slot lease owned by the same principal.
	AttachLease *AttachLeaseTarget
}

// OfferSelector picks the one device an offer reserves. The chosen device's
// exact platform and kind become the offer's frozen terms.
type OfferSelector struct {
	Platform PlatformFilter // empty: any
	Kind     KindFilter     // empty: any
	// Device optionally names the device: an exact serial, or the redacted
	// id a preview printed (iOS).
	Device string
}

// OfferReady is what the worker hands its launcher once the offer is
// reserved, audited, stoppable, and confirmed waiting on the broker. ClaimURL
// is the one bearer; everything else is non-secret.
type OfferReady struct {
	ClaimURL        string
	ClaimExpiresAt  time.Time
	Platform        string
	DeviceKind      string
	DeviceID        string // RedactedDeviceID: never a raw iOS UDID
	Model           string
	Rights          Rights
	RequireScreen   bool
	TTLSec          int
	LeaseID         string
	Fence           uint64
	AttachedLeaseID string
}

// String never prints the bearer.
func (r OfferReady) String() string {
	return fmt.Sprintf("OfferReady{lease=%s fence=%d device=%s rights=%s}", r.LeaseID, r.Fence, r.DeviceID, r.Rights)
}

// GoString never prints the bearer.
func (r OfferReady) GoString() string { return r.String() }

// RunOfferWorker runs one `lend offer` (spec §4.4):
//  1. mints the offer in memory and selects exactly one eligible device;
//  2. reserves it under pool.lock (phase offered, bumped fence, control
//     socket bound first) and audits `lend_offered`;
//  3. opens the broker wait and requires the broker's ready ack;
//  4. publish hands the launcher the claim URL and returns once the launcher
//     confirmed it printed it; until then no claim is served, and a missing
//     confirmation rolls the reservation back;
//  5. serves claims until the first matching ClaimRequest seals the offer,
//     re-waiting on the same rid after any attempt that did not;
//  6. activates the reservation under pool.lock and serves the lease through
//     the shared Direction 2 host session.
//
// Unclaimed expiry, `lend stop`, and failures release the lease with history
// and audit, keeping the fence.
func RunOfferWorker(ctx context.Context, cfg OfferWorkerConfig, publish func(OfferReady) error) (WorkerResult, error) {
	wc := cfg.WorkerConfig
	switch {
	case wc.StateDir == "":
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "lend offer worker requires stateDir")
	case wc.DiscoverDevices == nil || wc.HostDriver == nil || wc.StartControl == nil:
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend offer worker requires discovery, a host driver, and a control starter")
	case publish == nil:
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend offer worker requires a publisher")
	}
	window := cfg.ClaimWindow
	if window == 0 {
		window = DefaultClaimWindow
	}
	if window < MinClaimWindow || window > MaxClaimWindow || window%time.Second != 0 {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "claim window must be whole seconds in [%s, %s]", MinClaimWindow, MaxClaimWindow)
	}
	if cfg.TTL > wc.effectiveMaxTTL() {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "lease ttl %s exceeds the owner maximum %s", cfg.TTL, wc.effectiveMaxTTL())
	}
	broker := cfg.BrokerURL
	if len(wc.ConfiguredBrokers) > 0 {
		m, err := MatchConfiguredBroker(broker, wc.ConfiguredBrokers)
		if err != nil {
			return WorkerResult{}, err
		}
		broker = m
	}
	if reaper, ok := wc.HostDriver.(hostcap.OrphanReaper); ok && reaper != nil {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		ApplyOrphanReapResult(wc.StateDir, reaper.ReapOrphans(rctx, wc.StateDir), wc.now(), wc.pidAlive, wc.poolLockTimeout())
		rcancel()
	}

	// Termination and the Stop barrier exist before the control socket.
	termCh := make(chan termSignal, 4)
	signalTerm := func(sig termSignal) {
		select {
		case termCh <- sig:
		default:
		}
	}
	lgate := newLeaseGate()
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	var (
		phaseMu   sync.Mutex
		offered   = true
		stopped   bool
		expired   bool
		stopCode  envelope.Code
		activated bool
	)
	onControlRevoke := func(reason envelope.Code) error {
		cause, detail := CauseOwnerRevoked, "stopped via control socket"
		if reason == envelope.CodeLeaseExpired {
			cause, detail = CauseExpired, "lease deadline reached"
		}
		signalTerm(termSignal{cause: cause, detail: detail, code: reason})
		lgate.recordStopCause(tunnel.CloseCause(cause))
		phaseMu.Lock()
		if offered {
			stopped, stopCode = true, reason
			cancelWait()
		}
		phaseMu.Unlock()
		return lgate.Revoke(reason)
	}

	var (
		res       reservedGrant
		serial    string
		terms     OfferTerms
		effWindow = window
		sec       *OfferSecret
		claimURL  string
		err       error
	)
	if cfg.AttachLease != nil {
		if err := ValidateWatchAttachRights(cfg.Rights, cfg.RequireScreen); err != nil {
			return WorkerResult{}, err
		}
		var effTTL time.Duration
		res, serial, effWindow, effTTL, err = reserveWatchSlotInPool(ctx, reserveRequest{
			stateDir:      wc.StateDir,
			brokerURL:     broker,
			rights:        cfg.Rights,
			requireScreen: cfg.RequireScreen,
			ttl:           window,
			lockTimeout:   wc.poolLockTimeout(),
			nowFn:         wc.now,
			nowMono:       wc.NowMono,
			selfPID:       wc.selfPID(),
			pidAlive:      wc.pidAlive,
			discover:      wc.DiscoverDevices,
			startControl:  lgate.controlStarter(wc.StartControl),
			onRevoke:      onControlRevoke,
			transport:     store.LendTransport,
			ownerPrefix:   offerOwner,
			phase:         store.LendPhaseOffered,
		}, *cfg.AttachLease, cfg.Selector, window, cfg.TTL)
		if err != nil {
			return WorkerResult{}, mapOfferReserveError(err)
		}
		terms = OfferTerms{
			Rights: cfg.Rights, Platform: res.platform, DeviceKind: res.deviceKind,
			RequireScreen: cfg.RequireScreen, TTL: effTTL,
		}
		sec, err = NewOfferSecret(broker, effWindow, terms, res.startedAt)
		if err != nil {
			_ = rollbackReservedSlot(wc, serial, res, "", "lend", "lend-local", wc.ownerName(), "lend_rolled_back", res.caps.Profile, "offer_secret_failed")
			return WorkerResult{}, err
		}
		claimURL, err = sec.ClaimURL()
		if err != nil {
			_ = rollbackReservedSlot(wc, serial, res, "", "lend", "lend-local", wc.ownerName(), "lend_rolled_back", res.caps.Profile, "claim_url_failed")
			return WorkerResult{}, err
		}
	} else {
		chosen, err := SelectOfferDevice(ctx, wc, cfg.Selector)
		if err != nil {
			return WorkerResult{}, err
		}
		terms = OfferTerms{
			Rights: cfg.Rights, Platform: chosen.EffectivePlatform(), DeviceKind: chosen.EffectiveDeviceKind(),
			RequireScreen: cfg.RequireScreen, TTL: cfg.TTL,
		}
		sec, err = NewOfferSecret(broker, window, terms, wc.now())
		if err != nil {
			return WorkerResult{}, err
		}
		claimURL, err = sec.ClaimURL()
		if err != nil {
			return WorkerResult{}, err
		}
		platFilter := PlatformFilter(terms.Platform)
		kindFilter := sec.Offer.kindFilter()
		res, err = reserveSlotInPool(ctx, reserveRequest{
			stateDir:               wc.StateDir,
			serial:                 chosen.Serial,
			expectedPlatform:       chosen.EffectivePlatform(),
			expectedDeviceKind:     chosen.EffectiveDeviceKind(),
			expectedTransportID:    chosen.EffectiveTransportID(),
			expectedDeviceSet:      chosen.DeviceSet,
			expectedCoreDeviceID:   chosen.CoreDeviceID,
			expectedWDAEligibility: chosen.WDAEligibility,
			reqPlatformFilter:      platFilter,
			reqKindFilter:          kindFilter,
			brokerURL:              broker,
			rights:                 terms.Rights,
			requireScreen:          terms.RequireScreen,
			ttl:                    window, // the offered lease lives for the claim window
			lockTimeout:            wc.poolLockTimeout(),
			nowFn:                  wc.now,
			nowMono:                wc.NowMono,
			selfPID:                wc.selfPID(),
			pidAlive:               wc.pidAlive,
			discover:               wc.DiscoverDevices,
			startControl:           lgate.controlStarter(wc.StartControl),
			onRevoke:               onControlRevoke,
			transport:              store.LendTransport,
			ownerPrefix:            offerOwner,
			phase:                  store.LendPhaseOffered,
		})
		if err != nil {
			return WorkerResult{}, mapOfferReserveError(err)
		}
		serial = chosen.Serial
	}

	// For a local-lease watch-along, monitor the parent local lease across the
	// entire offer+active lifecycle so expiry or release ends the watch cleanly.
	var stopParentWatch func()
	if res.attachedWatch {
		pwCtx, pwCancel := context.WithCancel(ctx)
		pwDone := make(chan struct{})
		go func() {
			defer close(pwDone)
			watchParentLease(pwCtx, wc.StateDir, serial, res.parentLeaseID, res.parentFence, res.parentOwner, wc.now, wc.pidAlive, func(reason envelope.Code) {
				_ = onControlRevoke(reason)
			})
		}()
		stopParentWatch = func() {
			pwCancel()
			<-pwDone
		}
		defer stopParentWatch()
	}

	deviceID := RedactedDeviceID(res.platform, serial)
	owner := wc.ownerName()
	var callerFP string
	var rollbackErr error
	endOffer := func(event, cause, detail string) error {
		relErr := rollbackReservedSlot(wc, serial, res, callerFP, "lend", "lend-local", owner, event, res.caps.Profile, detail)
		now := wc.now().UTC()
		histErr := AppendHistory(wc.StateDir, HistoryEntry{
			Timestamp: now.Format(time.RFC3339), LeaseID: res.leaseID, Platform: res.platform, DeviceKind: res.deviceKind,
			Serial: deviceID, Model: res.model, Fence: res.fence, Rights: terms.Rights, CallerFP: callerFP,
			Broker: broker, Cause: cause, Detail: detail, StartedAt: res.startedAt.Format(time.RFC3339),
			EndedAt: now.Format(time.RFC3339), ExpiresAt: res.expiresWall.Format(time.RFC3339),
		})
		return errors.Join(relErr, histErr)
	}

	if aerr := appendSessionAudit(wc, auditLendOffered, "lend-local", owner, "lend", "", deviceID, res.platform, res.deviceKind, leaseCodecFor(res.platform, res.caps), string(res.wdaEligibility), res.leaseID, res.fence, string(res.caps.Profile), []string{string(terms.Rights)}, "anyone holding the claim link", fmt.Sprintf("ttl=%ds claim_window=%ds broker=%s", int(terms.TTL/time.Second), int(effWindow/time.Second), broker)); aerr != nil {
		_ = rollbackReservedSlot(wc, serial, res, "", "lend", "lend-local", owner, "lend_rolled_back", res.caps.Profile, "audit_persistence_failed")
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "persist lend offer audit entry: %v", aerr)
	}

	// The claim window, on wall and monotonic clocks, ends the wait.
	offerDL := tunnel.NewDualDeadline("offer-"+sec.Offer.RID, time.Unix(sec.Offer.ExpiresAtUnix, 0).UTC(), sec.Remaining(wc.now()), wc.now, wc.NowMono)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		watchDualDeadline(waitCtx, offerDL, func() {
			phaseMu.Lock()
			if offered {
				expired = true
				cancelWait()
			}
			phaseMu.Unlock()
		})
	}()
	defer func() { cancelWait(); <-watchDone }()
	// offerEnd classifies an unclaimed end and releases the offer.
	offerEnd := func(cause error) error {
		phaseMu.Lock()
		isStopped, isExpired, code := stopped, expired, stopCode
		phaseMu.Unlock()
		terminated := ctx.Err() != nil
		switch {
		case isStopped || terminated:
			detail := "stopped before claim"
			if !isStopped {
				detail = "worker terminated before claim"
			}
			if err := endOffer(auditLendOfferStopped, CauseOwnerRevoked, detail); err != nil {
				return err
			}
			if code == "" {
				code = envelope.CodePreempted
			}
			return envelope.New(code, "lend offer stopped before it was claimed")
		case isExpired || offerDL.IsExpired():
			if err := endOffer(auditLendOfferExpired, CauseOfferExpired, "claim window ended unclaimed"); err != nil {
				return err
			}
			return envelope.New(envelope.CodeDeviceCodeExpired, "lend offer expired unclaimed")
		default:
			if err := endOffer(auditLendOfferEnded, CauseOfferUnserved, offerEndDetail(cause, res.platform, serial, deviceID)); err != nil {
				return errors.Join(cause, err)
			}
			return cause
		}
	}

	// The answer to a claimer is a large packet. No claimer waits yet.
	padding := http.Header{"X-Padding": {strings.Repeat("0", relayproto.LargePacket)}}
	ws, err := dialClaimOffer(waitCtx, sec, wc.now(), wc.HTTPClient, padding)
	if err != nil {
		return WorkerResult{}, offerEnd(err)
	}
	closeWS := func() { _ = ws.CloseNow() }

	if err := publish(OfferReady{
		ClaimURL: claimURL, ClaimExpiresAt: time.Unix(sec.Offer.ExpiresAtUnix, 0).UTC(),
		Platform: res.platform, DeviceKind: res.deviceKind, DeviceID: deviceID, Model: res.model,
		Rights: terms.Rights, RequireScreen: terms.RequireScreen, TTLSec: int(terms.TTL / time.Second),
		LeaseID: res.leaseID, Fence: res.fence, AttachedLeaseID: res.parentLeaseID,
	}); err != nil {
		closeWS()
		_ = endOffer(auditLendOfferEnded, CauseOfferUnserved, "not_published")
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend offer was not published; rolled back")
	}

	var granted *reservedGrant
	picker := func(pctx context.Context, cr ClaimRequest) (ProviderDecision, error) {
		// Validation before the seal: a Deny here leaves the offer claimable
		// and records no claimer.
		if _, ierr := IntersectTransport(cr.Transport, wc.effectiveTransport()); ierr != nil {
			return ProviderDecision{Deny: true, DenyCode: envelope.CodeCapabilityUnsupported}, nil
		}
		phaseMu.Lock()
		if !offered || stopped || expired {
			phaseMu.Unlock()
			return ProviderDecision{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend offer ended before the claim")
		}
		offered = false
		phaseMu.Unlock()
		callerFP = tunnel.KeyFingerprint(cr.CallerPub)
		grantTTL := terms.TTL
		if res.attachedWatch {
			var aerr error
			grantTTL, aerr = activateWatchOffer(pctx, wc, serial, &res, callerFP, terms.TTL)
			if aerr != nil {
				return ProviderDecision{}, aerr
			}
		} else {
			if err := activateOffer(pctx, wc, serial, &res, callerFP, terms.TTL); err != nil {
				return ProviderDecision{}, err
			}
		}
		activated = true
		if aerr := appendSessionAudit(wc, "lend_granted", "lend-local", owner, "lend", callerFP, deviceID, res.platform, res.deviceKind, leaseCodecFor(res.platform, res.caps), string(res.wdaEligibility), res.leaseID, res.fence, string(res.caps.Profile), []string{string(terms.Rights)}, "anyone using the claimer's computer account", fmt.Sprintf("ttl=%ds broker=%s claim=1", int(grantTTL/time.Second), broker)); aerr != nil {
			return ProviderDecision{}, envelope.New(envelope.CodeInternal, "persist lend audit entry: %v", aerr)
		}
		ownerSTUN := wc.effectiveSTUN()
		var props map[string]string
		if terms.Rights.AllowsDeviceProps() {
			props = res.deviceProps
		}
		grant, hostPriv, _, gerr := BuildSignedClaimGrant(cr, GrantSpec{
			Platform: res.platform, DeviceKind: res.deviceKind, WDAEligibility: res.wdaEligibility,
			Slot: serial, Serial: serial, Executor: "lend", LeaseID: res.leaseID, Fence: res.fence,
			Rights: terms.Rights, TTL: grantTTL, IssuedAt: res.startedAt,
			OwnerTransport: wc.effectiveTransport(), OwnerSTUN: &ownerSTUN, DeviceProps: props,
			HostKey: sec.OfferPriv,
		})
		if gerr != nil {
			return ProviderDecision{}, gerr
		}
		res.grant, res.hostPriv = grant, hostPriv
		res.rights, res.ttl = terms.Rights, grantTTL
		granted = &res
		return ProviderDecision{
			Grant:              grant,
			CheckLeaseDeadline: res.leaseDL.Check,
			OnRollback:         func() { rollbackErr = endOffer("lend_rolled_back", CauseOfferUnserved, "caller_accept_failed") },
		}, nil
	}

	sigCtx, cancelSig := context.WithCancel(ctx)
	var bootRes *BootstrapResult
	for {
		conn := WSToNetConn(sigCtx, ws)
		bootRes, err = RunOfferBootstrap(waitCtx, conn, sec, ProviderBootstrapOptions{
			Now: wc.now, HandshakeTimeout: wc.HandshakeTimeout, AcceptTimeout: wc.AcceptTimeout,
			OpenRelay: wc.relayOpener(), HTTPClient: wc.HTTPClient,
		}, picker)
		if err == nil {
			break
		}
		var cbe *ClaimBootstrapError
		fresh := errors.As(err, &cbe) && cbe.Fresh
		_ = conn.Close()
		closeWS()
		if fresh && waitCtx.Err() == nil && !offerDL.IsExpired() {
			ws, err = redialClaimOffer(waitCtx, sec, wc)
			if err == nil {
				continue
			}
		}
		cancelSig()
		switch {
		case rollbackErr != nil:
			return WorkerResult{}, errors.Join(err, rollbackErr)
		case activated && granted != nil:
			// The Grant went out: OnRollback already released the lease.
			return WorkerResult{}, err
		case activated:
			return WorkerResult{}, errors.Join(err, endOffer("lend_rolled_back", CauseOfferUnserved, offerEndDetail(err, res.platform, serial, deviceID)))
		}
		phaseMu.Lock()
		offered = true // nothing activated: the offer ends unclaimed
		phaseMu.Unlock()
		return WorkerResult{}, offerEnd(err)
	}
	if granted == nil || bootRes == nil || granted.grant == nil {
		cancelSig()
		closeWS()
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "claim bootstrap succeeded without an activated grant")
	}
	cancelWait()
	<-watchDone
	closeBoot := func() {
		cancelSig()
		closeWS()
	}
	if bootRes.Signaling != nil {
		bootRes.Signaling.cleanup = closeBoot
	}
	defer func() {
		if bootRes.Signaling != nil {
			_ = bootRes.Close()
		} else {
			closeBoot()
		}
	}()
	return serveGrantedHostSession(ctx, wc, broker, callerFP, bootRes, granted, termCh, signalTerm, lgate, "lend", "lend-local", owner, "lend_ended")
}

// offerOwner is the lease owner of an offered (unclaimed) reservation; the
// activation rewrites it to "lend:<claimer fingerprint>".
const offerOwner = "lend:offer"

func offerEndDetail(err error, platform, rawSerial, deviceID string) string {
	if err == nil {
		return "ended"
	}
	ae := envelope.As(err)
	code := string(ae.Code)
	msg := strings.Join(strings.Fields(sanitize.Strip(ae.Message)), " ")
	if platform == tunnel.PlatformIOS && rawSerial != "" && deviceID != "" {
		msg = strings.ReplaceAll(msg, rawSerial, deviceID)
	}
	if msg == "" || msg == code {
		return code
	}
	const maxDetail = 200
	detail := code + ": " + msg
	if len(detail) > maxDetail {
		detail = detail[:maxDetail]
	}
	return detail
}

// redialClaimOffer re-enters the broker wait on the same rid after an attempt
// that left the offer claimable. The broker may still count the old pairing (a
// brief 409), and a request or its answer may get lost: none of that ends the
// offer, which goes on until its window does.
func redialClaimOffer(ctx context.Context, sec *OfferSecret, wc WorkerConfig) (*websocket.Conn, error) {
	patience, backoff := offerPatience, 25*time.Millisecond
	for {
		// The time counts from the request on, not for its connection.
		actx, cancel := context.WithTimeout(ctx, offerPatienceMax)
		ws, err := DialClaimOffer(relayproto.WithAsked(actx, func() { time.AfterFunc(patience, cancel) }), sec, wc.now(), wc.HTTPClient)
		if err == nil {
			cancel()
			return ws, nil
		}
		if actx.Err() != nil { // no answer: it may also be slow
			patience = min(4*patience, offerPatienceMax)
		}
		cancel()
		if sec.Remaining(wc.now()) <= 0 {
			return nil, err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}

// SelectOfferDevice discovers devices (read-only on pool state) and picks
// the one an offer reserves: an optional selector names a serial or a
// redacted id, and exactly one eligible candidate must remain.
func SelectOfferDevice(ctx context.Context, wc WorkerConfig, sel OfferSelector) (DeviceOption, error) {
	devices, err := wc.DiscoverDevices(ctx, PlatformFilterAll)
	if err != nil {
		return DeviceOption{}, err
	}
	devices, err = FilterAndAnnotateDevicesForFilter(ctx, wc.StateDir, devices, sel.Platform, sel.Kind, wc.now(), wc.pidAlive)
	if err != nil {
		return DeviceOption{}, err
	}
	return selectOfferDevice(devices, sel.Device)
}

// PreviewOfferDevice is `lend offer --dry-run`: the device SelectOfferDevice
// picks, checked for readiness and for the rights' capabilities the way the
// live reservation checks them, with nothing reserved, so a dry run and a
// live offer refuse the same device with the same error.
func PreviewOfferDevice(ctx context.Context, wc WorkerConfig, sel OfferSelector, rights Rights, requireScreen bool) (DeviceOption, error) {
	d, err := SelectOfferDevice(ctx, wc, sel)
	if err != nil {
		return DeviceOption{}, err
	}
	plat := d.EffectivePlatform()
	if _, err := verifyDeviceIdentity(&d, plat, d.EffectiveDeviceKind(), deviceIdentity{serial: d.Serial}); err != nil {
		return DeviceOption{}, mapOfferReserveError(err)
	}
	wdaEligible := plat == tunnel.PlatformAndroid || d.WDAEligibility == hostcap.WDAEligible
	if _, err := rights.CapabilitiesFor(plat, wdaEligible, requireScreen); err != nil {
		return DeviceOption{}, mapOfferReserveError(err)
	}
	return d, nil
}

func selectOfferDevice(devices []DeviceOption, selector string) (DeviceOption, error) {
	var matches []DeviceOption
	for _, d := range devices {
		if selector != "" && d.Serial != selector && RedactedDeviceID(d.EffectivePlatform(), d.Serial) != selector {
			continue
		}
		matches = append(matches, d)
	}
	if selector != "" {
		// A redacted id must name one device, never a collision.
		seen := map[string]int{}
		for _, d := range matches {
			seen[d.Serial]++
		}
		if len(seen) > 1 {
			return DeviceOption{}, envelope.New(envelope.CodeAmbiguousSlot, "device selector matches %d devices", len(seen))
		}
	}
	var eligible []DeviceOption
	for _, d := range matches {
		if !d.Busy {
			eligible = append(eligible, d)
		}
	}
	switch {
	case len(eligible) == 1:
		return eligible[0], nil
	case len(eligible) > 1:
		ids := make([]string, 0, len(eligible))
		for _, d := range eligible {
			ids = append(ids, RedactedDeviceID(d.EffectivePlatform(), d.Serial))
		}
		return DeviceOption{}, envelope.New(envelope.CodeAmbiguousSlot, "%d devices match; name one with --device", len(eligible)).
			WithDetails(map[string]any{"candidates": ids})
	case len(matches) > 0:
		return DeviceOption{}, busyDeviceError(matches[0])
	default:
		return DeviceOption{}, envelope.New(envelope.CodeNotFound, "no attached device matches the offer")
	}
}

func busyDeviceError(d DeviceOption) error {
	id := RedactedDeviceID(d.EffectivePlatform(), d.Serial)
	switch {
	case d.BusyReason == DenyReasonVirtualDeviceExclusive:
		return VirtualMutexError()
	case strings.HasPrefix(d.BusyReason, "cleanup_pending"):
		return envelope.New(envelope.CodeCleanupPending, "device %s is parked as cleanup_pending", id)
	case strings.HasPrefix(d.BusyReason, "revocation pending"):
		return envelope.New(envelope.CodeResourceLocked, "device %s has a revocation pending", id)
	default:
		return envelope.New(envelope.CodeHeldByOther, "device %s is currently leased", id)
	}
}

func mapOfferReserveError(err error) error {
	switch {
	case IsWDAUnavailableError(err):
		return envelope.New(envelope.CodeCapabilityUnsupported, "the device cannot serve a screen: WebDriverAgent is not prepared (%s)", DenyReasonWDAUnavailable).
			WithNextAction("device-slot lend setup --ios")
	case IsNoMatchingDeviceError(err):
		return envelope.New(envelope.CodeNotFound, "no attached device matches the offer")
	}
	return err
}

// activateOffer turns the offered reservation into the claimer's lease under
// pool.lock (spec §4.4): the same record, generation, and phase; no
// cleanup_pending or revocation pending; the virtual-device mutex excluding
// itself; and an unchanged device identity. It records the claimer, re-anchors
// the lease budget once, and keeps lease_id, fence, control socket, and gate.
func activateOffer(ctx context.Context, wc WorkerConfig, serial string, res *reservedGrant, callerFP string, ttl time.Duration) error {
	h, err := lock.Acquire(ctx, wc.StateDir, wc.poolLockTimeout())
	if err != nil {
		return err
	}
	defer h.Release()
	now := wc.now().UTC()
	rec, ok, err := store.ReadLeaseRaw(wc.StateDir, serial)
	if err != nil {
		return err
	}
	if !ok || rec.LeaseID != res.leaseID || rec.Fence != res.fence || rec.Lend == nil || rec.Lend.Phase != store.LendPhaseOffered {
		return envelope.New(envelope.CodeSuperseded, "the offered lease is no longer this worker's")
	}
	live, err := store.ReadAndReapLeases(wc.StateDir, now, wc.pidAlive, true)
	if err != nil {
		return err
	}
	effCleanup, err := store.ReadEffectiveCleanupPending(wc.StateDir, now, wc.pidAlive)
	if err != nil {
		return err
	}
	if _, parked := effCleanup[serial]; parked {
		return envelope.New(envelope.CodeCleanupPending, "the offered device is parked as cleanup_pending")
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(wc.StateDir, now, wc.pidAlive)
	if err != nil {
		return err
	}
	watches, err := store.ReadAndReapWatches(wc.StateDir, live, now, wc.pidAlive, false)
	if err != nil {
		return err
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
		return VirtualMutexError()
	}
	vctx, vcancel := context.WithTimeout(ctx, defaultPhoneVerifyTimeout)
	// Only where the offered device can be: the Caller waits for this, and to
	// list the devices of the other platform takes up to a second.
	fresh, err := wc.DiscoverDevices(vctx, PlatformFilter(res.platform))
	vcancel()
	if err != nil {
		return err
	}
	var chosen *DeviceOption
	for i := range fresh {
		if fresh[i].Serial == serial {
			chosen = &fresh[i]
			break
		}
	}
	if chosen == nil {
		return envelope.New(envelope.CodeSlotOffline, "the offered device is no longer attached")
	}
	if chosen.EffectivePlatform() != res.platform || chosen.EffectiveDeviceKind() != res.deviceKind {
		return envelope.New(envelope.CodeSlotOffline, "the offered device changed")
	}
	tid, err := verifyDeviceIdentity(chosen, res.platform, res.deviceKind, deviceIdentity{
		serial: serial, transportID: res.transportID, deviceSet: res.deviceSet,
		coreDeviceID: res.coreDeviceID, wdaEligibility: res.wdaEligibility,
	})
	if err != nil {
		return err
	}

	ttlSec := int(ttl / time.Second)
	expiresWall := time.Unix(now.Unix()+int64(ttlSec), 0).UTC()
	rec.Owner = "lend:" + callerFP
	rec.Lend.CallerFP = callerFP
	rec.Lend.Phase = store.LendPhaseActive
	rec.CreatedAt = now.Format(time.RFC3339)
	rec.TTLSec = ttlSec
	rec.ExpiresEpoch = expiresWall.Unix()
	rec.ExpiresAt = expiresWall.Format(time.RFC3339)
	if err := store.WriteLeaseAtomic(wc.StateDir, serial, rec); err != nil {
		return err
	}
	res.transportID = tid
	res.requiresBoot = chosen.RequiresBoot
	res.startedAt = now
	res.expiresWall = expiresWall
	res.leaseDL = tunnel.NewDualDeadline(res.leaseID, expiresWall, ttl, wc.now, wc.NowMono)
	return nil
}
