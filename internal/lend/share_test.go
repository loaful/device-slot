package lend_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/json"
	"github.com/loaful/device-slot/internal/androidhost"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func makeValidShareReqWithKeys(t *testing.T, serial string, tid uint64, rights lend.Rights, brokerURL string) (lend.ShareRequest, ed25519.PublicKey, ed25519.PrivateKey, *ecdh.PrivateKey) {
	t.Helper()
	cPub, cPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	xcPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	xcPub := xcPriv.PublicKey().Bytes()
	req := lend.ShareRequest{
		Serial:           serial,
		TransportID:      tid,
		Rights:           rights,
		TTLSec:           120,
		CallerPubKey:     cPub,
		CallerDataPubKey: xcPub,
		Broker:           brokerURL,
		Transport:        lend.TransportRelay,
	}
	return req, cPub, cPriv, xcPriv
}

func makeValidShareReq(t *testing.T, serial string, tid uint64, rights lend.Rights, brokerURL string) (lend.ShareRequest, ed25519.PublicKey, ed25519.PrivateKey, []byte) {
	req, cPub, cPriv, xcPriv := makeValidShareReqWithKeys(t, serial, tid, rights, brokerURL)
	return req, cPub, cPriv, xcPriv.PublicKey().Bytes()
}

func TestParseShareRequestStrictValidation(t *testing.T) {
	validReq, _, _, _ := makeValidShareReq(t, "emulator-5554", 3, lend.RightsInteract, "https://relay.example.com/slot/")
	raw, err := json.Marshal(validReq)
	if err != nil {
		t.Fatal(err)
	}
	got, err := lend.ParseShareRequest(raw)
	if err != nil {
		t.Fatalf("ParseShareRequest valid: %v", err)
	}
	if got.Broker != "https://relay.example.com/slot" || got.Serial != "emulator-5554" || got.TransportID != 3 || got.Rights != lend.RightsInteract {
		t.Fatalf("unexpected normalized req: %+v", got)
	}

	for _, r := range []lend.Rights{"", "full", lend.RightsInfo, "admin"} {
		bad := validReq
		bad.Rights = r
		b, _ := json.Marshal(bad)
		if _, err := lend.ParseShareRequest(b); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("rights=%q got %v, want invalid_input", r, err)
		}
	}

	badZeroTID := validReq
	badZeroTID.TransportID = 0
	if b, _ := json.Marshal(badZeroTID); func() bool { _, err := lend.ParseShareRequest(b); return err == nil }() {
		t.Fatal("expected zero transport_id to fail")
	}

	badTTL := validReq
	badTTL.TTLSec = int(lend.MaxLeaseTTL/time.Second) + 1
	if b, _ := json.Marshal(badTTL); func() bool { _, err := lend.ParseShareRequest(b); return err == nil }() {
		t.Fatal("expected ttl > 2h to fail")
	}

	badLowOrder := validReq
	badLowOrder.CallerDataPubKey = make([]byte, 32)
	if b, _ := json.Marshal(badLowOrder); func() bool { _, err := lend.ParseShareRequest(b); return err == nil }() {
		t.Fatal("expected all-zero low-order X25519 key to fail")
	}

	if _, err := lend.ParseShareRequest([]byte(`{"serial":"emulator-5554","extra":1}`)); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("unknown field got %v, want invalid_input", err)
	}
	if _, err := lend.ParseShareRequest(append(raw, []byte(" {}")...)); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("trailing data got %v, want invalid_input", err)
	}
}

