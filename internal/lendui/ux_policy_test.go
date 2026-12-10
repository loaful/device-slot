package lendui_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
)

func testConsentPromptForPolicy() lend.ConsentPrompt {
	return lend.ConsentPrompt{
		RID:               "0123456789abcdef0123456789abcdef",
		Broker:            "https://broker.example.test/slot",
		CallerFingerprint: "0123456789abcdef",
		CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
		RequestedRights:   lend.RightsDebug,
		RequestedTTL:      10 * time.Minute,
		MaxGrantTTL:       10 * time.Minute,
		OfferExpiresAt:    time.Date(2026, 12, 9, 12, 10, 0, 0, time.UTC),
		Devices: []lend.DeviceOption{
			{Serial: "USB-POL-1", State: "device", Model: "Pixel_9", TransportID: 1},
		},
	}
}

func fetchStateSnapshot(t *testing.T, client *http.Client, srv *lendui.Server, tok string, waitVer uint64) lendui.StateSnapshot {
	t.Helper()
	url := srv.Origin() + "/api/state"
	if waitVer > 0 {
		url += "?wait_version=" + jsonNumber(waitVer)
	}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set(lendui.HeaderSessionToken, tok)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", url, resp.StatusCode)
	}
	var snap lendui.StateSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	return snap
}

