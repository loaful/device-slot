package lendui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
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

// TestLendUIVirtualDebugNoticeDOM verifies S2-1 (v1.0.0 spec §3): selecting an
// Android emulator or iOS simulator under Debug rights renders the required
// platform-specific virtual-device notice in consent-text, while physical
// devices and non-Debug rights do not.
func TestLendUIVirtualDebugNoticeDOM(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name          string
		rights        lend.Rights
		dev           lend.DeviceOption
		wantZH   string
		wantEN   string
		forbidZH []string
		forbidEN []string
	}{
		{
			name:   "android_emulator_debug_shows_loopback_notice",
			rights: lend.RightsDebug,
			dev: lend.DeviceOption{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindEmulator,
				Serial:      "emulator-5554",
				State:       "device",
				Model:       "sdk_gphone64_arm64",
				TransportID: 4,
			},
			wantZH: "虚拟设备可访问这台 Mac 的本机回环服务",
			wantEN: "Virtual device can reach this Mac's loopback services under Debug rights",
			forbidZH: []string{
				"以你的本机用户身份在这台 Mac 上运行程序",
				"loopback services",
				"run programs on this Mac",
			},
			forbidEN: []string{"run programs on this Mac as you"},
		},
		{
			name:   "ios_simulator_debug_shows_host_exec_notice",
			rights: lend.RightsDebug,
			dev: lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindSimulator,
				Serial:         "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
				State:          "shutdown",
				Model:          "iPhone 17 Pro",
				DeviceSet:      "/tmp/sim-set",
				RequiresBoot:   true,
				WDAEligibility: hostcap.WDANotBuilt,
			},
			wantZH: "以你的本机用户身份在这台 Mac 上运行程序",
			wantEN: "Debug rights let the borrower run programs on this Mac as you",
			forbidZH: []string{
				"虚拟设备可访问这台 Mac 的本机回环服务",
				"run programs on this Mac",
				"loopback services",
			},
			forbidEN: []string{"loopback services"},
		},
		{
			name:   "android_physical_debug_hides_virtual_notices",
			rights: lend.RightsDebug,
			dev: lend.DeviceOption{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindPhysical,
				Serial:      "USB-PHYS-1",
				State:       "device",
				Model:       "Pixel_9",
				TransportID: 5,
			},
			forbidZH: []string{"本机回环服务", "运行程序", "loopback services", "run programs on this Mac"},
			forbidEN: []string{"loopback services", "run programs on this Mac"},
		},
		{
			name:   "android_emulator_view_hides_debug_notice",
			rights: lend.RightsView,
			dev: lend.DeviceOption{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindEmulator,
				Serial:      "emulator-5554",
				State:       "device",
				Model:       "sdk_gphone64_arm64",
				TransportID: 4,
			},
			forbidZH: []string{"本机回环服务", "运行程序", "loopback services", "run programs on this Mac"},
			forbidEN: []string{"loopback services", "run programs on this Mac"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := lend.ConsentPrompt{
				RID:               "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Broker:            "https://relay.example.com/slot",
				CallerFingerprint: "0123456789abcdef",
				CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
				RequestedRights:   tc.rights,
				PlatformFilter:    lend.PlatformFilterAll,
				KindFilter:        lend.KindFilterAny,
				RequestedTTL:      10 * time.Minute,
				MaxGrantTTL:       30 * time.Minute,
				OfferExpiresAt:    now.Add(5 * time.Minute),
				Devices:           []lend.DeviceOption{tc.dev},
			}
			srv, err := lendui.Start(lendui.Config{
				Prompt: prompt,
				Now:    func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			client := &http.Client{Timeout: 3 * time.Second}
			jsResp, err := client.Get(srv.Origin() + "/app.js")
			if err != nil {
				t.Fatal(err)
			}
			appJS, err := io.ReadAll(jsResp.Body)
			jsResp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}

			u, _ := srv.MintLaunchURL()
			tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
			req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
			req.Header.Set(lendui.HeaderSessionToken, tok)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			snapJSON, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}

			forbidZHJSON, _ := json.Marshal(tc.forbidZH)
			forbidENJSON, _ := json.Marshal(tc.forbidEN)
			script := fmt.Sprintf(`
const vm = require("vm");
const assert = require("assert");
function makeEl(id) {
  return {
    id, hidden: false, disabled: false, checked: false, textContent: "", className: "",
    style: {}, children: [], listeners: {},
    get firstChild() { return this.children[0] || null; },
    removeChild(c) { const i = this.children.indexOf(c); if (i >= 0) this.children.splice(i, 1); },
    setAttribute(k, v) { this[k] = v; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    appendChild(c) { this.children.push(c); },
    focus() {}
  };
}
const ids = [
  "app","workspace","lang-switch","btn-lang-zh","btn-lang-en","progress-track",
  "stepper-nav","stepper","step-connect","step-connect-dot","step-connect-label",
  "step-review","step-review-dot","step-review-label","step-active","step-active-dot",
  "step-active-label","step-ended","step-ended-dot","step-ended-label",
  "caller-banner","caller-badge","view-loading","loading-heading","loading-desc",
  "view-connecting","connecting-heading","connecting-desc","connecting-error",
  "btn-cancel-connecting","spin-cancel-connecting","label-cancel-connecting",
  "view-auth-error","auth-error-heading","auth-error-msg","auth-hint-p1","auth-hint-p2","auth-hint-p3",
  "view-pending","pending-heading","pending-lead","dt-caller","meta-caller",
  "dt-fp","meta-fp","dt-broker","meta-broker","dt-rights","meta-rights",
  "dt-deadline","meta-deadline","advisory-block","advisory-label","meta-advisory",
  "picker-heading","picker-legend","discovery-error","device-list","device-empty",
  "picker-status","btn-refresh","spin-refresh","label-refresh",
  "keep-awake","keep-awake-title","keep-awake-desc","consent-text","action-error",
  "btn-cancel","spin-cancel","label-cancel","btn-deny","spin-deny","label-deny",
  "btn-grant","spin-grant","label-grant","pending-footnote",
  "view-granting","granting-heading","granting-desc","granting-error",
  "btn-stop-granting","spin-stop-granting","label-stop-granting",
  "view-active","active-heading","countdown-label","active-countdown","active-until",
  "active-device","dt-active-fp","active-fp","dt-active-rights","active-rights",
  "dt-active-lease","active-lease","dt-active-path","active-path","dt-active-link","active-link-wrap","active-link","dt-active-ka","active-keep-awake","active-error",
  "btn-stop","spin-stop","label-stop","active-foot-p1","active-foot-p2",
  "view-ended","ended-heading","ended-summary","ended-detail","ended-meta",
  "dt-ended-device","ended-device","dt-ended-cause","ended-cause",
  "dt-ended-path","ended-path-wrap","ended-path",
  "dt-ended-timing","ended-timing-wrap","ended-timing",
  "dt-ended-owner-attr","ended-owner-attr-wrap","ended-owner-attr",
  "dt-ended-caller-attr","ended-caller-attr-wrap","ended-caller-attr",
  "dt-ended-at","ended-at","ended-footnote"
];
const elements = {};
for (const id of ids) elements[id] = makeEl(id);
elements["keep-awake"].parentNode = makeEl("keep-awake-row");
const snap = %s;
let polled = 0;
const sandbox = {
  console, setTimeout, clearTimeout, setInterval, clearInterval, AbortController,
  document: {
    readyState: "complete",
    documentElement: makeEl("html"),
    body: makeEl("body"),
    getElementById: (id) => elements[id] || null,
    createElement: (tag) => makeEl(tag),
    addEventListener: () => {}
  },
  window: {
    location: { hash: "#boot=" + "a".repeat(48), pathname: "/" },
    history: { replaceState: () => {} }
  },
  fetch: async (url) => {
    if (url === "/api/session") {
      return { ok: true, status: 200, json: async () => ({ token: "tok" }) };
    }
    if (polled++ === 0) return { ok: true, status: 200, json: async () => snap };
    return new Promise(() => {});
  }
};
vm.runInNewContext(%q, sandbox);
setTimeout(() => {
  const wantZH = %q;
  const wantEN = %q;
  const forbidZH = %s;
  const forbidEN = %s;
  const zhText = elements["consent-text"].textContent;
  if (wantZH) {
    assert.ok(zhText.includes(wantZH), "zh: consent-text missing " + wantZH + "; got: " + zhText);
  }
  for (const bad of forbidZH) {
    assert.ok(!zhText.includes(bad), "zh: consent-text unexpectedly contains " + bad + "; got: " + zhText);
  }
  for (const fn of elements["btn-lang-en"].listeners.click || []) fn();
  const enText = elements["consent-text"].textContent;
  if (wantEN) {
    assert.ok(enText.includes(wantEN), "en: consent-text missing " + wantEN + "; got: " + enText);
  }
  for (const bad of forbidEN) {
    assert.ok(!enText.includes(bad), "en: consent-text unexpectedly contains " + bad + "; got: " + enText);
  }
  process.exit(0);
}, 250);
`, string(snapJSON), string(appJS), tc.wantZH, tc.wantEN, string(forbidZHJSON), string(forbidENJSON))

			nodeCtx, cancelNode := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancelNode()
			if out, err := exec.CommandContext(nodeCtx, nodePath, "-e", script).CombinedOutput(); err != nil {
				t.Fatalf("node DOM virtual notice test failed: %v\n%s", err, string(out))
			}
		})
	}
}

