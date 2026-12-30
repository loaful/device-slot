/**
 * Pure TypeScript codec for the `device-slot-screen/2` wire protocol.
 *
 * Works identically in Node.js and browsers (no Node built-ins).
 * Mirrors `internal/screen/wire.go` and v1.0.0 spec §6.
 * Preserves full 64-bit integer precision (`bigint`) for all uint64/int64 wire
 * fields (`seq`, `ptsUs`, `id`, `credit_seq`, `nonce`, `echo_nonce`, `pointer_id`).
 */

export const WIRE_PROTOCOL = "device-slot-screen/2" as const;

export const RecordType = {
  Hello: 0x01,
  Video: 0x02,
  Input: 0x03,
  Ack: 0x04,
  Control: 0x05,
  End: 0x06,
  Status: 0x07,
} as const;

export type RecordTypeValue = (typeof RecordType)[keyof typeof RecordType];

export const FlagVideoConfig = 1 << 0; // 0x01
export const FlagVideoKeyFrame = 1 << 1; // 0x02
export const FlagVideoSnapshot = 1 << 2; // 0x04

export const VIDEO_HEADER_BYTES = 25;
export const MAX_WIRE_RECORD_BYTES = 8 * 1024 * 1024 + 64; // 8,388,672
export const MAX_CONTROL_RECORD_BODY = 64 * 1024; // 65,536

export const MAX_STANDALONE_CREDITS_PER_SECOND = 4;
export const STANDALONE_CREDIT_INTERVAL_MS = 1000 / MAX_STANDALONE_CREDITS_PER_SECOND; // 250 ms

export type ScreenRights = "view" | "interact" | "debug";
export type ScreenCodec = "h264" | "mjpeg";
export type ScreenFallback = "video_encoder_missing" | "video_encoder_failed";
export type ScreenPlatform = "android" | "ios";
export type ScreenDeviceKind = "physical" | "emulator" | "simulator";

export const SCREEN_RIGHTS = new Set<string>(["view", "interact", "debug"]);
export const SCREEN_CODECS = new Set<string>(["h264", "mjpeg"]);
export const SCREEN_FALLBACKS = new Set<string>(["video_encoder_missing", "video_encoder_failed"]);
export const SCREEN_PLATFORMS = new Set<string>(["android", "ios"]);
export const SCREEN_DEVICE_KINDS = new Set<string>(["physical", "emulator", "simulator"]);
export const SCREEN_INPUT_OPS = new Set<string>([
  "touch",
  "key",
  "text",
  "scroll",
  "back_or_screen_on",
  "tap",
  "swipe",
  "long_press",
  "home",
  "volume_up",
  "volume_down",
  "lock",
]);

export type Uint64Input = bigint | number;
export type Int64Input = bigint | number;

const MAX_UINT64 = 0xffffffffffffffffn;
const MIN_INT64 = -0x8000000000000000n;
const MAX_INT64 = 0x7fffffffffffffffn;
const MAX_UINT32 = 0xffffffff;
const MAX_UINT16 = 0xffff;
const MAX_UINT8 = 0xff;
const MIN_INT32 = -0x80000000;
const MAX_INT32 = 0x7fffffff;

const UNSIGNED_INT_RE = /^(?:0|[1-9][0-9]*)$/;
const SIGNED_INT_RE = /^-?(?:0|[1-9][0-9]*)$/;

export interface HelloMessage {
  protocol: string;
  rights: ScreenRights | string;
  codec: ScreenCodec | string;
  /** Why an iOS screen shows MJPEG and not H.264. */
  fallback?: ScreenFallback | string;
  platform: ScreenPlatform | string;
  device_kind: ScreenDeviceKind | string;
  input?: string[];
  epoch: number;
  width: number;
  height: number;
  device_width?: number;
  device_height?: number;
  device_name?: string;
  initial_credits?: number;
  /** Stream generation (canonical decimal, >= 1); a new one restarts the decoder. */
  stream_gen?: string;
}

export interface VideoFrame {
  epoch: number;
  seq: bigint;
  ptsUs: bigint;
  flags: number;
  captureAgeMs: number;
  annexb: Uint8Array;
}

export interface InputMessage {
  id: bigint;
  epoch: number;
  op: string;
  scrcpy_opcode?: number;
  action?: string;
  pointer_id?: bigint;
  x?: number;
  y?: number;
  width?: number;
  height?: number;
  pressure?: number;
  action_button?: number;
  buttons?: number;
  keycode?: number;
  repeat?: number;
  meta_state?: number;
  text?: string;
  h_scroll?: number;
  v_scroll?: number;
  credit_seq?: bigint;
  stream_gen?: string;
}

export interface InputMessageInput {
  id: Uint64Input;
  epoch: number;
  op: string;
  scrcpy_opcode?: number;
  action?: string;
  pointer_id?: Int64Input;
  x?: number;
  y?: number;
  width?: number;
  height?: number;
  pressure?: number;
  action_button?: number;
  buttons?: number;
  keycode?: number;
  repeat?: number;
  meta_state?: number;
  text?: string;
  h_scroll?: number;
  v_scroll?: number;
  credit_seq?: Uint64Input;
  stream_gen?: string;
}

export interface AckMessage {
  id?: bigint;
  seq?: bigint;
  ok: boolean;
  code?: string;
  message?: string;
  coalesced?: boolean;
  echo_nonce?: bigint;
  stream_gen?: string;
  /** The request was lost with a screen lane: not an error, resend it. */
  interrupted?: boolean;
}

export interface AckMessageInput {
  id?: Uint64Input;
  seq?: Uint64Input;
  ok: boolean;
  code?: string;
  message?: string;
  coalesced?: boolean;
  echo_nonce?: Uint64Input;
  stream_gen?: string;
  interrupted?: boolean;
}

export interface ControlMessage {
  op: "stream" | "shot" | "credit" | "echo" | string;
  fresh?: boolean;
  seq?: bigint;
  nonce?: bigint;
  rtt_ms?: number;
  stream_gen?: string;
}

export interface ControlMessageInput {
  op: "stream" | "shot" | "credit" | "echo" | string;
  fresh?: boolean;
  seq?: Uint64Input;
  nonce?: Uint64Input;
  rtt_ms?: number;
  stream_gen?: string;
}

