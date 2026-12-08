package tunnel

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

func makeValidLendTicket(t *testing.T, rights string, profile adbproto.Profile) (*Ticket, []byte) {
	t.Helper()
	hostPub, hostPriv, err := GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	digest := sha256.Sum256([]byte("lend-grant-digest-test"))
	tk := &Ticket{
		LeaseID:       "lease-lend-1",
		HostID:        "lend-host-1",
		Slot:          "pixel-1",
		Serial:        "SERIAL001",
		Fence:         7,
		Diskless:      true,
		CallerLabel:   UnverifiedRemoteCallerLabel,
		Executor:      "lend-remote",
		TrustMode:     "shared_uid",
		Capabilities:  Capabilities{Profile: profile, DenyDevTools: true, NonRenewable: true},
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		GrantDigest:   digest[:],
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(15 * time.Minute).Unix(),
		RightsVersion: LendRightsVersion,
		Rights:        rights,
	}
	return tk, hostPriv
}

func TestV1TicketCanonicalBytesUnchanged(t *testing.T) {
	hostPub, hostPriv, err := GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerPub, _, err := GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	digest := sha256.Sum256([]byte("pool-grant"))
	tk := &Ticket{
		LeaseID:       "lease-pool-1",
		HostID:        "host-1",
		Slot:          "s1",
		Serial:        "SER1",
		Fence:         3,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "exec-1",
		TrustMode:     "isolated_network",
		Capabilities:  Capabilities{Profile: adbproto.ProfileFull, AllowForward: true, AllowReverse: true},
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerPub,
		GrantDigest:   digest[:],
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(10 * time.Minute).Unix(),
	}
	if err := SignTicket(tk, hostPriv); err != nil {
		t.Fatalf("SignTicket v1 pool ticket: %v", err)
	}
	if err := VerifyTicket(tk, hostPub, now.Add(time.Minute)); err != nil {
		t.Fatalf("VerifyTicket v1 pool ticket: %v", err)
	}
	payload := canonicalTicketPayload(tk)
	if bytes.Contains(payload, []byte("lend-rights-v1\x00")) {
		t.Fatalf("v1 pool ticket canonical payload unexpectedly includes lend-rights-v1 suffix")
	}
}

func TestLendTicketInvariantsAndCeiling(t *testing.T) {
	now := time.Now().UTC()

	for _, tc := range []struct {
		name    string
		rights  string
		profile adbproto.Profile
	}{
		{name: "debug", rights: LendRightsDebug, profile: adbproto.ProfileFull},
		{name: "info", rights: LendRightsInfo, profile: adbproto.ProfileInfo},
	} {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			tk, hostPriv := makeValidLendTicket(t, tc.rights, tc.profile)
			if err := SignTicket(tk, hostPriv); err != nil {
				t.Fatalf("SignTicket(%s): %v", tc.name, err)
			}
			if err := VerifyTicket(tk, tk.HostPubKey, now.Add(time.Minute)); err != nil {
				t.Fatalf("VerifyTicket(%s): %v", tc.name, err)
			}
			if !bytes.Contains(canonicalTicketPayload(tk), []byte("lend-rights-v1\x00")) {
				t.Fatalf("lend ticket payload missing lend-rights-v1 domain separator")
			}
			if tc.rights == LendRightsInfo {
				pol := tk.Capabilities.ToPolicy()
				if err := pol.AuthorizeDeviceService(t.Context(), "shell:id"); err == nil {
					t.Fatalf("ProfileInfo policy unexpectedly allowed shell:id")
				}
			}
		})
	}

	rejectCases := []struct {
		name   string
		mutate func(tk *Ticket)
	}{
		{name: "empty_rights_with_remote_label", mutate: func(tk *Ticket) { tk.RightsVersion = 0; tk.Rights = "" }},
		{name: "empty_rights_with_version", mutate: func(tk *Ticket) { tk.Rights = "" }},
		{name: "unknown_rights", mutate: func(tk *Ticket) { tk.Rights = "admin" }},
		{name: "wrong_rights_version", mutate: func(tk *Ticket) { tk.RightsVersion = 2 }},
		{name: "not_diskless", mutate: func(tk *Ticket) { tk.Diskless = false; tk.Principal = "alice" }},
		{name: "named_principal", mutate: func(tk *Ticket) { tk.Principal = "alice" }},
		{name: "wrong_caller_label", mutate: func(tk *Ticket) { tk.CallerLabel = UnverifiedDisklessLabel }},
		{name: "wrong_trust_mode", mutate: func(tk *Ticket) { tk.TrustMode = "isolated_network" }},
		{name: "allow_forward", mutate: func(tk *Ticket) { tk.Capabilities.AllowForward = true }},
		{name: "allow_reverse", mutate: func(tk *Ticket) { tk.Capabilities.AllowReverse = true }},
		{name: "allow_chrome_devtools", mutate: func(tk *Ticket) { tk.Capabilities.AllowChromeDevTools = true }},
		{name: "deny_devtools_false", mutate: func(tk *Ticket) { tk.Capabilities.DenyDevTools = false }},
		{name: "renewable", mutate: func(tk *Ticket) { tk.Capabilities.NonRenewable = false }},
		{name: "enrolled_packages", mutate: func(tk *Ticket) { tk.Capabilities.EnrolledPackages = []string{"com.example.app"} }},
		{name: "debug_with_h5_profile", mutate: func(tk *Ticket) { tk.Capabilities.Profile = adbproto.ProfileH5 }},
		{name: "debug_with_info_profile", mutate: func(tk *Ticket) { tk.Capabilities.Profile = adbproto.ProfileInfo }},
		{name: "info_with_full_profile", mutate: func(tk *Ticket) { tk.Rights = LendRightsInfo; tk.Capabilities.Profile = adbproto.ProfileFull }},
	}

	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			tk, hostPriv := makeValidLendTicket(t, LendRightsDebug, adbproto.ProfileFull)
			tc.mutate(tk)
			err := SignTicket(tk, hostPriv)
			if err == nil {
				t.Fatalf("expected SignTicket to reject %s", tc.name)
			}
			if envelope.As(err).Code != envelope.CodeTicketInvalid {
				t.Fatalf("expected CodeTicketInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}