// TestLendUIEmptyPickerDenyEmitsNoMatchingDevice verifies S2-4: denying when
// zero matching devices exist emits the structured not_found / no_matching_device
// selection instead of generic owner denial.
func TestLendUIEmptyPickerDenyEmitsNoMatchingDevice(t *testing.T) {
	now := time.Now().UTC()
	prompt := lend.ConsentPrompt{
		RID:               "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Broker:            "https://relay.example.com/slot",
		CallerFingerprint: "0123456789abcdef",
		CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
		RequestedRights:   lend.RightsDebug,
		PlatformFilter:    lend.PlatformFilterIOS,
		KindFilter:        lend.KindFilterPhysical,
		RequestedTTL:      10 * time.Minute,
		MaxGrantTTL:       30 * time.Minute,
		OfferExpiresAt:    now.Add(5 * time.Minute),
		Devices:           nil,
	}
	srv, err := lendui.Start(lendui.Config{Prompt: prompt})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	u, _ := srv.MintLaunchURL()
	tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
	resp, raw := doAuthedPOST(t, client, srv, tok, "/api/deny", `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/deny = %d: %s", resp.StatusCode, raw)
	}
	dec, err := srv.WaitDecision(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if dec.Selection.Action != lend.ActionDeny || dec.Selection.DenyCode != envelope.CodeNotFound || dec.Selection.Reason != lend.DenyReasonNoMatchingDevice {
		t.Fatalf("empty picker deny selection = %+v, want (deny, not_found, no_matching_device)", dec.Selection)
	}
}

// TestLendUIRefreshFailureFailsClosedAndBlocksGrant verifies S2-2: when
// /api/refresh fails (e.g. pool.lock contention or discovery error), stale
// ready rows are cleared and /api/grant is rejected with 409 Conflict until a
// subsequent /api/refresh succeeds.
func TestLendUIRefreshFailureFailsClosedAndBlocksGrant(t *testing.T) {
	now := time.Now().UTC()
	emu := lend.DeviceOption{
		Platform:    tunnel.PlatformAndroid,
		DeviceKind:  tunnel.DeviceKindEmulator,
		Serial:      "emulator-5554",
		State:       "device",
		Model:       "sdk_gphone64_arm64",
		TransportID: 4,
	}
	prompt := lend.ConsentPrompt{
		RID:               "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Broker:            "https://relay.example.com/slot",
		CallerFingerprint: "0123456789abcdef",
		CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
		RequestedRights:   lend.RightsDebug,
		PlatformFilter:    lend.PlatformFilterAll,
		KindFilter:        lend.KindFilterAny,
		RequestedTTL:      10 * time.Minute,
		MaxGrantTTL:       30 * time.Minute,
		OfferExpiresAt:    now.Add(5 * time.Minute),
		Devices:           []lend.DeviceOption{emu},
	}

	failRefresh := true
	srv, err := lendui.Start(lendui.Config{
		Prompt: prompt,
		RefreshDevices: func(context.Context) ([]lend.DeviceOption, error) {
			if failRefresh {
				return nil, envelope.New(envelope.CodeResourceLocked, "pool.lock held")
			}
			return []lend.DeviceOption{emu}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	u, _ := srv.MintLaunchURL()
	tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))

	// Read initial ready token.
	req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
	req.Header.Set(lendui.HeaderSessionToken, tok)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var initSnap lendui.StateSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&initSnap); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(initSnap.Devices) != 1 || !initSnap.Devices[0].Ready {
		t.Fatalf("initial snapshot = %+v, want 1 ready device", initSnap.Devices)
	}
	staleToken := initSnap.Devices[0].SelectionToken

	// Failed refresh MUST clear stale rows and report discovery_error.
	r, raw := doAuthedPOST(t, client, srv, tok, "/api/refresh", `{}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("/api/refresh = %d: %s", r.StatusCode, raw)
	}
	var errSnap lendui.StateSnapshot
	if err := json.Unmarshal([]byte(raw), &errSnap); err != nil {
		t.Fatal(err)
	}
	if errSnap.DiscoveryError == "" {
		t.Fatalf("expected discovery_error after failed refresh, got %+v", errSnap)
	}
	if len(errSnap.Devices) != 0 {
		t.Fatalf("failed refresh retained stale devices: %+v", errSnap.Devices)
	}

	// /api/grant with the previously valid token MUST fail closed with 409.
	r, raw = doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"emulator-5554","selection_token":"`+staleToken+`","rights":"debug","ttl_sec":120,"keep_awake":false}`)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("/api/grant during discovery_error = %d (%s), want 409", r.StatusCode, raw)
	}

	// Successful refresh restores ready device and allows grant.
	failRefresh = false
	r, raw = doAuthedPOST(t, client, srv, tok, "/api/refresh", `{}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("recovery /api/refresh = %d: %s", r.StatusCode, raw)
	}
	var okSnap lendui.StateSnapshot
	if err := json.Unmarshal([]byte(raw), &okSnap); err != nil {
		t.Fatal(err)
	}
	if okSnap.DiscoveryError != "" || len(okSnap.Devices) != 1 || !okSnap.Devices[0].Ready {
		t.Fatalf("recovery snapshot = %+v", okSnap)
	}
	r, raw = doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"emulator-5554","selection_token":"`+okSnap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":120,"keep_awake":false}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("grant after recovery refresh = %d (%s), want 200", r.StatusCode, raw)
	}
}

