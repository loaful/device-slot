import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import {
  ConsumedWatermark,
  CreditPacer,
  FlagVideoConfig,
  FlagVideoKeyFrame,
  FlagVideoSnapshot,
  MAX_CONTROL_RECORD_BODY,
  MAX_WIRE_RECORD_BYTES,
  RecordFrameReader,
  RecordType,
  VIDEO_HEADER_BYTES,
  WIRE_PROTOCOL,
  WireError,
  _setJSONParseForTest,
  decodeAckBody,
  decodeControlBody,
  decodeRawRecord,
  decodeRecord,
  encodeAckRecord,
  encodeControlRecord,
  encodeEndRecord,
  encodeHelloRecord,
  encodeInputRecord,
  encodeStatusRecord,
  encodeVideoRecord,
  isValidStreamGen,
  splitAnnexBParameterSets,
  type AckMessage,
  type ControlMessage,
  type EndMessage,
  type HelloMessage,
  type InputMessage,
  type StatusMessage,
} from "../src/wire.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
// dist/test/wire_conformance.test.js -> repo root -> internal/screen/testdata/wire_vectors.json
const VECTORS_PATH = path.resolve(
  __dirname,
  "..",
  "..",
  "..",
  "..",
  "internal",
  "screen",
  "testdata",
  "wire_vectors.json",
);

interface ValidVector {
  name: string;
  record_type: number;
  kind: "hello" | "video" | "input" | "ack" | "control" | "end" | "status";
  wire_hex: string;
  payload?: Record<string, unknown>;
  video?: {
    epoch: number;
    seq: string;
    pts_us: string;
    flags: number;
    capture_age_ms: number;
    annexb_hex: string;
  };
}

interface InvalidVector {
  name: string;
  stage: "frame" | "body";
  kind?: string;
  wire_hex: string;
  reason: string;
}

interface VectorFile {
  protocol: string;
  constants: {
    video_header_bytes: number;
    max_wire_record_bytes: number;
    max_control_record_body: number;
    flags: Record<string, number>;
    record_types: Record<string, number>;
  };
  valid_records: ValidVector[];
  invalid_records: InvalidVector[];
}

function hexToBytes(hex: string): Uint8Array {
  return Uint8Array.from(Buffer.from(hex, "hex"));
}

function bytesToHex(bytes: Uint8Array): string {
  return Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength).toString("hex");
}

const BIGINT_PAYLOAD_FIELDS = new Set([
  "id",
  "seq",
  "credit_seq",
  "nonce",
  "echo_nonce",
  "pointer_id",
]);

function loadVectors(): VectorFile {
  const raw = fs.readFileSync(VECTORS_PATH, "utf8");
  return JSON.parse(raw, (key, value, ctx?: { source?: string }) => {
    if (typeof value === "number" && BIGINT_PAYLOAD_FIELDS.has(key) && ctx?.source) {
      return BigInt(ctx.source);
    }
    return value;
  }) as VectorFile;
}

const vectors = loadVectors();

test("wire constants match shared conformance vector file", () => {
  assert.equal(vectors.protocol, WIRE_PROTOCOL);
  assert.equal(vectors.constants.video_header_bytes, VIDEO_HEADER_BYTES);
  assert.equal(vectors.constants.max_wire_record_bytes, MAX_WIRE_RECORD_BYTES);
  assert.equal(vectors.constants.max_control_record_body, MAX_CONTROL_RECORD_BODY);
  assert.equal(vectors.constants.flags.config, FlagVideoConfig);
  assert.equal(vectors.constants.flags.keyframe, FlagVideoKeyFrame);
  assert.equal(vectors.constants.flags.snapshot, FlagVideoSnapshot);
  assert.equal(vectors.constants.record_types.hello, RecordType.Hello);
  assert.equal(vectors.constants.record_types.video, RecordType.Video);
  assert.equal(vectors.constants.record_types.input, RecordType.Input);
  assert.equal(vectors.constants.record_types.ack, RecordType.Ack);
  assert.equal(vectors.constants.record_types.control, RecordType.Control);
  assert.equal(vectors.constants.record_types.end, RecordType.End);
  assert.equal(vectors.constants.record_types.status, RecordType.Status);
});

