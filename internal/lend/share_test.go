package lend_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func makeValidShareReq(t *testing.T, serial string, tid uint64, rights lend.Rights, brokerURL string) (lend.ShareRequest, ed25519.PublicKey, ed25519.PrivateKey, []byte) {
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
	return req, cPub, cPriv, xcPub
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
		StateDir: stateDir,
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

	// 2. Human lend picker MUST still exclude emulator-*.
	filtered := lend.FilterAndAnnotateDevices(context.Background(), stateDir, []lend.DeviceOption{
		{Serial: "emulator-5554", State: "device", TransportID: 9},
		{Serial: "USB-PHYS-1", State: "device", TransportID: 10},
	}, time.Now(), nil)
	if len(filtered) != 1 || filtered[0].Serial != "USB-PHYS-1" {
		t.Fatalf("human lend picker must exclude emulator-*, got %+v", filtered)
	}

	// 3. Matching transport_id succeeds, emits signed Ticket, and rejects an
	// attacker attempting tunnel handshake with a different X25519 key.
	grantCh := make(chan *lend.Grant, 1)
	cancelCh := make(chan struct{})
	shareDone := make(chan error, 1)
	go func() {
		_, serr := lend.RunShare(context.Background(), req, lend.WorkerConfig{
			StateDir: stateDir,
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
	_, dialErr := tunnel.DialCallerTransport(dialCtx, grant.Ticket, tunnel.CallerAuth{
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
