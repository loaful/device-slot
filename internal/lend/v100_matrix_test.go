package lend_test

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestV100MatrixA1RightsAndWDAEligibility verifies every cell of the v1.0.0
// spec §2.3 rights -> caps validity table through BuildSignedGrant and
// VerifyGrant across all four device kinds and all five §7 WDA eligibility
// states.
func TestV100MatrixA1RightsAndWDAEligibility(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://broker.example.test/slot"

	type devTarget struct {
		platform string
		kind     string
		serial   string
	}
	targets := []devTarget{
		{tunnel.PlatformAndroid, tunnel.DeviceKindPhysical, "USB-A1-01"},
		{tunnel.PlatformAndroid, tunnel.DeviceKindEmulator, "emulator-5554"},
		{tunnel.PlatformIOS, tunnel.DeviceKindSimulator, "589C0CBE-9DBE-4537-8961-C899FAAAF66C"},
		{tunnel.PlatformIOS, tunnel.DeviceKindPhysical, "00008140-0011223344556677"},
	}
	rightsList := []lend.Rights{lend.RightsInfo, lend.RightsView, lend.RightsInteract, lend.RightsDebug}
	wdaStates := []hostcap.WDAEligibility{
		hostcap.WDAEligible,
		hostcap.WDANotBuilt,
		hostcap.WDAUnsigned,
		hostcap.WDADeviceLocked,
		hostcap.WDADeveloperModeOff,
	}

	for _, tgt := range targets {
		eligList := []hostcap.WDAEligibility{""}
		if tgt.platform == tunnel.PlatformIOS {
			eligList = wdaStates
		}
		for _, rights := range rightsList {
			reqScreenCases := []bool{false}
			switch rights {
			case lend.RightsView, lend.RightsInteract:
				reqScreenCases = []bool{true}
			case lend.RightsDebug:
				reqScreenCases = []bool{false, true}
			}
			for _, wda := range eligList {
				for _, reqScreen := range reqScreenCases {
					name := tgt.platform + "_" + tgt.kind + "_" + string(rights)
					if wda != "" {
						name += "_" + string(wda)
					}
					if reqScreen {
						name += "_reqscreen"
					}
					t.Run(name, func(t *testing.T) {
						sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
						if err != nil {
							t.Fatal(err)
						}
						offer, err := lend.NewCallerOffer(sec, rights, 2*time.Minute, "", lend.CallerOfferOptions{
							Now:           func() time.Time { return now },
							Transport:     lend.TransportRelay,
							Platform:      lend.PlatformFilterAll,
							Kind:          lend.KindFilterAny,
							RequireScreen: reqScreen,
						})
						if err != nil {
							t.Fatalf("NewCallerOffer: %v", err)
						}

						g, _, _, err := lend.BuildSignedGrant(offer.Request, lend.GrantSpec{
							Platform:       tgt.platform,
							DeviceKind:     tgt.kind,
							WDAEligibility: wda,
							Serial:         tgt.serial,
							LeaseID:        "sl-a1-1",
							Fence:          1,
							Rights:         rights,
							TTL:            2 * time.Minute,
							IssuedAt:       now,
							OwnerTransport: lend.TransportRelay,
						})

						wdaOK := tgt.platform == tunnel.PlatformAndroid || wda == hostcap.WDAEligible
						wantDenyWDA := tgt.platform == tunnel.PlatformIOS && !wdaOK && (rights == lend.RightsView || rights == lend.RightsInteract || reqScreen)
						if wantDenyWDA {
							if err == nil || !lend.IsWDAUnavailableError(err) {
								t.Fatalf("expected wda_unavailable refusal, got grant=%v err=%v", g, err)
							}
							return
						}
						if err != nil {
							t.Fatalf("BuildSignedGrant unexpected error: %v", err)
						}
						if err := lend.VerifyGrant(g, offer.Request, now.Add(time.Second)); err != nil {
							t.Fatalf("VerifyGrant failed on valid cell: %v", err)
						}

						var wantCaps []tunnel.CapID
						switch rights {
						case lend.RightsInfo:
							wantCaps = []tunnel.CapID{tunnel.CapInfo}
						case lend.RightsView, lend.RightsInteract:
							wantCaps = []tunnel.CapID{tunnel.CapInfo, tunnel.CapScreen}
						case lend.RightsDebug:
							if tgt.platform == tunnel.PlatformAndroid {
								wantCaps = []tunnel.CapID{tunnel.CapADB, tunnel.CapInfo, tunnel.CapScreen}
							} else if wdaOK {
								wantCaps = []tunnel.CapID{tunnel.CapInfo, tunnel.CapIOS, tunnel.CapScreen}
							} else {
								wantCaps = []tunnel.CapID{tunnel.CapInfo, tunnel.CapIOS}
							}
						}
						if !slices.Equal(g.Ticket.Caps, wantCaps) {
							t.Fatalf("caps = %v, want %v", g.Ticket.Caps, wantCaps)
						}
						if g.Ticket.Platform != tgt.platform || g.Ticket.DeviceKind != tgt.kind {
							t.Fatalf("ticket (%s/%s) != target (%s/%s)", g.Ticket.Platform, g.Ticket.DeviceKind, tgt.platform, tgt.kind)
						}
					})
				}
			}
		}
	}
}