export const StatusState = {
  Booting: "booting",
  Switching: "switching",
  Reconnecting: "reconnecting",
  Live: "live",
} as const;

export const STATUS_STATES = new Set<string>(["booting", "switching", "reconnecting", "live"]);
export const BOOT_PHASES = new Set<string>(["starting", "booting", "migration", "ready", "failed"]);
export const STATUS_PATHS = new Set<string>(["", "direct_lan", "direct_p2p", "turn_udp", "relay"]);
export const STATUS_REASONS = new Set<string>([
  "",
  "carrier_lost",
  "lane_lost",
  "planned_switch",
  "degraded",
  "upgrade",
  "recovered",
]);

/** Transient carrier/boot status (record 0x07): never an error, never an End. */
export interface StatusMessage {
  state: "booting" | "switching" | "reconnecting" | "live" | string;
  boot_phase?: string;
  path?: string;
  rtt_ms?: number;
  reason?: string;
}

export interface EndMessage {
  code: string;
  message?: string;
}

export interface RawRecord {
  type: number;
  body: Uint8Array;
}

export type DecodedRecord =
  | { kind: "hello"; type: typeof RecordType.Hello; value: HelloMessage }
  | { kind: "video"; type: typeof RecordType.Video; value: VideoFrame }
  | { kind: "input"; type: typeof RecordType.Input; value: InputMessage }
  | { kind: "ack"; type: typeof RecordType.Ack; value: AckMessage }
  | { kind: "control"; type: typeof RecordType.Control; value: ControlMessage }
  | { kind: "end"; type: typeof RecordType.End; value: EndMessage }
  | { kind: "status"; type: typeof RecordType.Status; value: StatusMessage };

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder("utf-8", { fatal: true });

export class WireError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "WireError";
  }
}

export function encodeRawRecord(type: RecordTypeValue, body: Uint8Array): Uint8Array {
  const total = 1 + body.byteLength;
  if (total > MAX_WIRE_RECORD_BYTES) {
    throw new WireError(`screen wire record too large (${total} bytes)`);
  }
  if (type !== RecordType.Video && body.byteLength > MAX_CONTROL_RECORD_BODY) {
    throw new WireError(
      `control record type 0x${type.toString(16).padStart(2, "0")} length ${body.byteLength} exceeds limit ${MAX_CONTROL_RECORD_BODY}`,
    );
  }
  const out = new Uint8Array(4 + total);
  const dv = new DataView(out.buffer, out.byteOffset, out.byteLength);
  dv.setUint32(0, total, false);
  out[4] = type;
  out.set(body, 5);
  return out;
}

/**
 * Decodes one complete length-prefixed record from `buf` starting at `offset`.
 * Throws `WireError` if truncated, malformed, or exceeding size caps.
 */
export function decodeRawRecord(
  buf: Uint8Array,
  offset = 0,
): { record: RawRecord; bytesRead: number } {
  const avail = buf.byteLength - offset;
  if (avail < 4) {
    throw new WireError(`truncated screen wire length prefix (${avail} bytes)`);
  }
  const dv = new DataView(buf.buffer, buf.byteOffset + offset, avail);
  const total = dv.getUint32(0, false);
  if (total < 1 || total > MAX_WIRE_RECORD_BYTES) {
    throw new WireError(`invalid screen wire record length ${total}`);
  }
  if (avail < 5) {
    throw new WireError(`truncated screen wire record type`);
  }
  const type = buf[offset + 4]!;
  const bodyLen = total - 1;
  if (type !== RecordType.Video && bodyLen > MAX_CONTROL_RECORD_BODY) {
    throw new WireError(
      `control record type 0x${type.toString(16).padStart(2, "0")} length ${bodyLen} exceeds limit ${MAX_CONTROL_RECORD_BODY}`,
    );
  }
  if (avail < 4 + total) {
    throw new WireError(
      `truncated screen wire record body: have ${avail - 5} bytes, need ${bodyLen}`,
    );
  }
  const body = buf.subarray(offset + 5, offset + 4 + total);
  return {
    record: { type, body },
    bytesRead: 4 + total,
  };
}

/**
 * Incremental frame reassembler for stream transports (AF_UNIX, TCP, chunked streams).
 */
export class RecordFrameReader {
  #chunks: Uint8Array[] = [];
  #buffered = 0;

  push(chunk: Uint8Array): RawRecord[] {
    if (chunk.byteLength > 0) {
      this.#chunks.push(chunk);
      this.#buffered += chunk.byteLength;
    }
    const records: RawRecord[] = [];
    while (this.#buffered >= 4) {
      const lenBytes = this.#peek(4);
      const lenDV = new DataView(lenBytes.buffer, lenBytes.byteOffset, lenBytes.byteLength);
      const total = lenDV.getUint32(0, false);
      if (total < 1 || total > MAX_WIRE_RECORD_BYTES) {
        throw new WireError(`invalid screen wire record length ${total}`);
      }
      if (this.#buffered < 5) {
        break;
      }
      const hdr = this.#peek(5);
      const type = hdr[4]!;
      const bodyLen = total - 1;
      if (type !== RecordType.Video && bodyLen > MAX_CONTROL_RECORD_BODY) {
        throw new WireError(
          `control record type 0x${type.toString(16).padStart(2, "0")} length ${bodyLen} exceeds limit ${MAX_CONTROL_RECORD_BODY}`,
        );
      }
      if (this.#buffered < 4 + total) {
        break;
      }
      const frame = this.#consume(4 + total);
      records.push({
        type: frame[4]!,
        body: frame.subarray(5),
      });
    }
    return records;
  }

  get bufferedBytes(): number {
    return this.#buffered;
  }

