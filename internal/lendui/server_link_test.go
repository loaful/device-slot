package lendui_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/tunnel"
)

// The lend page shows the lease's zero-secret link telemetry (v0.9.0 spec
// §11): path, epoch, RTT and reconnect status, refreshed while active and
// never anything outside the closed vocabularies.
func TestLinkTelemetrySnapshotRefreshAndDOMRendering(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv, err := lendui.Start(lendui.Config{Prompt: samplePrompt(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	bootTok := strings.TrimPrefix(launchURL, srv.Origin()+"/#boot=")
	client := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequest(http.MethodPost, srv.Origin()+"/api/session", strings.NewReader(`{"boot":"`+bootTok+`"}`))
	req.Header.Set("Origin", srv.Origin())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sessOut struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sessOut)
	resp.Body.Close()
	getState := func() lendui.StateSnapshot {
		sreq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		sreq.Header.Set("Origin", srv.Origin())
		sreq.Header.Set("Sec-Fetch-Site", "same-origin")
		sreq.Header.Set(lendui.HeaderSessionToken, sessOut.Token)
		sresp, err := client.Do(sreq)
		if err != nil {
			t.Fatal(err)
		}
		defer sresp.Body.Close()
		var snap lendui.StateSnapshot
		if err := json.NewDecoder(sresp.Body).Decode(&snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}

	var mu sync.Mutex
	link := lend.LinkStatus{State: "live", Path: string(tunnel.PathDirectLAN), Epoch: 1, RTTMs: 4}
	srv.SetActive(lend.ActiveLendInfo{
		LeaseID: "sl-ui-link", Serial: "USB-UI-1", Fence: 4, Rights: lend.RightsDebug,
		Path: string(tunnel.PathDirectLAN), StartedAt: now, ExpiresAt: now.Add(10 * time.Minute),
		Link: func() lend.LinkStatus { mu.Lock(); defer mu.Unlock(); return link },
	}, lendui.KeepAwakeOff)
	if s := getState(); s.Active == nil || s.Active.Link == nil || *s.Active.Link != link {
		t.Fatalf("active link = %+v, want %+v", s.Active, link)
	}

	// A reconnect onto relay: the next refresh publishes it and wakes the
	// page's long-poll; an unknown path never reaches the page.
	before := getState().Version
	mu.Lock()
	link = lend.LinkStatus{State: "live", Path: string(tunnel.PathRelay), Epoch: 3, RTTMs: 112, Reconnects: 1, Switches: 1}
	mu.Unlock()
	if !srv.RefreshLink() {
		t.Fatal("RefreshLink stopped while active")
	}
	actSnap := getState()
	if actSnap.Version == before || actSnap.Active.Link == nil || *actSnap.Active.Link != link {
		t.Fatalf("after refresh: version %d (was %d), link %+v; want %+v", actSnap.Version, before, actSnap.Active.Link, link)
	}
	mu.Lock()
	link.Path = "203.0.113.7:4433"
	mu.Unlock()
	srv.RefreshLink()
	if p := getState().Active.Link.Path; p != "" {
		t.Fatalf("a non-enum path reached the page: %q", p)
	}
	srv.SetEnded(lend.CauseCallerReleased, "caller released", now.Add(time.Minute))
	if srv.RefreshLink() {
		t.Fatal("RefreshLink kept running after the lend ended")
	}
	// The terminal snapshot never says live nor carries a stale RTT
	// (codex-02 S2-3).
	if end := getState(); end.Active != nil && end.Active.Link != nil && (end.Active.Link.State != "ended" || end.Active.Link.RTTMs != 0) {
		t.Fatalf("terminal link = %+v, want state ended with no RTT", *end.Active.Link)
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping DOM link rendering check")
	}
	appJS, err := os.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	actJSON, _ := json.Marshal(actSnap)
	script := fmt.Sprintf(`
const assert = require("assert");
const vm = require("vm");
function makeEl(id) {
  return {
    id, hidden: false, disabled: false, textContent: "", className: "",
    style: {}, children: [], listeners: {},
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
const actSnap = %s;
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
    // One active snapshot, then a long-poll that never answers (an
    // instant answer each time would spin the page's poll loop).
    if (polled++ === 0) return { ok: true, status: 200, json: async () => actSnap };
    return new Promise(() => {});
  }
};
vm.runInNewContext(%q, sandbox);
setTimeout(() => {
  assert.strictEqual(elements["active-link"].textContent, "在线 · relay · 第 3 代 · 112 ms · 重连 1 次 · 切换 1 次");
  assert.strictEqual(elements["active-link-wrap"].hidden, false);
  for (const fn of elements["btn-lang-en"].listeners.click || []) fn();
  assert.strictEqual(elements["dt-active-link"].textContent, "Link");
  // The activation path is labeled as such, so it never reads as a second
  // current path beside the live link (codex-02 S2-2).
  assert.strictEqual(elements["dt-active-path"].textContent, "Initial path");
  process.exit(0);
}, 250);
`, string(actJSON), string(appJS))
	// Bounded: a page script that never reaches process.exit must not
	// outlive the test as an orphan spinning a core.
	nodeCtx, cancelNode := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelNode()
	if out, err := exec.CommandContext(nodeCtx, nodePath, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("node DOM link test failed: %v\n%s", err, string(out))
	}
}
