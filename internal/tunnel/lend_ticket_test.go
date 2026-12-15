package tunnel

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

func makeValidLendTicket(t *testing.T, rights string, profile Profile) (*Ticket, []byte) {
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
	caps := Capabilities{Profile: profile, DenyDevTools: true, NonRenewable: true}
	switch rights {
	case LendRightsDebug:
		caps.AllowScreen = true
		caps.AllowScreenInput = true
	case LendRightsInteract:
		caps.AllowScreen = true
		caps.AllowScreenInput = true
	case LendRightsView:
		caps.AllowScreen = true
	}
	tk := &Ticket{
		Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
		CallerIDPub: make([]byte, 32), PathPolicy: "relay",
		LeaseID:       "lease-lend-1",
		HostID:        "lend-host-1",
		Slot:          "pixel-1",
		Serial:        "SERIAL001",
		Fence:         7,
		Diskless:      true,
		CallerLabel:   UnverifiedRemoteCallerLabel,
		Executor:      "lend-remote",
		TrustMode:     "shared_uid",
		Capabilities:  caps,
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
		Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
		LeaseID:       "lease-pool-1",
		HostID:        "host-1",
		Slot:          "s1",
		Serial:        "SER1",
		Fence:         3,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "exec-1",
		TrustMode:     "isolated_network",
		Capabilities:  Capabilities{Profile: ProfileFull, AllowForward: true, AllowReverse: true},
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
	if bytes.Contains(payload, []byte("lend-rights-v2\x00")) {
		t.Fatalf("v1 pool ticket canonical payload unexpectedly includes lend-rights-v2 suffix")
	}
}

func TestLendTicketInvariantsAndCeiling(t *testing.T) {
	now := time.Now().UTC()

	for _, tc := range []struct {
		name    string
		rights  string
		profile Profile
	}{
		{name: "debug", rights: LendRightsDebug, profile: ProfileFull},
		{name: "interact", rights: LendRightsInteract, profile: ProfileScreen},
		{name: "view", rights: LendRightsView, profile: ProfileScreen},
		{name: "info", rights: LendRightsInfo, profile: ProfileInfo},
	} {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			tk, hostPriv := makeValidLendTicket(t, tc.rights, tc.profile)
			if err := SignTicket(tk, hostPriv); err != nil {
				t.Fatalf("SignTicket(%s): %v", tc.name, err)
			}
			if err := VerifyTicket(tk, tk.HostPubKey, now.Add(time.Minute)); err != nil {
				t.Fatalf("VerifyTicket(%s): %v", tc.name, err)
			}
			if !bytes.Contains(canonicalTicketPayload(tk), []byte("lend-rights-v2\x00")) {
				t.Fatalf("lend ticket payload missing lend-rights-v2 domain separator")
			}
			pol := adbproto.Policy{Profile: adbproto.Profile(tk.Capabilities.Profile), DenyDevTools: tk.Capabilities.DenyDevTools}
			if tc.rights == LendRightsInfo || tc.rights == LendRightsView || tc.rights == LendRightsInteract {
				if err := pol.AuthorizeDeviceService(t.Context(), "shell:id"); err == nil {
					t.Fatalf("%s policy unexpectedly allowed shell:id", tc.rights)
				}
			}
			if tc.rights == LendRightsView || tc.rights == LendRightsInteract {
				if err := pol.AuthorizeDeviceService(t.Context(), "shell:getprop ro.product.model"); err == nil {
					t.Fatalf("%s policy unexpectedly allowed fixed getprop", tc.rights)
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
		{name: "full_rights_rejected", mutate: func(tk *Ticket) { tk.Rights = "full" }},
		{name: "v1_rights_version_rejected", mutate: func(tk *Ticket) { tk.RightsVersion = 1 }},
		{name: "future_rights_version_rejected", mutate: func(tk *Ticket) { tk.RightsVersion = 3 }},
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
		{name: "debug_with_h5_profile", mutate: func(tk *Ticket) { tk.Capabilities.Profile = ProfileH5 }},
		{name: "debug_with_info_profile", mutate: func(tk *Ticket) { tk.Capabilities.Profile = ProfileInfo }},
		{name: "debug_without_screen", mutate: func(tk *Ticket) { tk.Capabilities.AllowScreen = false; tk.Capabilities.AllowScreenInput = false }},
		{name: "info_with_full_profile", mutate: func(tk *Ticket) {
			tk.Rights = LendRightsInfo
			tk.Capabilities.Profile = ProfileFull
			tk.Capabilities.AllowScreen = false
			tk.Capabilities.AllowScreenInput = false
		}},
		{name: "info_with_screen", mutate: func(tk *Ticket) {
			tk.Rights = LendRightsInfo
			tk.Capabilities.Profile = ProfileInfo
			tk.Capabilities.AllowScreen = true
			tk.Capabilities.AllowScreenInput = false
		}},
		{name: "view_with_input", mutate: func(tk *Ticket) {
			tk.Rights = LendRightsView
			tk.Capabilities.Profile = ProfileScreen
			tk.Capabilities.AllowScreen = true
			tk.Capabilities.AllowScreenInput = true
		}},
		{name: "view_with_info_profile", mutate: func(tk *Ticket) {
			tk.Rights = LendRightsView
			tk.Capabilities.Profile = ProfileInfo
			tk.Capabilities.AllowScreen = true
			tk.Capabilities.AllowScreenInput = false
		}},
		{name: "interact_with_full_profile", mutate: func(tk *Ticket) { tk.Rights = LendRightsInteract; tk.Capabilities.Profile = ProfileFull }},
		{name: "interact_without_input", mutate: func(tk *Ticket) {
			tk.Rights = LendRightsInteract
			tk.Capabilities.Profile = ProfileScreen
			tk.Capabilities.AllowScreenInput = false
		}},
		{name: "screen_input_without_video", mutate: func(tk *Ticket) { tk.Capabilities.AllowScreen = false; tk.Capabilities.AllowScreenInput = true }},
	}

	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			tk, hostPriv := makeValidLendTicket(t, LendRightsDebug, ProfileFull)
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