  #peek(n: number): Uint8Array {
    if (this.#chunks.length > 0 && this.#chunks[0]!.byteLength >= n) {
      return this.#chunks[0]!.subarray(0, n);
    }
    const out = new Uint8Array(n);
    let copied = 0;
    for (const c of this.#chunks) {
      const take = Math.min(c.byteLength, n - copied);
      out.set(c.subarray(0, take), copied);
      copied += take;
      if (copied >= n) break;
    }
    return out;
  }

  #consume(n: number): Uint8Array {
    this.#buffered -= n;
    if (this.#chunks.length > 0 && this.#chunks[0]!.byteLength === n) {
      return this.#chunks.shift()!;
    }
    if (this.#chunks.length > 0 && this.#chunks[0]!.byteLength > n) {
      const head = this.#chunks[0]!;
      this.#chunks[0] = head.subarray(n);
      return head.subarray(0, n);
    }
    const out = new Uint8Array(n);
    let copied = 0;
    while (copied < n) {
      const head = this.#chunks[0]!;
      const need = n - copied;
      if (head.byteLength <= need) {
        out.set(head, copied);
        copied += head.byteLength;
        this.#chunks.shift();
      } else {
        out.set(head.subarray(0, need), copied);
        this.#chunks[0] = head.subarray(need);
        copied += need;
      }
    }
    return out;
  }
}

const HELLO_FIELDS = new Set([
  "protocol",
  "rights",
  "codec",
  "fallback",
  "platform",
  "device_kind",
  "input",
  "epoch",
  "width",
  "height",
  "device_width",
  "device_height",
  "device_name",
  "initial_credits",
  "stream_gen",
]);

const INPUT_FIELDS = new Set([
  "id",
  "epoch",
  "op",
  "scrcpy_opcode",
  "action",
  "pointer_id",
  "x",
  "y",
  "width",
  "height",
  "pressure",
  "action_button",
  "buttons",
  "keycode",
  "repeat",
  "meta_state",
  "text",
  "h_scroll",
  "v_scroll",
  "credit_seq",
  "stream_gen",
]);

const ACK_FIELDS = new Set([
  "id",
  "seq",
  "ok",
  "code",
  "message",
  "coalesced",
  "echo_nonce",
  "stream_gen",
  "interrupted",
]);

const CONTROL_FIELDS = new Set(["op", "fresh", "seq", "nonce", "rtt_ms", "stream_gen"]);

const STATUS_FIELDS = new Set(["state", "boot_phase", "path", "rtt_ms", "reason"]);

const STREAM_GEN_RE = /^[1-9][0-9]{0,19}$/;
const MAX_STREAM_GEN = 0xffffffffffffffffn;

/** Validates a canonical stream generation (decimal uint64 >= 1, no leading zeros). */
export function isValidStreamGen(v: string): boolean {
  return STREAM_GEN_RE.test(v) && BigInt(v) <= MAX_STREAM_GEN;
}

function asStreamGen(v: unknown): string | undefined {
  const s = asString(v, "stream_gen", true);
  if (s === undefined || s === "") return undefined;
  if (!isValidStreamGen(s)) {
    throw new WireError(`field "stream_gen" must be a canonical decimal generation >= 1 (got ${s})`);
  }
  return s;
}

function checkStreamGen(v: string): string {
  if (!isValidStreamGen(v)) {
    throw new WireError(`field "stream_gen" must be a canonical decimal generation >= 1 (got ${v})`);
  }
  return v;
}

const END_FIELDS = new Set(["code", "message"]);

const UINT64_JSON_FIELDS = new Set(["id", "seq", "credit_seq", "nonce", "echo_nonce"]);
const INT64_JSON_FIELDS = new Set(["pointer_id"]);
const UINT_SMALL_JSON_FIELDS = new Set([
  "epoch",
  "width",
  "height",
  "initial_credits",
  "scrcpy_opcode",
  "rtt_ms",
]);
const INT32_JSON_FIELDS = new Set([
  "x",
  "y",
  "action_button",
  "buttons",
  "keycode",
  "repeat",
  "meta_state",
]);

interface ReviverContext {
  source?: string;
}

type JSONParseFn = (
  text: string,
  reviver?: (key: string, value: unknown, context?: ReviverContext) => unknown,
) => unknown;

let jsonParseImpl: JSONParseFn = JSON.parse as JSONParseFn;

/**
 * Test-only hook allowing unit tests to verify fail-closed behavior when a
 * runtime's `JSON.parse` reviver does not supply ES2025 `context.source`.
 */
export function _setJSONParseForTest(fn: JSONParseFn | null): void {
  jsonParseImpl = fn ?? (JSON.parse as JSONParseFn);
}

function parseStrictJSONObject(
  body: Uint8Array,
  allowed: Set<string>,
  label: string,
): Record<string, unknown> {
  let text: string;
  try {
    text = textDecoder.decode(body);
  } catch (err) {
    throw new WireError(
      `invalid UTF-8 in ${label} JSON: ${err instanceof Error ? err.message : String(err)}`,
    );
  }

  let parsed: unknown;
  try {
    const reviver = (key: string, value: unknown, context?: ReviverContext): unknown => {
      if (typeof value !== "number") {
        return value;
      }
      const isUint64 = UINT64_JSON_FIELDS.has(key);
      const isInt64 = INT64_JSON_FIELDS.has(key);
      const isUintSmall = UINT_SMALL_JSON_FIELDS.has(key);
      const isInt32 = INT32_JSON_FIELDS.has(key);
      if (!isUint64 && !isInt64 && !isUintSmall && !isInt32) {
        return value;
      }
      if (typeof context?.source !== "string") {
        throw new WireError(
          `JSON.parse reviver missing context.source for integer field "${key}" (refusing lossy float64 fallback)`,
        );
      }
      const src = context.source;
      if (isUint64) {
        if (!UNSIGNED_INT_RE.test(src)) {
          throw new WireError(`field "${key}" must be an unsigned integer (got ${src})`);
        }
        const bi = BigInt(src);
        if (bi < 0n || bi > MAX_UINT64) {
          throw new WireError(`field "${key}" out of uint64 range (${src})`);
        }
        return bi;
      }
      if (isInt64) {
        if (!SIGNED_INT_RE.test(src)) {
          throw new WireError(`field "${key}" must be a signed integer (got ${src})`);
        }
        const bi = BigInt(src);
        if (bi < MIN_INT64 || bi > MAX_INT64) {
          throw new WireError(`field "${key}" out of int64 range (${src})`);
        }
        return bi;
      }
      if (isUintSmall) {
        if (!UNSIGNED_INT_RE.test(src)) {
          throw new WireError(`field "${key}" must be an unsigned integer (got ${src})`);
        }
        return Number(src);
      }
      if (!SIGNED_INT_RE.test(src)) {
        throw new WireError(`field "${key}" must be a signed integer (got ${src})`);
      }
      return Number(src);
    };
    parsed = jsonParseImpl(text, reviver);
  } catch (err) {
    if (err instanceof WireError) throw err;
    throw new WireError(`invalid ${label} JSON: ${err instanceof Error ? err.message : String(err)}`);
  }

  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
    throw new WireError(`${label} JSON body must be an object`);
  }
  const obj = parsed as Record<string, unknown>;
  for (const key of Object.keys(obj)) {
    if (!allowed.has(key)) {
      throw new WireError(`unknown field "${key}" in ${label} record`);
    }
  }
  return obj;
}

