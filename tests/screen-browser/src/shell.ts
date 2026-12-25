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

/** Formats remaining lease time as H:MM:SS / M:SS; an expired lease reads 0:00. */
export function formatRemaining(seconds: number): string {
  const s = Number.isFinite(seconds) ? Math.max(0, Math.floor(seconds)) : 0;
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

const LINK_STATES = ["live", "reconnecting", "ended"] as const;
const LINK_PATHS = ["direct_lan", "direct_p2p", "turn_udp", "relay"] as const;

export type LinkPath = (typeof LINK_PATHS)[number];

export interface LinkFacts {
  state: (typeof LINK_STATES)[number];
  path: LinkPath | null;
  rttMs: number | null;
  reconnects: number;
  switches: number;
}

/**
 * Reads a lease's link telemetry into closed values the page can show.
 * Anything outside the closed vocabularies is dropped; an unknown state reads
 * as no telemetry at all.
 */
export function readLink(link: LinkStateView | undefined | null): LinkFacts | null {
  const state = LINK_STATES.find((s) => s === link?.state);
  if (!link || !state) return null;
  const count = (n: unknown): number => (typeof n === "number" && Number.isFinite(n) && n > 0 ? Math.floor(n) : 0);
  return {
    state,
    path: LINK_PATHS.find((p) => p === link.path) ?? null,
    rttMs: count(link.rtt_ms) || null,
    reconnects: count(link.reconnects),
    switches: count(link.switches),
  };
}

/** Backoff schedule for transient `/ws` drops while the lease stays alive. */
export const WS_RECONNECT_BACKOFF_MS = [100, 250, 500, 1000, 2000] as const;

/** Total wall-clock budget for one `/ws` reconnect episode. */
export const WS_RECONNECT_BUDGET_MS = 15_000;

/** Periodic live RTT re-probe cadence while streaming without an in-flight echo. */
export const RTT_PROBE_INTERVAL_MS = 15_000;

/** Backoff delays for transient `/api/state` network errors before ending the API. */
export const STATE_FETCH_RETRY_DELAYS_MS = [150, 300] as const;

const NON_RETRYABLE_WS_CLOSE_CODES = new Set<number>([
  1002, // Protocol error
  1003, // Unsupported data
  1007, // Invalid frame payload data
  1008, // Policy violation
]);

/** Returns false for terminal WebSocket protocol/policy close codes. */
export function isRetryableWsCloseCode(code: number): boolean {
  return !NON_RETRYABLE_WS_CLOSE_CODES.has(code);
}

/**
 * Computes the next `/ws` reconnect delay in ms within `budgetMs`, or `null`
 * once the episode budget is exhausted.
 */
export function nextWsReconnectDelayMs(
  attempt: number,
  elapsedMs: number,
  budgetMs = WS_RECONNECT_BUDGET_MS,
): number | null {
  if (!Number.isFinite(elapsedMs) || !Number.isFinite(budgetMs) || elapsedMs >= budgetMs) {
    return null;
  }
  const idx = Math.min(Math.max(0, Math.floor(attempt)), WS_RECONNECT_BACKOFF_MS.length - 1);
  const base = WS_RECONNECT_BACKOFF_MS[idx]!;
  const remaining = Math.max(1, Math.floor(budgetMs - elapsedMs));
  return Math.min(base, remaining);
}

/**
 * Returns the backoff delay in ms for the given 0-based consecutive
 * `/api/state` network failure count, or `null` once retries are exhausted.
 */
export function nextStateFetchRetryDelayMs(consecutiveFailures: number): number | null {
  if (
    !Number.isInteger(consecutiveFailures) ||
    consecutiveFailures < 0 ||
    consecutiveFailures >= STATE_FETCH_RETRY_DELAYS_MS.length
  ) {
    return null;
  }
  return STATE_FETCH_RETRY_DELAYS_MS[consecutiveFailures]!;
}

export interface HelloGenEpoch {
  epoch: number;
  stream_gen?: string;
  codec?: string;
}

export type HelloTransitionResult =
  | {
      ok: true;
      genChanged: boolean;
      epochChanged: boolean;
      resetStreamState: boolean;
    }
  | {
      ok: false;
      error: string;
    };

/**
 * Validates a newly received `RecordHello` against the previous accepted Hello.
 *
 * - On the same WebSocket (`isSocketFirstHello === false`), a changed
 *   `stream_gen` must strictly increase (`nextGen > prevGen`), and an unchanged
 *   `stream_gen` must not regress `epoch` (`next.epoch >= prev.epoch`).
 * - On the first `RecordHello` of a reconnected WebSocket
 *   (`isSocketFirstHello === true`), an unchanged `stream_gen` (either omitted
 *   on a local `screen.sock` or equal on a `/ws`-only reconnect) is permitted
 *   and still resets decoder/watermark/subscription state, while a strictly
 *   smaller `nextGen < prevGen` (including dropping a previously advertised
 *   `stream_gen`) or a regressed `epoch` on the same generation fails closed.
 */
export function validateHelloTransition(
  prev: HelloGenEpoch | null,
  next: HelloGenEpoch,
  isSocketFirstHello: boolean,
): HelloTransitionResult {
  if (prev === null) {
    return {
      ok: true,
      genChanged: false,
      epochChanged: false,
      resetStreamState: false,
    };
  }
  const prevGen = prev.stream_gen ? BigInt(prev.stream_gen) : 0n;
  const nextGen = next.stream_gen ? BigInt(next.stream_gen) : 0n;
  const genChanged = prev.stream_gen !== next.stream_gen;
  const epochChanged = prev.epoch !== next.epoch;
  // An iOS screen may go on in the other codec, as a new capture.
  if (!genChanged && prev.codec !== next.codec) {
    return { ok: false, error: `codec change ${prev.codec ?? ""} -> ${next.codec ?? ""} within one stream_gen` };
  }

  if (isSocketFirstHello) {
    if (prevGen > 0n && nextGen < prevGen) {
      return {
        ok: false,
        error: `retrograde stream_gen ${prev.stream_gen} -> ${next.stream_gen ?? ""}`,
      };
    }
    if (!genChanged && next.epoch < prev.epoch) {
      return {
        ok: false,
        error: `retrograde geometry epoch ${prev.epoch} -> ${next.epoch}`,
      };
    }
    return {
      ok: true,
      genChanged,
      epochChanged,
      resetStreamState: true,
    };
  }

  if (genChanged) {
    if (prevGen > 0n && nextGen <= prevGen) {
      return {
        ok: false,
        error: `retrograde stream_gen ${prev.stream_gen} -> ${next.stream_gen ?? ""}`,
      };
    }
  } else if (next.epoch < prev.epoch) {
    return {
      ok: false,
      error: `retrograde geometry epoch ${prev.epoch} -> ${next.epoch}`,
    };
  }
  return {
    ok: true,
    genChanged,
    epochChanged,
    resetStreamState: genChanged,
  };
}