func TestLendUIUnattendedPreGrantPickerPolicy(t *testing.T) {
	// Verify production default matches spec D5.4 / S3 (75 s enabled).
	def := lendui.DefaultUnattendedPickerPolicy()
	if !def.Enabled || def.Timeout != 75*time.Second || lendui.DefaultUnattendedPickerTimeout != 75*time.Second {
		t.Fatalf("DefaultUnattendedPickerPolicy() = %+v (const=%v), want Enabled=true Timeout=75s", def, lendui.DefaultUnattendedPickerTimeout)
	}

	t.Run("no_poll_timeout_in_pending_ends_as_silent_cancel", func(t *testing.T) {
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: 100 * time.Millisecond,
			},
			Now: func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil {
			t.Fatalf("WaitDecision err = %v, want silent ActionCancel", err)
		}
		if dec.Selection.Action != lend.ActionCancel {
			t.Fatalf("WaitDecision action = %q, want %q", dec.Selection.Action, lend.ActionCancel)
		}
	})

	t.Run("no_poll_timeout_in_connecting_invokes_on_cancel", func(t *testing.T) {
		var cancelCalls atomic.Int32
		srv, err := lendui.Start(lendui.Config{
			InitialPhase: lendui.PhaseConnecting,
			OnCancel:     func() { cancelCalls.Add(1) },
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: 100 * time.Millisecond,
			},
			Now: func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil {
			t.Fatalf("WaitDecision err = %v, want ActionCancel", err)
		}
		if dec.Selection.Action != lend.ActionCancel {
			t.Fatalf("WaitDecision action = %q, want %q", dec.Selection.Action, lend.ActionCancel)
		}
		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf("OnCancel called %d times, want 1", got)
		}
	})

	t.Run("foreground_continuing_polls_do_not_cancel", func(t *testing.T) {
		const timeout = 120 * time.Millisecond
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: timeout,
			},
			LongPollMaxWait: 30 * time.Millisecond,
			Now:             func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		decCh := make(chan lendui.Decision, 1)
		waitCtx, waitCancel := context.WithCancel(context.Background())
		defer waitCancel()
		go func() {
			if dec, werr := srv.WaitDecision(waitCtx); werr == nil {
				decCh <- dec
			}
		}()

		client := &http.Client{Timeout: 3 * time.Second}
		launchURL, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))
		snap := fetchStateSnapshot(t, client, srv, tok, 0)
		if snap.Phase != lendui.PhasePending || len(snap.Devices) != 1 {
			t.Fatalf("initial snap = %+v, want pending with 1 device", snap)
		}

		// Continuously long-poll across >3x the unattended timeout: must NOT cancel.
		deadline := time.Now().Add(380 * time.Millisecond)
		polls := 0
		for time.Now().Before(deadline) {
			snap = fetchStateSnapshot(t, client, srv, tok, snap.Version)
			polls++
			if snap.Phase != lendui.PhasePending {
				t.Fatalf("picker unexpectedly left pending after %d continuing polls: phase=%s cause=%s", polls, snap.Phase, snap.TerminalCause)
			}
		}
		if polls < 5 {
			t.Fatalf("expected >=5 long-poll cycles, got %d", polls)
		}
		select {
		case dec := <-decCh:
			t.Fatalf("unexpected decision while polls continued: %+v", dec)
		default:
		}

		// Owner can still Grant cleanly after >3x unattended timeout.
		resp, _ := doAuthedPOST(t, client, srv, tok, "/api/grant",
			`{"serial":"USB-POL-1","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":300,"keep_awake":false}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/grant status = %d, want 200", resp.StatusCode)
		}
		dec := <-decCh
		if dec.Selection.Action != lend.ActionGrant || dec.Selection.Serial != "USB-POL-1" {
			t.Fatalf("got decision %+v, want grant USB-POL-1", dec)
		}
	})

	t.Run("background_delayed_polls_within_budget_do_not_cancel", func(t *testing.T) {
		const timeout = 180 * time.Millisecond
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: timeout,
			},
			LongPollMaxWait: 20 * time.Millisecond,
			Now:             func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 3 * time.Second}
		launchURL, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))

		// Simulate slow-start (first poll arrives at ~0.4*timeout) followed by
		// background-throttled polls every ~0.4*timeout across >2.5x timeout.
		time.Sleep(70 * time.Millisecond)
		snap := fetchStateSnapshot(t, client, srv, tok, 0)
		if snap.Phase != lendui.PhasePending {
			t.Fatalf("slow-start first poll saw phase=%s, want pending", snap.Phase)
		}
		for i := 0; i < 5; i++ {
			time.Sleep(65 * time.Millisecond)
			snap = fetchStateSnapshot(t, client, srv, tok, snap.Version)
			if snap.Phase != lendui.PhasePending {
				t.Fatalf("background-delayed poll %d saw phase=%s cause=%s, want pending", i, snap.Phase, snap.TerminalCause)
			}
		}

		// Now stop polling completely -> must silently cancel after timeout.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil || dec.Selection.Action != lend.ActionCancel {
			t.Fatalf("after stopping polls: dec=%+v err=%v, want ActionCancel", dec, err)
		}
	})

	t.Run("timeout_measured_from_poll_arrival_across_full_wait_long_poll", func(t *testing.T) {
		const timeout = 240 * time.Millisecond
		const longWait = 120 * time.Millisecond
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: timeout,
			},
			LongPollMaxWait: longWait,
			Now:             func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 3 * time.Second}
		launchURL, _ := srv.MintLaunchURL()
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))
		snap := fetchStateSnapshot(t, client, srv, tok, 0)

		// Wait 80ms after the first poll so if the second long-poll never entered
		// the server handler, the first poll's 240ms timer would fire ~160ms after
		// pollStart (failing the >=180ms lower bound below).
		time.Sleep(80 * time.Millisecond)
		pollStart := time.Now()
		snap = fetchStateSnapshot(t, client, srv, tok, snap.Version)
		if snap.Phase != lendui.PhasePending {
			t.Fatalf("long-poll returned phase=%q, want pending", snap.Phase)
		}
		if pollDur := time.Since(pollStart); pollDur < 95*time.Millisecond {
			t.Fatalf("expected full-wait long-poll (~120ms), got %v", pollDur)
		}

		// No more polls: cancel must fire ~240ms from pollStart (NOT 120ms+240ms = 360ms).
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil || dec.Selection.Action != lend.ActionCancel {
			t.Fatalf("WaitDecision = (%+v, %v), want ActionCancel", dec, err)
		}
		totalFromArrival := time.Since(pollStart)
		if totalFromArrival < 180*time.Millisecond || totalFromArrival >= 330*time.Millisecond {
			t.Fatalf("unattended cancel fired %v after poll arrival, want ~240ms in [180ms, 330ms) (not double-counting longPollMaxWait)", totalFromArrival)
		}
	})

	t.Run("timeout_measured_from_poll_arrival_across_mid_poll_disconnect", func(t *testing.T) {
		const timeout = 240 * time.Millisecond
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: timeout,
			},
			LongPollMaxWait: 600 * time.Millisecond,
			Now:             func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 3 * time.Second}
		launchURL, _ := srv.MintLaunchURL()
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))
		snap := fetchStateSnapshot(t, client, srv, tok, 0)

		// Wait 80ms after the first poll so if the second long-poll never entered
		// the server handler, the first poll's 240ms timer would fire ~160ms after
		// pollStart (failing the >=180ms lower bound below).
		time.Sleep(80 * time.Millisecond)
		pollStart := time.Now()
		reqCtx, reqCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer reqCancel()
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, srv.Origin()+"/api/state?wait_version="+jsonNumber(snap.Version), nil)
		req.Header.Set(lendui.HeaderSessionToken, tok)
		resp, derr := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(derr, context.DeadlineExceeded) {
			t.Fatalf("mid-poll disconnect err = %v, want context.DeadlineExceeded", derr)
		}
		if disconnectDur := time.Since(pollStart); disconnectDur < 95*time.Millisecond {
			t.Fatalf("expected second long-poll to stay open until ~120ms client cancel, returned in %v", disconnectDur)
		}

		// After mid-poll disconnect at ~120ms, cancel must fire ~240ms from pollStart (NOT 120ms+240ms = 360ms).
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil || dec.Selection.Action != lend.ActionCancel {
			t.Fatalf("WaitDecision after disconnect = (%+v, %v), want ActionCancel", dec, err)
		}
		totalFromArrival := time.Since(pollStart)
		if totalFromArrival < 180*time.Millisecond || totalFromArrival >= 330*time.Millisecond {
			t.Fatalf("unattended cancel after disconnect fired %v from poll arrival, want ~240ms in [180ms, 330ms)", totalFromArrival)
		}
	})

	t.Run("post_grant_never_cancels_when_polls_stop", func(t *testing.T) {
		const timeout = 90 * time.Millisecond
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: true,
				Timeout: timeout,
			},
			Now: func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 3 * time.Second}
		launchURL, _ := srv.MintLaunchURL()
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))
		snap := fetchStateSnapshot(t, client, srv, tok, 0)

		resp, _ := doAuthedPOST(t, client, srv, tok, "/api/grant",
			`{"serial":"USB-POL-1","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":300,"keep_awake":false}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("grant status = %d", resp.StatusCode)
		}
		srv.SetActive(lend.ActiveLendInfo{
			LeaseID:   "sl-active-1",
			Serial:    "USB-POL-1",
			Fence:     1,
			Rights:    lend.RightsDebug,
			StartedAt: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
			ExpiresAt: time.Date(2026, 12, 9, 12, 5, 0, 0, time.UTC),
		}, lendui.KeepAwakeOff)

		// Zero polls for >3x unattended timeout after Grant: active lend MUST stay active!
		time.Sleep(300 * time.Millisecond)
		snap = fetchStateSnapshot(t, client, srv, tok, 0)
		if snap.Phase != lendui.PhaseActive {
			t.Fatalf("post-grant phase after tab idle = %q (cause=%q), want %q", snap.Phase, snap.TerminalCause, lendui.PhaseActive)
		}
	})

	t.Run("disabled_policy_never_cancels", func(t *testing.T) {
		srv, err := lendui.Start(lendui.Config{
			Prompt: testConsentPromptForPolicy(),
			UnattendedPicker: &lendui.UnattendedPickerPolicy{
				Enabled: false,
				Timeout: 50 * time.Millisecond,
			},
			Now: func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		time.Sleep(150 * time.Millisecond)
		client := &http.Client{Timeout: 3 * time.Second}
		launchURL, _ := srv.MintLaunchURL()
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))
		snap := fetchStateSnapshot(t, client, srv, tok, 0)
		if snap.Phase != lendui.PhasePending {
			t.Fatalf("disabled policy phase = %q, want pending", snap.Phase)
		}
	})
}