test("all valid conformance vectors round-trip byte-for-byte", async (t) => {
  assert.ok(vectors.valid_records.length > 0);
  for (const tc of vectors.valid_records) {
    await t.test(tc.name, () => {
      const wantWire = hexToBytes(tc.wire_hex);
      const { record, bytesRead } = decodeRawRecord(wantWire, 0);
      assert.equal(bytesRead, wantWire.byteLength);
      assert.equal(record.type, tc.record_type);

      const decoded = decodeRecord(record);
      assert.equal(decoded.kind, tc.kind);

      let reencoded: Uint8Array;
      switch (decoded.kind) {
        case "hello":
          assert.deepEqual(decoded.value, tc.payload as unknown as HelloMessage);
          reencoded = encodeHelloRecord(decoded.value);
          break;
        case "video":
          assert.ok(tc.video);
          assert.equal(decoded.value.epoch, tc.video.epoch);
          assert.equal(decoded.value.seq, BigInt(tc.video.seq));
          assert.equal(decoded.value.ptsUs, BigInt(tc.video.pts_us));
          assert.equal(decoded.value.flags, tc.video.flags);
          assert.equal(decoded.value.captureAgeMs, tc.video.capture_age_ms);
          assert.equal(bytesToHex(decoded.value.annexb), tc.video.annexb_hex);
          reencoded = encodeVideoRecord(decoded.value);
          break;
        case "input":
          assert.deepEqual(decoded.value, tc.payload as unknown as InputMessage);
          reencoded = encodeInputRecord(decoded.value);
          break;
        case "ack":
          assert.deepEqual(decoded.value, tc.payload as unknown as AckMessage);
          reencoded = encodeAckRecord(decoded.value);
          break;
        case "control":
          assert.deepEqual(decoded.value, tc.payload as unknown as ControlMessage);
          reencoded = encodeControlRecord(decoded.value);
          break;
        case "end":
          assert.deepEqual(decoded.value, tc.payload as unknown as EndMessage);
          reencoded = encodeEndRecord(decoded.value);
          break;
        case "status":
          assert.deepEqual(decoded.value, tc.payload as unknown as StatusMessage);
          reencoded = encodeStatusRecord(decoded.value);
          break;
      }

      assert.equal(
        bytesToHex(reencoded),
        tc.wire_hex,
        `re-encoded bytes differ for ${tc.name}`,
      );
    });
  }
});

test("all invalid conformance vectors are strictly rejected", async (t) => {
  assert.ok(vectors.invalid_records.length > 0);
  for (const tc of vectors.invalid_records) {
    await t.test(tc.name, () => {
      const rawBytes = hexToBytes(tc.wire_hex);
      if (tc.stage === "frame") {
        assert.throws(
          () => decodeRawRecord(rawBytes, 0),
          WireError,
          `expected frame rejection (${tc.reason})`,
        );
        return;
      }
      const { record } = decodeRawRecord(rawBytes, 0);
      assert.throws(
        () => decodeRecord(record),
        WireError,
        `expected body/type rejection (${tc.reason})`,
      );
    });
  }
});

test("stream_gen is a canonical decimal uint64 >= 1 and encoders refuse anything else", () => {
  for (const ok of ["1", "2", "42", "18446744073709551615"]) assert.ok(isValidStreamGen(ok), ok);
  for (const bad of ["", "0", "01", "-1", "1.0", " 1", "18446744073709551616", "123456789012345678901"]) {
    assert.ok(!isValidStreamGen(bad), bad);
  }
  assert.throws(() => encodeControlRecord({ op: "stream", stream_gen: "01" }), WireError);
  assert.throws(() => encodeInputRecord({ id: 1, epoch: 1, op: "text", text: "x", stream_gen: "0" }), WireError);
  assert.throws(() => encodeStatusRecord({ state: "degraded" }), WireError);
});

test("encoders reject negative, fractional, and out-of-range integer fields", () => {
  assert.throws(() => encodeAckRecord({ seq: -1, ok: true }), WireError);
  assert.throws(() => encodeAckRecord({ seq: 1.5, ok: true }), WireError);
  assert.throws(() => encodeAckRecord({ seq: -1n, ok: true }), WireError);
  assert.throws(() => encodeControlRecord({ op: "credit", rtt_ms: -5 }), WireError);
  assert.throws(() => encodeControlRecord({ op: "credit", rtt_ms: 1.25 }), WireError);
  assert.throws(
    () => encodeInputRecord({ id: 1.5, epoch: 1, op: "touch" }),
    WireError,
  );
});

test("decoders reject near-integer float literals and fail closed without reviver context.source", () => {
  // 1.0000000000000001 rounds to 1 in IEEE-754 float64, so only source-level validation catches it.
  assert.throws(
    () => decodeControlBody(new TextEncoder().encode('{"op":"credit","rtt_ms":1.0000000000000001}')),
    WireError,
  );
  // Missing reviver context.source must fail closed rather than silently rounding >2^53 uint64.
  _setJSONParseForTest((text, reviver) =>
    JSON.parse(text, reviver ? (k, v) => reviver(k, v, undefined) : undefined),
  );
  try {
    assert.throws(
      () => decodeAckBody(new TextEncoder().encode('{"seq":9007199254740993,"ok":true}')),
      WireError,
    );
  } finally {
    _setJSONParseForTest(null);
  }
});

