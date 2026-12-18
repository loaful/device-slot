// Browser MJPEG decode loop for device-slot-screen/2 (v1.0.0 spec §6):
//   - Canvas2D context `getContext("2d", { alpha: false, desynchronized: true })`
//   - At most ONE `createImageBitmap(new Blob([jpeg], { type: "image/jpeg" }))`
//     in flight, plus ONE latest-pending slot (newer frame replaces pending and
//     advances the consumed watermark so credits never stall)
//   - `bitmap.close()` ALWAYS called in `finally`
//   - Frames from an old geometry epoch or retired generation are discarded
//   - Zero production pixel readback and zero CSP widening (`<img src=blob:>`
//     is never used).

import {
  FlagVideoConfig,
  type VideoFrame as WireVideoFrame,
} from "./wire.js";

/** Minimal Canvas2D sink interface (also trivially mockable in Node unit tests). */
export interface MJPEGCanvasSink {
  setSize(width: number, height: number): void;
  drawBitmap(bitmap: ImageBitmap): void;
}

export type DecodeBitmapFn = (blob: Blob) => Promise<ImageBitmap>;

export interface MJPEGDecoderHooks {
  onConsumed(seq: bigint): void;
  onDrawn(): void;
  onError(msg: string): void;
}

const MAX_MJPEG_FRAME_BYTES = 2 * 1024 * 1024; // 2 MiB (spec §6)

/**
 * Persistent single-scheduler MJPEG decoder: <= 1 createImageBitmap in flight
 * globally (including across carrier stream-generation cuts) + 1 latest-pending
 * slot, strict epoch/generation filtering, guaranteed `bitmap.close()` in
 * `finally`, and zero pixel readback.
 */
export class MJPEGDecoder {
  #sink: MJPEGCanvasSink;
  #hooks: MJPEGDecoderHooks;
  #decodeBitmap: DecodeBitmapFn;
  #epoch: number;
  #gen = 0;
  #disposed = false;

  #inFlight = 0;
  #pending: WireVideoFrame | null = null;
  #width = 0;
  #height = 0;

  // Contiguous consumed-watermark tracking matching ScreenDecoder.
  #tracked = new Set<bigint>();
  #maxDone = 0n;
  #reported = 0n;

  framesDrawn = 0;
  framesDropped = 0;
  staleDropped = 0;
  maxInFlight = 0;
  bitmapsClosed = 0;
  maxQueue = 0;
  maxPending = 0;
  maxIngress = 0;

  constructor(
    sink: MJPEGCanvasSink,
    initialEpoch: number,
    hooks: MJPEGDecoderHooks,
    decodeBitmap?: DecodeBitmapFn,
  ) {
    this.#sink = sink;
    this.#epoch = initialEpoch;
    this.#hooks = hooks;
    this.#decodeBitmap = decodeBitmap ?? ((blob: Blob) => createImageBitmap(blob));
  }

  get inFlight(): number {
    return this.#inFlight;
  }

  get epoch(): number {
    return this.#epoch;
  }

