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
		{"platform_empty", func(tk *Ticket) { tk.Platform = "" }, true},
		{"platform_unknown", func(tk *Ticket) { tk.Platform = "linux" }, true},
		{"android_simulator_pair", func(tk *Ticket) { tk.Platform = PlatformAndroid; tk.DeviceKind = DeviceKindSimulator }, true},
		{"ios_emulator_pair", func(tk *Ticket) { tk.Platform = PlatformIOS; tk.DeviceKind = DeviceKindEmulator }, true},
		{"kind_unknown", func(tk *Ticket) { tk.DeviceKind = "tablet" }, true},
		{"caps_unknown", func(tk *Ticket) { tk.Caps = append(tk.Caps, CapID("cap/unknown")) }, false},
		{"caps_ios_on_android", func(tk *Ticket) { tk.Caps = []CapID{CapIOS, CapInfo} }, false},
		{"caps_widened_unsigned", func(tk *Ticket) { tk.Caps = []CapID{CapADB, CapInfo} }, false},
		{"caps_dropped_unsigned", func(tk *Ticket) { tk.Caps = nil }, false},
		{"platform_flipped_unsigned", func(tk *Ticket) { tk.Platform = PlatformIOS }, false},
		{"kind_flipped_unsigned", func(tk *Ticket) { tk.DeviceKind = DeviceKindEmulator }, false},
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

