import assert from "node:assert/strict";
import test from "node:test";
import { MAX_DECODE_PENDING, ScreenDecoder } from "../src/decoder.js";
import { MJPEGDecoder } from "../src/mjpeg_decoder.js";
import { FlagVideoConfig, FlagVideoKeyFrame, type VideoFrame as WireVideoFrame } from "../src/wire.js";

// A VideoDecoder test double that accepts chunks and withholds every output
// (a saturated or stuck hardware decoder).
class StuckDecoder {
  static all: StuckDecoder[] = [];
  state = "unconfigured";
  decodeQueueSize = 0;
  chunks: { type: string; timestamp: number }[] = [];
  resets = 0;
  constructor(_init: unknown) {
    StuckDecoder.all.push(this);
  }
  configure(): void {
    this.state = "configured";
  }
  decode(c: { type: string; timestamp: number }): void {
    this.chunks.push(c);
  }
  reset(): void {
    this.state = "unconfigured";
    this.resets++;
  }
  close(): void {
    this.state = "closed";
  }
  addEventListener(): void {}
}

class Chunk {
  type: string;
  timestamp: number;
  constructor(init: { type: string; timestamp: number }) {
    this.type = init.type;
    this.timestamp = init.timestamp;
  }
}

const sps = [0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1f, 0xaa];
const pps = [0, 0, 0, 1, 0x68, 0xce, 0x3c, 0x80];
const frame = (seq: number, flags: number, nal: number[]): WireVideoFrame => ({
  epoch: 1,
  seq: BigInt(seq),
  ptsUs: BigInt(seq) * 16_000n,
  flags,
  captureAgeMs: 0,
  annexb: Uint8Array.from(nal),
});
const config = (seq: number) => frame(seq, FlagVideoConfig, [...sps, ...pps]);
const key = (seq: number) => frame(seq, FlagVideoKeyFrame, [0, 0, 0, 1, 0x65, 0x88, 0x84]);
const delta = (seq: number) => frame(seq, 0, [0, 0, 0, 1, 0x41, 0x9a]);

// Spec §12: at most 2 live chunks outstanding; a recovery keyframe resets a
// decoder blocked on older work instead of waiting behind it; and the
// consumed watermark covers only a contiguous presented-or-dropped prefix,
// never a frame still waiting in the decoder (codex-02 S4).
test("a stuck decoder holds <= 2 chunks, a recovery IDR resets it, and the watermark never passes a pending frame", () => {
  const g = globalThis as Record<string, unknown>;
  const saved = { VideoDecoder: g.VideoDecoder, EncodedVideoChunk: g.EncodedVideoChunk };
  g.VideoDecoder = StuckDecoder;
  g.EncodedVideoChunk = Chunk;
  StuckDecoder.all = [];
  try {
    const consumed: bigint[] = [];
    const dec = new ScreenDecoder(
      { setSize() {}, async draw() {} },
      { onConsumed: (s) => consumed.push(s), onDrawn() {}, onNeedKeyframe() {}, onError: (m) => assert.fail(m) },
    );
    dec.feed(config(1));
    dec.feed(key(2));
    for (let s = 3; s <= 6; s++) dec.feed(delta(s));
    assert.ok(dec.outstanding <= MAX_DECODE_PENDING && MAX_DECODE_PENDING === 2, `outstanding ${dec.outstanding}`);
    // 2 and 3 are in the decoder: nothing past the config is consumed.
    assert.ok(consumed.every((s) => s <= 1n), `watermarks ${consumed.join(",")} passed pending seq 2`);

    dec.feed(key(7)); // the recovery keyframe: 4-6 jump, the blocked decoder resets
    const d = StuckDecoder.all.at(-1)!;
    assert.equal(d.resets, 1, "the blocked decoder was not reset for the recovery keyframe");
    assert.equal(d.chunks.at(-1)?.type, "key", "the recovery keyframe was not submitted");
    assert.ok(dec.maxPending <= 2, `max outstanding ${dec.maxPending} > 2`);
    // 2-6 were dropped (none presented, none pending): the watermark is 6,
    // never 7 (still in the decoder).
    assert.equal(consumed.at(-1), 6n);
    for (let i = 1; i < consumed.length; i++) assert.ok(consumed[i]! > consumed[i - 1]!, "watermark went backwards");
  } finally {
    g.VideoDecoder = saved.VideoDecoder;
    g.EncodedVideoChunk = saved.EncodedVideoChunk;
  }
});

