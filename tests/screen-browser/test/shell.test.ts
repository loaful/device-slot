import assert from "node:assert/strict";
import test from "node:test";
import {
  AndroidKey,
  AndroidMeta,
  MAX_SCROLL,
  MAX_TEXT_BYTES,
  RTT_PROBE_INTERVAL_MS,
  STATE_FETCH_RETRY_DELAYS_MS,
  WS_RECONNECT_BACKOFF_MS,
  WS_RECONNECT_BUDGET_MS,
  fitScreen,
  formatRemaining,
  isRetryableWsCloseCode,
  mapKeyboardEvent,
  nextStateFetchRetryDelayMs,
  nextWsReconnectDelayMs,
  readLink,
  splitUTF8,
  validateHelloTransition,
  wheelToScroll,
} from "../src/shell.js";
import { pickLang } from "../src/lang.js";
import { SCREEN_COPY, endMessage } from "../src/ui/copy.js";
import { derivePhase, type PhaseInputs } from "../src/ui/model.js";

const key = (k: string, mods: Partial<{ shiftKey: boolean; altKey: boolean; ctrlKey: boolean; metaKey: boolean }> = {}) => ({
  key: k,
  shiftKey: false,
  altKey: false,
  ctrlKey: false,
  metaKey: false,
  ...mods,
});

test("fitScreen keeps the device aspect inside the stage and reports orientation", () => {
  assert.deepEqual(fitScreen(1080, 2400, 800, 600), { width: 270, height: 600, orientation: "portrait" });
  assert.deepEqual(fitScreen(2400, 1080, 800, 600), { width: 800, height: 360, orientation: "landscape" });
  assert.deepEqual(fitScreen(320, 240, 640, 480), { width: 640, height: 480, orientation: "landscape" });
  // Square counts as portrait; empty geometry yields an empty box.
  assert.equal(fitScreen(500, 500, 100, 100).orientation, "portrait");
  assert.deepEqual(fitScreen(0, 2400, 800, 600), { width: 0, height: 0, orientation: "portrait" });
  assert.deepEqual(fitScreen(1080, 2400, 0, 600), { width: 0, height: 0, orientation: "portrait" });
});

test("mapKeyboardEvent maps named keys to Android keycodes with meta state", () => {
  assert.deepEqual(mapKeyboardEvent(key("Enter")), { kind: "key", keycode: AndroidKey.ENTER, metaState: 0 });
  assert.deepEqual(mapKeyboardEvent(key("Backspace")), { kind: "key", keycode: AndroidKey.DEL, metaState: 0 });
  assert.deepEqual(mapKeyboardEvent(key("Escape")), { kind: "key", keycode: AndroidKey.ESCAPE, metaState: 0 });
  assert.deepEqual(mapKeyboardEvent(key("ArrowLeft", { shiftKey: true })), {
    kind: "key",
    keycode: AndroidKey.DPAD_LEFT,
    metaState: AndroidMeta.SHIFT_ON,
  });
  assert.deepEqual(mapKeyboardEvent(key("PageDown", { ctrlKey: true, altKey: true })), {
    kind: "key",
    keycode: AndroidKey.PAGE_DOWN,
    metaState: AndroidMeta.CTRL_ON | AndroidMeta.ALT_ON,
  });
  // Tab (and Shift+Tab) stay with the browser: focus can always leave the screen.
  assert.deepEqual(mapKeyboardEvent(key("Tab")), { kind: "ignore" });
  assert.deepEqual(mapKeyboardEvent(key("Tab", { shiftKey: true })), { kind: "ignore" });
});

