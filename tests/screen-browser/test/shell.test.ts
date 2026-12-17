import assert from "node:assert/strict";
import test from "node:test";
import {
  AndroidKey,
  AndroidMeta,
  MAX_SCROLL,
  MAX_TEXT_BYTES,
  fitScreen,
  formatLinkState,
  formatRemaining,
  mapKeyboardEvent,
  splitUTF8,
  wheelToScroll,
} from "../src/shell.js";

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
  assert.equal(formatRemaining(0), "expired");
  assert.equal(formatRemaining(-5), "expired");
  assert.equal(formatRemaining(Number.NaN), "expired");
  assert.equal(formatRemaining(59.9), "0:59");
  assert.equal(formatRemaining(90), "1:30");
  assert.equal(formatRemaining(3600), "1:00:00");
  assert.equal(formatRemaining(7322), "2:02:02");
});

test("formatLinkState shows path, epoch, round trip and reconnects, and only closed enums", () => {
  assert.equal(
    formatLinkState({ state: "live", path: "relay", epoch: 3, rtt_ms: 112, reconnects: 1, switches: 2 }),
    "relay · epoch 3 · 112 ms · 1 reconnect · 2 switches",
  );
  assert.equal(formatLinkState({ state: "live", path: "direct_lan", epoch: 1, reconnects: 0, switches: 0 }), "direct_lan · epoch 1 · 0 reconnects");
  assert.equal(formatLinkState({ state: "reconnecting", path: "turn_udp", epoch: 2, reconnects: 0, switches: 0 }), "reconnecting · turn_udp · epoch 2 · 0 reconnects");
  // Anything outside the closed vocabularies never reaches the page.
  assert.equal(formatLinkState({ state: "live", path: "203.0.113.7:4433", epoch: 1, reconnects: 0, switches: 0 }), "epoch 1 · 0 reconnects");
  assert.equal(formatLinkState({ state: "<b>x</b>", path: "relay", reconnects: 0, switches: 0 }), "");
  assert.equal(formatLinkState(undefined), "");
});