// TestV100MatrixA2LendFiltersAndVerifyGrant verifies Matrix Row A2:
//   - lend/8 ALPN rejects v7 peers cleanly at TLS handshake;
//   - Provider picker filters strictly to devices matching (platform, kind);
//   - Caller VerifyGrant rejects out-of-filter grants and screenless grants
//     under require_screen=true before sending Accept;
//   - iOS WDA-ineligible screen requests deny over the wire with
//     capability_unsupported / wda_unavailable.
func TestV100MatrixA2LendFiltersAndVerifyGrant(t *testing.T) {
	now := time.Now().UTC()
	_, brokerURL := startTestLendBroker(t)

	allDevices := []lend.DeviceOption{
		{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, Serial: "USB-PHYS-1", State: "device", Model: "Pixel_9", TransportID: 1},
		{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, Serial: "emulator-5554", State: "device", Model: "Emu_35", TransportID: 2},
		{Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindSimulator, Serial: "589C0CBE-9DBE-4537-8961-C899FAAAF66C", State: "booted", Model: "iPhone 17 Pro", DeviceSet: "/tmp/sim-set", WDAEligibility: hostcap.WDANotBuilt},
		{Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindPhysical, Serial: "00008140-0011223344556677", State: "device", Model: "Lab iPhone", CoreDeviceID: "F1C710A1-81F7-4BAA-8F11-102030405060", WDAEligibility: hostcap.WDAEligible},
	}

	// 1. Provider picker receives ONLY devices matching each (platform, kind) pair.
	filterCases := []struct {
		platform lend.PlatformFilter
		kind     lend.KindFilter
		want     []string
	}{
		{lend.PlatformFilterAll, lend.KindFilterAny, []string{"USB-PHYS-1", "emulator-5554", "589C0CBE-9DBE-4537-8961-C899FAAAF66C", "00008140-0011223344556677"}},
		{lend.PlatformFilterAll, lend.KindFilterPhysical, []string{"USB-PHYS-1", "00008140-0011223344556677"}},
		{lend.PlatformFilterAll, lend.KindFilterSimulator, []string{"emulator-5554", "589C0CBE-9DBE-4537-8961-C899FAAAF66C"}},
		{lend.PlatformFilterAndroid, lend.KindFilterAny, []string{"USB-PHYS-1", "emulator-5554"}},
		{lend.PlatformFilterAndroid, lend.KindFilterPhysical, []string{"USB-PHYS-1"}},
		{lend.PlatformFilterAndroid, lend.KindFilterSimulator, []string{"emulator-5554"}},
		{lend.PlatformFilterIOS, lend.KindFilterAny, []string{"589C0CBE-9DBE-4537-8961-C899FAAAF66C", "00008140-0011223344556677"}},
		{lend.PlatformFilterIOS, lend.KindFilterPhysical, []string{"00008140-0011223344556677"}},
		{lend.PlatformFilterIOS, lend.KindFilterSimulator, []string{"589C0CBE-9DBE-4537-8961-C899FAAAF66C"}},
	}
	for _, fc := range filterCases {
		t.Run("picker_"+string(fc.platform)+"_"+string(fc.kind), func(t *testing.T) {
			stateDir := shortWorkerDir(t, "ds-a2-flt-")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
			if err != nil {
				t.Fatal(err)
			}
			waiting := make(chan struct{}, 2)
			offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
				Transport: lend.TransportRelay,
				Platform:  fc.platform,
				Kind:      fc.kind,
				OnWaiting: func() {
					select {
					case waiting <- struct{}{}:
					default:
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			offerCtx, offerCancel := context.WithCancel(ctx)
			defer offerCancel()
			go func() { _, _ = offer.WaitForGrant(offerCtx, nil) }()
			<-waiting

			var gotPrompt lend.ConsentPrompt
			_, err = lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return allDevices, nil },
				StartControl:      startTestControl,
				Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
					gotPrompt = p
					return lend.ConsentSelection{Action: lend.ActionCancel}, nil
				}),
			})
			if envelope.As(err).Code != envelope.CodeLeaseNotApproved {
				t.Fatalf("cancel worker = %v, want lease_not_approved", err)
			}
			if gotPrompt.PlatformFilter != fc.platform || gotPrompt.KindFilter != fc.kind {
				t.Fatalf("prompt filters = (%s,%s), want (%s,%s)", gotPrompt.PlatformFilter, gotPrompt.KindFilter, fc.platform, fc.kind)
			}
			gotSerials := make([]string, 0, len(gotPrompt.Devices))
			for _, d := range gotPrompt.Devices {
				gotSerials = append(gotSerials, d.Serial)
			}
			if !slices.Equal(gotSerials, fc.want) {
				t.Fatalf("picker saw %v, want %v", gotSerials, fc.want)
			}
		})
	}

	// 2. Caller VerifyGrant MUST reject out-of-filter grants and screenless
	// grants under require_screen=true even if a rogue Provider signs a valid
	// Ticket with matching GrantDigest.
	t.Run("caller_verify_grant_rejects_mismatched_grants", func(t *testing.T) {
		forgeGrant := func(t *testing.T, req lend.Request, plat, kind, serial string, caps tunnel.Capabilities) *lend.Grant {
			t.Helper()
			hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
			if err != nil {
				t.Fatal(err)
			}
			hostEph, err := tunnel.GenerateX25519Keypair()
			if err != nil {
				t.Fatal(err)
			}
			reqHash, err := lend.CanonicalRequestHash(req)
			if err != nil {
				t.Fatal(err)
			}
			exp := now.Add(2 * time.Minute).Unix()
			digest, err := lend.ComputeGrantDigest(lend.GrantDigestParams{
				RequestHash:        reqHash,
				RID:                req.RID,
				BrokerID:           req.BrokerID,
				CallerPub:          req.CallerPub,
				RecipientPub:       req.RecipientPub,
				CallerDataPub:      req.CallerDataPub,
				HostDataPub:        hostEph.PublicKey().Bytes(),
				HostPubKey:         hostPub,
				Platform:           plat,
				DeviceKind:         kind,
				Serial:             serial,
				RightsVersion:      lend.RightsVersion,
				Rights:             req.Rights,
				AllowScreen:        caps.AllowScreen,
				AllowScreenInput:   caps.AllowScreenInput,
				LeaseID:            "sl-forged-1",
				Fence:              1,
				ExpiresAtUnix:      exp,
				EffectiveTransport: lend.TransportRelay,
				EffectiveSTUN:      false,
			})
			if err != nil {
				t.Fatal(err)
			}
			tk := &tunnel.Ticket{
				Platform:      plat,
				DeviceKind:    kind,
				LeaseID:       "sl-forged-1",
				HostID:        "lend-forged",
				Slot:          serial,
				Serial:        serial,
				Fence:         1,
				Diskless:      true,
				CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
				Executor:      "lend",
				TrustMode:     "shared_uid",
				Capabilities:  caps,
				HostPubKey:    hostPub,
				HostEphPubKey: hostEph.PublicKey().Bytes(),
				CallerPubKey:  append([]byte(nil), req.CallerDataPub...),
				CallerIDPub:   append([]byte(nil), req.CallerPub...),
				PathPolicy:    string(lend.TransportRelay),
				GrantDigest:   digest,
				IssuedAtUnix:  now.Unix(),
				ExpiresAtUnix: exp,
				RightsVersion: lend.RightsVersion,
				Rights:        string(req.Rights),
			}
			if err := tunnel.SignTicket(tk, hostPriv); err != nil {
				t.Fatalf("SignTicket forged: %v", err)
			}
			return &lend.Grant{
				Type:               "grant",
				Version:            lend.ProtocolVersion,
				RID:                req.RID,
				BrokerID:           req.BrokerID,
				HostPubKey:         hostPub,
				Ticket:             tk,
				EffectiveTransport: lend.TransportRelay,
				EffectiveSTUN:      false,
			}
		}

		rejectCases := []struct {
			name        string
			reqPlatform lend.PlatformFilter
			reqKind     lend.KindFilter
			reqScreen   bool
			grantPlat   string
			grantKind   string
			grantSerial string
			grantCaps   tunnel.Capabilities
		}{
			{
				name:        "ios_grant_for_android_filter",
				reqPlatform: lend.PlatformFilterAndroid,
				reqKind:     lend.KindFilterAny,
				grantPlat:   tunnel.PlatformIOS,
				grantKind:   tunnel.DeviceKindPhysical,
				grantSerial: "00008140-0011223344556677",
				grantCaps:   tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
			},
			{
				name:        "emulator_grant_for_physical_filter",
				reqPlatform: lend.PlatformFilterAll,
				reqKind:     lend.KindFilterPhysical,
				grantPlat:   tunnel.PlatformAndroid,
				grantKind:   tunnel.DeviceKindEmulator,
				grantSerial: "emulator-5554",
				grantCaps:   tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
			},
			{
				name:        "physical_grant_for_simulator_filter",
				reqPlatform: lend.PlatformFilterAll,
				reqKind:     lend.KindFilterSimulator,
				grantPlat:   tunnel.PlatformAndroid,
				grantKind:   tunnel.DeviceKindPhysical,
				grantSerial: "USB-PHYS-1",
				grantCaps:   tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
			},
			{
				name:        "screenless_ios_debug_when_require_screen_true",
				reqPlatform: lend.PlatformFilterIOS,
				reqKind:     lend.KindFilterSimulator,
				reqScreen:   true,
				grantPlat:   tunnel.PlatformIOS,
				grantKind:   tunnel.DeviceKindSimulator,
				grantSerial: "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
				grantCaps:   tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: false, AllowScreenInput: false},
			},
		}

		for _, rc := range rejectCases {
			t.Run(rc.name, func(t *testing.T) {
				sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
				if err != nil {
					t.Fatal(err)
				}
				offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
					Now:           func() time.Time { return now },
					Transport:     lend.TransportRelay,
					Platform:      rc.reqPlatform,
					Kind:          rc.reqKind,
					RequireScreen: rc.reqScreen,
				})
				if err != nil {
					t.Fatal(err)
				}
				forged := forgeGrant(t, offer.Request, rc.grantPlat, rc.grantKind, rc.grantSerial, rc.grantCaps)
				if err := lend.VerifyGrant(forged, offer.Request, now.Add(time.Second)); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
					t.Fatalf("VerifyGrant(%s) = %v, want approval_binding_failed", rc.name, err)
				}
			})
		}
	})

	// 3. Protocol ALPN bump: an older peer is rejected at TLS 1.3 ALPN negotiation.
	t.Run("alpn_old_peer_rejected", func(t *testing.T) {
		if lend.LendALPN != "device-slot-lend/8" || lend.ProtocolVersion != 8 || lend.ClaimALPN != "device-slot-claim/2" {
			t.Fatalf("LendALPN=%q ProtocolVersion=%d ClaimALPN=%q, want device-slot-lend/8 v8 device-slot-claim/2", lend.LendALPN, lend.ProtocolVersion, lend.ClaimALPN)
		}
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		inv := sec.Invitation()
		_, pPriv, err := inv.RecipientKey()
		if err != nil {
			t.Fatal(err)
		}
		srvCfg, err := lend.CallerServerTLSConfig(sec.CallerPriv, sec.RecipientPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, sec.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg.NextProtos = []string{"device-slot-lend/7"}
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		srvErr := make(chan error, 1)
		go func() {
			s := tls.Server(c1, srvCfg)
			srvErr <- s.Handshake()
		}()
		c := tls.Client(c2, cliCfg)
		if err := c.Handshake(); err == nil {
			t.Fatalf("v7 ALPN client unexpectedly succeeded against v8 server")
		}
		if err := <-srvErr; err == nil {
			t.Fatalf("v8 server unexpectedly accepted v7 ALPN client")
		}
	})

	// 4. iOS WDA-ineligible screen request sends authenticated Deny with
	// capability_unsupported / wda_unavailable to Caller and does not bump fence.
	t.Run("wda_unavailable_wire_deny", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-a2-wda-")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{
			Transport:     lend.TransportRelay,
			Platform:      lend.PlatformFilterIOS,
			Kind:          lend.KindFilterSimulator,
			RequireScreen: true,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		callerErrCh := make(chan error, 1)
		go func() {
			_, werr := offer.WaitForGrant(ctx, nil)
			callerErrCh <- werr
		}()
		<-waiting

		simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return allDevices, nil },
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:     lend.ActionGrant,
					Serial:     simUDID,
					Platform:   tunnel.PlatformIOS,
					DeviceKind: tunnel.DeviceKindSimulator,
					DeviceSet:  "/tmp/sim-set",
					Rights:     lend.RightsDebug,
					TTL:        2 * time.Minute,
				}, nil
			}),
		})
		if !lend.IsWDAUnavailableError(werr) {
			t.Fatalf("worker err = %v, want wda_unavailable", werr)
		}
		cerr := <-callerErrCh
		if !lend.IsWDAUnavailableError(cerr) {
			t.Fatalf("caller err = %v, want wda_unavailable", cerr)
		}
		if _, err := os.Stat(store.FenceFile(stateDir, simUDID)); !os.IsNotExist(err) {
			t.Fatalf("fence file must not exist after wda_unavailable denial: %v", err)
		}
	})
}