test("mapKeyboardEvent sends printable characters as text and ignores shortcuts and modifiers", () => {
  assert.deepEqual(mapKeyboardEvent(key("a")), { kind: "text", text: "a" });
  assert.deepEqual(mapKeyboardEvent(key("A", { shiftKey: true })), { kind: "text", text: "A" });
  assert.deepEqual(mapKeyboardEvent(key(" ")), { kind: "text", text: " " });
  assert.deepEqual(mapKeyboardEvent(key("😀")), { kind: "text", text: "😀" });
  assert.deepEqual(mapKeyboardEvent(key("c", { metaKey: true })), { kind: "ignore" });
  assert.deepEqual(mapKeyboardEvent(key("v", { ctrlKey: true })), { kind: "ignore" });
  for (const k of ["Shift", "Control", "Meta", "Alt", "Dead", "Process", "F5", "Unidentified"]) {
    assert.deepEqual(mapKeyboardEvent(key(k)), { kind: "ignore" }, k);
  }
});

test("wheelToScroll converts DOM wheel pixels to clamped Android scroll axes", () => {
  assert.deepEqual(wheelToScroll(0, 100), { h: 0, v: -1 });
  assert.deepEqual(wheelToScroll(-250, 0), { h: 2.5, v: 0 });
  assert.deepEqual(wheelToScroll(0, -3), { h: 0, v: 0.03 });
  assert.deepEqual(wheelToScroll(0, 1e6), { h: 0, v: -MAX_SCROLL });
  assert.deepEqual(wheelToScroll(-1e6, 0), { h: MAX_SCROLL, v: 0 });
});

test("splitUTF8 splits on code point boundaries within the text record limit", () => {
  assert.deepEqual(splitUTF8("", MAX_TEXT_BYTES), []);
  assert.deepEqual(splitUTF8("hello", MAX_TEXT_BYTES), ["hello"]);
  const enc = new TextEncoder();
  const long = "你好😀a".repeat(80); // 3+3+4+1 = 11 bytes x 80 = 880 bytes
  const parts = splitUTF8(long, MAX_TEXT_BYTES);
  assert.equal(parts.join(""), long);
  assert.ok(parts.length >= 3);
  for (const p of parts) {
    const n = enc.encode(p).byteLength;
    assert.ok(n >= 1 && n <= MAX_TEXT_BYTES, `chunk of ${n} bytes`);
    assert.ok(!p.includes("�"));
  }
});

test("formatRemaining renders lease time left", () => {
  assert.equal(formatRemaining(0), "0:00");
  assert.equal(formatRemaining(-5), "0:00");
  assert.equal(formatRemaining(Number.NaN), "0:00");
  assert.equal(formatRemaining(59.9), "0:59");
  assert.equal(formatRemaining(90), "1:30");
  assert.equal(formatRemaining(3600), "1:00:00");
  assert.equal(formatRemaining(7322), "2:02:02");
});

test("readLink keeps only closed enums and positive counters", () => {
  assert.deepEqual(readLink({ state: "live", path: "relay", epoch: 3, rtt_ms: 112, reconnects: 1, switches: 2 }), {
    state: "live",
    path: "relay",
    rttMs: 112,
    reconnects: 1,
    switches: 2,
  });
  assert.equal(readLink({ state: "reconnecting", path: "turn_udp", reconnects: 0, switches: 0 })?.state, "reconnecting");
  // Anything outside the closed vocabularies never reaches the page.
  assert.equal(readLink({ state: "live", path: "203.0.113.7:4433", reconnects: 0, switches: 0 })?.path, null);
  assert.equal(readLink({ state: "<b>x</b>", path: "relay", reconnects: 0, switches: 0 }), null);
  assert.equal(readLink(undefined), null);
});