/**
 * Serializes a flat wire record object to UTF-8 JSON bytes, writing `bigint`
 * values as lossless unquoted JSON integers while preserving exact key order.
 */
function encodeFlatJSONObject(
  entries: Array<[string, string | number | boolean | bigint | string[]]>,
): Uint8Array {
  const parts: string[] = [];
  for (const [key, val] of entries) {
    const encodedVal = typeof val === "bigint" ? val.toString(10) : JSON.stringify(val);
    parts.push(`${JSON.stringify(key)}:${encodedVal}`);
  }
  return textEncoder.encode(`{${parts.join(",")}}`);
}

function toUint64(v: Uint64Input, field: string): bigint {
  if (typeof v === "bigint") {
    if (v < 0n || v > MAX_UINT64) {
      throw new WireError(`field "${field}" out of uint64 range (${v.toString()})`);
    }
    return v;
  }
  if (typeof v !== "number" || !Number.isSafeInteger(v) || v < 0) {
    throw new WireError(
      `field "${field}" must be a non-negative safe integer or bigint (got ${String(v)})`,
    );
  }
  return BigInt(v);
}

function toInt64(v: Int64Input, field: string): bigint {
  if (typeof v === "bigint") {
    if (v < MIN_INT64 || v > MAX_INT64) {
      throw new WireError(`field "${field}" out of int64 range (${v.toString()})`);
    }
    return v;
  }
  if (typeof v !== "number" || !Number.isSafeInteger(v)) {
    throw new WireError(
      `field "${field}" must be a safe integer or bigint (got ${String(v)})`,
    );
  }
  return BigInt(v);
}

function checkUint(v: number, max: number, field: string): number {
  if (typeof v !== "number" || !Number.isInteger(v) || v < 0 || v > max) {
    throw new WireError(`field "${field}" must be an integer in [0, ${max}] (got ${String(v)})`);
  }
  return v;
}

function checkInt32(v: number, field: string): number {
  if (typeof v !== "number" || !Number.isInteger(v) || v < MIN_INT32 || v > MAX_INT32) {
    throw new WireError(`field "${field}" must be an int32 (got ${String(v)})`);
  }
  return v;
}

function asString(v: unknown, field: string, optional = false): string | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return "";
  }
  if (typeof v !== "string") {
    throw new WireError(`field "${field}" must be a string`);
  }
  return v;
}

function asUint(v: unknown, max: number, field: string, optional = false): number | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return 0;
  }
  if (typeof v !== "number" || !Number.isInteger(v) || v < 0 || v > max) {
    throw new WireError(`field "${field}" must be an integer in [0, ${max}]`);
  }
  return v;
}

function asInt32(v: unknown, field: string, optional = false): number | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return 0;
  }
  if (typeof v !== "number" || !Number.isInteger(v) || v < MIN_INT32 || v > MAX_INT32) {
    throw new WireError(`field "${field}" must be an int32`);
  }
  return v;
}

function asFloat(v: unknown, field: string, optional = false): number | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return 0;
  }
  if (typeof v !== "number" || !Number.isFinite(v)) {
    throw new WireError(`field "${field}" must be a finite number`);
  }
  return v;
}

function asUint64(v: unknown, field: string, optional = false): bigint | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return 0n;
  }
  if (typeof v !== "bigint" || v < 0n || v > MAX_UINT64) {
    throw new WireError(`field "${field}" must be a uint64`);
  }
  return v;
}

function asInt64(v: unknown, field: string, optional = false): bigint | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return 0n;
  }
  if (typeof v !== "bigint" || v < MIN_INT64 || v > MAX_INT64) {
    throw new WireError(`field "${field}" must be an int64`);
  }
  return v;
}

function asBoolean(v: unknown, field: string, optional = false): boolean | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return false;
  }
  if (typeof v !== "boolean") {
    throw new WireError(`field "${field}" must be a boolean`);
  }
  return v;
}

function asInputOps(v: unknown): string[] | undefined {
  if (v === undefined) return undefined;
  if (!Array.isArray(v)) {
    throw new WireError(`field "input" must be an array of strings`);
  }
  if (v.length > 16) {
    throw new WireError(`field "input" exceeds cap (${v.length})`);
  }
  const seen = new Set<string>();
  const out: string[] = [];
  for (const item of v) {
    if (typeof item !== "string" || !SCREEN_INPUT_OPS.has(item)) {
      throw new WireError(`unsupported screen input op "${String(item)}"`);
    }
    if (seen.has(item)) {
      throw new WireError(`duplicate screen input op "${item}"`);
    }
    seen.add(item);
    out.push(item);
  }
  return out.length > 0 ? out : undefined;
}