// TestV100MatrixA3VirtualDeviceMutexRaceTable verifies Matrix Row A3 under -race:
// every symmetric M1/M2 cell, picker/reserve agreement, exact
// resource_locked / virtual_device_exclusive error + Deny wire code, zero fence
// bump on refusal, and concurrent RunWorker contention.
func TestV100MatrixA3VirtualDeviceMutexRaceTable(t *testing.T) {
	now := time.Now().UTC()
	_, brokerURL := startTestLendBroker(t)
	selfPID := os.Getpid()
	pidAlive := func(pid int) bool { return pid == selfPID }

	const (
		phys1   = "USB-PHYS-1"
		phys2   = "USB-PHYS-2"
		emu1    = "emulator-5554"
		iosSim1 = "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	)

	allDevices := []lend.DeviceOption{
		{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, Serial: phys1, State: "device", Model: "Pixel_9", TransportID: 1},
		{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, Serial: phys2, State: "device", Model: "Pixel_8", TransportID: 2},
		{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, Serial: emu1, State: "device", Model: "Emu_35", TransportID: 3},
		{Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindSimulator, Serial: iosSim1, State: "booted", Model: "iPhone 17 Pro", DeviceSet: "/tmp/sim-set", WDAEligibility: hostcap.WDAEligible},
	}

	writeLive := func(t *testing.T, stateDir, serial, platform, kind, transport string, remote bool, expiredScoped bool) {
		t.Helper()
		exp := now.Add(10 * time.Minute)
		if expiredScoped {
			exp = now.Add(-1 * time.Minute)
		}
		rec := store.LeaseRecord{
			LeaseID:      "sl-seed-" + serial,
			Serial:       serial,
			Slot:         serial,
			Platform:     platform,
			Kind:         kind,
			Owner:        "seed-owner",
			PID:          &selfPID,
			Fence:        1,
			Transport:    transport,
			Profile:      "full",
			Scoped:       true,
			CreatedAt:    now.Add(-2 * time.Minute).Format(time.RFC3339),
			TTLSec:       600,
			ExpiresEpoch: exp.Unix(),
			ExpiresAt:    exp.Format(time.RFC3339),
		}
		if remote {
			rec.Lend = &store.LendLeaseMeta{Rights: "debug", CallerFP: "deadbeef01234567", Broker: brokerURL}
		}
		if err := store.WriteLeaseAtomic(stateDir, serial, rec); err != nil {
			t.Fatal(err)
		}
	}

	type raceRow struct {
		name         string
		seed         func(t *testing.T, stateDir string)
		targetSerial string
		targetPlat   string
		targetKind   string
		wantBlocked  bool
	}

	rows := []raceRow{
		{
			name:         "M1_remote_emulator_blocks_remote_physical",
			seed:         func(t *testing.T, s string) { writeLive(t, s, emu1, "android", "emulator", "lend", true, false) },
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name:         "M1_remote_ios_sim_blocks_remote_physical",
			seed:         func(t *testing.T, s string) { writeLive(t, s, iosSim1, "ios", "simulator", "lend", true, false) },
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name:         "M1_remote_emulator_blocks_remote_ios_sim",
			seed:         func(t *testing.T, s string) { writeLive(t, s, emu1, "android", "emulator", "lend", true, false) },
			targetSerial: iosSim1, targetPlat: "ios", targetKind: "simulator", wantBlocked: true,
		},
		{
			name:         "M2_remote_physical_blocks_remote_emulator",
			seed:         func(t *testing.T, s string) { writeLive(t, s, phys1, "android", "physical", "lend", true, false) },
			targetSerial: emu1, targetPlat: "android", targetKind: "emulator", wantBlocked: true,
		},
		{
			name:         "M2_remote_physical_blocks_remote_ios_sim",
			seed:         func(t *testing.T, s string) { writeLive(t, s, phys1, "android", "physical", "lend", true, false) },
			targetSerial: iosSim1, targetPlat: "ios", targetKind: "simulator", wantBlocked: true,
		},
		{
			name:         "M1_local_emulator_blocks_remote_physical",
			seed:         func(t *testing.T, s string) { writeLive(t, s, emu1, "android", "emulator", "local", false, false) },
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name:         "M1_local_ios_sim_blocks_remote_physical",
			seed:         func(t *testing.T, s string) { writeLive(t, s, iosSim1, "ios", "simulator", "local", false, false) },
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name:         "M2_default_local_physical_allows_remote_emulator",
			seed:         func(t *testing.T, s string) { writeLive(t, s, phys1, "android", "physical", "local", false, false) },
			targetSerial: emu1, targetPlat: "android", targetKind: "emulator", wantBlocked: false,
		},
		{
			name:         "M2_default_local_physical_allows_remote_ios_sim",
			seed:         func(t *testing.T, s string) { writeLive(t, s, phys1, "android", "physical", "local", false, false) },
			targetSerial: iosSim1, targetPlat: "ios", targetKind: "simulator", wantBlocked: false,
		},
		{
			name: "M1_cleanup_pending_emulator_blocks_remote_physical",
			seed: func(t *testing.T, s string) {
				if err := store.WriteCleanupPending(s, emu1, "unverified cleanup", now); err != nil {
					t.Fatal(err)
				}
			},
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name: "M1_cleanup_pending_ios_sim_blocks_remote_physical",
			seed: func(t *testing.T, s string) {
				if err := store.WriteCleanupPendingWithMeta(s, iosSim1, "ios", "simulator", true, "sim cleanup pending", now); err != nil {
					t.Fatal(err)
				}
			},
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name:         "M1_expired_scoped_emulator_blocks_remote_physical",
			seed:         func(t *testing.T, s string) { writeLive(t, s, emu1, "android", "emulator", "local", false, true) },
			targetSerial: phys1, targetPlat: "android", targetKind: "physical", wantBlocked: true,
		},
		{
			name:         "remote_physical_allows_other_remote_physical",
			seed:         func(t *testing.T, s string) { writeLive(t, s, phys1, "android", "physical", "lend", true, false) },
			targetSerial: phys2, targetPlat: "android", targetKind: "physical", wantBlocked: false,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			stateDir := shortWorkerDir(t, "ds-a3-mtx-")
			row.seed(t, stateDir)

			// 1. Check picker preview (LOCK_SH).
			annotated := lend.FilterAndAnnotateDevices(context.Background(), stateDir, allDevices, now, pidAlive)
			var pickerDev *lend.DeviceOption
			for i := range annotated {
				if annotated[i].Serial == row.targetSerial {
					pickerDev = &annotated[i]
					break
				}
			}
			if pickerDev == nil {
				t.Fatalf("picker missing target %s", row.targetSerial)
			}
			if row.wantBlocked {
				if !pickerDev.Busy || pickerDev.BusyReason != lend.DenyReasonVirtualDeviceExclusive {
					t.Fatalf("picker target %s busy=(%v,%q), want (true,%q)", row.targetSerial, pickerDev.Busy, pickerDev.BusyReason, lend.DenyReasonVirtualDeviceExclusive)
				}
			} else if pickerDev.Busy {
				t.Fatalf("picker target %s unexpectedly busy: %q", row.targetSerial, pickerDev.BusyReason)
			}

			// 2. Check reserveSlotInPool + wire Deny agreement through RunWorker (LOCK_EX).
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
			if err != nil {
				t.Fatal(err)
			}
			waiting := make(chan struct{}, 2)
			offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, 2*time.Minute, "", lend.CallerOfferOptions{
				Now:       func() time.Time { return now },
				Transport: lend.TransportRelay,
				OnWaiting: func() {
					select {
					case waiting <- struct{}{}:
					default:
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			callerRes := make(chan error, 1)
			go func() {
				_, werr := offer.WaitForGrant(ctx, nil)
				callerRes <- werr
			}()
			<-waiting

			// Dummy driver that immediately revokes on OpenDevice when allowed so we
			// prove reserveSlotInPool succeeded and bumped the fence cleanly.
			stubDriver := &mutexStubDriver{}
			_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:        stubDriver,
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return allDevices, nil },
				StartControl:      startTestControl,
				Now:               func() time.Time { return now },
				SelfPID:           selfPID,
				PIDAlive:          pidAlive,
				Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{
						Action:     lend.ActionGrant,
						Serial:     row.targetSerial,
						Platform:   row.targetPlat,
						DeviceKind: row.targetKind,
						DeviceSet:  "/tmp/sim-set",
						Rights:     lend.RightsInfo,
						TTL:        2 * time.Minute,
					}, nil
				}),
			})
			cerr := <-callerRes

			if row.wantBlocked {
				if !lend.IsVirtualMutexError(werr) {
					t.Fatalf("worker err = %v, want resource_locked(virtual_device_exclusive)", werr)
				}
				if !lend.IsVirtualMutexError(cerr) {
					t.Fatalf("caller err = %v, want resource_locked(virtual_device_exclusive)", cerr)
				}
				if envelope.ExitCode(envelope.As(werr).Code) != 5 {
					t.Fatalf("exit code = %d, want 5", envelope.ExitCode(envelope.As(werr).Code))
				}
				if _, err := os.Stat(store.FenceFile(stateDir, row.targetSerial)); !os.IsNotExist(err) {
					t.Fatalf("mutex refusal bumped fence file for %s", row.targetSerial)
				}
			} else {
				if !stubDriver.opened.Load() {
					t.Fatalf("expected grant to proceed past mutex for %s, got werr=%v cerr=%v", row.targetSerial, werr, cerr)
				}
				if cerr != nil {
					t.Fatalf("caller WaitForGrant failed for allowed row %s: %v", row.name, cerr)
				}
			}
		})
	}

	// 3. Concurrent contention under -race: race physical vs emulator workers on
	// the SAME stateDir; at most one may hold the host mutex at a time, and any
	// loser receives resource_locked(virtual_device_exclusive).
	t.Run("concurrent_physical_vs_emulator_race", func(t *testing.T) {
		for round := 0; round < 6; round++ {
			stateDir := shortWorkerDir(t, "ds-a3-race-")
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)

			holdCh := make(chan struct{})
			// The slot is asked for by both: one has its device or its refusal.
			settled := make(chan struct{}, 4)
			var activeVirtual atomic.Int32
			var activeRemote atomic.Int32
			var overlapViolation atomic.Bool

			raceDriver := &raceHoldDriver{
				holdCh: holdCh,
				onOpen: func(tk *tunnel.Ticket) {
					rem := activeRemote.Add(1)
					isVirt := lend.IsVirtualDevice(tk.DeviceKind, tk.Serial)
					if isVirt {
						v := activeVirtual.Add(1)
						if rem > 1 || v > 1 {
							overlapViolation.Store(true)
						}
					} else if activeVirtual.Load() > 0 {
						overlapViolation.Store(true)
					}
					settled <- struct{}{}
				},
				onClose: func(tk *tunnel.Ticket) {
					if lend.IsVirtualDevice(tk.DeviceKind, tk.Serial) {
						activeVirtual.Add(-1)
					}
					activeRemote.Add(-1)
				},
			}

			targets := []struct {
				serial string
				kind   string
			}{
				{emu1, tunnel.DeviceKindEmulator},
				{phys1, tunnel.DeviceKindPhysical},
			}
			startGate := make(chan struct{})
			var wg sync.WaitGroup
			errs := make([]error, len(targets))
			opened := make([]bool, len(targets))
			var openMu sync.Mutex

			for i, tgt := range targets {
				i, tgt := i, tgt
				sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				waiting := make(chan struct{}, 2)
				offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, 2*time.Minute, "", lend.CallerOfferOptions{
					Transport: lend.TransportRelay,
					OnWaiting: func() {
						select {
						case waiting <- struct{}{}:
						default:
						}
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = offer.WaitForGrant(ctx, nil)
				}()
				<-waiting

				wg.Add(1)
				go func() {
					defer wg.Done()
					_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
						HostDriver:        raceDriver,
						OpenLease:         leasetest.Open,
						Transport:         lend.TransportRelay,
						StateDir:          stateDir,
						ConfiguredBrokers: []string{brokerURL},
						DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return allDevices, nil },
						StartControl:      startTestControl,
						SelfPID:           selfPID,
						PIDAlive:          pidAlive,
						Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
							<-startGate
							return lend.ConsentSelection{
								Action:     lend.ActionGrant,
								Serial:     tgt.serial,
								Platform:   tunnel.PlatformAndroid,
								DeviceKind: tgt.kind,
								Rights:     lend.RightsInfo,
								TTL:        2 * time.Minute,
							}, nil
						}),
					})
					openMu.Lock()
					errs[i] = werr
					opened[i] = werr == nil || !lend.IsVirtualMutexError(werr)
					openMu.Unlock()
					settled <- struct{}{}
				}()
			}

			close(startGate)
			// The winner holds its device until the other was refused.
			for range targets {
				select {
				case <-settled:
				case <-ctx.Done():
					t.Errorf("round %d: a worker neither opened its device nor ended", round)
				}
			}
			close(holdCh)
			cancel()
			wg.Wait()

			if overlapViolation.Load() {
				t.Fatalf("round %d: virtual mutex invariant violated under concurrent race", round)
			}
			// Exactly one side wins reservation; the other gets virtual_device_exclusive.
			winners := 0
			mutexLosses := 0
			for i := range targets {
				if lend.IsVirtualMutexError(errs[i]) {
					mutexLosses++
				} else if opened[i] {
					winners++
				}
			}
			if winners != 1 || mutexLosses != 1 {
				t.Fatalf("round %d: winners=%d mutexLosses=%d errs=%v (want 1 winner, 1 virtual_device_exclusive)", round, winners, mutexLosses, errs)
			}
		}
	})
}

