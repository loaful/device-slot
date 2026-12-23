package tunnel_test

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Only the Host's key makes a ticket, no signed field can change, and nobody
// accepts one without the Host's key pinned (S1-03).
func TestTicketCannotBeForged(t *testing.T) {
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	alicePub, _, _ := tunnel.GenerateEd25519Keypair()
	_, brokerRoguePriv, _ := tunnel.GenerateEd25519Keypair()
	hostEph, _ := tunnel.GenerateX25519Keypair()
	now := time.Now()
	grantSum := sha256.Sum256([]byte("forge-test"))

	forged := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		LeaseID:       "sl-forged",
		HostID:        "mac-host-1",
		Slot:          "mac-host-1/DEV-SEC-01",
		Serial:        "DEV-SEC-01",
		Fence:         99,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "isolated-ws",
		TrustMode:     "isolated_network",
		Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull},
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  alicePub,
		GrantDigest:   grantSum[:],
		IssuedAtUnix:  now.Unix() - 1,
		ExpiresAtUnix: now.Add(time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(forged, brokerRoguePriv); err != nil {
		t.Fatal(err)
	}
	if err := tunnel.VerifyTicket(forged, hostPub, now); err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
		t.Fatalf("broker-forged ticket accepted: %v, want ticket_invalid", err)
	}

	real := *forged
	real.Capabilities.Profile = tunnel.ProfileH5
	if err := tunnel.SignTicket(&real, hostPriv); err != nil {
		t.Fatal(err)
	}
	if err := tunnel.VerifyTicket(&real, hostPub, now); err != nil {
		t.Fatalf("valid host ticket rejected: %v", err)
	}

	tamperedProfile := real
	tamperedProfile.Capabilities.Profile = tunnel.ProfileFull
	if err := tunnel.VerifyTicket(&tamperedProfile, hostPub, now); err == nil {
		t.Fatal("broker-escalated ticket profile (h5->full) was accepted")
	}

	tamperedFence := real
	tamperedFence.Fence++
	if err := tunnel.VerifyTicket(&tamperedFence, hostPub, now); err == nil {
		t.Fatal("broker-modified ticket fence was accepted")
	}

	malloryPub, _, _ := tunnel.GenerateEd25519Keypair()
	tamperedCaller := real
	tamperedCaller.CallerPubKey = malloryPub
	if err := tunnel.VerifyTicket(&tamperedCaller, hostPub, now); err == nil {
		t.Fatal("broker-substituted caller pubkey in ticket was accepted")
	}
	if err := tunnel.VerifyTicket(&real, nil, now); err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
		t.Fatalf("VerifyTicket without a pinned Host key = %v, want ticket_invalid", err)
	}
}