function validateHelloFields(msg: HelloMessage): void {
  if (msg.protocol !== WIRE_PROTOCOL) {
    throw new WireError(`unsupported screen protocol "${msg.protocol}" (want "${WIRE_PROTOCOL}")`);
  }
  if (!SCREEN_RIGHTS.has(msg.rights)) {
    throw new WireError(`invalid screen rights "${msg.rights}"`);
  }
  if (!SCREEN_CODECS.has(msg.codec)) {
    throw new WireError(`unsupported screen codec "${msg.codec}"`);
  }
  if (msg.fallback && (!SCREEN_FALLBACKS.has(msg.fallback) || msg.codec !== "mjpeg")) {
    throw new WireError(`unsupported screen fallback "${msg.fallback}" of codec "${msg.codec}"`);
  }
  if (!SCREEN_PLATFORMS.has(msg.platform)) {
    throw new WireError(`unsupported screen platform "${msg.platform}"`);
  }
  if (!SCREEN_DEVICE_KINDS.has(msg.device_kind)) {
    throw new WireError(`unsupported screen device_kind "${msg.device_kind}"`);
  }
  if (!Number.isInteger(msg.epoch) || msg.epoch < 1 || msg.epoch > MAX_UINT32) {
    throw new WireError(`screen hello epoch must be >= 1 (got ${String(msg.epoch)})`);
  }
  if (msg.input !== undefined) {
    asInputOps(msg.input);
  }
  const hasDevW = msg.device_width !== undefined && msg.device_width !== 0;
  const hasDevH = msg.device_height !== undefined && msg.device_height !== 0;
  if (hasDevW !== hasDevH) {
    throw new WireError("screen hello device dimensions must set both device_width and device_height or neither");
  }
}

export function decodeHelloBody(body: Uint8Array): HelloMessage {
  const obj = parseStrictJSONObject(body, HELLO_FIELDS, "hello");
  const out: HelloMessage = {
    protocol: asString(obj.protocol, "protocol")!,
    rights: asString(obj.rights, "rights")!,
    codec: asString(obj.codec, "codec")!,
    platform: asString(obj.platform, "platform")!,
    device_kind: asString(obj.device_kind, "device_kind")!,
    epoch: asUint(obj.epoch, MAX_UINT32, "epoch")!,
    width: asUint(obj.width, MAX_UINT32, "width")!,
    height: asUint(obj.height, MAX_UINT32, "height")!,
  };
  const deviceWidth = asUint(obj.device_width, MAX_UINT32, "device_width", true);
  if (deviceWidth !== undefined && deviceWidth !== 0) {
    out.device_width = deviceWidth;
  }
  const deviceHeight = asUint(obj.device_height, MAX_UINT32, "device_height", true);
  if (deviceHeight !== undefined && deviceHeight !== 0) {
    out.device_height = deviceHeight;
  }
  const fallback = asString(obj.fallback, "fallback", true);
  if (fallback) out.fallback = fallback;
  const input = asInputOps(obj.input);
  if (input !== undefined) {
    out.input = input;
  }
  const devName = asString(obj.device_name, "device_name", true);
  if (devName !== undefined && devName !== "") {
    out.device_name = devName;
  }
  const initCredits = asUint(obj.initial_credits, MAX_UINT32, "initial_credits", true);
  if (initCredits !== undefined && initCredits !== 0) {
    out.initial_credits = initCredits;
  }
  const gen = asStreamGen(obj.stream_gen);
  if (gen !== undefined) out.stream_gen = gen;
  validateHelloFields(out);
  return out;
}

export function encodeHelloRecord(msg: HelloMessage): Uint8Array {
  validateHelloFields(msg);
  const entries: Array<[string, string | number | boolean | bigint | string[]]> = [
    ["protocol", msg.protocol],
    ["rights", msg.rights],
    ["codec", msg.codec],
  ];
  if (msg.fallback) entries.push(["fallback", msg.fallback]);
  entries.push(["platform", msg.platform], ["device_kind", msg.device_kind]);
  if (msg.input && msg.input.length > 0) {
    entries.push(["input", msg.input]);
  }
  entries.push(
    ["epoch", checkUint(msg.epoch, MAX_UINT32, "epoch")],
    ["width", checkUint(msg.width, MAX_UINT32, "width")],
    ["height", checkUint(msg.height, MAX_UINT32, "height")],
  );
  if (msg.device_width) {
    entries.push(["device_width", checkUint(msg.device_width, MAX_UINT32, "device_width")]);
  }
  if (msg.device_height) {
    entries.push(["device_height", checkUint(msg.device_height, MAX_UINT32, "device_height")]);
  }
  if (msg.device_name) {
    entries.push(["device_name", msg.device_name]);
  }
  if (msg.initial_credits) {
    entries.push(["initial_credits", checkUint(msg.initial_credits, MAX_UINT32, "initial_credits")]);
  }
  if (msg.stream_gen) entries.push(["stream_gen", checkStreamGen(msg.stream_gen)]);
  return encodeRawRecord(RecordType.Hello, encodeFlatJSONObject(entries));
}

export function decodeVideoBody(body: Uint8Array): VideoFrame {
  if (body.byteLength < VIDEO_HEADER_BYTES) {
    throw new WireError(`short video record body (${body.byteLength} bytes)`);
  }
  const dv = new DataView(body.buffer, body.byteOffset, body.byteLength);
  const epoch = dv.getUint32(0, false);
  if (epoch < 1) {
    throw new WireError(`video record epoch must be >= 1`);
  }
  return {
    epoch,
    seq: dv.getBigUint64(4, false),
    ptsUs: dv.getBigUint64(12, false),
    flags: dv.getUint8(20),
    captureAgeMs: dv.getUint32(21, false),
    annexb: body.subarray(VIDEO_HEADER_BYTES),
  };
}

export function encodeVideoRecord(frame: VideoFrame): Uint8Array {
  if (!Number.isInteger(frame.epoch) || frame.epoch < 1 || frame.epoch > MAX_UINT32) {
    throw new WireError(`video record epoch must be >= 1 (got ${String(frame.epoch)})`);
  }
  const body = new Uint8Array(VIDEO_HEADER_BYTES + frame.annexb.byteLength);
  const dv = new DataView(body.buffer, body.byteOffset, body.byteLength);
  dv.setUint32(0, checkUint(frame.epoch, MAX_UINT32, "epoch"), false);
  dv.setBigUint64(4, toUint64(frame.seq, "seq"), false);
  dv.setBigUint64(12, toUint64(frame.ptsUs, "ptsUs"), false);
  dv.setUint8(20, checkUint(frame.flags, MAX_UINT8, "flags"));
  dv.setUint32(21, checkUint(frame.captureAgeMs, MAX_UINT32, "captureAgeMs"), false);
  body.set(frame.annexb, VIDEO_HEADER_BYTES);
  return encodeRawRecord(RecordType.Video, body);
}

