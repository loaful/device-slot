/**
 * Pure screen-shell helpers shared by the browser consumer and Node tests:
 * orientation-aware fitting, keyboard mapping, wheel normalization, and the
 * lease countdown. No DOM access.
 */

export type Orientation = "portrait" | "landscape";

export interface FitResult {
  width: number;
  height: number;
  orientation: Orientation;
}

/** Largest integer CSS box with the device aspect ratio that fits the stage. */
export function fitScreen(deviceW: number, deviceH: number, stageW: number, stageH: number): FitResult {
  const orientation: Orientation = deviceW > deviceH ? "landscape" : "portrait";
  if (deviceW <= 0 || deviceH <= 0 || stageW <= 0 || stageH <= 0) {
    return { width: 0, height: 0, orientation };
  }
  const scale = Math.min(stageW / deviceW, stageH / deviceH);
  return {
    width: Math.max(1, Math.floor(deviceW * scale)),
    height: Math.max(1, Math.floor(deviceH * scale)),
    orientation,
  };
}

/** Android KeyEvent keycodes used by the shell (android.view.KeyEvent). */
export const AndroidKey = {
  HOME: 3,
  BACK: 4,
  DPAD_UP: 19,
  DPAD_DOWN: 20,
  DPAD_LEFT: 21,
  DPAD_RIGHT: 22,
  VOLUME_UP: 24,
  VOLUME_DOWN: 25,
  POWER: 26,
  TAB: 61,
  SPACE: 62,
  ENTER: 66,
  DEL: 67,
  PAGE_UP: 92,
  PAGE_DOWN: 93,
  ESCAPE: 111,
  FORWARD_DEL: 112,
  MOVE_HOME: 122,
  MOVE_END: 123,
  APP_SWITCH: 187,
} as const;

/** Android KeyEvent meta-state bits. */
export const AndroidMeta = {
  SHIFT_ON: 0x1,
  ALT_ON: 0x2,
  CTRL_ON: 0x1000,
  META_ON: 0x10000,
} as const;

const KEY_TO_ANDROID: Record<string, number> = {
  Enter: AndroidKey.ENTER,
  Backspace: AndroidKey.DEL,
  Delete: AndroidKey.FORWARD_DEL,
  Escape: AndroidKey.ESCAPE,
  ArrowUp: AndroidKey.DPAD_UP,
  ArrowDown: AndroidKey.DPAD_DOWN,
  ArrowLeft: AndroidKey.DPAD_LEFT,
  ArrowRight: AndroidKey.DPAD_RIGHT,
  Home: AndroidKey.MOVE_HOME,
  End: AndroidKey.MOVE_END,
  PageUp: AndroidKey.PAGE_UP,
  PageDown: AndroidKey.PAGE_DOWN,
};

export interface KeyLike {
  key: string;
  shiftKey: boolean;
  altKey: boolean;
  ctrlKey: boolean;
  metaKey: boolean;
}

export type MappedKey =
  | { kind: "key"; keycode: number; metaState: number }
  | { kind: "text"; text: string }
  | { kind: "ignore" };

/**
 * Maps a browser keyboard event to Android input: named keys become keycodes
 * (with meta state), a printable character without Ctrl/Alt/Meta becomes text,
 * and everything else (bare modifiers, browser shortcuts) is ignored.
 */
export function mapKeyboardEvent(ev: KeyLike): MappedKey {
  // Tab stays with the browser so keyboard users can always leave the screen.
  const meta =
    (ev.shiftKey ? AndroidMeta.SHIFT_ON : 0) |
    (ev.altKey ? AndroidMeta.ALT_ON : 0) |
    (ev.ctrlKey ? AndroidMeta.CTRL_ON : 0) |
    (ev.metaKey ? AndroidMeta.META_ON : 0);
  const code = KEY_TO_ANDROID[ev.key];
  if (code !== undefined) {
    return { kind: "key", keycode: code, metaState: meta };
  }
  if ([...ev.key].length === 1 && !ev.ctrlKey && !ev.altKey && !ev.metaKey) {
    return { kind: "text", text: ev.key };
  }
  return { kind: "ignore" };
}