func TestBuildAndVerifyShareGrantBindings(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	req, cPub, _, xcPub := makeValidShareReq(t, "emulator-5554", 5, lend.RightsView, "https://relay.example.com/slot")
	grant, _, _, err := lend.BuildSignedShareGrant(req, lend.GrantSpec{
		LeaseID:  "sl-share0000001",
		Fence:    7,
		TTL:      120 * time.Second,
		IssuedAt: now,
	}, 5)
	if err != nil {
		t.Fatalf("BuildSignedShareGrant: %v", err)
	}
	if err := lend.VerifyShareGrant(grant, cPub, xcPub, "https://relay.example.com/slot", lend.TransportAuto, now.Add(time.Second)); err != nil {
		t.Fatalf("VerifyShareGrant valid: %v", err)
	}
	if err := tunnel.VerifyTicket(grant.Ticket, ed25519.PublicKey(grant.HostPubKey), now.Add(time.Second)); err != nil {
		t.Fatalf("tunnel.VerifyTicket: %v", err)
	}
	if grant.Ticket.TransportID != 5 || grant.Ticket.Executor != "share" || grant.Ticket.Rights != string(lend.RightsView) {
		t.Fatalf("unexpected ticket fields: %+v", grant.Ticket)
	}

	// Envelope and raw JSON parsing both succeed.
	rawGrant, _ := json.Marshal(grant)
	if parsed, err := lend.ParseShareGrantJSON(rawGrant); err != nil || parsed.Ticket.LeaseID != "sl-share0000001" {
		t.Fatalf("ParseShareGrantJSON raw = (%+v, %v)", parsed, err)
	}
	wrapped, _ := json.Marshal(map[string]any{"ok": true, "v": 1, "data": grant})
	if parsed, err := lend.ParseShareGrantJSON(wrapped); err != nil || parsed.Ticket.LeaseID != "sl-share0000001" {
		t.Fatalf("ParseShareGrantJSON envelope = (%+v, %v)", parsed, err)
	}

	// Wrong caller Ed25519 key fails GrantDigest binding.
	otherPub, _, _ := tunnel.GenerateEd25519Keypair()
	if err := lend.VerifyShareGrant(grant, otherPub, xcPub, "", lend.TransportAuto, now); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("wrong callerPub = %v, want approval_binding_failed", err)
	}
	// Wrong caller X25519 key fails key check.
	otherXC, _ := tunnel.GenerateX25519Keypair()
	if err := lend.VerifyShareGrant(grant, cPub, otherXC.PublicKey().Bytes(), "", lend.TransportAuto, now); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("wrong callerDataPub = %v, want approval_binding_failed", err)
	}
	// Incompatible transport fails closed with capability_unsupported.
	if err := lend.VerifyShareGrant(grant, cPub, xcPub, "", lend.TransportDirect, now); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("direct vs relay = %v, want capability_unsupported", err)
	}
	// Tampering serial fails signature verification.
	tampered := *grant
	tkCopy := *grant.Ticket
	tkCopy.Serial = "USB-OTHER"
	tampered.Ticket = &tkCopy
	if err := lend.VerifyShareGrant(&tampered, cPub, xcPub, "", lend.TransportAuto, now); err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
		t.Fatalf("tampered serial = %v, want ticket_invalid", err)
	}
}

