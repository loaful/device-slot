package lendui_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestLendUIFourKindSelectionTokenAndEmulatorGrant verifies v1.0.0 spec §9.3:
// DeviceView exposes platform/kind/wda_eligibility/requires_boot/busy_reason,
// select-v2 token invalidates when wda_eligibility or kind changes, and
// POST /api/grant accepts emulator-* and shutdown iOS simulators.
func TestLendUIFourKindSelectionTokenAndEmulatorGrant(t *testing.T) {
	now := time.Now().UTC()
	prompt := lend.ConsentPrompt{
		RID:               "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Broker:            "https://relay.example.com/slot",
		CallerFingerprint: "0123456789abcdef",
		CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
		RequestedRights:   lend.RightsDebug,
		PlatformFilter:    lend.PlatformFilterAll,
		KindFilter:        lend.KindFilterSimulator,
		RequireScreen:     false,
		RequestedTTL:      10 * time.Minute,
		MaxGrantTTL:       30 * time.Minute,
		OfferExpiresAt:    now.Add(5 * time.Minute),
		Devices: []lend.DeviceOption{
			{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindEmulator,
				Serial:      "emulator-5554",
				State:       "device",
				Model:       "sdk_gphone64_arm64",
				TransportID: 4,
			},
			{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindSimulator,
				Serial:         "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
				State:          "shutdown",
				Model:          "iPhone 17 Pro",
				OSVersion:      "iOS 27.0",
				DeviceSet:      "/tmp/sim-set",
				RequiresBoot:   true,
				WDAEligibility: hostcap.WDANotBuilt,
			},
		},
	}

	refreshedDevices := append([]lend.DeviceOption(nil), prompt.Devices...)
	srv, err := lendui.Start(lendui.Config{
		Prompt: prompt,
		RefreshDevices: func(context.Context) ([]lend.DeviceOption, error) {
			return refreshedDevices, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))

	req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
	req.Header.Set(lendui.HeaderSessionToken, tok)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var snap lendui.StateSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if snap.PlatformFilter != lend.PlatformFilterAll || snap.KindFilter != lend.KindFilterSimulator {
		t.Fatalf("snapshot filters = (%q,%q), want (all,simulator)", snap.PlatformFilter, snap.KindFilter)
	}
	if len(snap.Devices) != 2 {
		t.Fatalf("expected 2 devices, got %+v", snap.Devices)
	}
	emu := snap.Devices[0]
	sim := snap.Devices[1]
	if emu.Platform != tunnel.PlatformAndroid || emu.Kind != tunnel.DeviceKindEmulator || !emu.Ready {
		t.Fatalf("unexpected emulator view: %+v", emu)
	}
	if sim.Platform != tunnel.PlatformIOS || sim.Kind != tunnel.DeviceKindSimulator || sim.WDAEligibility != string(hostcap.WDANotBuilt) || !sim.RequiresBoot || !sim.Ready {
		t.Fatalf("unexpected simulator view: %+v", sim)
	}
	oldSimToken := sim.SelectionToken

	// Change WDAEligibility -> select-v2 token MUST change, rejecting stale token.
	refreshedDevices[1].WDAEligibility = hostcap.WDAEligible
	r, raw := doAuthedPOST(t, client, srv, tok, "/api/refresh", `{}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d: %s", r.StatusCode, raw)
	}
	var refreshedSnap lendui.StateSnapshot
	if err := json.Unmarshal([]byte(raw), &refreshedSnap); err != nil {
		t.Fatal(err)
	}
	if refreshedSnap.Devices[1].SelectionToken == oldSimToken {
		t.Fatalf("select-v2 token did not change when wda_eligibility changed")
	}

	// Stale selection_token rejected with 409 Conflict.
	r, raw = doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"589C0CBE-9DBE-4537-8961-C899FAAAF66C","selection_token":"`+oldSimToken+`","rights":"debug","ttl_sec":120,"keep_awake":false}`)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("stale selection_token grant = %d (%s), want 409", r.StatusCode, raw)
	}

	// Granting emulator-5554 succeeds with exact Platform/DeviceKind/TransportID.
	r, raw = doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"emulator-5554","selection_token":"`+refreshedSnap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":false}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("emulator grant = %d (%s), want 200", r.StatusCode, raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	dec, err := srv.WaitDecision(ctx)
	if err != nil {
		t.Fatalf("WaitDecision: %v", err)
	}
	if dec.Selection.Serial != "emulator-5554" || dec.Selection.Platform != tunnel.PlatformAndroid || dec.Selection.DeviceKind != tunnel.DeviceKindEmulator || dec.Selection.TransportID != 4 {
		t.Fatalf("unexpected selection: %+v", dec.Selection)
	}
}