// TestV100MatrixA4RemoteAndroidEmulatorEndToEnd verifies Matrix Row A4:
// a full remote Android emulator grant and session through androidhost.Driver,
// real ADB traffic over the encrypted tunnel, Owner Stop <= 500 ms with zero
// post-barrier deliveries, monotonic persisted fence across generations, and
// platform/device_kind/codec persisted in history.jsonl and audit.jsonl.
func TestV100MatrixA4RemoteAndroidEmulatorEndToEnd(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-a4-emu-")
	const emuSerial = "emulator-5554"

	streamActive := make(chan struct{}, 1)
	upstreamLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upstreamLn.Close() })
	go func() {
		for {
			c, aerr := upstreamLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				selected := ""
				for {
					req, rerr := adbproto.ReadMessage(conn)
					if rerr != nil {
						return
					}
					if selected == "" {
						if req == "host:tport:serial:"+emuSerial {
							_ = adbproto.WriteOKAYTransport(conn, 7)
							selected = emuSerial
							continue
						}
						_ = adbproto.WriteFAIL(conn, "unknown host req: "+req)
						return
					}
					switch req {
					case "shell:echo emu-ok":
						_ = adbproto.WriteOKAY(conn)
						_, _ = conn.Write([]byte("emu-ok\n"))
						return
					case "shell:stream-forever":
						_ = adbproto.WriteOKAY(conn)
						select {
						case streamActive <- struct{}{}:
						default:
						}
						buf := []byte("0123456789abcdef\n")
						for {
							if _, werr := conn.Write(buf); werr != nil {
								return
							}
							time.Sleep(5 * time.Millisecond)
						}
					default:
						_ = adbproto.WriteFAIL(conn, "unsupported: "+req)
						return
					}
				}
			}(c)
		}
	}()
	upstreamDialer := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", upstreamLn.Addr().String())
	}
	devices := []lend.DeviceOption{
		{
			Platform:    tunnel.PlatformAndroid,
			DeviceKind:  tunnel.DeviceKindEmulator,
			Serial:      emuSerial,
			State:       "device",
			Model:       "sdk_gphone64_arm64",
			TransportID: 7,
			Props:       map[string]string{"model": "sdk_gphone64_arm64", "transport_id": "7"},
		},
	}

	runEmulatorLend := func(t *testing.T, wantFence uint64, testOwnerStop bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo emu-ok", lend.CallerOfferOptions{
			Transport: lend.TransportRelay,
			Platform:  lend.PlatformFilterAndroid,
			Kind:      lend.KindFilterSimulator,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		type grantRes struct {
			g   *lend.BootstrapResult
			err error
		}
		callerCh := make(chan grantRes, 1)
		go func() {
			g, gerr := offer.WaitForGrantWithSignaling(ctx, nil)
			callerCh <- grantRes{g: g, err: gerr}
		}()
		<-waiting

		activeCh := make(chan lend.ActiveLendInfo, 1)
		workerDone := make(chan struct {
			res lend.WorkerResult
			err error
		}, 1)
		go func() {
			r, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
				DialUpstream:      upstreamDialer,
				StartControl:      startTestControl,
				OnGrantActivated: func(info lend.ActiveLendInfo) {
					select {
					case activeCh <- info:
					default:
					}
				},
				Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
					if len(p.Devices) != 1 || p.Devices[0].Serial != emuSerial || p.Devices[0].DeviceKind != tunnel.DeviceKindEmulator {
						return lend.ConsentSelection{}, envelope.New(envelope.CodeInternal, "unexpected picker devices: %+v", p.Devices)
					}
					return lend.ConsentSelection{
						Action:      lend.ActionGrant,
						Serial:      emuSerial,
						Platform:    tunnel.PlatformAndroid,
						DeviceKind:  tunnel.DeviceKindEmulator,
						TransportID: 7,
						Rights:      lend.RightsDebug,
						TTL:         2 * time.Minute,
					}, nil
				}),
			})
			workerDone <- struct {
				res lend.WorkerResult
				err error
			}{res: r, err: werr}
		}()

		gr := <-callerCh
		if gr.err != nil {
			t.Fatalf("WaitForGrant: %v", gr.err)
		}
		tk := gr.g.Grant.Ticket
		if tk.Platform != tunnel.PlatformAndroid || tk.DeviceKind != tunnel.DeviceKindEmulator {
			t.Fatalf("ticket platform/kind = %s/%s, want android/emulator", tk.Platform, tk.DeviceKind)
		}
		if tk.Fence != wantFence {
			t.Fatalf("ticket fence = %d, want %d", tk.Fence, wantFence)
		}
		if !slices.Equal(tk.Caps, []tunnel.CapID{tunnel.CapADB, tunnel.CapInfo, tunnel.CapScreen}) {
			t.Fatalf("ticket caps = %v, want [cap/adb cap/info cap/screen]", tk.Caps)
		}

		rs, callerTr := connectCallerAfterGrant(t, ctx, brokerURL, sec, gr.g, nil, nil, adbcap.RemoteSessionOptions{})
		defer callerTr.Close()
		defer rs.Close()

		// Verify real ADB execution through androidhost on emulator-5554.
		st, err := rs.OpenService(ctx, "shell:echo emu-ok")
		if err != nil {
			t.Fatalf("OpenService(echo): %v", err)
		}
		out, err := io.ReadAll(st)
		_ = st.Close()
		if err != nil || string(out) != "emu-ok\n" {
			t.Fatalf("echo output = (%q, %v), want %q", string(out), err, "emu-ok\n")
		}

		if testOwnerStop {
			info := <-activeCh
			if info.Platform != tunnel.PlatformAndroid || info.DeviceKind != tunnel.DeviceKindEmulator {
				t.Fatalf("ActiveLendInfo platform/kind = %s/%s", info.Platform, info.DeviceKind)
			}
			// Start continuous streaming on emulator to prove zero post-barrier bytes.
			flood, err := rs.OpenService(ctx, "shell:stream-forever")
			if err != nil {
				t.Fatalf("OpenService(stream-forever): %v", err)
			}
			defer flood.Close()
			select {
			case <-streamActive:
			case <-ctx.Done():
				t.Fatal("timed out waiting for emulator stream")
			}

			// Counted where the Host sends: what was on its way at the stop
			// still reaches the Caller.
			var postBarrier atomic.Bool
			var before, after atomic.Int64
			defer tunnel.ObserveHostPayloadWrites(func(n int) {
				if postBarrier.Load() {
					after.Add(int64(n))
				} else {
					before.Add(int64(n))
				}
			})()
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _ = io.Copy(io.Discard, flood)
			}()
			time.Sleep(30 * time.Millisecond)

			stopStart := time.Now()
			if err := requestTestControlRevoke(stateDir, tk.LeaseID, tk.Fence, envelope.CodePreempted); err != nil {
				t.Fatalf("control revoke: %v", err)
			}
			stopDur := time.Since(stopStart)
			postBarrier.Store(true)
			if stopDur > 500*time.Millisecond {
				t.Fatalf("Owner Stop latency %s exceeded 500 ms SLO", stopDur)
			}
			<-readDone
			if b, a := before.Load(), after.Load(); b == 0 || a != 0 {
				t.Fatalf("the Host sent %d bytes before the Owner Stop barrier and %d after it", b, a)
			}
		} else {
			relCtx, relCancel := context.WithTimeout(ctx, 2*time.Second)
			_ = rs.NotifyCallerReleased(relCtx, "done")
			relCancel()
			_ = rs.Close()
			_ = callerTr.Close()
		}

		wd := <-workerDone
		if wd.err != nil {
			t.Fatalf("worker err: %v", wd.err)
		}
		if wd.res.Platform != tunnel.PlatformAndroid || wd.res.DeviceKind != tunnel.DeviceKindEmulator {
			t.Fatalf("WorkerResult platform/kind = %s/%s", wd.res.Platform, wd.res.DeviceKind)
		}
	}

	// Generation 1: Owner Stop <= 500 ms + zero post-barrier deliveries.
	runEmulatorLend(t, 1, true)
	// Generation 2: fence strictly increases (1 -> 2) across sequential emulator lends.
	runEmulatorLend(t, 2, false)

	persistedFence, err := store.ReadFence(stateDir, emuSerial)
	if err != nil || persistedFence != 2 {
		t.Fatalf("persisted fence = (%d, %v), want 2", persistedFence, err)
	}
	hist, err := lend.ReadRecentHistory(stateDir, 5)
	if err != nil || len(hist) < 2 {
		t.Fatalf("ReadRecentHistory = (%d, %v), want >=2", len(hist), err)
	}
	if hist[0].Platform != tunnel.PlatformAndroid || hist[0].DeviceKind != tunnel.DeviceKindEmulator || hist[0].Codec != "h264" {
		t.Fatalf("history entry missing v1.0.0 fields: %+v", hist[0])
	}
	audit, err := store.ReadAudit(stateDir)
	if err != nil || len(audit) == 0 {
		t.Fatalf("ReadAudit = (%d, %v)", len(audit), err)
	}
	foundAudit := false
	for _, a := range audit {
		if a.Event == "lend_granted" && a.Platform == tunnel.PlatformAndroid && a.DeviceKind == tunnel.DeviceKindEmulator && a.Codec == "h264" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("audit log missing lend_granted with platform/device_kind/codec: %+v", audit)
	}
}