  /**
   * Advances the active geometry epoch. Any pending frame from an older epoch
   * is discarded immediately (and marked consumed so credits advance).
   */
  setEpoch(epoch: number): void {
    if (this.#disposed || epoch <= this.#epoch) return;
    this.#epoch = epoch;
    if (this.#pending !== null && this.#pending.epoch !== epoch) {
      const old = this.#pending;
      this.#pending = null;
      this.staleDropped++;
      this.framesDropped++;
      this.#finish(old.seq);
    }
  }

  /**
   * Transitions the single decode scheduler to a new carrier stream generation
   * (S2-3). Any queued frame from the old generation is discarded and any
   * currently in-flight decode is invalidated so its bitmap will be closed
   * without painting; the in-flight slot stays occupied until that decode
   * settles so global createImageBitmap concurrency never exceeds 1.
   */
  resetGeneration(epoch: number): void {
    if (this.#disposed) return;
    this.#gen++;
    this.#epoch = epoch;
    if (this.#pending !== null) {
      this.#pending = null;
      this.staleDropped++;
      this.framesDropped++;
    }
    this.#tracked.clear();
    this.#maxDone = 0n;
    this.#reported = 0n;
  }

  feed(frame: WireVideoFrame): void {
    if (this.#disposed) return;
    this.#tracked.add(frame.seq);

    // Reject stale-epoch frames, invalid config-flagged MJPEG frames, or oversized JPEGs.
    if (
      frame.epoch !== this.#epoch ||
      (frame.flags & FlagVideoConfig) !== 0 ||
      frame.annexb.byteLength < 4 ||
      frame.annexb.byteLength > MAX_MJPEG_FRAME_BYTES
    ) {
      this.staleDropped++;
      this.framesDropped++;
      this.#finish(frame.seq);
      return;
    }

    if (this.#inFlight > 0) {
      // Latest-pending slot of depth 1: newer frame overwrites unsent pending frame.
      if (this.#pending !== null) {
        const replaced = this.#pending;
        this.framesDropped++;
        this.#finish(replaced.seq);
      }
      this.#pending = frame;
      this.maxIngress = Math.max(this.maxIngress, 1);
      return;
    }

    this.#startDecode(frame);
  }

  dispose(): void {
    if (this.#disposed) return;
    this.#disposed = true;
    this.#pending = null;
    this.#tracked.clear();
  }

  #startDecode(frame: WireVideoFrame): void {
    if (this.#disposed) return;
    // Copy into a standalone ArrayBuffer slice so Blob never retains a huge parent buffer.
    const jpegBytes = new Uint8Array(frame.annexb.byteLength);
    jpegBytes.set(frame.annexb);
    const blob = new Blob([jpegBytes], { type: "image/jpeg" });
    const decodeGen = this.#gen;

    this.#inFlight++;
    this.maxInFlight = Math.max(this.maxInFlight, this.#inFlight);
    this.maxQueue = Math.max(this.maxQueue, this.#inFlight);
    this.maxPending = Math.max(this.maxPending, this.#inFlight);

    void this.#decodeOne(frame, blob, decodeGen);
  }

  async #decodeOne(frame: WireVideoFrame, blob: Blob, decodeGen: number): Promise<void> {
    let bitmap: ImageBitmap | null = null;
    try {
      bitmap = await this.#decodeBitmap(blob);
      if (this.#disposed || decodeGen !== this.#gen || frame.epoch !== this.#epoch) {
        this.staleDropped++;
        return;
      }
      const w = bitmap.width;
      const h = bitmap.height;
      if (w > 0 && h > 0 && (w !== this.#width || h !== this.#height)) {
        this.#width = w;
        this.#height = h;
        this.#sink.setSize(w, h);
      }
      this.#sink.drawBitmap(bitmap);
      this.framesDrawn++;
      this.#hooks.onDrawn();
    } catch (err) {
      if (!this.#disposed && decodeGen === this.#gen) {
        this.#hooks.onError(`mjpeg decode: ${err instanceof Error ? err.message : String(err)}`);
      }
    } finally {
      if (bitmap !== null) {
        bitmap.close();
        this.bitmapsClosed++;
      }
      this.#inFlight--;
      if (decodeGen === this.#gen) {
        this.#finish(frame.seq);
      }
      if (!this.#disposed && this.#pending !== null && this.#inFlight === 0) {
        const next = this.#pending;
        this.#pending = null;
        if (next.epoch !== this.#epoch) {
          this.staleDropped++;
          this.framesDropped++;
          this.#finish(next.seq);
        } else {
          this.#startDecode(next);
        }
      }
    }
  }

  #finish(seq: bigint): void {
    if (this.#disposed) return;
    this.#tracked.delete(seq);
    if (seq > this.#maxDone) this.#maxDone = seq;
    let min: bigint | null = null;
    for (const s of this.#tracked) {
      if (min === null || s < min) min = s;
    }
    const w = min !== null && min <= this.#maxDone ? min - 1n : this.#maxDone;
    if (w > this.#reported) {
      this.#reported = w;
      this.#hooks.onConsumed(w);
    }
  }
}

/** Creates a Canvas2D MJPEG sink with `{ alpha: false, desynchronized: true }` (spec §6). */
export function createMJPEGCanvasSink(canvas: HTMLCanvasElement): MJPEGCanvasSink {
  const ctx = canvas.getContext("2d", { alpha: false, desynchronized: true });
  if (!ctx) {
    throw new Error("failed to create 2D canvas context for MJPEG renderer");
  }
  return {
    setSize(width: number, height: number) {
      if (width > 0 && height > 0 && (canvas.width !== width || canvas.height !== height)) {
        canvas.width = width;
        canvas.height = height;
      }
    },
    drawBitmap(bitmap: ImageBitmap) {
      ctx.drawImage(bitmap, 0, 0);
    },
  };
}