test("nextWsReconnectDelayMs follows [100, 250, 500, 1000, 2000] backoff and stops at the 15s budget", () => {
  assert.deepEqual(WS_RECONNECT_BACKOFF_MS, [100, 250, 500, 1000, 2000]);
  assert.equal(WS_RECONNECT_BUDGET_MS, 15_000);
  assert.equal(RTT_PROBE_INTERVAL_MS, 15_000);

  assert.equal(nextWsReconnectDelayMs(0, 0), 100);
  assert.equal(nextWsReconnectDelayMs(1, 100), 250);
  assert.equal(nextWsReconnectDelayMs(2, 350), 500);
  assert.equal(nextWsReconnectDelayMs(3, 850), 1000);
  assert.equal(nextWsReconnectDelayMs(4, 1850), 2000);
  assert.equal(nextWsReconnectDelayMs(8, 9850), 2000);
  // Remaining budget clamps the final wait so the episode never overshoots 15s.
  assert.equal(nextWsReconnectDelayMs(9, 14_350), 650);
  assert.equal(nextWsReconnectDelayMs(10, 15_000), null);
  assert.equal(nextWsReconnectDelayMs(0, 15_001), null);
  assert.equal(nextWsReconnectDelayMs(0, Number.NaN), null);
});

test("isRetryableWsCloseCode rejects protocol and policy close codes and retries transport drops", () => {
  for (const terminal of [1002, 1003, 1007, 1008]) {
    assert.equal(isRetryableWsCloseCode(terminal), false, `code ${terminal} must not retry`);
  }
  for (const retryable of [1000, 1001, 1005, 1006, 1011, 1012, 1013]) {
    assert.equal(isRetryableWsCloseCode(retryable), true, `code ${retryable} must retry`);
  }
});

test("nextStateFetchRetryDelayMs retries twice at 150ms and 300ms (450ms total) before ending", () => {
  assert.deepEqual(STATE_FETCH_RETRY_DELAYS_MS, [150, 300]);
  assert.equal(nextStateFetchRetryDelayMs(0), 150);
  assert.equal(nextStateFetchRetryDelayMs(1), 300);
  assert.equal(nextStateFetchRetryDelayMs(2), null);
  assert.equal(nextStateFetchRetryDelayMs(-1), null);
});

test("validateHelloTransition distinguishes same-socket Hellos from reconnected-socket first Hellos", () => {
  // Initial Hello never resets an existing decoder.
  assert.deepEqual(validateHelloTransition(null, { epoch: 1, stream_gen: "1" }, true), {
    ok: true,
    genChanged: false,
    epochChanged: false,
    resetStreamState: false,
  });

  // Same-socket geometry rotation keeps stream state and does not count as a generation change.
  assert.deepEqual(validateHelloTransition({ epoch: 1, stream_gen: "1" }, { epoch: 2, stream_gen: "1" }, false), {
    ok: true,
    genChanged: false,
    epochChanged: true,
    resetStreamState: false,
  });

  // Same-socket stream_gen advance resets stream state even when the new generation starts at epoch 1.
  assert.deepEqual(validateHelloTransition({ epoch: 3, stream_gen: "1" }, { epoch: 1, stream_gen: "2" }, false), {
    ok: true,
    genChanged: true,
    epochChanged: true,
    resetStreamState: true,
  });

  // The codec changes with the generation only, also across a reconnected socket.
  assert.equal(validateHelloTransition({ epoch: 3, stream_gen: "1", codec: "h264" }, { epoch: 1, stream_gen: "2", codec: "mjpeg" }, false).ok, true);
  assert.equal(validateHelloTransition({ epoch: 1, stream_gen: "2", codec: "h264" }, { epoch: 2, stream_gen: "2", codec: "mjpeg" }, false).ok, false);
  assert.equal(validateHelloTransition({ epoch: 1, stream_gen: "2", codec: "h264" }, { epoch: 1, stream_gen: "2", codec: "mjpeg" }, true).ok, false);

  // Same-socket retrograde stream_gen or epoch fails closed.
  assert.equal(validateHelloTransition({ epoch: 1, stream_gen: "2" }, { epoch: 1, stream_gen: "1" }, false).ok, false);
  assert.equal(validateHelloTransition({ epoch: 1, stream_gen: "2" }, { epoch: 1 }, false).ok, false);
  assert.equal(validateHelloTransition({ epoch: 2, stream_gen: "2" }, { epoch: 1, stream_gen: "2" }, false).ok, false);

  // Reconnected `/ws` first Hello: local screen.sock without stream_gen is accepted and resets stream state.
  assert.deepEqual(validateHelloTransition({ epoch: 2 }, { epoch: 2 }, true), {
    ok: true,
    genChanged: false,
    epochChanged: false,
    resetStreamState: true,
  });

  // Reconnected `/ws` first Hello: equal stream_gen across a local `/ws`-only drop is accepted and resets stream state.
  assert.deepEqual(validateHelloTransition({ epoch: 2, stream_gen: "4" }, { epoch: 2, stream_gen: "4" }, true), {
    ok: true,
    genChanged: false,
    epochChanged: false,
    resetStreamState: true,
  });

  // Reconnected `/ws` first Hello: advancing stream_gen is accepted and marks genChanged.
  assert.deepEqual(validateHelloTransition({ epoch: 2, stream_gen: "4" }, { epoch: 1, stream_gen: "5" }, true), {
    ok: true,
    genChanged: true,
    epochChanged: true,
    resetStreamState: true,
  });

  // Reconnected `/ws` first Hello: strictly smaller stream_gen or regressed same-gen epoch fails closed.
  const retroReconnect = validateHelloTransition({ epoch: 1, stream_gen: "4" }, { epoch: 1, stream_gen: "3" }, true);
  assert.equal(retroReconnect.ok, false);
  const droppedGenReconnect = validateHelloTransition({ epoch: 1, stream_gen: "4" }, { epoch: 1 }, true);
  assert.equal(droppedGenReconnect.ok, false);
  const retroEpochReconnect = validateHelloTransition({ epoch: 3, stream_gen: "4" }, { epoch: 2, stream_gen: "4" }, true);
  assert.equal(retroEpochReconnect.ok, false);
});