// --- tiny test drivers for A3 ---

type mutexStubDriver struct {
	opened atomic.Bool
}

func (d *mutexStubDriver) OpenDevice(hostcap.DeviceSpec) (hostcap.Device, error) {
	d.opened.Store(true)
	return nil, envelope.New(envelope.CodePreempted, "stub stop after reservation")
}

func (d *mutexStubDriver) Serve(hostcap.Device, tunnel.LeaseLink, hostcap.ServeSpec) (hostcap.Session, error) {
	return nil, errors.New("unused")
}

type raceHoldDriver struct {
	holdCh  <-chan struct{}
	onOpen  func(*tunnel.Ticket)
	onClose func(*tunnel.Ticket)
}

type raceHoldDev struct {
	tk      *tunnel.Ticket
	done    chan struct{}
	once    sync.Once
	onClose func(*tunnel.Ticket)
}

func (d *raceHoldDev) CheckActive() error {
	select {
	case <-d.done:
		return envelope.New(envelope.CodePreempted, "revoked")
	default:
		return nil
	}
}
func (d *raceHoldDev) Revoke(envelope.Code) error { d.once.Do(func() { close(d.done) }); return nil }
func (d *raceHoldDev) Done() <-chan struct{}      { return d.done }
func (d *raceHoldDev) WaitCleanup()               {}
func (d *raceHoldDev) CleanupPending() bool       { return false }
func (d *raceHoldDev) Close() error {
	d.once.Do(func() { close(d.done) })
	if d.onClose != nil {
		d.onClose(d.tk)
	}
	return nil
}