test("RecordFrameReader reassembles arbitrarily chunked multi-record streams", () => {
  const frames = vectors.valid_records.map((v) => hexToBytes(v.wire_hex));
  const combined = Buffer.concat(frames);
  const reader = new RecordFrameReader();
  const got = [];

  // Feed 7 bytes at a time across record boundaries.
  for (let off = 0; off < combined.byteLength; off += 7) {
    const slice = combined.subarray(off, Math.min(off + 7, combined.byteLength));
    got.push(...reader.push(new Uint8Array(slice)));
  }

  assert.equal(reader.bufferedBytes, 0);
  assert.equal(got.length, vectors.valid_records.length);
  for (let i = 0; i < got.length; i++) {
    assert.equal(got[i]!.type, vectors.valid_records[i]!.record_type);
  }
});

test("RecordFrameReader rejects zero-length and oversized headers immediately", () => {
  assert.throws(() => {
    new RecordFrameReader().push(new Uint8Array([0, 0, 0, 0]));
  }, WireError);
  assert.throws(() => {
    const oversized = new Uint8Array(5);
    new DataView(oversized.buffer).setUint32(0, MAX_WIRE_RECORD_BYTES + 1, false);
    oversized[4] = RecordType.Video;
    new RecordFrameReader().push(oversized);
  }, WireError);
  assert.throws(() => {
    const oversizedCtrl = new Uint8Array(5);
    new DataView(oversizedCtrl.buffer).setUint32(0, MAX_CONTROL_RECORD_BODY + 2, false);
    oversizedCtrl[4] = RecordType.Control;
    new RecordFrameReader().push(oversizedCtrl);
  }, WireError);
});

test("splitAnnexBParameterSets splits SPS+PPS from IDR for both 4-byte and 3-byte start codes", () => {
  const cfg = "000000016742c01ed90141fb0110000003001000000303c0f162e4800000000168cb83cb20";
  const idr3 = "0000016588840bf118";
  const combined = hexToBytes(cfg + idr3);
  const split = splitAnnexBParameterSets(combined);
  assert.ok(split.config !== null);
  assert.equal(bytesToHex(split.config), cfg);
  assert.equal(bytesToHex(split.slices), idr3);

  const deltaOnly = hexToBytes("00000001419a3817e012d8");
  const splitDelta = splitAnnexBParameterSets(deltaOnly);
  assert.equal(splitDelta.config, null);
  assert.equal(bytesToHex(splitDelta.slices), "00000001419a3817e012d8");
});

test("CreditPacer caps standalone credits at 4/s and preserves >2^53 uint64 precision", () => {
  let now = 1000;
  const pacer = new CreditPacer(() => now);
  const largeA = 9007199254740995n; // 2^53 + 3 (would round to ...996 in float64)
  const largeB = 9007199254740997n;
  const largeC = 9007199254740999n;

  pacer.noteReceived(largeA);
  assert.equal(pacer.takeStandalone(), largeA);

  // Within 250 ms cooldown, standalone returns null.
  pacer.noteReceived(largeB);
  now += 100;
  assert.equal(pacer.takeStandalone(), null);

  // Piggyback immediately takes exact cumulative bigint without rounding.
  assert.equal(pacer.takePiggyback(), largeB);

  // After cooldown, no new frames -> still null.
  now += 250;
  assert.equal(pacer.takeStandalone(), null);

  // New frame after cooldown -> exact bigint allowed.
  pacer.noteReceived(largeC);
  assert.equal(pacer.takeStandalone(), largeC);
});

test("ConsumedWatermark reports every 2 frames or within 40 ms, piggybacks, and keeps >2^53 precision", () => {
  let now = 0;
  const w = new ConsumedWatermark(() => now);
  const big = 9007199254740995n;
  assert.equal(w.consume(big), null); // 1 unreported frame
  now += 10;
  assert.equal(w.due(), null); // not yet 40 ms
  assert.equal(w.consume(big + 1n), big + 1n); // the 2nd frame reports
  assert.equal(w.consume(big + 1n), null); // not an advance
  assert.equal(w.consume(big + 2n), null);
  now += 39;
  assert.equal(w.due(), null);
  now += 1;
  assert.equal(w.due(), big + 2n); // 40 ms after the oldest unreported frame
  assert.equal(w.due(), null);
  assert.equal(w.consume(big + 5n), null);
  assert.equal(w.takePiggyback(), big + 5n); // an input carries it at once
  now += 100;
  assert.equal(w.due(), null); // nothing left unreported
  assert.equal(w.consumed, big + 5n);
});