// TestLendUIIOSDebugConsentCopyDOM verifies S3-6: under Debug rights for iOS
// devices whose wda_eligibility != eligible, both zh and en consent copy,
// requested-rights summary, and Grant CTA honestly describe CLI-only iOS
// debugging without claiming ADB shell or screen view/input, while keeping the
// simulator-only host-exec notice.
func TestLendUIIOSDebugConsentCopyDOM(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		dev          lend.DeviceOption
		wantENNotice bool
	}{
		{
			name: "ios_simulator_debug_cli_only_with_host_exec_notice",
			dev: lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindSimulator,
				Serial:         "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
				State:          "shutdown",
				Model:          "iPhone 17 Pro",
				DeviceSet:      "/tmp/sim-set",
				RequiresBoot:   true,
				WDAEligibility: hostcap.WDANotBuilt,
			},
			wantENNotice: true,
		},
		{
			name: "ios_physical_debug_cli_only_without_simulator_notice",
			dev: lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindPhysical,
				Serial:         "00008140-001122334455",
				State:          "device",
				Model:          "QA iPhone",
				CoreDeviceID:   "CORE-1",
				WDAEligibility: hostcap.WDANotBuilt,
			},
			wantENNotice: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := lend.ConsentPrompt{
				RID:               "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Broker:            "https://relay.example.com/slot",
				CallerFingerprint: "0123456789abcdef",
				CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
				RequestedRights:   lend.RightsDebug,
				PlatformFilter:    lend.PlatformFilterIOS,
				KindFilter:        lend.KindFilterAny,
				RequestedTTL:      10 * time.Minute,
				MaxGrantTTL:       30 * time.Minute,
				OfferExpiresAt:    now.Add(5 * time.Minute),
				Devices:           []lend.DeviceOption{tc.dev},
			}
			srv, err := lendui.Start(lendui.Config{
				Prompt: prompt,
				Now:    func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			client := &http.Client{Timeout: 3 * time.Second}
			jsResp, err := client.Get(srv.Origin() + "/app.js")
			if err != nil {
				t.Fatal(err)
			}
			appJS, err := io.ReadAll(jsResp.Body)
			jsResp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}

			u, _ := srv.MintLaunchURL()
			tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
			req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
			req.Header.Set(lendui.HeaderSessionToken, tok)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			snapJSON, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}

			script := fmt.Sprintf(`
const vm = require("vm");
const assert = require("assert");
function makeEl(id) {
  return {
    id, hidden: false, disabled: false, checked: false, textContent: "", className: "",
    style: {}, children: [], listeners: {},
    get firstChild() { return this.children[0] || null; },
    removeChild(c) { const i = this.children.indexOf(c); if (i >= 0) this.children.splice(i, 1); },
    setAttribute(k, v) { this[k] = v; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    appendChild(c) { this.children.push(c); },
    focus() {}
  };
}
const ids = [
  "app","workspace","lang-switch","btn-lang-zh","btn-lang-en","progress-track",
  "stepper-nav","stepper","step-connect","step-connect-dot","step-connect-label",
  "step-review","step-review-dot","step-review-label","step-active","step-active-dot",
  "step-active-label","step-ended","step-ended-dot","step-ended-label",
  "caller-banner","caller-badge","view-loading","loading-heading","loading-desc",
  "view-connecting","connecting-heading","connecting-desc","connecting-error",
  "btn-cancel-connecting","spin-cancel-connecting","label-cancel-connecting",
  "view-auth-error","auth-error-heading","auth-error-msg","auth-hint-p1","auth-hint-p2","auth-hint-p3",
  "view-pending","pending-heading","pending-lead","dt-caller","meta-caller",
  "dt-fp","meta-fp","dt-broker","meta-broker","dt-rights","meta-rights",
  "dt-deadline","meta-deadline","advisory-block","advisory-label","meta-advisory",
  "picker-heading","picker-legend","discovery-error","device-list","device-empty",
  "picker-status","btn-refresh","spin-refresh","label-refresh",
  "keep-awake","keep-awake-title","keep-awake-desc","consent-text","action-error",
  "btn-cancel","spin-cancel","label-cancel","btn-deny","spin-deny","label-deny",
  "btn-grant","spin-grant","label-grant","pending-footnote",
  "view-granting","granting-heading","granting-desc","granting-error",
  "btn-stop-granting","spin-stop-granting","label-stop-granting",
  "view-active","active-heading","countdown-label","active-countdown","active-until",
  "active-device","dt-active-fp","active-fp","dt-active-rights","active-rights",
  "dt-active-lease","active-lease","dt-active-path","active-path","dt-active-link","active-link-wrap","active-link","dt-active-ka","active-keep-awake","active-error",
  "btn-stop","spin-stop","label-stop","active-foot-p1","active-foot-p2",
  "view-ended","ended-heading","ended-summary","ended-detail","ended-meta",
  "dt-ended-device","ended-device","dt-ended-cause","ended-cause",
  "dt-ended-path","ended-path-wrap","ended-path",
  "dt-ended-timing","ended-timing-wrap","ended-timing",
  "dt-ended-owner-attr","ended-owner-attr-wrap","ended-owner-attr",
  "dt-ended-caller-attr","ended-caller-attr-wrap","ended-caller-attr",
  "dt-ended-at","ended-at","ended-footnote"
];
const elements = {};
for (const id of ids) elements[id] = makeEl(id);
elements["keep-awake"].parentNode = makeEl("keep-awake-row");
const snap = %s;
let polled = 0;
const sandbox = {
  console, setTimeout, clearTimeout, setInterval, clearInterval, AbortController,
  document: {
    readyState: "complete",
    documentElement: makeEl("html"),
    body: makeEl("body"),
    getElementById: (id) => elements[id] || null,
    createElement: (tag) => makeEl(tag),
    addEventListener: () => {}
  },
  window: {
    location: { hash: "#boot=" + "a".repeat(48), pathname: "/" },
    history: { replaceState: () => {} }
  },
  fetch: async (url) => {
    if (url === "/api/session") {
      return { ok: true, status: 200, json: async () => ({ token: "tok" }) };
    }
    if (polled++ === 0) return { ok: true, status: 200, json: async () => snap };
    return new Promise(() => {});
  }
};
vm.runInNewContext(%q, sandbox);
setTimeout(() => {
  const wantNotice = %v;
  // ZH checks
  const zhConsent = elements["consent-text"].textContent;
  const zhMeta = elements["meta-rights"].textContent;
  const zhGrant = elements["label-grant"].textContent;
  assert.ok(!zhConsent.includes("ADB"), "zh consent-text mentions ADB: " + zhConsent);
  assert.ok(!zhMeta.includes("ADB"), "zh meta-rights mentions ADB: " + zhMeta);
  assert.ok(!zhGrant.includes("ADB"), "zh grant label mentions ADB: " + zhGrant);
  assert.ok(!zhConsent.includes("查看和操作屏幕"), "zh consent promises screen: " + zhConsent);
  assert.ok(zhConsent.includes("仅 CLI"), "zh consent missing CLI-only note: " + zhConsent);
  assert.ok(zhGrant.includes("远程 iOS CLI 调试"), "zh grant missing iOS CLI label: " + zhGrant);
  if (wantNotice) {
    assert.ok(zhConsent.includes("以你的本机用户身份在这台 Mac 上运行程序"), "zh missing sim notice: " + zhConsent);
    assert.ok(!zhConsent.includes("run programs on this Mac"), "zh must not embed English sim notice: " + zhConsent);
  } else {
    assert.ok(!zhConsent.includes("以你的本机用户身份在这台 Mac 上运行程序"), "zh unexpected sim notice: " + zhConsent);
  }
  // Switch to EN
  for (const fn of elements["btn-lang-en"].listeners.click || []) fn();
  const enConsent = elements["consent-text"].textContent;
  const enMeta = elements["meta-rights"].textContent;
  const enGrant = elements["label-grant"].textContent;
  assert.ok(!enConsent.includes("ADB"), "en consent-text mentions ADB: " + enConsent);
  assert.ok(!enMeta.includes("ADB"), "en meta-rights mentions ADB: " + enMeta);
  assert.ok(!enGrant.includes("ADB"), "en grant label mentions ADB: " + enGrant);
  assert.ok(!enConsent.includes("screen view/input"), "en consent promises screen: " + enConsent);
  assert.ok(enConsent.includes("CLI-only"), "en consent missing CLI-only: " + enConsent);
  assert.ok(enGrant.includes("Grant CLI-only access on"), "en grant missing CLI-only CTA label: " + enGrant);
  if (wantNotice) {
    assert.ok(enConsent.includes("run programs on this Mac as you"), "en missing sim notice: " + enConsent);
  } else {
    assert.ok(!enConsent.includes("run programs on this Mac as you"), "en unexpected sim notice: " + enConsent);
  }
  process.exit(0);
}, 250);
`, string(snapJSON), string(appJS), tc.wantENNotice)

			nodeCtx, cancelNode := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancelNode()
			if out, err := exec.CommandContext(nodeCtx, nodePath, "-e", script).CombinedOutput(); err != nil {
				t.Fatalf("node DOM iOS debug consent test failed: %v\n%s", err, string(out))
			}
		})
	}
}