test("endMessage maps cleanup_pending to dedicated localized copy instead of fallback", () => {
  for (const lang of ["en", "zh"] as const) {
    const entry = endMessage(lang, {
      by: "host",
      code: "cleanup_pending",
      message: "slot 192.0.2.10:5555 is parked as cleanup_pending",
    });
    assert.notDeepEqual(entry, SCREEN_COPY[lang].ended.fallback, `${lang} cleanup_pending fell back to generic copy`);
    assert.ok(entry.title.length > 0 && entry.detail.length > 0);
    assert.equal(entry.detail.includes("192.0.2.10"), false, `${lang} copy must not echo raw addresses`);
  }
});

test("pickLang takes the first language the pages speak and otherwise English", () => {
  assert.equal(pickLang(["zh-Hant-TW", "en-US"]), "zh");
  assert.equal(pickLang(["en-GB", "zh-CN"]), "en");
  assert.equal(pickLang(["fr-FR", "zh-CN"]), "zh");
  assert.equal(pickLang(["fr-FR"]), "en");
  assert.equal(pickLang([]), "en");
  assert.equal(pickLang(undefined), "en");
});

test("derivePhase folds every flag into exactly one phase", () => {
  const live: PhaseInputs = {
    api: "open",
    stateKnown: true,
    offerOpen: false,
    offerSeen: false,
    connected: true,
    reconnecting: false,
    transportClosed: false,
    hasHello: true,
    end: null,
    carrier: { state: "live" },
  };
  const noHello: PhaseInputs = { ...live, hasHello: false, carrier: null };
  const end = { code: "preempted", message: "x" };
  const cases: Array<[string, PhaseInputs, unknown]> = [
    ["live", live, { kind: "live" }],
    ["live before any carrier status", { ...live, carrier: null }, { kind: "live" }],
    ["connecting", noHello, { kind: "connecting" }],
    ["waiting", { ...noHello, offerOpen: true, offerSeen: true }, { kind: "waiting" }],
    ["booting beats waiting", { ...noHello, offerOpen: true, carrier: { state: "booting" } }, { kind: "booting" }],
    ["switching", { ...live, carrier: { state: "switching" } }, { kind: "switching" }],
    ["reconnecting on the carrier", { ...live, carrier: { state: "reconnecting" } }, { kind: "reconnecting" }],
    ["reconnecting on the socket", { ...live, connected: false, reconnecting: true }, { kind: "reconnecting" }],
    ["a dropped socket beats a switch", { ...live, connected: false, carrier: { state: "switching" } }, { kind: "reconnecting" }],
    ["returned beats everything", { ...live, api: "released", end, transportClosed: true }, { kind: "ended", reason: { by: "released" } }],
    ["host end", { ...live, end, transportClosed: true }, { kind: "ended", reason: { by: "host", ...end } }],
    ["host end beats a gone API", { ...live, end, api: "gone" }, { kind: "ended", reason: { by: "host", ...end } }],
    ["API gone while live", { ...live, api: "gone" }, { kind: "ended", reason: { by: "disconnected" } }],
    ["stream closed for good", { ...live, connected: false, transportClosed: true }, { kind: "ended", reason: { by: "disconnected" } }],
    ["offer gone before a picture", { ...noHello, offerSeen: true, api: "gone" }, { kind: "ended", reason: { by: "waiting" } }],
    ["stream refused before a picture", { ...noHello, connected: false, transportClosed: true }, { kind: "ended", reason: { by: "disconnected" } }],
    // The first /api/state answer decides whether a refused stream is a wait or an end.
    ["stream refused, state unknown", { ...noHello, stateKnown: false, transportClosed: true }, { kind: "connecting" }],
    ["stream refused, offer still open", { ...noHello, offerOpen: true, transportClosed: true }, { kind: "waiting" }],
  ];
  for (const [name, input, want] of cases) assert.deepEqual(derivePhase(input), want, name);
});