// TestTicketV2ValidityMatrixA1 (v1.0.0 spec §2.3, §11 row A1): every valid
// (platform, kind, rights, screen) cell signs and verifies with exact sorted
// Caps, every unlisted or cross-platform combination fails closed with
// ticket_invalid, and mutating any signed field breaks verification.
func TestTicketV2ValidityMatrixA1(t *testing.T) {
	now := time.Now().UTC()

	type cell struct {
		name             string
		platform         string
		kind             string
		rights           string
		profile          Profile
		allowScreen      bool
		allowScreenInput bool
		wantOK           bool
		wantCaps         []CapID
	}

	cells := []cell{
		// Android physical (all 4 rights)
		{"android_physical_info", PlatformAndroid, DeviceKindPhysical, LendRightsInfo, ProfileInfo, false, false, true, []CapID{CapInfo}},
		{"android_physical_view", PlatformAndroid, DeviceKindPhysical, LendRightsView, ProfileScreen, true, false, true, []CapID{CapInfo, CapScreen}},
		{"android_physical_interact", PlatformAndroid, DeviceKindPhysical, LendRightsInteract, ProfileScreen, true, true, true, []CapID{CapInfo, CapScreen}},
		{"android_physical_debug", PlatformAndroid, DeviceKindPhysical, LendRightsDebug, ProfileFull, true, true, true, []CapID{CapADB, CapInfo, CapScreen}},
		{"android_physical_debug_no_screen_rejected", PlatformAndroid, DeviceKindPhysical, LendRightsDebug, ProfileFull, false, false, false, nil},
		{"android_physical_debug_screen_no_input_rejected", PlatformAndroid, DeviceKindPhysical, LendRightsDebug, ProfileFull, true, false, false, nil},
		// Android emulator (all 4 rights)
		{"android_emulator_info", PlatformAndroid, DeviceKindEmulator, LendRightsInfo, ProfileInfo, false, false, true, []CapID{CapInfo}},
		{"android_emulator_view", PlatformAndroid, DeviceKindEmulator, LendRightsView, ProfileScreen, true, false, true, []CapID{CapInfo, CapScreen}},
		{"android_emulator_interact", PlatformAndroid, DeviceKindEmulator, LendRightsInteract, ProfileScreen, true, true, true, []CapID{CapInfo, CapScreen}},
		{"android_emulator_debug", PlatformAndroid, DeviceKindEmulator, LendRightsDebug, ProfileFull, true, true, true, []CapID{CapADB, CapInfo, CapScreen}},
		{"android_emulator_debug_no_screen_rejected", PlatformAndroid, DeviceKindEmulator, LendRightsDebug, ProfileFull, false, false, false, nil},
		// iOS simulator (info, view, interact, debug+screen, debug CLI-only)
		{"ios_simulator_info", PlatformIOS, DeviceKindSimulator, LendRightsInfo, ProfileInfo, false, false, true, []CapID{CapInfo}},
		{"ios_simulator_view", PlatformIOS, DeviceKindSimulator, LendRightsView, ProfileScreen, true, false, true, []CapID{CapInfo, CapScreen}},
		{"ios_simulator_interact", PlatformIOS, DeviceKindSimulator, LendRightsInteract, ProfileScreen, true, true, true, []CapID{CapInfo, CapScreen}},
		{"ios_simulator_debug_with_screen", PlatformIOS, DeviceKindSimulator, LendRightsDebug, ProfileFull, true, true, true, []CapID{CapInfo, CapIOS, CapScreen}},
		{"ios_simulator_debug_cli_only", PlatformIOS, DeviceKindSimulator, LendRightsDebug, ProfileFull, false, false, true, []CapID{CapInfo, CapIOS}},
		{"ios_simulator_debug_screen_no_input_rejected", PlatformIOS, DeviceKindSimulator, LendRightsDebug, ProfileFull, true, false, false, nil},
		{"ios_simulator_debug_input_no_screen_rejected", PlatformIOS, DeviceKindSimulator, LendRightsDebug, ProfileFull, false, true, false, nil},
		{"ios_simulator_view_no_screen_rejected", PlatformIOS, DeviceKindSimulator, LendRightsView, ProfileScreen, false, false, false, nil},
		{"ios_simulator_interact_no_screen_rejected", PlatformIOS, DeviceKindSimulator, LendRightsInteract, ProfileScreen, false, false, false, nil},
		// iOS physical (info, view, interact, debug+screen, debug CLI-only)
		{"ios_physical_info", PlatformIOS, DeviceKindPhysical, LendRightsInfo, ProfileInfo, false, false, true, []CapID{CapInfo}},
		{"ios_physical_view", PlatformIOS, DeviceKindPhysical, LendRightsView, ProfileScreen, true, false, true, []CapID{CapInfo, CapScreen}},
		{"ios_physical_interact", PlatformIOS, DeviceKindPhysical, LendRightsInteract, ProfileScreen, true, true, true, []CapID{CapInfo, CapScreen}},
		{"ios_physical_debug_with_screen", PlatformIOS, DeviceKindPhysical, LendRightsDebug, ProfileFull, true, true, true, []CapID{CapInfo, CapIOS, CapScreen}},
		{"ios_physical_debug_cli_only", PlatformIOS, DeviceKindPhysical, LendRightsDebug, ProfileFull, false, false, true, []CapID{CapInfo, CapIOS}},
		{"ios_physical_debug_screen_no_input_rejected", PlatformIOS, DeviceKindPhysical, LendRightsDebug, ProfileFull, true, false, false, nil},
		// Cross-platform invalid pairs
		{"android_simulator_rejected", PlatformAndroid, DeviceKindSimulator, LendRightsDebug, ProfileFull, true, true, false, nil},
		{"ios_emulator_rejected", PlatformIOS, DeviceKindEmulator, LendRightsDebug, ProfileFull, true, true, false, nil},
		{"unknown_platform_rejected", "windows", DeviceKindPhysical, LendRightsInfo, ProfileInfo, false, false, false, nil},
		{"unknown_kind_rejected", PlatformIOS, "virtual", LendRightsInfo, ProfileInfo, false, false, false, nil},
		// H5 profile invalid on lend tickets (both platforms)
		{"ios_debug_h5_rejected", PlatformIOS, DeviceKindSimulator, LendRightsDebug, ProfileH5, false, false, false, nil},
		{"android_emulator_h5_rejected", PlatformAndroid, DeviceKindEmulator, LendRightsDebug, ProfileH5, true, true, false, nil},
	}

	for _, tc := range cells {
		t.Run(tc.name, func(t *testing.T) {
			tk, priv := makeValidLendTicket(t, tc.rights, tc.profile)
			tk.Platform = tc.platform
			tk.DeviceKind = tc.kind
			tk.Capabilities.Profile = tc.profile
			tk.Capabilities.AllowScreen = tc.allowScreen
			tk.Capabilities.AllowScreenInput = tc.allowScreenInput
			err := SignTicket(tk, priv)
			if !tc.wantOK {
				if err == nil {
					t.Fatalf("SignTicket unexpectedly accepted invalid cell %s", tc.name)
				}
				if c := envelope.As(err).Code; c != envelope.CodeTicketInvalid {
					t.Fatalf("code = %s, want %s (%v)", c, envelope.CodeTicketInvalid, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("SignTicket failed for valid cell %s: %v", tc.name, err)
			}
			if tk.Version != TicketVersion {
				t.Fatalf("version = %d, want %d", tk.Version, TicketVersion)
			}
			if err := VerifyTicket(tk, tk.HostPubKey, now); err != nil {
				t.Fatalf("VerifyTicket failed for %s: %v", tc.name, err)
			}
			if len(tk.Caps) != len(tc.wantCaps) {
				t.Fatalf("caps = %v, want %v", tk.Caps, tc.wantCaps)
			}
			for i := range tc.wantCaps {
				if tk.Caps[i] != tc.wantCaps[i] {
					t.Fatalf("caps = %v, want %v", tk.Caps, tc.wantCaps)
				}
			}
			// Cross-platform cap presence sanity check.
			if tc.platform == PlatformIOS && tk.Grants(CapADB) {
				t.Fatalf("ios ticket granted cap/adb: %v", tk.Caps)
			}
			if tc.platform == PlatformAndroid && tk.Grants(CapIOS) {
				t.Fatalf("android ticket granted cap/ios: %v", tk.Caps)
			}
		})
	}

	// Mutating any signed field on a valid iOS debug ticket must fail VerifyTicket
	// with CodeTicketInvalid (cross-platform cap substitution included).
	t.Run("mutate_every_signed_field", func(t *testing.T) {
		mutations := []struct {
			name   string
			mutate func(*Ticket)
		}{
			{"platform", func(tk *Ticket) { tk.Platform = PlatformAndroid }},
			{"device_kind", func(tk *Ticket) { tk.DeviceKind = DeviceKindPhysical }},
			{"lease_id", func(tk *Ticket) { tk.LeaseID = "lease-tampered" }},
			{"host_id", func(tk *Ticket) { tk.HostID = "host-tampered" }},
			{"slot", func(tk *Ticket) { tk.Slot = "slot-tampered" }},
			{"serial", func(tk *Ticket) { tk.Serial = "SERIAL-TAMPERED" }},
			{"fence", func(tk *Ticket) { tk.Fence++ }},
			{"allow_screen", func(tk *Ticket) { tk.Capabilities.AllowScreen = false; tk.Capabilities.AllowScreenInput = false }},
			{"caps_swap_adb", func(tk *Ticket) { tk.Caps = []CapID{CapADB, CapInfo, CapScreen} }},
			{"path_policy", func(tk *Ticket) { tk.PathPolicy = "auto" }},
			{"caller_pub", func(tk *Ticket) { tk.CallerPubKey[0] ^= 0xff }},
			{"caller_id_pub", func(tk *Ticket) { tk.CallerIDPub[0] ^= 0xff }},
			{"host_eph_pub", func(tk *Ticket) { tk.HostEphPubKey[0] ^= 0xff }},
			{"grant_digest", func(tk *Ticket) { tk.GrantDigest[0] ^= 0xff }},
			{"issued_at", func(tk *Ticket) { tk.IssuedAtUnix-- }},
			{"expires_at", func(tk *Ticket) { tk.ExpiresAtUnix++ }},
			{"transport_id", func(tk *Ticket) { tk.TransportID = 99 }},
			{"rights", func(tk *Ticket) { tk.Rights = LendRightsInteract }},
			{"device_props", func(tk *Ticket) { tk.DeviceProps = map[string]string{"k": "v"} }},
		}
		for _, m := range mutations {
			t.Run(m.name, func(t *testing.T) {
				tk, priv := makeValidLendTicket(t, LendRightsDebug, ProfileFull)
				tk.Platform = PlatformIOS
				tk.DeviceKind = DeviceKindSimulator
				tk.Capabilities.AllowScreen = true
				tk.Capabilities.AllowScreenInput = true
				if err := SignTicket(tk, priv); err != nil {
					t.Fatal(err)
				}
				m.mutate(tk)
				err := VerifyTicket(tk, tk.HostPubKey, now)
				if err == nil {
					t.Fatalf("VerifyTicket accepted mutation %s", m.name)
				}
				if c := envelope.As(err).Code; c != envelope.CodeTicketInvalid {
					t.Fatalf("mutation %s code = %s, want %s", m.name, c, envelope.CodeTicketInvalid)
				}
			})
		}
	})
}