func (d *raceHoldDriver) OpenDevice(spec hostcap.DeviceSpec) (hostcap.Device, error) {
	if d.onOpen != nil {
		d.onOpen(spec.Ticket)
	}
	<-d.holdCh
	return &raceHoldDev{tk: spec.Ticket, done: make(chan struct{}), onClose: d.onClose}, nil
}

func (d *raceHoldDriver) Serve(hostcap.Device, tunnel.LeaseLink, hostcap.ServeSpec) (hostcap.Session, error) {
	return nil, errors.New("unused")
}

// TestS2ReviewFixesRegressions locks in regression proofs for S2 review findings
// S2-2 (preview fails closed on LOCK_EX contention), S2-4 (strict closed wire
// Deny validation with zero peer text echo and no_matching_device emission),
// and S2-5 (WDAEligibility flip between picker and locked reservation refused).
func TestS2ReviewFixesRegressions(t *testing.T) {
	t.Run("S2_2_preview_fails_closed_under_pool_lock_contention", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-s22-prev-")
		held, err := lock.Acquire(context.Background(), stateDir, lock.DefaultTimeout)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		devs := []lend.DeviceOption{
			{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindEmulator, Serial: "emulator-5554", State: "device", TransportID: 1},
			{Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical, Serial: "USB-1", State: "device", TransportID: 2},
		}

		// FilterAndAnnotateDevicesForFilter must fail closed with error when LOCK_SH cannot be acquired.
		shortCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		out, ferr := lend.FilterAndAnnotateDevicesForFilter(shortCtx, stateDir, devs, lend.PlatformFilterAll, lend.KindFilterAny, time.Now().UTC(), nil)
		if ferr == nil {
			t.Fatalf("FilterAndAnnotateDevicesForFilter succeeded while LOCK_EX held: %+v", out)
		}
		if len(out) != 0 {
			t.Fatalf("expected empty list on lock error, got %+v", out)
		}

		// FilterAndAnnotateDevices must never mark any row ready when pool state cannot be read.
		shortCtx2, cancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel2()
		fallback := lend.FilterAndAnnotateDevices(shortCtx2, stateDir, devs, time.Now().UTC(), nil)
		for _, d := range fallback {
			if d.Ready() || !d.Busy || d.BusyReason != "pool_state_unavailable" {
				t.Fatalf("FilterAndAnnotateDevices under LOCK_EX leaked ready row: %+v", d)
			}
		}
	})

	t.Run("S2_4_wire_deny_strict_closed_enum_and_zero_peer_text", func(t *testing.T) {
		_, brokerURL := startTestLendBroker(t)
		const sentinel = "UNTRUSTED-PEER-DENY-SENTINEL-9f2b"

		writeRawFrame := func(w io.Writer, payload []byte) error {
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
			if _, err := w.Write(hdr[:]); err != nil {
				return err
			}
			_, err := w.Write(payload)
			return err
		}
		readRawFrame := func(r io.Reader) ([]byte, error) {
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return nil, err
			}
			n := binary.BigEndian.Uint32(hdr[:])
			buf := make([]byte, n)
			_, err := io.ReadFull(r, buf)
			return buf, err
		}

		cases := []struct {
			name         string
			code         envelope.Code
			reason       string
			wantErrCode  envelope.Code
			wantConsumed bool
			wantDetail   string
		}{
			{
				name:         "free_text_reason_on_lease_not_approved_rejected",
				code:         envelope.CodeLeaseNotApproved,
				reason:       sentinel,
				wantErrCode:  envelope.CodeApprovalBindingFailed,
				wantConsumed: false,
			},
			{
				name:         "mismatched_resource_locked_empty_reason_rejected",
				code:         envelope.CodeResourceLocked,
				reason:       "",
				wantErrCode:  envelope.CodeApprovalBindingFailed,
				wantConsumed: false,
			},
			{
				name:         "mismatched_resource_locked_wrong_reason_rejected",
				code:         envelope.CodeResourceLocked,
				reason:       lend.DenyReasonNoMatchingDevice,
				wantErrCode:  envelope.CodeApprovalBindingFailed,
				wantConsumed: false,
			},
			{
				name:         "unknown_code_rejected",
				code:         envelope.Code("bogus_code"),
				reason:       "",
				wantErrCode:  envelope.CodeApprovalBindingFailed,
				wantConsumed: false,
			},
			{
				name:         "free_text_reason_on_capability_unsupported_rejected",
				code:         envelope.CodeCapabilityUnsupported,
				reason:       sentinel,
				wantErrCode:  envelope.CodeApprovalBindingFailed,
				wantConsumed: false,
			},
			{
				name:         "valid_no_matching_device_accepted",
				code:         envelope.CodeNotFound,
				reason:       lend.DenyReasonNoMatchingDevice,
				wantErrCode:  envelope.CodeNotFound,
				wantConsumed: true,
				wantDetail:   lend.DenyReasonNoMatchingDevice,
			},
			{
				name:         "valid_code_only_capability_unsupported_accepted",
				code:         envelope.CodeCapabilityUnsupported,
				reason:       "",
				wantErrCode:  envelope.CodeCapabilityUnsupported,
				wantConsumed: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				now := time.Now().UTC()
				sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
				if err != nil {
					t.Fatal(err)
				}
				offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, time.Minute, "", lend.CallerOfferOptions{
					Transport: lend.TransportRelay,
				})
				if err != nil {
					t.Fatal(err)
				}
				cConn, hConn := net.Pipe()
				defer cConn.Close()
				defer hConn.Close()

				type attemptRes struct {
					terminal bool
					err      error
				}
				callerCh := make(chan attemptRes, 1)
				go func() {
					_, term, gerr := offer.ServeBootstrapConn(ctx, cConn)
					callerCh <- attemptRes{terminal: term, err: gerr}
				}()

				inv := sec.Invitation()
				_, pPriv, err := inv.RecipientKey()
				if err != nil {
					t.Fatal(err)
				}
				cliTLS, err := lend.ProviderClientTLSConfig(pPriv, inv.CallerPub, now)
				if err != nil {
					t.Fatal(err)
				}
				tlsConn := tls.Client(hConn, cliTLS)
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					t.Fatalf("tls client handshake: %v", err)
				}
				if _, err := readRawFrame(tlsConn); err != nil {
					t.Fatalf("read Request: %v", err)
				}
				rawDeny, _ := json.Marshal(lend.Deny{
					Type:    "deny",
					Version: lend.ProtocolVersion,
					RID:     inv.RID,
					Code:    tc.code,
					Reason:  tc.reason,
				})
				if err := writeRawFrame(tlsConn, rawDeny); err != nil {
					t.Fatalf("write Deny: %v", err)
				}
				_ = tlsConn.Close()

				res := <-callerCh
				if res.err == nil {
					t.Fatalf("expected error, got nil")
				}
				ae := envelope.As(res.err)
				if ae.Code != tc.wantErrCode {
					t.Fatalf("caller error = %v (code=%s), want %s", res.err, ae.Code, tc.wantErrCode)
				}
				if strings.Contains(ae.Message, sentinel) {
					t.Fatalf("caller error echoed untrusted peer sentinel: %q", ae.Message)
				}
				if res.terminal != tc.wantConsumed || offer.IsConsumed() != tc.wantConsumed {
					t.Fatalf("terminal=%v consumed=%v, want %v", res.terminal, offer.IsConsumed(), tc.wantConsumed)
				}
				if tc.wantDetail != "" {
					m, _ := ae.Details.(map[string]any)
					if got, _ := m["reason"].(string); got != tc.wantDetail {
						t.Fatalf("error details = %+v, want reason=%q", ae.Details, tc.wantDetail)
					}
				}
			})
		}
	})

	t.Run("S2_4_worker_emits_no_matching_device_on_empty_picker_deny", func(t *testing.T) {
		_, brokerURL := startTestLendBroker(t)
		stateDir := shortWorkerDir(t, "ds-s24-nomatch-")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		now := time.Now().UTC()

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		waiting := make(chan struct{}, 2)
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{
			Platform:  lend.PlatformFilterIOS,
			Kind:      lend.KindFilterPhysical,
			Transport: lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		callerErrCh := make(chan error, 1)
		go func() {
			_, gerr := offer.WaitForGrant(ctx, nil)
			callerErrCh <- gerr
		}()
		<-waiting

		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        &mutexStubDriver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
				if len(p.Devices) != 0 {
					t.Errorf("expected empty matching devices, got %+v", p.Devices)
				}
				return lend.ConsentSelection{
					Action:   lend.ActionDeny,
					DenyCode: envelope.CodeNotFound,
					Reason:   lend.DenyReasonNoMatchingDevice,
				}, nil
			}),
		})
		if werr == nil || !lend.IsNoMatchingDeviceError(werr) {
			t.Fatalf("worker err = %v, want not_found/no_matching_device", werr)
		}
		cerr := <-callerErrCh
		if cerr == nil || !lend.IsNoMatchingDeviceError(cerr) {
			t.Fatalf("caller err = %v, want not_found/no_matching_device", cerr)
		}
	})

	t.Run("S2_5_wda_eligibility_flip_under_pool_lock_refused", func(t *testing.T) {
		_, brokerURL := startTestLendBroker(t)
		stateDir := shortWorkerDir(t, "ds-s25-wda-")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		now := time.Now().UTC()

		const simUDID = "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		waiting := make(chan struct{}, 2)
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{
			Platform:      lend.PlatformFilterIOS,
			Kind:          lend.KindFilterSimulator,
			RequireScreen: false,
			Transport:     lend.TransportRelay,
			OnWaiting: func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			},
		})
		offerCtx, offerCancel := context.WithCancel(ctx)
		defer offerCancel()
		callerGotGrant := make(chan bool, 1)
		go func() {
			g, _ := offer.WaitForGrant(offerCtx, nil)
			callerGotGrant <- (g != nil)
		}()
		<-waiting

		var mu sync.Mutex
		curElig := hostcap.WDANotBuilt
		var heldLock *lock.Handle

		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        &mutexStubDriver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
				mu.Lock()
				e := curElig
				mu.Unlock()
				return []lend.DeviceOption{{
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindSimulator,
					Serial:         simUDID,
					State:          "booted",
					Model:          "iPhone 17 Pro",
					DeviceSet:      "/tmp/sim-set",
					WDAEligibility: e,
				}}, nil
			},
			StartControl: startTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				var lerr error
				heldLock, lerr = lock.Acquire(ctx, stateDir, lock.DefaultTimeout)
				if lerr != nil {
					return lend.ConsentSelection{}, lerr
				}
				go func() {
					time.Sleep(60 * time.Millisecond)
					mu.Lock()
					curElig = hostcap.WDAEligible
					mu.Unlock()
					_ = heldLock.Release()
				}()
				return lend.ConsentSelection{
					Action:         lend.ActionGrant,
					Serial:         simUDID,
					Platform:       tunnel.PlatformIOS,
					DeviceKind:     tunnel.DeviceKindSimulator,
					DeviceSet:      "/tmp/sim-set",
					WDAEligibility: hostcap.WDANotBuilt,
					Rights:         lend.RightsDebug,
					TTL:            30 * time.Second,
				}, nil
			}),
		})
		offerCancel()
		if werr == nil || envelope.As(werr).Code != envelope.CodeSlotOffline {
			t.Fatalf("WDAEligibility flip worker err = %v, want slot_offline", werr)
		}
		if <-callerGotGrant {
			t.Fatalf("caller unexpectedly received Grant after WDAEligibility widened under lock")
		}
		if f, _ := store.ReadFence(stateDir, simUDID); f != 0 {
			t.Fatalf("fence bumped to %d despite WDAEligibility mismatch", f)
		}
	})
}