test("MJPEGDecoder caps in-flight decodes at 1, keeps 1 latest-pending slot, closes every bitmap in finally, and drops stale epochs", async () => {
  const pendingResolves: Array<(bm: ImageBitmap) => void> = [];
  let closedCount = 0;
  let drawnCount = 0;
  const consumed: bigint[] = [];
  const errors: string[] = [];

  const fakeBitmap = (w: number, h: number): ImageBitmap =>
    ({
      width: w,
      height: h,
      close() {
        closedCount++;
      },
    }) as unknown as ImageBitmap;

  const dec = new MJPEGDecoder(
    {
      setSize() {},
      drawBitmap() {
        drawnCount++;
      },
    },
    1,
    {
      onConsumed: (s) => consumed.push(s),
      onDrawn() {},
      onError: (m) => errors.push(m),
    },
    () =>
      new Promise<ImageBitmap>((resolve) => {
        pendingResolves.push(resolve);
      }),
  );

  const jpegFrame = (epoch: number, seq: number, flags = FlagVideoKeyFrame): WireVideoFrame => ({
    epoch,
    seq: BigInt(seq),
    ptsUs: BigInt(seq) * 33_000n,
    flags,
    captureAgeMs: 5,
    annexb: Uint8Array.from([0xff, 0xd8, 0xff, 0xd9]),
  });

  // Feed 4 frames back-to-back while decode #1 is in flight:
  // #1 starts decoding, #2 enters pending, #3 replaces #2, #4 replaces #3!
  dec.feed(jpegFrame(1, 1));
  dec.feed(jpegFrame(1, 2));
  dec.feed(jpegFrame(1, 3));
  dec.feed(jpegFrame(1, 4));

  assert.equal(dec.inFlight, 1);
  assert.equal(dec.maxInFlight, 1);
  assert.equal(pendingResolves.length, 1, "at most 1 createImageBitmap may be in flight");
  assert.equal(dec.framesDropped, 2, "frames 2 and 3 should have been overwritten by latest-pending");

  // Resolve decode #1 -> draws #1, closes bitmap, immediately kicks off decode #4.
  pendingResolves.shift()!(fakeBitmap(402, 874));
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(drawnCount, 1);
  assert.equal(closedCount, 1);
  assert.equal(dec.bitmapsClosed, 1);
  assert.equal(pendingResolves.length, 1);
  assert.equal(dec.maxInFlight, 1);

  // Advance geometry epoch to 2 while decode #4 (epoch 1) is still in flight:
  // its bitmap MUST still be closed in finally and NOT drawn!
  dec.setEpoch(2);
  pendingResolves.shift()!(fakeBitmap(402, 874));
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(drawnCount, 1, "stale-epoch bitmap must not be drawn");
  assert.equal(closedCount, 2, "stale-epoch bitmap must still be closed in finally");
  assert.equal(dec.bitmapsClosed, 2);
  assert.ok(dec.staleDropped >= 1);

  // Config-flagged MJPEG record and stale epoch 1 frame are both rejected.
  dec.feed(jpegFrame(2, 5, FlagVideoConfig));
  dec.feed(jpegFrame(1, 6));
  assert.equal(pendingResolves.length, 0);

  // Valid epoch 2 frame decodes and draws cleanly.
  dec.feed(jpegFrame(2, 7));
  assert.equal(pendingResolves.length, 1);
  pendingResolves.shift()!(fakeBitmap(874, 402));
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(drawnCount, 2);
  assert.equal(closedCount, 3);
  assert.equal(dec.bitmapsClosed, 3);
  assert.equal(consumed.at(-1), 7n);
  assert.deepEqual(errors, []);

  // S2-3: carrier generation cut while a decode is in flight MUST wait for the
  // old decode to settle and close its bitmap before starting the new generation's
  // decode (global concurrency <= 1 across generations).
  dec.feed(jpegFrame(2, 8));
  assert.equal(dec.inFlight, 1);
  assert.equal(pendingResolves.length, 1);
  dec.resetGeneration(1); // carrier cut -> fresh epoch 1
  dec.feed(jpegFrame(1, 1)); // new generation's frame #1 enters latest-pending, does NOT start yet
  assert.equal(dec.inFlight, 1, "must not start gen-2 decode while gen-1 decode is still in flight");
  assert.equal(pendingResolves.length, 1, "global createImageBitmap concurrency must stay <= 1 across generation cut");
  const drawnBeforeCut = drawnCount;
  const staleBeforeCut = dec.staleDropped;
  // Resolve the old gen-1 decode: must NOT paint, MUST close bitmap, then kick off gen-2 frame #1.
  pendingResolves.shift()!(fakeBitmap(402, 874));
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(drawnCount, drawnBeforeCut, "old-generation decode must not paint after generation cut");
  assert.ok(dec.staleDropped > staleBeforeCut, "old-generation decode must count as staleDropped");
  assert.equal(dec.bitmapsClosed, 4);
  assert.equal(pendingResolves.length, 1, "gen-2 pending frame should now start decoding");
  // Resolve gen-2 frame #1: paints cleanly!
  pendingResolves.shift()!(fakeBitmap(402, 874));
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(drawnCount, drawnBeforeCut + 1, "gen-2 frame should draw after gen-1 settles");
  assert.equal(dec.maxInFlight, 1, "maxInFlight must stay 1 across generation cut");
  assert.equal(dec.bitmapsClosed, 5);
  assert.deepEqual(errors, []);
  dec.dispose();
});
