package tunnel

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// TestTicketV2BindingsFailClosed (v0.9.0 spec §4): the platform, device
// kind, capability set, caller identity key, and path policy are part of
// the signed Ticket v2 binding; each wrong or tampered value fails closed.
func TestTicketV2BindingsFailClosed(t *testing.T) {
	now := time.Now().UTC()
	signed := func(t *testing.T, rights string, profile Profile) *Ticket {
		t.Helper()
		tk, priv := makeValidLendTicket(t, rights, profile)
		if err := SignTicket(tk, priv); err != nil {
			t.Fatal(err)
		}
		if err := VerifyTicket(tk, tk.HostPubKey, now); err != nil {
			t.Fatalf("valid ticket: %v", err)
		}
		return tk
	}

	wantCaps := map[string][]CapID{
		LendRightsDebug:    {CapADB, CapInfo, CapScreen},
		LendRightsInteract: {CapInfo, CapScreen},
		LendRightsView:     {CapInfo, CapScreen},
		LendRightsInfo:     {CapInfo},
	}
	profiles := map[string]Profile{LendRightsDebug: ProfileFull, LendRightsInteract: ProfileScreen, LendRightsView: ProfileScreen, LendRightsInfo: ProfileInfo}
	for rights, want := range wantCaps {
		tk := signed(t, rights, profiles[rights])
		if len(tk.Caps) != len(want) {
			t.Fatalf("%s caps = %v, want %v", rights, tk.Caps, want)
		}
		for i := range want {
			if tk.Caps[i] != want[i] {
				t.Fatalf("%s caps = %v, want %v", rights, tk.Caps, want)
			}
		}
	}

	for _, tc := range []struct {
		name   string
		tamper func(*Ticket)
		resign bool
	}{
		{"platform_ios", func(tk *Ticket) { tk.Platform = "ios" }, true},
		{"platform_empty", func(tk *Ticket) { tk.Platform = "" }, true},
		{"kind_emulator", func(tk *Ticket) { tk.DeviceKind = "emulator" }, true},
		{"caps_unknown", func(tk *Ticket) { tk.Caps = append(tk.Caps, CapID("cap/ios")) }, false},
		{"caps_widened_unsigned", func(tk *Ticket) { tk.Caps = []CapID{CapADB, CapInfo} }, false},
		{"caps_dropped_unsigned", func(tk *Ticket) { tk.Caps = nil }, false},
		{"caller_id_missing", func(tk *Ticket) { tk.CallerIDPub = nil }, true},
		{"caller_id_swapped", func(tk *Ticket) { tk.CallerIDPub = make([]byte, 32); tk.CallerIDPub[0] = 1 }, false},
		{"path_policy_missing", func(tk *Ticket) { tk.PathPolicy = "" }, true},
		{"path_policy_unknown", func(tk *Ticket) { tk.PathPolicy = "turn" }, true},
		{"path_policy_flipped", func(tk *Ticket) { tk.PathPolicy = "direct" }, false},
		{"version_1", func(tk *Ticket) { tk.Version = 1 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tk, priv := makeValidLendTicket(t, LendRightsInfo, ProfileInfo)
			if tc.resign {
				tc.tamper(tk)
				if err := SignTicket(tk, priv); err == nil {
					t.Fatal("SignTicket accepted an invalid v2 binding")
				}
				return
			}
			if err := SignTicket(tk, priv); err != nil {
				t.Fatal(err)
			}
			tc.tamper(tk)
			err := VerifyTicket(tk, tk.HostPubKey, now)
			if err == nil {
				t.Fatal("VerifyTicket accepted a tampered v2 binding")
			}
			if c := envelope.As(err).Code; c != envelope.CodeTicketInvalid {
				t.Fatalf("code = %s, want %s", c, envelope.CodeTicketInvalid)
			}
		})
	}

	// A signer cannot grant caps its capabilities do not carry: SignTicket
	// derives Caps from Capabilities, so an info ticket never grants screen.
	tk, priv := makeValidLendTicket(t, LendRightsInfo, ProfileInfo)
	tk.Caps = []CapID{CapInfo, CapScreen}
	if err := SignTicket(tk, priv); err != nil {
		t.Fatal(err)
	}
	if tk.Grants(CapScreen) || tk.Grants(CapADB) || !tk.Grants(CapInfo) {
		t.Fatalf("info ticket grants %v", tk.Caps)
	}
}