export function decodeInputBody(body: Uint8Array): InputMessage {
  const obj = parseStrictJSONObject(body, INPUT_FIELDS, "input");
  const out: InputMessage = {
    id: asUint64(obj.id, "id")!,
    epoch: asUint(obj.epoch, MAX_UINT32, "epoch")!,
    op: asString(obj.op, "op")!,
  };
  const scrcpyOpcode = asUint(obj.scrcpy_opcode, MAX_UINT8, "scrcpy_opcode", true);
  if (scrcpyOpcode !== undefined) out.scrcpy_opcode = scrcpyOpcode;
  const action = asString(obj.action, "action", true);
  if (action) out.action = action;
  const pointerID = asInt64(obj.pointer_id, "pointer_id", true);
  if (pointerID !== undefined && pointerID !== 0n) out.pointer_id = pointerID;
  const x = asInt32(obj.x, "x", true);
  if (x) out.x = x;
  const y = asInt32(obj.y, "y", true);
  if (y) out.y = y;
  const width = asUint(obj.width, MAX_UINT16, "width", true);
  if (width) out.width = width;
  const height = asUint(obj.height, MAX_UINT16, "height", true);
  if (height) out.height = height;
  const pressure = asFloat(obj.pressure, "pressure", true);
  if (pressure) out.pressure = pressure;
  const actionButton = asInt32(obj.action_button, "action_button", true);
  if (actionButton) out.action_button = actionButton;
  const buttons = asInt32(obj.buttons, "buttons", true);
  if (buttons) out.buttons = buttons;
  const keycode = asInt32(obj.keycode, "keycode", true);
  if (keycode) out.keycode = keycode;
  const repeat = asInt32(obj.repeat, "repeat", true);
  if (repeat) out.repeat = repeat;
  const metaState = asInt32(obj.meta_state, "meta_state", true);
  if (metaState) out.meta_state = metaState;
  const text = asString(obj.text, "text", true);
  if (text) out.text = text;
  const hScroll = asFloat(obj.h_scroll, "h_scroll", true);
  if (hScroll) out.h_scroll = hScroll;
  const vScroll = asFloat(obj.v_scroll, "v_scroll", true);
  if (vScroll) out.v_scroll = vScroll;
  const creditSeq = asUint64(obj.credit_seq, "credit_seq", true);
  if (creditSeq !== undefined && creditSeq !== 0n) out.credit_seq = creditSeq;
  const gen = asStreamGen(obj.stream_gen);
  if (gen !== undefined) out.stream_gen = gen;
  return out;
}

export function encodeInputRecord(msg: InputMessageInput): Uint8Array {
  const entries: Array<[string, string | number | boolean | bigint]> = [
    ["id", toUint64(msg.id, "id")],
    ["epoch", checkUint(msg.epoch, MAX_UINT32, "epoch")],
    ["op", msg.op],
  ];
  if (msg.scrcpy_opcode !== undefined) {
    entries.push(["scrcpy_opcode", checkUint(msg.scrcpy_opcode, MAX_UINT8, "scrcpy_opcode")]);
  }
  if (msg.action) entries.push(["action", msg.action]);
  if (msg.pointer_id !== undefined) {
    const pid = toInt64(msg.pointer_id, "pointer_id");
    if (pid !== 0n) entries.push(["pointer_id", pid]);
  }
  if (msg.x) entries.push(["x", checkInt32(msg.x, "x")]);
  if (msg.y) entries.push(["y", checkInt32(msg.y, "y")]);
  if (msg.width) entries.push(["width", checkUint(msg.width, MAX_UINT16, "width")]);
  if (msg.height) entries.push(["height", checkUint(msg.height, MAX_UINT16, "height")]);
  if (msg.pressure) entries.push(["pressure", msg.pressure]);
  if (msg.action_button) entries.push(["action_button", checkInt32(msg.action_button, "action_button")]);
  if (msg.buttons) entries.push(["buttons", checkInt32(msg.buttons, "buttons")]);
  if (msg.keycode) entries.push(["keycode", checkInt32(msg.keycode, "keycode")]);
  if (msg.repeat) entries.push(["repeat", checkInt32(msg.repeat, "repeat")]);
  if (msg.meta_state) entries.push(["meta_state", checkInt32(msg.meta_state, "meta_state")]);
  if (msg.text) entries.push(["text", msg.text]);
  if (msg.h_scroll) entries.push(["h_scroll", msg.h_scroll]);
  if (msg.v_scroll) entries.push(["v_scroll", msg.v_scroll]);
  if (msg.credit_seq !== undefined) {
    const cs = toUint64(msg.credit_seq, "credit_seq");
    if (cs !== 0n) entries.push(["credit_seq", cs]);
  }
  if (msg.stream_gen) entries.push(["stream_gen", checkStreamGen(msg.stream_gen)]);
  return encodeRawRecord(RecordType.Input, encodeFlatJSONObject(entries));
}

export function decodeAckBody(body: Uint8Array): AckMessage {
  const obj = parseStrictJSONObject(body, ACK_FIELDS, "ack");
  const out: AckMessage = {
    ok: asBoolean(obj.ok, "ok")!,
  };
  const id = asUint64(obj.id, "id", true);
  if (id !== undefined && id !== 0n) out.id = id;
  const seq = asUint64(obj.seq, "seq", true);
  if (seq !== undefined && seq !== 0n) out.seq = seq;
  const code = asString(obj.code, "code", true);
  if (code) out.code = code;
  const message = asString(obj.message, "message", true);
  if (message) out.message = message;
  const coalesced = asBoolean(obj.coalesced, "coalesced", true);
  if (coalesced) out.coalesced = coalesced;
  const echoNonce = asUint64(obj.echo_nonce, "echo_nonce", true);
  if (echoNonce !== undefined && echoNonce !== 0n) out.echo_nonce = echoNonce;
  const gen = asStreamGen(obj.stream_gen);
  if (gen !== undefined) out.stream_gen = gen;
  const interrupted = asBoolean(obj.interrupted, "interrupted", true);
  if (interrupted) out.interrupted = true;
  return out;
}