test("a wda_unavailable end reads as a missing picture, not an unsupported device", () => {
  for (const lang of ["en", "zh"] as const) {
    const end = (message: string) => endMessage(lang, { by: "host", code: "capability_unsupported", message });
    assert.deepEqual(end("wda_unavailable(runner_failed)"), SCREEN_COPY[lang].ended.wda_unavailable);
    assert.deepEqual(end("no screen"), SCREEN_COPY[lang].ended.capability_unsupported);
    assert.deepEqual(endMessage(lang, { by: "host", code: "toString" }), SCREEN_COPY[lang].ended.fallback);
  }
});

test("pre-live claim and connection failure codes map to dedicated localized copy", () => {
  const codes = [
    "not_found",
    "device_code_expired",
    "lend_route_occupied",
    "broker_unreachable",
    "broker_rate_limited",
    "lease_not_approved",
    "approval_binding_failed",
    "resource_locked",
  ];
  for (const lang of ["en", "zh"] as const) {
    for (const code of codes) {
      const entry = endMessage(lang, { by: "host", code, message: "detail" });
      assert.notDeepEqual(entry, SCREEN_COPY[lang].ended.fallback, `${lang} ${code} fell back to generic copy`);
      assert.notDeepEqual(entry, SCREEN_COPY[lang].disconnected, `${lang} ${code} showed disconnected copy`);
      assert.ok(entry.title.length > 0 && entry.detail.length > 0);
    }
  }
  const phase = derivePhase({
    api: "ended",
    stateKnown: true,
    offerOpen: false,
    offerSeen: false,
    connected: false,
    reconnecting: false,
    transportClosed: true,
    hasHello: false,
    end: { code: "not_found", message: "no device offer is waiting" },
    carrier: null,
  });
  assert.deepEqual(phase, {
    kind: "ended",
    reason: { by: "host", code: "not_found", message: "no device offer is waiting" },
  });
});