// TestLendUIWDAEligibilityPickerAndLiveStatus verifies spec §7 in lendui:
//   - ineligible iOS rows are disabled (Ready=false) and refused by /api/grant
//     when RequireScreen=true (or view/interact rights);
//   - ineligible physical iPhones display "CLI only" + one-line remediation
//     `device-slot lend setup --ios --apple-team-id <TEAM>` in DOM;
//   - ActiveView.WDAStatus starts empty (never "ready" before verification) and
//     updates only through the closed post-Commit enum.
func TestLendUIWDAEligibilityPickerAndLiveStatus(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// 1. RequireScreen=true disables ineligible iOS device and refuses /api/grant.
	ineligPhone := lend.DeviceOption{
		Platform:       tunnel.PlatformIOS,
		DeviceKind:     tunnel.DeviceKindPhysical,
		Serial:         "00008140-001122334455",
		State:          "device",
		Model:          "Lab iPhone",
		CoreDeviceID:   "CORE-1",
		WDAEligibility: hostcap.WDAUnsigned,
	}
	srvReq, err := lendui.Start(lendui.Config{
		Prompt: lend.ConsentPrompt{
			RID:               "cccccccccccccccccccccccccccccccc",
			Broker:            "https://relay.example.com/slot",
			CallerFingerprint: "0123456789abcdef",
			CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
			RequestedRights:   lend.RightsView,
			PlatformFilter:    lend.PlatformFilterIOS,
			KindFilter:        lend.KindFilterAny,
			RequireScreen:     true,
			RequestedTTL:      10 * time.Minute,
			MaxGrantTTL:       30 * time.Minute,
			OfferExpiresAt:    now.Add(5 * time.Minute),
			Devices:           []lend.DeviceOption{ineligPhone},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srvReq.Close()

	client := &http.Client{Timeout: 3 * time.Second}
	u, _ := srvReq.MintLaunchURL()
	tok := exchangeBoot(t, client, srvReq, extractBootFromURL(t, u, srvReq.Host()))
	req, _ := http.NewRequest(http.MethodGet, srvReq.Origin()+"/api/state", nil)
	req.Header.Set(lendui.HeaderSessionToken, tok)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var snap lendui.StateSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&snap)
	resp.Body.Close()
	if len(snap.Devices) != 1 || snap.Devices[0].Ready {
		t.Fatalf("ineligible iPhone under require_screen must be disabled (Ready=false), got %+v", snap.Devices)
	}
	r, raw := doAuthedPOST(t, client, srvReq, tok, "/api/grant", `{"serial":"`+ineligPhone.Serial+`","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"view","ttl_sec":120,"keep_awake":false}`)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("/api/grant on ineligible require_screen iPhone = %d (%s), want 409", r.StatusCode, raw)
	}

	// 2. Live ActiveView.WDAStatus: empty before verification, never "ready" early,
	//    then accepts closed enum values and rejects bogus strings.
	srvLive, err := lendui.Start(lendui.Config{
		Prompt: lend.ConsentPrompt{
			RID:               "dddddddddddddddddddddddddddddddd",
			Broker:            "https://relay.example.com/slot",
			CallerFingerprint: "0123456789abcdef",
			CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
			RequestedRights:   lend.RightsDebug,
			PlatformFilter:    lend.PlatformFilterIOS,
			KindFilter:        lend.KindFilterAny,
			RequestedTTL:      10 * time.Minute,
			MaxGrantTTL:       30 * time.Minute,
			OfferExpiresAt:    now.Add(5 * time.Minute),
			Devices:           []lend.DeviceOption{ineligPhone},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srvLive.Close()
	u2, _ := srvLive.MintLaunchURL()
	tok2 := exchangeBoot(t, client, srvLive, extractBootFromURL(t, u2, srvLive.Host()))

	readLive := func() lendui.StateSnapshot {
		req, _ := http.NewRequest(http.MethodGet, srvLive.Origin()+"/api/state", nil)
		req.Header.Set(lendui.HeaderSessionToken, tok2)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var s lendui.StateSnapshot
		if err := json.NewDecoder(res.Body).Decode(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	srvLive.SetActive(lend.ActiveLendInfo{
		LeaseID:    "sl-wda-live",
		Platform:   tunnel.PlatformIOS,
		DeviceKind: tunnel.DeviceKindPhysical,
		Serial:     ineligPhone.Serial,
		Fence:      1,
		Rights:     lend.RightsDebug,
		StartedAt:  now,
		ExpiresAt:  now.Add(5 * time.Minute),
	}, lendui.KeepAwakeOff)
	if s := readLive(); s.Active == nil || s.Active.WDAStatus != "" {
		t.Fatalf("ActiveView.WDAStatus must start empty before post-Commit verification, got %+v", s.Active)
	}
	srvLive.SetWDAStatus("bogus_unlisted_status")
	if s := readLive(); s.Active.WDAStatus != "" {
		t.Fatalf("bogus WDAStatus must be ignored, got %q", s.Active.WDAStatus)
	}
	srvLive.SetWDAStatus(hostcap.WDAStatusReady)
	if s := readLive(); s.Active.WDAStatus != hostcap.WDAStatusReady {
		t.Fatalf("expected WDAStatus=ready after verification, got %q", s.Active.WDAStatus)
	}
	srvLive.SetWDAStatus(hostcap.WDAStatusNotLoopback)
	if s := readLive(); s.Active.WDAStatus != hostcap.WDAStatusNotLoopback {
		t.Fatalf("expected WDAStatus=not_loopback, got %q", s.Active.WDAStatus)
	}

	// 3. Verify picker renders "CLI only" + remediation command for ineligible physical iPhone.
	if nodePath, err := exec.LookPath("node"); err == nil {
		jsResp, err := client.Get(srvReq.Origin() + "/app.js")
		if err != nil {
			t.Fatal(err)
		}
		appJS, _ := io.ReadAll(jsResp.Body)
		jsResp.Body.Close()
		snapJSON, _ := json.Marshal(snap)
		script := fmt.Sprintf(`
const vm = require("vm");
const assert = require("assert");
function makeEl(id) {
  return {
    id, hidden: false, disabled: false, checked: false, textContent: "", className: "",
    style: {}, children: [], listeners: {},
    get firstChild() { return this.children[0] || null; },
    removeChild(c) { const i = this.children.indexOf(c); if (i >= 0) this.children.splice(i, 1); },
    setAttribute(k, v) { this[k] = v; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    appendChild(c) { this.children.push(c); },
    focus() {}
  };
}
const ids = [
  "app","workspace","lang-switch","btn-lang-zh","btn-lang-en","progress-track",
  "stepper-nav","stepper","step-connect","step-connect-dot","step-connect-label",
  "step-review","step-review-dot","step-review-label","step-active","step-active-dot",
  "step-active-label","step-ended","step-ended-dot","step-ended-label",
  "caller-banner","caller-badge","view-loading","loading-heading","loading-desc",
  "view-connecting","connecting-heading","connecting-desc","connecting-error",
  "btn-cancel-connecting","spin-cancel-connecting","label-cancel-connecting",
  "view-auth-error","auth-error-heading","auth-error-msg","auth-hint-p1","auth-hint-p2","auth-hint-p3",
  "view-pending","pending-heading","pending-lead","dt-caller","meta-caller",
  "dt-fp","meta-fp","dt-broker","meta-broker","dt-rights","meta-rights",
  "dt-deadline","meta-deadline","advisory-block","advisory-label","meta-advisory",
  "picker-heading","picker-legend","discovery-error","device-list","device-empty",
  "picker-status","btn-refresh","spin-refresh","label-refresh",
  "keep-awake","keep-awake-title","keep-awake-desc","consent-text","action-error",
  "btn-cancel","spin-cancel","label-cancel","btn-deny","spin-deny","label-deny",
  "btn-grant","spin-grant","label-grant","pending-footnote",
  "view-granting","granting-heading","granting-desc","granting-error",
  "btn-stop-granting","spin-stop-granting","label-stop-granting",
  "view-active","active-heading","countdown-label","active-countdown","active-until",
  "active-device","dt-active-fp","active-fp","dt-active-rights","active-rights",
  "dt-active-lease","active-lease","dt-active-path","active-path","dt-active-link","active-link-wrap","active-link","dt-active-wda","active-wda-wrap","active-wda","dt-active-ka","active-keep-awake","active-error",
  "btn-stop","spin-stop","label-stop","active-foot-p1","active-foot-p2",
  "view-ended","ended-heading","ended-summary","ended-detail","ended-meta",
  "dt-ended-device","ended-device","dt-ended-cause","ended-cause",
  "dt-ended-path","ended-path-wrap","ended-path",
  "dt-ended-timing","ended-timing-wrap","ended-timing",
  "dt-ended-owner-attr","ended-owner-attr-wrap","ended-owner-attr",
  "dt-ended-caller-attr","ended-caller-attr-wrap","ended-caller-attr",
  "dt-ended-at","ended-at","ended-footnote"
];
const elements = {};
for (const id of ids) elements[id] = makeEl(id);
elements["keep-awake"].parentNode = makeEl("keep-awake-row");
const snap = %s;
let polled = 0;
const sandbox = {
  console, setTimeout, clearTimeout, setInterval, clearInterval, AbortController,
  document: {
    readyState: "complete",
    documentElement: makeEl("html"),
    body: makeEl("body"),
    getElementById: (id) => elements[id] || null,
    createElement: (tag) => makeEl(tag),
    addEventListener: () => {}
  },
  window: {
    location: { hash: "#boot=" + "b".repeat(48), pathname: "/" },
    history: { replaceState: () => {} }
  },
  fetch: async (url) => {
    if (url === "/api/session") return { ok: true, status: 200, json: async () => ({ token: "tok" }) };
    if (polled++ === 0) return { ok: true, status: 200, json: async () => snap };
    return new Promise(() => {});
  }
};
vm.runInNewContext(%q, sandbox);
setTimeout(() => {
  for (const fn of elements["btn-lang-en"].listeners.click || []) fn();
  const row = elements["device-list"].children[0];
  assert.ok(row, "expected 1 rendered device row");
  const radio = row.children[0];
  assert.strictEqual(radio.disabled, true, "ineligible iPhone row must be disabled under require_screen");
  const detail = row.children[1].children[1].textContent;
  assert.ok(detail.includes("CLI only"), "missing CLI only badge: " + detail);
  assert.ok(detail.includes("device-slot lend setup --ios --apple-team-id <TEAM>"), "missing remediation cmd: " + detail);
  assert.strictEqual(elements["btn-grant"].disabled, true, "grant CTA must be disabled");
  process.exit(0);
}, 250);
`, string(snapJSON), string(appJS))
		nodeCtx, cancelNode := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelNode()
		if out, err := exec.CommandContext(nodeCtx, nodePath, "-e", script).CombinedOutput(); err != nil {
			t.Fatalf("node DOM WDA eligibility picker test failed: %v\n%s", err, string(out))
		}
	}
}