/** Wire limit for `scroll` h_scroll/v_scroll (docs/screen-wire.md §4.3). */
export const MAX_SCROLL = 16;

/** Pixels of wheel travel per Android scroll unit (one notch ~ 100px in Chrome). */
export const WHEEL_PIXELS_PER_UNIT = 100;

/**
 * Converts accumulated wheel deltas (pixels, DOM sign: positive = content
 * moves up / user scrolls down) to Android scroll axes (positive v = up),
 * clamped to the wire limit.
 */
export function wheelToScroll(deltaX: number, deltaY: number): { h: number; v: number } {
  const clamp = (n: number) => Math.max(-MAX_SCROLL, Math.min(MAX_SCROLL, n));
  // `|| 0` folds -0 (no wheel travel on that axis) into 0.
  const round = (n: number) => Math.round(n * 1000) / 1000 || 0;
  return {
    h: round(clamp(-deltaX / WHEEL_PIXELS_PER_UNIT)),
    v: round(clamp(-deltaY / WHEEL_PIXELS_PER_UNIT)),
  };
}

/** Wire limit for one `text` input record, in UTF-8 bytes (docs/screen-wire.md §4.3). */
export const MAX_TEXT_BYTES = 300;

/** Splits text into chunks of at most maxBytes UTF-8 bytes on code point boundaries. */
export function splitUTF8(text: string, maxBytes: number): string[] {
  const enc = new TextEncoder();
  const out: string[] = [];
  let cur = "";
  let curBytes = 0;
  for (const ch of text) {
    const n = enc.encode(ch).byteLength;
    if (curBytes + n > maxBytes && cur !== "") {
      out.push(cur);
      cur = "";
      curBytes = 0;
    }
    cur += ch;
    curBytes += n;
  }
  if (cur !== "") out.push(cur);
  return out;
}

/** Formats remaining lease time as H:MM:SS / M:SS, or "expired". */
export function formatRemaining(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return "expired";
  const s = Math.floor(seconds);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  const pad = (n: number) => n.toString().padStart(2, "0");
  return h > 0 ? `${h}:${pad(m)}:${pad(sec)}` : `${m}:${pad(sec)}`;
}

/** Zero-secret link telemetry of a remote lease (closed enums, counters). */
export interface LinkStateView {
  state: string;
  path?: string;
  epoch?: number;
  rtt_ms?: number;
  reconnects: number;
  switches: number;
}

const LINK_STATES = new Set(["live", "reconnecting", "ended"]);
const LINK_PATHS = new Set(["direct_lan", "direct_p2p", "turn_udp", "relay"]);

/**
 * formatLinkState renders a lease's link telemetry for the status bar:
 * path, epoch, round trip and reconnects. Anything outside the closed
 * vocabularies is dropped; an unknown state shows nothing.
 */
export function formatLinkState(link: LinkStateView | undefined | null): string {
  if (!link || !LINK_STATES.has(link.state)) return "";
  const count = (n: unknown): number => (typeof n === "number" && Number.isFinite(n) && n > 0 ? Math.floor(n) : 0);
  const parts: string[] = [];
  if (typeof link.path === "string" && LINK_PATHS.has(link.path)) parts.push(link.path);
  const epoch = count(link.epoch);
  if (epoch) parts.push(`epoch ${epoch}`);
  const rtt = count(link.rtt_ms);
  if (rtt) parts.push(`${rtt} ms`);
  const rc = count(link.reconnects);
  parts.push(rc === 1 ? "1 reconnect" : `${rc} reconnects`);
  const sw = count(link.switches);
  if (sw) parts.push(sw === 1 ? "1 switch" : `${sw} switches`);
  if (link.state !== "live") parts.unshift(link.state);
  return parts.join(" · ");
}