export function encodeAckRecord(msg: AckMessageInput): Uint8Array {
  const entries: Array<[string, string | number | boolean | bigint]> = [];
  if (msg.id !== undefined) {
    const id = toUint64(msg.id, "id");
    if (id !== 0n) entries.push(["id", id]);
  }
  if (msg.seq !== undefined) {
    const seq = toUint64(msg.seq, "seq");
    if (seq !== 0n) entries.push(["seq", seq]);
  }
  entries.push(["ok", Boolean(msg.ok)]);
  if (msg.code) entries.push(["code", msg.code]);
  if (msg.message) entries.push(["message", msg.message]);
  if (msg.coalesced) entries.push(["coalesced", true]);
  if (msg.echo_nonce !== undefined) {
    const nonce = toUint64(msg.echo_nonce, "echo_nonce");
    if (nonce !== 0n) entries.push(["echo_nonce", nonce]);
  }
  if (msg.stream_gen) entries.push(["stream_gen", checkStreamGen(msg.stream_gen)]);
  if (msg.interrupted) entries.push(["interrupted", true]);
  return encodeRawRecord(RecordType.Ack, encodeFlatJSONObject(entries));
}

export function decodeControlBody(body: Uint8Array): ControlMessage {
  const obj = parseStrictJSONObject(body, CONTROL_FIELDS, "control");
  const out: ControlMessage = {
    op: asString(obj.op, "op")!,
  };
  const fresh = asBoolean(obj.fresh, "fresh", true);
  if (fresh) out.fresh = fresh;
  const seq = asUint64(obj.seq, "seq", true);
  if (seq !== undefined && seq !== 0n) out.seq = seq;
  const nonce = asUint64(obj.nonce, "nonce", true);
  if (nonce !== undefined && nonce !== 0n) out.nonce = nonce;
  const rttMs = asUint(obj.rtt_ms, MAX_UINT32, "rtt_ms", true);
  if (rttMs) out.rtt_ms = rttMs;
  const gen = asStreamGen(obj.stream_gen);
  if (gen !== undefined) out.stream_gen = gen;
  return out;
}

export function encodeControlRecord(msg: ControlMessageInput): Uint8Array {
  const entries: Array<[string, string | number | boolean | bigint]> = [["op", msg.op]];
  if (msg.fresh) entries.push(["fresh", true]);
  if (msg.seq !== undefined) {
    const seq = toUint64(msg.seq, "seq");
    if (seq !== 0n) entries.push(["seq", seq]);
  }
  if (msg.nonce !== undefined) {
    const nonce = toUint64(msg.nonce, "nonce");
    if (nonce !== 0n) entries.push(["nonce", nonce]);
  }
  if (msg.rtt_ms) entries.push(["rtt_ms", checkUint(msg.rtt_ms, MAX_UINT32, "rtt_ms")]);
  if (msg.stream_gen) entries.push(["stream_gen", checkStreamGen(msg.stream_gen)]);
  return encodeRawRecord(RecordType.Control, encodeFlatJSONObject(entries));
}

export function decodeEndBody(body: Uint8Array): EndMessage {
  const obj = parseStrictJSONObject(body, END_FIELDS, "end");
  const out: EndMessage = {
    code: asString(obj.code, "code")!,
  };
  const message = asString(obj.message, "message", true);
  if (message) out.message = message;
  return out;
}

export function encodeEndRecord(msg: EndMessage): Uint8Array {
  const entries: Array<[string, string | number | boolean | bigint]> = [["code", msg.code]];
  if (msg.message) entries.push(["message", msg.message]);
  return encodeRawRecord(RecordType.End, encodeFlatJSONObject(entries));
}

export function decodeStatusBody(body: Uint8Array): StatusMessage {
  const obj = parseStrictJSONObject(body, STATUS_FIELDS, "status");
  const state = asString(obj.state, "state")!;
  if (!STATUS_STATES.has(state)) {
    throw new WireError(`unknown status state "${state}"`);
  }
  const out: StatusMessage = { state };
  const bootPhase = asString(obj.boot_phase, "boot_phase", true);
  if (bootPhase !== undefined && bootPhase !== "") {
    if (state !== StatusState.Booting || !BOOT_PHASES.has(bootPhase)) {
      throw new WireError(`invalid status boot_phase "${bootPhase}" for state "${state}"`);
    }
    out.boot_phase = bootPhase;
  }
  const path = asString(obj.path, "path", true);
  if (path !== undefined && !STATUS_PATHS.has(path)) {
    throw new WireError(`unknown status path "${path}"`);
  }
  if (path) out.path = path;
  const rttMs = asUint(obj.rtt_ms, MAX_UINT32, "rtt_ms", true);
  if (rttMs) out.rtt_ms = rttMs;
  const reason = asString(obj.reason, "reason", true);
  if (reason !== undefined && !STATUS_REASONS.has(reason)) {
    throw new WireError(`unknown status reason "${reason}"`);
  }
  if (reason) out.reason = reason;
  return out;
}

export function encodeStatusRecord(msg: StatusMessage): Uint8Array {
  if (!STATUS_STATES.has(msg.state)) throw new WireError(`unknown status state "${msg.state}"`);
  const entries: Array<[string, string | number | boolean | bigint]> = [["state", msg.state]];
  if (msg.boot_phase) {
    if (msg.state !== StatusState.Booting || !BOOT_PHASES.has(msg.boot_phase)) {
      throw new WireError(`invalid status boot_phase "${msg.boot_phase}" for state "${msg.state}"`);
    }
    entries.push(["boot_phase", msg.boot_phase]);
  }
  if (msg.path) {
    if (!STATUS_PATHS.has(msg.path)) throw new WireError(`unknown status path "${msg.path}"`);
    entries.push(["path", msg.path]);
  }
  if (msg.rtt_ms) entries.push(["rtt_ms", checkUint(msg.rtt_ms, MAX_UINT32, "rtt_ms")]);
  if (msg.reason) {
    if (!STATUS_REASONS.has(msg.reason)) throw new WireError(`unknown status reason "${msg.reason}"`);
    entries.push(["reason", msg.reason]);
  }
  return encodeRawRecord(RecordType.Status, encodeFlatJSONObject(entries));
}

