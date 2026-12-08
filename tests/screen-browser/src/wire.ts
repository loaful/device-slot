/**
 * Pure TypeScript codec for the `device-slot-screen/1` wire protocol.
 *
 * Works identically in Node.js and browsers (no Node built-ins).
 * Mirrors `internal/screen/wire.go` and `docs/screen-wire.md`.
 */

export const WIRE_PROTOCOL = "device-slot-screen/1" as const;

export const RecordType = {
  Hello: 0x01,
  Video: 0x02,
  Input: 0x03,
  Ack: 0x04,
  Control: 0x05,
  End: 0x06,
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

export interface HelloMessage {
  protocol: string;
  rights: ScreenRights | string;
  codec: string;
  epoch: number;
  width: number;
  height: number;
  device_name?: string;
  initial_credits?: number;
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
  id: number;
  epoch: number;
  op: string;
  scrcpy_opcode?: number;
  action?: string;
  pointer_id?: number;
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
  credit_seq?: number;
}

export interface AckMessage {
  id?: number;
  seq?: number;
  ok: boolean;
  code?: string;
  message?: string;
  coalesced?: boolean;
  echo_nonce?: number;
}

export interface ControlMessage {
  op: "stream" | "shot" | "credit" | "echo" | string;
  fresh?: boolean;
  seq?: number;
  nonce?: number;
  rtt_ms?: number;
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
  | { kind: "end"; type: typeof RecordType.End; value: EndMessage };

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
  "epoch",
  "width",
  "height",
  "device_name",
  "initial_credits",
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
]);

const ACK_FIELDS = new Set([
  "id",
  "seq",
  "ok",
  "code",
  "message",
  "coalesced",
  "echo_nonce",
]);

const CONTROL_FIELDS = new Set(["op", "fresh", "seq", "nonce", "rtt_ms"]);

const END_FIELDS = new Set(["code", "message"]);