func TestRunShareTransportIDMismatchAndWrongCallerKeyRejected(t *testing.T) {
	srv, err := broker.NewServer(broker.Config{BrokerID: "test-share-broker"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())
	brokerURL := ts.URL + "/slot"

	stateDir, err := os.MkdirTemp("/tmp", "ds-sh-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stateDir)

	dummyUpstream := func(context.Context) (net.Conn, error) {
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	startCtl := func(dir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
		return adbadapter.StartControlServer(dir, leaseID, fence, onRevoke)
	}

	req, _, _, _ := makeValidShareReq(t, "emulator-5554", 9, lend.RightsInteract, brokerURL)

	// 1. Wrong transport_id fails closed BEFORE bumping fence.
	if _, err := lend.RunShare(context.Background(), req, lend.WorkerConfig{
		HostDriver: androidhost.Driver{},
		StateDir:   stateDir,
		DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
			return []lend.DeviceOption{{Serial: "emulator-5554", State: "device", TransportID: 42}}, nil
		},
		DialUpstream: dummyUpstream,
		StartControl: startCtl,
	}); err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("transport_id mismatch got %v, want slot_offline", err)
	}
	if _, err := os.Stat(store.FenceFile(stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("fence file should not exist after rejected transport_id, err=%v", err)
	}

	// 2. Human lend picker admits both emulator-* and physical devices under
	// default filters, and excludes emulator-* only when KindFilterPhysical is
	// requested (v1.0.0 spec §1.5, §2.2).
	all := lend.FilterAndAnnotateDevices(context.Background(), stateDir, []lend.DeviceOption{
		{Serial: "emulator-5554", State: "device", TransportID: 9},
		{Serial: "USB-PHYS-1", State: "device", TransportID: 10},
	}, time.Now(), nil)
	if len(all) != 2 || all[0].DeviceKind != "emulator" || all[1].DeviceKind != "physical" {
		t.Fatalf("default lend picker should include both emulator and physical, got %+v", all)
	}
	physOnly, ferr := lend.FilterAndAnnotateDevicesForFilter(context.Background(), stateDir, []lend.DeviceOption{
		{Serial: "emulator-5554", State: "device", TransportID: 9},
		{Serial: "USB-PHYS-1", State: "device", TransportID: 10},
	}, lend.PlatformFilterAll, lend.KindFilterPhysical, time.Now(), nil)
	if ferr != nil {
		t.Fatalf("FilterAndAnnotateDevicesForFilter: %v", ferr)
	}
	if len(physOnly) != 1 || physOnly[0].Serial != "USB-PHYS-1" {
		t.Fatalf("physical-filtered lend picker must exclude emulator-*, got %+v", physOnly)
	}

	// 3. Matching transport_id succeeds, emits signed Ticket, and rejects an
	// attacker attempting tunnel handshake with a different X25519 key.
	grantCh := make(chan *lend.Grant, 1)
	cancelCh := make(chan struct{})
	shareDone := make(chan error, 1)
	go func() {
		_, serr := lend.RunShare(context.Background(), req, lend.WorkerConfig{
			HostDriver: androidhost.Driver{},
			StateDir:   stateDir,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{Serial: "emulator-5554", State: "device", TransportID: 9}}, nil
			},
			DialUpstream:    dummyUpstream,
			StartControl:    startCtl,
			DataDialTimeout: 5 * time.Second,
			CancelCh:        cancelCh,
			OnGrantIssued: func(g *lend.Grant, _ lend.ActiveLendInfo) error {
				grantCh <- g
				return nil
			},
		})
		shareDone <- serr
	}()

	var grant *lend.Grant
	select {
	case grant = <-grantCh:
	case err := <-shareDone:
		t.Fatalf("share exited before emitting grant: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for share grant")
	}

	// Attacker holds the full signed Grant, tries connecting with wrong X25519 key.
	wrongXC, _ := tunnel.GenerateX25519Keypair()
	dataDialer, err := lend.NewLendDataDialer(brokerURL, grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, dialErr := tunnel.DialCallerTransport(dialCtx, grant.Ticket, tunnel.CallerAuth{Route: grant.DataRouteID,
		ExpectedHostPub:    grant.HostPubKey,
		DisklessX25519Priv: wrongXC,
	}, tunnel.MuxConfig{DialData: dataDialer})
	dialCancel()
	if dialErr == nil || envelope.As(dialErr).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("wrong caller key handshake = %v, want approval_binding_failed", dialErr)
	}

	// Cancel share via CancelCh (stdin EOF) and verify clean lease release + audit.
	close(cancelCh)
	select {
	case err := <-shareDone:
		if err != nil {
			t.Fatalf("RunShare returned error on clean EOF cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for share teardown")
	}

	if _, ok, err := store.ReadLeaseRaw(stateDir, "emulator-5554"); err != nil || ok {
		t.Fatalf("lease should be released after EOF cancel, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(store.FenceFile(stateDir, "emulator-5554")); err != nil {
		t.Fatalf("monotonic fence file should persist after release: %v", err)
	}
	auditRaw, err := os.ReadFile(store.AuditLogPath(stateDir))
	if err != nil {
		t.Fatalf("read audit.jsonl: %v", err)
	}
	if !strings.Contains(string(auditRaw), `"event":"share_granted"`) || !strings.Contains(string(auditRaw), `"event":"share_ended"`) {
		t.Fatalf("audit.jsonl missing share_granted/share_ended:\n%s", auditRaw)
	}
}

func TestRunShareRelayEnforcesCallerEd25519AndX25519HostSide(t *testing.T) {
	srv, err := broker.NewServer(broker.Config{BrokerID: "test-share-auth-broker"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())
	brokerURL := ts.URL + "/slot"

	dummyUpstream := func(context.Context) (net.Conn, error) {
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	startCtl := func(dir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
		return adbadapter.StartControlServer(dir, leaseID, fence, onRevoke)
	}

	startShare := func(t *testing.T, req lend.ShareRequest, stateDir string) (*lend.Grant, chan struct{}, chan lend.WorkerResult, chan error) {
		t.Helper()
		grantCh := make(chan *lend.Grant, 1)
		cancelCh := make(chan struct{})
		resCh := make(chan lend.WorkerResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, serr := lend.RunShare(context.Background(), req, lend.WorkerConfig{
				HostDriver: androidhost.Driver{},
				StateDir:   stateDir,
				DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
					return []lend.DeviceOption{{Serial: req.Serial, State: "device", TransportID: req.TransportID}}, nil
				},
				DialUpstream:    dummyUpstream,
				StartControl:    startCtl,
				DataDialTimeout: 5 * time.Second,
				CancelCh:        cancelCh,
				OnGrantIssued: func(g *lend.Grant, _ lend.ActiveLendInfo) error {
					grantCh <- g
					return nil
				},
			})
			resCh <- res
			errCh <- serr
		}()
		select {
		case g := <-grantCh:
			return g, cancelCh, resCh, errCh
		case serr := <-errCh:
			t.Fatalf("share exited before emitting grant: %v", serr)
			return nil, nil, nil, nil
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for share grant")
			return nil, nil, nil, nil
		}
	}

	// Subcase 1: Valid X25519 key (Xc) + WRONG Ed25519 key (Csk) under forced relay -> HOST rejects!
	t.Run("wrong_ed25519_key_host_rejects", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-sh-ed1-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(stateDir)

		req, _, _, xcPriv := makeValidShareReqWithKeys(t, "emulator-5554", 11, lend.RightsView, brokerURL)
		grant, cancelCh, resCh, errCh := startShare(t, req, stateDir)
		defer close(cancelCh)

		_, wrongEdPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		dataDialer, err := lend.NewLendDataDialer(brokerURL, grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, dialErr := tunnel.DialCallerTransport(dialCtx, grant.Ticket, tunnel.CallerAuth{Route: grant.DataRouteID,
			ExpectedHostPub:    grant.HostPubKey,
			DisklessX25519Priv: xcPriv,
			Ed25519Priv:        wrongEdPriv,
		}, tunnel.MuxConfig{DialData: dataDialer})
		dialCancel()
		if dialErr == nil {
			t.Fatal("expected host to reject wrong Ed25519 signature under forced relay")
		}
		select {
		case res := <-resCh:
			if err := <-errCh; err != nil {
				t.Fatalf("RunShare cleanup error: %v", err)
			}
			if res.CloseReport == nil || res.CloseReport.Phase == tunnel.PhaseActive {
				t.Fatalf("host must reject before PhaseActive, got %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("host did not reject wrong Ed25519 caller promptly")
		}
	})

	// Subcase 2: Valid X25519 key (Xc) + MISSING Ed25519 signature under forced relay -> HOST rejects!
	t.Run("missing_ed25519_sig_host_rejects", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-sh-ed2-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(stateDir)

		req, _, _, xcPriv := makeValidShareReqWithKeys(t, "emulator-5554", 12, lend.RightsView, brokerURL)
		grant, cancelCh, resCh, errCh := startShare(t, req, stateDir)
		defer close(cancelCh)

		dataDialer, err := lend.NewLendDataDialer(brokerURL, grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, dialErr := tunnel.DialCallerTransport(dialCtx, grant.Ticket, tunnel.CallerAuth{Route: grant.DataRouteID,
			ExpectedHostPub:    grant.HostPubKey,
			DisklessX25519Priv: xcPriv,
		}, tunnel.MuxConfig{DialData: dataDialer})
		dialCancel()
		if dialErr == nil {
			t.Fatal("expected host to reject missing Ed25519 signature under forced relay")
		}
		select {
		case res := <-resCh:
			if err := <-errCh; err != nil {
				t.Fatalf("RunShare cleanup error: %v", err)
			}
			if res.CloseReport == nil || res.CloseReport.Phase == tunnel.PhaseActive {
				t.Fatalf("host must reject before PhaseActive, got %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("host did not reject missing Ed25519 caller promptly")
		}
	})

	// Subcase 3: Raw forged wsClientHello with bogus X25519 client_proof sent over /v1/data -> HOST rejects!
	t.Run("forged_raw_hello_bad_x25519_host_rejects", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "ds-sh-xc-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(stateDir)

		req, _, _, _ := makeValidShareReqWithKeys(t, "emulator-5554", 13, lend.RightsView, brokerURL)
		grant, cancelCh, resCh, errCh := startShare(t, req, stateDir)
		defer close(cancelCh)

		dataDialer, err := lend.NewLendDataDialer(brokerURL, grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 3*time.Second)
		ws, err := dataDialer(dialCtx, grant.Ticket.LeaseID, "data", relayproto.RoleCaller)
		if err != nil {
			dialCancel()
			t.Fatalf("dial /v1/data: %v", err)
		}
		eph, _ := tunnel.GenerateX25519Keypair()
		forgedHello, _ := json.Marshal(map[string]any{
			"v":              1,
			"lease_id":       grant.Ticket.LeaseID,
			"fence":          grant.Ticket.Fence,
			"channel":        "data",
			"caller_eph_pub": eph.PublicKey().Bytes(),
			"caller_nonce":   make([]byte, 32),
			"client_proof":   make([]byte, 32),
			"caller_sig":     make([]byte, ed25519.SignatureSize),
		})
		_ = ws.Write(dialCtx, websocket.MessageBinary, forgedHello)
		// Host must reject and close rather than sending wsServerHello.
		_, _, readErr := ws.Read(dialCtx)
		_ = ws.CloseNow()
		dialCancel()
		if readErr == nil {
			t.Fatal("expected host to reject forged raw wsClientHello")
		}
		select {
		case res := <-resCh:
			if err := <-errCh; err != nil {
				t.Fatalf("RunShare cleanup error: %v", err)
			}
			if res.CloseReport == nil || res.CloseReport.Phase == tunnel.PhaseActive {
				t.Fatalf("host must reject forged hello before PhaseActive, got %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("host did not reject forged raw hello promptly")
		}
	})
}

func TestRunShareCancelBeforeHandshakeDirectSignalingAndBlockedEmit(t *testing.T) {
	srv, err := broker.NewServer(broker.Config{BrokerID: "test-share-cancel-broker"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())
	brokerURL := ts.URL + "/slot"

	dummyUpstream := func(context.Context) (net.Conn, error) {
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	startCtl := func(dir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
		return adbadapter.StartControlServer(dir, leaseID, fence, onRevoke)
	}

	cases := []struct {
		name      string
		transport lend.TransportMode
		blockEmit bool
	}{
		{name: "eof_before_relay_handshake", transport: lend.TransportRelay},
		{name: "eof_during_direct_signaling", transport: lend.TransportDirect},
		{name: "eof_while_on_grant_issued_blocked", transport: lend.TransportRelay, blockEmit: true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, err := os.MkdirTemp("/tmp", "ds-sh-can-*")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(stateDir)

			req, _, _, _ := makeValidShareReq(t, "emulator-5554", uint64(20+i), lend.RightsView, brokerURL)
			req.Transport = tc.transport

			emitEntered := make(chan struct{})
			unblockEmit := make(chan struct{})
			defer close(unblockEmit)
			cancelCh := make(chan struct{})
			doneCh := make(chan error, 1)

			go func() {
				_, serr := lend.RunShare(context.Background(), req, lend.WorkerConfig{
					HostDriver: androidhost.Driver{},
					StateDir:   stateDir,
					DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
						return []lend.DeviceOption{{Serial: req.Serial, State: "device", TransportID: req.TransportID}}, nil
					},
					DialUpstream:    dummyUpstream,
					StartControl:    startCtl,
					DataDialTimeout: 15 * time.Second,
					CancelCh:        cancelCh,
					OnGrantIssued: func(*lend.Grant, lend.ActiveLendInfo) error {
						close(emitEntered)
						if tc.blockEmit {
							<-unblockEmit
						}
						return nil
					},
				})
				doneCh <- serr
			}()

			select {
			case <-emitEntered:
			case serr := <-doneCh:
				t.Fatalf("share exited before emit: %v", serr)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for emit")
			}
			if tc.transport == lend.TransportDirect && !tc.blockEmit {
				// Let host enter dialShareSignalingHost (/v1/data?channel=sig).
				time.Sleep(50 * time.Millisecond)
			}

			startCancel := time.Now()
			close(cancelCh)
			select {
			case serr := <-doneCh:
				if serr != nil {
					t.Fatalf("RunShare error on cancel: %v", serr)
				}
				if elapsed := time.Since(startCancel); elapsed > 3*time.Second {
					t.Fatalf("cancel took %s (should abort immediately, not wait for 15s dial timeout)", elapsed)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("RunShare hung on cancel")
			}

			if _, ok, err := store.ReadLeaseRaw(stateDir, req.Serial); err != nil || ok {
				t.Fatalf("lease must be released after cancel, got ok=%v err=%v", ok, err)
			}
			if _, err := os.Stat(store.FenceFile(stateDir, req.Serial)); err != nil {
				t.Fatalf("monotonic fence must persist: %v", err)
			}
			auditRaw, err := os.ReadFile(store.AuditLogPath(stateDir))
			if err != nil {
				t.Fatalf("read audit.jsonl: %v", err)
			}
			if !strings.Contains(string(auditRaw), `"event":"share_granted"`) || !strings.Contains(string(auditRaw), `"event":"share_ended"`) {
				t.Fatalf("audit.jsonl missing share_granted/share_ended:\n%s", auditRaw)
			}
		})
	}
}