export function decodeRecord(raw: RawRecord): DecodedRecord {
  switch (raw.type) {
    case RecordType.Hello:
      return { kind: "hello", type: RecordType.Hello, value: decodeHelloBody(raw.body) };
    case RecordType.Video:
      return { kind: "video", type: RecordType.Video, value: decodeVideoBody(raw.body) };
    case RecordType.Input:
      return { kind: "input", type: RecordType.Input, value: decodeInputBody(raw.body) };
    case RecordType.Ack:
      return { kind: "ack", type: RecordType.Ack, value: decodeAckBody(raw.body) };
    case RecordType.Control:
      return { kind: "control", type: RecordType.Control, value: decodeControlBody(raw.body) };
    case RecordType.End:
      return { kind: "end", type: RecordType.End, value: decodeEndBody(raw.body) };
    case RecordType.Status:
      return { kind: "status", type: RecordType.Status, value: decodeStatusBody(raw.body) };
    default:
      throw new WireError(
        `unsupported screen wire record type 0x${raw.type.toString(16).padStart(2, "0")}`,
      );
  }
}

/**
 * Splits leading H.264 Annex-B parameter-set NAL units (SPS = 7, PPS = 8) from
 * slice NAL units (IDR = 5, etc.). Handles both 3-byte (00 00 01) and 4-byte
 * (00 00 00 01) start codes.
 */
export function splitAnnexBParameterSets(annexb: Uint8Array): {
  config: Uint8Array | null;
  slices: Uint8Array;
} {
  const starts: Array<{ pos: number; scLen: number }> = [];
  for (let i = 0; i < annexb.byteLength - 3; i++) {
    if (
      annexb[i] === 0 &&
      annexb[i + 1] === 0 &&
      annexb[i + 2] === 0 &&
      annexb[i + 3] === 1
    ) {
      starts.push({ pos: i, scLen: 4 });
      i += 3;
    } else if (annexb[i] === 0 && annexb[i + 1] === 0 && annexb[i + 2] === 1) {
      starts.push({ pos: i, scLen: 3 });
      i += 2;
    }
  }
  if (starts.length === 0) {
    return { config: null, slices: annexb };
  }

  let sliceStart = annexb.byteLength;
  let hasParamSet = false;
  for (let idx = 0; idx < starts.length; idx++) {
    const s = starts[idx]!;
    const hdrIdx = s.pos + s.scLen;
    if (hdrIdx >= annexb.byteLength) {
      break;
    }
    const nalType = annexb[hdrIdx]! & 0x1f;
    if (nalType === 7 || nalType === 8) {
      hasParamSet = true;
    } else {
      sliceStart = s.pos;
      break;
    }
  }

  if (!hasParamSet) {
    return { config: null, slices: annexb };
  }
  return {
    config: annexb.subarray(0, sliceStart),
    slices: annexb.subarray(sliceStart),
  };
}

export function bytesEqual(a: Uint8Array | null, b: Uint8Array | null): boolean {
  if (a === b) return true;
  if (!a || !b || a.byteLength !== b.byteLength) return false;
  for (let i = 0; i < a.byteLength; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

/** A consumed watermark is reported every this many frames (spec §12)... */
export const CONSUMED_ACK_FRAMES = 2;
/** ...or within this long of the oldest unreported frame. */
export const CONSUMED_ACK_DELAY_MS = 40;

/**
 * The page's consumed watermark (spec §12): the highest video seq it
 * presented or dropped, reported as RecordAck{seq} every 2 frames or within
 * 40 ms. It travels only over the loopback WebSocket and screen.sock; the
 * Caller proxy's one path-paced issuer turns it into WAN credit.
 */
export class ConsumedWatermark {
  #consumed = 0n;
  #reported = 0n;
  #count = 0;
  #pendingAt = 0;
  #now: () => number;

  constructor(now: () => number = () => Date.now()) {
    this.#now = now;
  }

  /** The highest seq consumed so far. */
  get consumed(): bigint {
    return this.#consumed;
  }

  /** Records seq as consumed; returns the watermark to report, if due. */
  consume(seq: bigint): bigint | null {
    if (seq <= this.#consumed) return null;
    this.#consumed = seq;
    if (this.#count === 0) this.#pendingAt = this.#now();
    this.#count++;
    if (this.#count < CONSUMED_ACK_FRAMES) return null;
    return this.#take();
  }

  /** The watermark to report once an unreported frame waited CONSUMED_ACK_DELAY_MS. */
  due(): bigint | null {
    if (this.#count === 0 || this.#now() - this.#pendingAt < CONSUMED_ACK_DELAY_MS) return null;
    return this.#take();
  }

  /** The watermark to piggyback on an input record (0n before any frame). */
  takePiggyback(): bigint {
    if (this.#consumed > this.#reported) {
      this.#reported = this.#consumed;
      this.#count = 0;
    }
    return this.#consumed;
  }

  #take(): bigint | null {
    this.#count = 0;
    if (this.#consumed <= this.#reported) return null;
    this.#reported = this.#consumed;
    return this.#consumed;
  }
}

/**
 * Caller-side credit pacer enforcing <= 4 standalone credit messages/second
 * while allowing immediate zero-cost piggybacking on input messages.
 * Preserves lossless `bigint` uint64 sequence numbers.
 */
export class CreditPacer {
  #receivedSeq = 0n;
  #lastSentSeq = 0n;
  #lastStandaloneMs = -Infinity;
  #now: () => number;

  constructor(now: () => number = () => Date.now()) {
    this.#now = now;
  }

  noteReceived(seq: bigint): void {
    if (seq > this.#receivedSeq) {
      this.#receivedSeq = seq;
    }
  }

  takePiggyback(): bigint {
    if (this.#receivedSeq > this.#lastSentSeq) {
      this.#lastSentSeq = this.#receivedSeq;
    }
    return this.#receivedSeq;
  }

  takeStandalone(): bigint | null {
    if (this.#receivedSeq <= this.#lastSentSeq) {
      return null;
    }
    const now = this.#now();
    if (now - this.#lastStandaloneMs < STANDALONE_CREDIT_INTERVAL_MS) {
      return null;
    }
    this.#lastSentSeq = this.#receivedSeq;
    this.#lastStandaloneMs = now;
    return this.#receivedSeq;
  }
}