function parseStrictJSONObject(body: Uint8Array, allowed: Set<string>, label: string): Record<string, unknown> {
  let parsed: unknown;
  try {
    parsed = JSON.parse(textDecoder.decode(body));
  } catch (err) {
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

function asNumber(v: unknown, field: string, optional = false): number | undefined {
  if (v === undefined) {
    if (optional) return undefined;
    return 0;
  }
  if (typeof v !== "number" || !Number.isFinite(v)) {
    throw new WireError(`field "${field}" must be a finite number`);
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

export function decodeHelloBody(body: Uint8Array): HelloMessage {
  const obj = parseStrictJSONObject(body, HELLO_FIELDS, "hello");
  const out: HelloMessage = {
    protocol: asString(obj.protocol, "protocol")!,
    rights: asString(obj.rights, "rights")!,
    codec: asString(obj.codec, "codec")!,
    epoch: asNumber(obj.epoch, "epoch")!,
    width: asNumber(obj.width, "width")!,
    height: asNumber(obj.height, "height")!,
  };
  const devName = asString(obj.device_name, "device_name", true);
  if (devName !== undefined && devName !== "") {
    out.device_name = devName;
  }
  const initCredits = asNumber(obj.initial_credits, "initial_credits", true);
  if (initCredits !== undefined && initCredits !== 0) {
    out.initial_credits = initCredits;
  }
  return out;
}

export function encodeHelloRecord(msg: HelloMessage): Uint8Array {
  const wire: Record<string, unknown> = {
    protocol: msg.protocol,
    rights: msg.rights,
    codec: msg.codec,
    epoch: msg.epoch,
    width: msg.width,
    height: msg.height,
  };
  if (msg.device_name) {
    wire.device_name = msg.device_name;
  }
  if (msg.initial_credits) {
    wire.initial_credits = msg.initial_credits;
  }
  return encodeRawRecord(RecordType.Hello, textEncoder.encode(JSON.stringify(wire)));
}

export function decodeVideoBody(body: Uint8Array): VideoFrame {
  if (body.byteLength < VIDEO_HEADER_BYTES) {
    throw new WireError(`short video record body (${body.byteLength} bytes)`);
  }
  const dv = new DataView(body.buffer, body.byteOffset, body.byteLength);
  return {
    epoch: dv.getUint32(0, false),
    seq: dv.getBigUint64(4, false),
    ptsUs: dv.getBigUint64(12, false),
    flags: dv.getUint8(20),
    captureAgeMs: dv.getUint32(21, false),
    annexb: body.subarray(VIDEO_HEADER_BYTES),
  };
}

export function encodeVideoRecord(frame: VideoFrame): Uint8Array {
  const body = new Uint8Array(VIDEO_HEADER_BYTES + frame.annexb.byteLength);
  const dv = new DataView(body.buffer, body.byteOffset, body.byteLength);
  dv.setUint32(0, frame.epoch >>> 0, false);
  dv.setBigUint64(4, frame.seq, false);
  dv.setBigUint64(12, frame.ptsUs, false);
  dv.setUint8(20, frame.flags & 0xff);
  dv.setUint32(21, frame.captureAgeMs >>> 0, false);
  body.set(frame.annexb, VIDEO_HEADER_BYTES);
  return encodeRawRecord(RecordType.Video, body);
}

export function decodeInputBody(body: Uint8Array): InputMessage {
  const obj = parseStrictJSONObject(body, INPUT_FIELDS, "input");
  const out: InputMessage = {
    id: asNumber(obj.id, "id")!,
    epoch: asNumber(obj.epoch, "epoch")!,
    op: asString(obj.op, "op")!,
  };
  const scrcpyOpcode = asNumber(obj.scrcpy_opcode, "scrcpy_opcode", true);
  if (scrcpyOpcode !== undefined) out.scrcpy_opcode = scrcpyOpcode;
  const action = asString(obj.action, "action", true);
  if (action) out.action = action;
  const pointerID = asNumber(obj.pointer_id, "pointer_id", true);
  if (pointerID) out.pointer_id = pointerID;
  const x = asNumber(obj.x, "x", true);
  if (x) out.x = x;
  const y = asNumber(obj.y, "y", true);
  if (y) out.y = y;
  const width = asNumber(obj.width, "width", true);
  if (width) out.width = width;
  const height = asNumber(obj.height, "height", true);
  if (height) out.height = height;
  const pressure = asNumber(obj.pressure, "pressure", true);
  if (pressure) out.pressure = pressure;
  const actionButton = asNumber(obj.action_button, "action_button", true);
  if (actionButton) out.action_button = actionButton;
  const buttons = asNumber(obj.buttons, "buttons", true);
  if (buttons) out.buttons = buttons;
  const keycode = asNumber(obj.keycode, "keycode", true);
  if (keycode) out.keycode = keycode;
  const repeat = asNumber(obj.repeat, "repeat", true);
  if (repeat) out.repeat = repeat;
  const metaState = asNumber(obj.meta_state, "meta_state", true);
  if (metaState) out.meta_state = metaState;
  const text = asString(obj.text, "text", true);
  if (text) out.text = text;
  const hScroll = asNumber(obj.h_scroll, "h_scroll", true);
  if (hScroll) out.h_scroll = hScroll;
  const vScroll = asNumber(obj.v_scroll, "v_scroll", true);
  if (vScroll) out.v_scroll = vScroll;
  const creditSeq = asNumber(obj.credit_seq, "credit_seq", true);
  if (creditSeq) out.credit_seq = creditSeq;
  return out;
}

export function encodeInputRecord(msg: InputMessage): Uint8Array {
  const wire: Record<string, unknown> = {
    id: msg.id,
    epoch: msg.epoch,
    op: msg.op,
  };
  if (msg.scrcpy_opcode !== undefined) wire.scrcpy_opcode = msg.scrcpy_opcode;
  if (msg.action) wire.action = msg.action;
  if (msg.pointer_id) wire.pointer_id = msg.pointer_id;
  if (msg.x) wire.x = msg.x;
  if (msg.y) wire.y = msg.y;
  if (msg.width) wire.width = msg.width;
  if (msg.height) wire.height = msg.height;
  if (msg.pressure) wire.pressure = msg.pressure;
  if (msg.action_button) wire.action_button = msg.action_button;
  if (msg.buttons) wire.buttons = msg.buttons;
  if (msg.keycode) wire.keycode = msg.keycode;
  if (msg.repeat) wire.repeat = msg.repeat;
  if (msg.meta_state) wire.meta_state = msg.meta_state;
  if (msg.text) wire.text = msg.text;
  if (msg.h_scroll) wire.h_scroll = msg.h_scroll;
  if (msg.v_scroll) wire.v_scroll = msg.v_scroll;
  if (msg.credit_seq) wire.credit_seq = msg.credit_seq;
  return encodeRawRecord(RecordType.Input, textEncoder.encode(JSON.stringify(wire)));
}

export function decodeAckBody(body: Uint8Array): AckMessage {
  const obj = parseStrictJSONObject(body, ACK_FIELDS, "ack");
  const out: AckMessage = {
    ok: asBoolean(obj.ok, "ok")!,
  };
  const id = asNumber(obj.id, "id", true);
  if (id) out.id = id;
  const seq = asNumber(obj.seq, "seq", true);
  if (seq) out.seq = seq;
  const code = asString(obj.code, "code", true);
  if (code) out.code = code;
  const message = asString(obj.message, "message", true);
  if (message) out.message = message;
  const coalesced = asBoolean(obj.coalesced, "coalesced", true);
  if (coalesced) out.coalesced = coalesced;
  const echoNonce = asNumber(obj.echo_nonce, "echo_nonce", true);
  if (echoNonce) out.echo_nonce = echoNonce;
  return out;
}

export function encodeAckRecord(msg: AckMessage): Uint8Array {
  const wire: Record<string, unknown> = {};
  if (msg.id) wire.id = msg.id;
  if (msg.seq) wire.seq = msg.seq;
  wire.ok = Boolean(msg.ok);
  if (msg.code) wire.code = msg.code;
  if (msg.message) wire.message = msg.message;
  if (msg.coalesced) wire.coalesced = true;
  if (msg.echo_nonce) wire.echo_nonce = msg.echo_nonce;
  return encodeRawRecord(RecordType.Ack, textEncoder.encode(JSON.stringify(wire)));
}

export function decodeControlBody(body: Uint8Array): ControlMessage {
  const obj = parseStrictJSONObject(body, CONTROL_FIELDS, "control");
  const out: ControlMessage = {
    op: asString(obj.op, "op")!,
  };
  const fresh = asBoolean(obj.fresh, "fresh", true);
  if (fresh) out.fresh = fresh;
  const seq = asNumber(obj.seq, "seq", true);
  if (seq) out.seq = seq;
  const nonce = asNumber(obj.nonce, "nonce", true);
  if (nonce) out.nonce = nonce;
  const rttMs = asNumber(obj.rtt_ms, "rtt_ms", true);
  if (rttMs) out.rtt_ms = rttMs;
  return out;
}

export function encodeControlRecord(msg: ControlMessage): Uint8Array {
  const wire: Record<string, unknown> = {
    op: msg.op,
  };
  if (msg.fresh) wire.fresh = true;
  if (msg.seq) wire.seq = msg.seq;
  if (msg.nonce) wire.nonce = msg.nonce;
  if (msg.rtt_ms) wire.rtt_ms = msg.rtt_ms;
  return encodeRawRecord(RecordType.Control, textEncoder.encode(JSON.stringify(wire)));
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
  const wire: Record<string, unknown> = {
    code: msg.code,
  };
  if (msg.message) wire.message = msg.message;
  return encodeRawRecord(RecordType.End, textEncoder.encode(JSON.stringify(wire)));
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

/**
 * Caller-side credit pacer enforcing <= 4 standalone credit messages/second
 * while allowing immediate zero-cost piggybacking on input messages.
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

  takePiggyback(): number {
    if (this.#receivedSeq > this.#lastSentSeq) {
      this.#lastSentSeq = this.#receivedSeq;
    }
    return Number(this.#receivedSeq);
  }

  takeStandalone(): number | null {
    if (this.#receivedSeq <= this.#lastSentSeq) {
      return null;
    }
    const now = this.#now();
    if (now - this.#lastStandaloneMs < STANDALONE_CREDIT_INTERVAL_MS) {
      return null;
    }
    this.#lastSentSeq = this.#receivedSeq;
    this.#lastStandaloneMs = now;
    return Number(this.#receivedSeq);
  }
}