func TestLendUIFourDistinctErrorCopiesAndPollChaining(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping app.js error copy and poll-chaining harness")
	}
	appJSPath, err := filepath.Abs("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}

	harness := `
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");

const code = fs.readFileSync(process.argv[1], "utf8");

function makeElement(id, doc) {
  return {
    id, textContent: "", hidden: false, disabled: false, checked: false,
    className: "", attrs: {}, listeners: {}, children: [],
    setAttribute(k, v) { this.attrs[k] = String(v); },
    getAttribute(k) { return this.attrs[k]; },
    appendChild(c) { this.children.push(c); return c; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    click() { for (const fn of (this.listeners.click || [])) fn(); },
    dispatch(ev) { for (const fn of (this.listeners[ev] || [])) fn(); },
    focus() {}
  };
}

const IDS = [
  "app", "workspace", "lang-switch", "btn-lang-zh", "btn-lang-en", "progress-track",
  "stepper-nav", "stepper", "step-connect", "step-connect-dot", "step-connect-label",
  "step-review", "step-review-dot", "step-review-label", "step-active", "step-active-dot",
  "step-active-label", "step-ended", "step-ended-dot", "step-ended-label",
  "caller-banner", "caller-badge", "view-loading", "loading-heading", "loading-desc",
  "view-connecting", "connecting-heading", "connecting-desc", "connecting-error",
  "btn-cancel-connecting", "spin-cancel-connecting", "label-cancel-connecting",
  "view-auth-error", "auth-error-heading", "auth-error-msg", "auth-hint-p1", "auth-hint-p2", "auth-hint-p3",
  "view-pending", "pending-heading", "pending-lead", "dt-caller", "meta-caller",
  "dt-fp", "meta-fp", "dt-broker", "meta-broker", "dt-rights", "meta-rights",
  "dt-deadline", "meta-deadline", "advisory-block", "advisory-label", "meta-advisory",
  "picker-heading", "picker-legend", "discovery-error", "device-list", "device-empty",
  "picker-status", "btn-refresh", "spin-refresh", "label-refresh",
  "keep-awake", "keep-awake-title", "keep-awake-desc", "consent-text", "action-error",
  "btn-cancel", "spin-cancel", "label-cancel", "btn-deny", "spin-deny", "label-deny",
  "btn-grant", "spin-grant", "label-grant", "pending-footnote",
  "view-granting", "granting-heading", "granting-desc", "granting-error",
  "btn-stop-granting", "spin-stop-granting", "label-stop-granting",
  "view-active", "active-heading", "countdown-label", "active-countdown", "active-until",
  "active-device", "dt-active-fp", "active-fp", "dt-active-rights", "active-rights",
  "dt-active-lease", "active-lease", "dt-active-ka", "active-keep-awake", "active-error",
  "btn-stop", "spin-stop", "label-stop", "active-foot-p1", "active-foot-p2",
  "view-ended", "ended-heading", "ended-summary", "ended-detail", "ended-meta",
  "dt-ended-device", "ended-device", "dt-ended-cause", "ended-cause", "dt-ended-at", "ended-at",
  "ended-footnote"
];

function jsonResp(status, body) {
  return { ok: status >= 200 && status < 300, status, json: async () => body };
}
function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
async function flush() { for (let i = 0; i < 20; i++) await Promise.resolve(); }

function boot(fetchImpl) {
  const doc = {
    readyState: "complete",
    documentElement: { lang: "zh-CN" },
    body: { id: "__body__" },
    activeElement: null,
    getElementById: (id) => elements[id],
    createElement: () => makeElement("", doc),
    addEventListener() {}
  };
  const elements = {};
  for (const id of IDS) elements[id] = makeElement(id, doc);
  elements["keep-awake"].parentNode = makeElement("ka-row", doc);
  const timers = [];
  let nid = 1;
  const sandbox = {
    console, Date, Math, JSON, Error, RegExp, String, Number, Boolean, encodeURIComponent,
    AbortController: class { constructor() { this.signal = { aborted: false }; } abort() { this.signal.aborted = true; } },
    setTimeout(fn, ms) { const id = nid++; timers.push({ id, fn, ms }); return id; },
    clearTimeout() {},
    setInterval() { return nid++; },
    clearInterval() {},
    document: doc,
    window: { location: { hash: "#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", pathname: "/" }, history: { replaceState() {} } },
    fetch: fetchImpl
  };
  vm.runInNewContext(code, sandbox);
  return { elements, timers };
}

(async () => {
  // Part 1: 4 distinct owner-page copies (409, 429, 404, local duplicate) + own_invitation in ZH & EN.
  const causes = ["lend_route_occupied", "broker_rate_limited", "caller_gone", "local_duplicate"];
  const zhHeadings = new Set();
  const zhSummaries = new Set();
  const enHeadings = new Set();
  const enSummaries = new Set();

  for (const cause of causes) {
    const h = boot(async (url) => {
      if (url === "/api/session") return jsonResp(200, { token: "tok-" + cause });
      if (url.startsWith("/api/state")) {
        return jsonResp(200, {
          version: 2, phase: "ended", now_unix: 1700000000, devices: [],
          terminal_cause: cause,
          terminal_detail: "detail for " + cause,
          ended_at: "2026-12-09T12:00:00Z"
        });
      }
      throw new Error("unexpected " + url);
    });
    await flush();
    const zhH = h.elements["ended-heading"].textContent;
    const zhS = h.elements["ended-summary"].textContent;
    zhHeadings.add(zhH);
    zhSummaries.add(zhS);
    assert(h.elements["step-ended"].className.includes("is-error"), cause + " must mark step-ended as error");

    h.elements["btn-lang-en"].click();
    const enH = h.elements["ended-heading"].textContent;
    const enS = h.elements["ended-summary"].textContent;
    enHeadings.add(enH);
    enSummaries.add(enS);

    if (cause === "lend_route_occupied") {
      assert.strictEqual(zhS, "此邀请已有连接正在处理。若误开，请在误开的授权窗口取消，再用同一条未过期的邀请重试。");
      for (const s of [zhH, zhS, enH, enS]) {
        assert(!s.includes("繁忙"), "409 copy must not contain 繁忙: " + s);
        assert(!s.toLowerCase().includes("busy"), "409 copy must not contain busy: " + s);
        assert(!s.includes("已借出") && !s.toLowerCase().includes("is lent"), "409 copy must not claim phone is lent: " + s);
        assert(!s.includes("请求方") && !s.toLowerCase().includes("caller"), "409 copy must not blame caller: " + s);
      }
    }
    if (cause === "broker_rate_limited") {
      for (const s of [zhH, zhS, enH, enS]) {
        assert(!s.includes("占用"), "429 copy must not contain 占用: " + s);
        assert(!s.toLowerCase().includes("occupied"), "429 copy must not contain occupied: " + s);
      }
    }
  }
  assert.strictEqual(zhHeadings.size, 4, "expected 4 distinct ZH headings");
  assert.strictEqual(zhSummaries.size, 4, "expected 4 distinct ZH summaries");
  assert.strictEqual(enHeadings.size, 4, "expected 4 distinct EN headings");
  assert.strictEqual(enSummaries.size, 4, "expected 4 distinct EN summaries");

  // Part 2: Immediate long-poll chaining on success (0 timers), setTimeout backoff ONLY on error (500ms -> 1000ms -> resets to 0 timers on success).
  let pollCount = 0;
  let curPoll = null;
  const ph = boot(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-poll" });
    if (url === "/api/state") return jsonResp(200, { version: 1, phase: "connecting", now_unix: 1700000000, devices: [] });
    if (url.startsWith("/api/state?wait_version=")) {
      pollCount++;
      curPoll = deferred();
      return curPoll.promise;
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  assert.strictEqual(pollCount, 1);
  assert.strictEqual(ph.timers.length, 0, "initial poll must not schedule setTimeout");

  // 3 consecutive successful long-polls chain immediately with zero setTimeout calls.
  for (let v = 2; v <= 4; v++) {
    curPoll.resolve(jsonResp(200, { version: v, phase: "connecting", now_unix: 1700000000 + v, devices: [] }));
    await flush();
    assert.strictEqual(pollCount, v, "poll " + v + " must chain immediately");
    assert.strictEqual(ph.timers.length, 0, "successful poll " + v + " must schedule zero setTimeout");
  }

  // First error schedules 500ms backoff timer.
  curPoll.reject(new Error("transient network error"));
  await flush();
  assert.strictEqual(ph.timers.length, 1, "first error must schedule 1 backoff timer");
  assert.strictEqual(ph.timers[0].ms, 500, "first error backoff must be 500ms");

  // Fire timer -> poll 5 fails -> schedules 1000ms backoff timer.
  ph.timers.shift().fn();
  await flush();
  assert.strictEqual(pollCount, 5);
  curPoll.reject(new Error("second transient error"));
  await flush();
  assert.strictEqual(ph.timers.length, 1, "second error must schedule 1 backoff timer");
  assert.strictEqual(ph.timers[0].ms, 1000, "second error backoff must double to 1000ms");

  // Fire timer -> poll 6 succeeds -> immediately chains poll 7 with zero setTimeout!
  ph.timers.shift().fn();
  await flush();
  assert.strictEqual(pollCount, 6);
  curPoll.resolve(jsonResp(200, { version: 5, phase: "connecting", now_unix: 1700000010, devices: [] }));
  await flush();
  assert.strictEqual(pollCount, 7, "recovery poll must immediately chain next poll");
  assert.strictEqual(ph.timers.length, 0, "recovery poll must not schedule setTimeout");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app.js error copy / poll-chaining harness failed: %v\n%s", err, out)
	}
}
