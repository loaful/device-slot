// Browser H.264 decode loop for device-slot-screen/1 (v0.9.0 spec §12):
// WebCodecs `VideoDecoder` fed Annex B with a decoder queue of at most
// MAX_DECODE_QUEUE frames (a bounded ingress queue in front of it), outputs tagged by generation, every replaced frame
// closed, and a consumed watermark (presented or dropped) for credits.
// It never reads pixels back.

import {
  FlagVideoConfig,
  FlagVideoKeyFrame,
  bytesEqual,
  splitAnnexBParameterSets,
  type VideoFrame as WireVideoFrame,
} from "./wire.js";

/** The decoder queue (`VideoDecoder.decodeQueueSize`) never exceeds this (spec §12: ≤2). */
export const MAX_DECODE_QUEUE = 2;
/**
 * Live chunks submitted and not yet output (queue plus the codec pipeline):
 * at most 2 outstanding (spec §12), so a decoder that stops emitting cannot
 * accumulate frames. A recovery keyframe that finds them blocked resets the
 * decoder instead of waiting behind the work it supersedes.
 */
export const MAX_DECODE_PENDING = 2;
/**
 * Wire frames waiting to enter the decoder: one cached-GOP bootstrap replay
 * (the host's maxReplayFrames). They are not consumed, so they hold the
 * credit window: a burst is absorbed and a stall backpressures the host.
 * Overflow drops to the next keyframe (spec §12).
 */
export const MAX_INGRESS_FRAMES = 120;

/** Where decoded frames go (the page's renderer). It never reads pixels. */
export interface FrameSink {
  setSize(width: number, height: number): void;
  draw(frame: globalThis.VideoFrame): Promise<void>;
}

export interface ScreenDecoderHooks {
  /** A frame's seq was presented or dropped (the consumed watermark). */
  onConsumed(seq: bigint): void;
  /** A frame was drawn. */
  onDrawn(): void;
  /** Deltas were dropped on overflow: a fresh keyframe is needed. */
  onNeedKeyframe(): void;
  onError(msg: string): void;
}

/**
 * The WebCodecs codec string ("avc1.PPCCLL", RFC 6381) of the first SPS in
 * an Annex B parameter set, or null without one.
 */
export function avcCodecString(annexb: Uint8Array): string | null {
  for (let i = 0; i + 3 < annexb.byteLength; i++) {
    let start = -1;
    if (annexb[i] === 0 && annexb[i + 1] === 0 && annexb[i + 2] === 1) {
      start = i + 3;
    }
    if (start < 0 || start + 3 >= annexb.byteLength) continue;
    if ((annexb[start]! & 0x1f) !== 7) continue;
    const hex = (b: number) => b.toString(16).padStart(2, "0");
    return `avc1.${hex(annexb[start + 1]!)}${hex(annexb[start + 2]!)}${hex(annexb[start + 3]!)}`;
  }
  return null;
}

interface DecoderConfig {
  codec: string;
  raw: Uint8Array;
  epoch: number;
}

/**
 * One generation's decoder. Feed it wire video frames in order; dispose it
 * when the stream generation changes (its late outputs are then closed,
 * never drawn).
 */
export class ScreenDecoder {
  #sink: FrameSink;
  #hooks: ScreenDecoderHooks;
  #decoder: VideoDecoder | null = null;
  #config: DecoderConfig | null = null;
  #configured = false;
  #awaitingKeyframe = true;
  /** chunk timestamp -> wire seq, for every chunk not yet output. */
  #pending = new Map<number, bigint>();
  #nextTimestamp = 1;
  #drawing = false;
  #next: { frame: globalThis.VideoFrame; seq: bigint } | null = null;
  #disposed = false;
  #width = 0;
  #height = 0;
  /** Wire frames in arrival order, waiting for room in the decoder queue. */
  #ingress: WireVideoFrame[] = [];
  /** A keyframe jumped a backlog: if the decoder is blocked, reset it for it. */
  #recovering = false;
  /**
   * Seqs fed and neither presented nor dropped yet. The consumed watermark
   * covers only a contiguous prefix: it never passes a frame still waiting
   * (in ingress, in the decoder, or being drawn), so a drop never credits
   * frames that may still be presented.
   */
  #inflight = new Set<bigint>();
  #maxDone = 0n;
  #reported = 0n;

  framesDrawn = 0;
  /** Frames decoded but replaced before they were drawn. */
  framesReplaced = 0;
  /** Deltas dropped because the decoder was full or no keyframe preceded them. */
  framesDropped = 0;
  /** Outstanding frames dropped by a keyframe jump (decoder reset). */
  framesJumped = 0;
  /** The highest decoder queue ever seen right after a submit (test witness for ≤2). */
  maxQueue = 0;
  /** The highest number of frames ever submitted and not yet output. */
  maxPending = 0;
  /** The longest the ingress queue ever got. */
  maxIngress = 0;

  constructor(sink: FrameSink, hooks: ScreenDecoderHooks) {
    this.#sink = sink;
    this.#hooks = hooks;
  }

  /** Frames handed to the decoder and not yet output. */
  get outstanding(): number {
    return this.#pending.size;
  }

  get awaitingKeyframe(): boolean {
    return this.#awaitingKeyframe;
  }

  feed(frame: WireVideoFrame): void {
    if (this.#disposed) return;
    const isConfig = (frame.flags & FlagVideoConfig) !== 0;
    const isKey = (frame.flags & FlagVideoKeyFrame) !== 0;
    this.#inflight.add(frame.seq);
    if (isKey && (this.#ingress.length > 0 || this.#awaitingKeyframe)) {
      // The IDR jump: frames still waiting are superseded by this keyframe,
      // and a decoder still blocked on older work is reset for it.
      this.framesJumped += this.#dropIngress();
      this.#recovering = true;
    } else if (!isConfig && this.#ingress.length >= MAX_INGRESS_FRAMES) {
      // Overflow: drop to the next keyframe, never queue more.
      this.framesDropped += this.#dropIngress() + 1;
      this.#awaitingKeyframe = true;
      this.#finish(frame.seq);
      this.#hooks.onNeedKeyframe();
      return;
    }
    this.#ingress.push(frame);
    this.maxIngress = Math.max(this.maxIngress, this.#ingress.length);
    this.#pump();
  }

  /** Drops the video waiting in ingress (configs stay), counting it consumed. */
  #dropIngress(): number {
    let dropped = 0;
    const kept: WireVideoFrame[] = [];
    for (const f of this.#ingress) {
      if ((f.flags & FlagVideoConfig) !== 0) {
        kept.push(f);
      } else {
        dropped++;
        this.#finish(f.seq);
      }
    }
    this.#ingress = kept;
    return dropped;
  }

  /** Moves frames from ingress into the decoder while its queue has room. */
  #pump(): void {
    while (this.#ingress.length > 0 && !this.#disposed) {
      const head = this.#ingress[0]!;
      const media = (head.flags & FlagVideoConfig) === 0;
      if (media && ((this.#decoder?.decodeQueueSize ?? 0) >= MAX_DECODE_QUEUE || this.#pending.size >= MAX_DECODE_PENDING)) {
        if (!(this.#recovering && (head.flags & FlagVideoKeyFrame) !== 0)) {
          return; // resumed by the decoder's dequeue or output
        }
        // A recovery keyframe never waits behind the work it supersedes:
        // the blocked decoder is reset, its outstanding chunks dropped.
        this.framesJumped += this.#pending.size;
        this.#resetDecoder();
      }
      if (media && (head.flags & FlagVideoKeyFrame) !== 0) this.#recovering = false;
      this.#ingress.shift();
      this.#process(head);
    }
  }

  #process(frame: WireVideoFrame): void {
    const isConfig = (frame.flags & FlagVideoConfig) !== 0;
    const isKey = (frame.flags & FlagVideoKeyFrame) !== 0;
    if (isConfig) {
      // A same-epoch identical repeat SPS/PPS never resets the decoder mid-GOP.
      const c = this.#config;
      if (!(c && c.epoch === frame.epoch && bytesEqual(c.raw, frame.annexb) && !this.#awaitingKeyframe)) {
        this.#setConfig(frame.epoch, frame.annexb);
      }
      this.#finish(frame.seq);
      return;
    }
    if (isKey) {
      const { config, slices } = splitAnnexBParameterSets(frame.annexb);
      const c = this.#config;
      if (config !== null && (c === null || c.epoch !== frame.epoch || !bytesEqual(config, c.raw))) {
        this.#setConfig(frame.epoch, config);
      }
      if (this.#config === null || (config !== null && slices.byteLength === 0)) {
        this.#finish(frame.seq);
        return;
      }
      this.#decodeKey(slices.byteLength > 0 ? slices : frame.annexb, frame.seq);
      return;
    }
    if (this.#awaitingKeyframe || !this.#configured) {
      this.framesDropped++;
      this.#finish(frame.seq);
      return;
    }
    this.#decode(frame.annexb, "delta", frame.seq);
  }

  /**
   * Marks seq presented or dropped and reports the consumed watermark: the
   * highest seq with nothing at or below it still in flight.
   */
  #finish(seq: bigint): void {
    if (this.#disposed) return;
    this.#inflight.delete(seq);
    if (seq > this.#maxDone) this.#maxDone = seq;
    let min: bigint | null = null;
    for (const s of this.#inflight) {
      if (min === null || s < min) min = s;
    }
    const w = min !== null && min <= this.#maxDone ? min - 1n : this.#maxDone;
    if (w > this.#reported) {
      this.#reported = w;
      this.#hooks.onConsumed(w);
    }
  }

  /** Resets a blocked decoder (its late outputs are closed, never drawn). */
  #resetDecoder(): void {
    const d = this.#decoder;
    if (d && d.state === "configured") {
      try {
        d.reset();
      } catch {
        // closed under us: the next keyframe creates a new one
      }
    }
    this.#dropPending();
    this.#configured = false;
  }

  dispose(): void {
    if (this.#disposed) return;
    this.#disposed = true;
    this.#ingress = [];
    this.#inflight.clear();
    this.#closeDecoder();
    this.#next?.frame.close();
    this.#next = null;
  }

  #setConfig(epoch: number, raw: Uint8Array): void {
    const codec = avcCodecString(raw);
    if (codec === null) {
      this.#hooks.onError("configuration record without an SPS");
      return;
    }
    const copy = new Uint8Array(raw.byteLength);
    copy.set(raw);
    this.#config = { codec, raw: copy, epoch };
    this.#configured = false;
    this.#awaitingKeyframe = true;
  }

  #ensureDecoder(): VideoDecoder {
    if (this.#decoder && this.#decoder.state !== "closed") return this.#decoder;
    const d = new VideoDecoder({
      output: (frame) => {
        this.#onOutput(frame);
        this.#pump();
      },
      error: (err) => {
        if (this.#disposed) return;
        this.#hooks.onError(`video decoder error: ${err.message}`);
        this.#dropPending();
        this.#configured = false;
        this.#awaitingKeyframe = true;
        this.#hooks.onNeedKeyframe();
      },
    });
    d.addEventListener("dequeue", () => this.#pump());
    this.#decoder = d;
    return d;
  }

  #closeDecoder(): void {
    const d = this.#decoder;
    this.#decoder = null;
    if (d && d.state !== "closed") {
      try {
        d.close();
      } catch {
        // already closed
      }
    }
    this.#dropPending();
  }

  #dropPending(): void {
    for (const seq of this.#pending.values()) {
      this.#finish(seq);
    }
    this.#pending.clear();
  }

  #decodeKey(slices: Uint8Array, seq: bigint): void {
    const c = this.#config!;
    const d = this.#ensureDecoder();
    let payload = slices;
    if (!this.#configured) {
      try {
        d.configure({ codec: c.codec, optimizeForLatency: true, hardwareAcceleration: "no-preference" });
      } catch (err) {
        this.#hooks.onError(`configure ${c.codec}: ${err instanceof Error ? err.message : String(err)}`);
        this.#finish(seq);
        return;
      }
      this.#configured = true;
      // Annex B: the parameter sets travel with the first keyframe.
      payload = new Uint8Array(c.raw.byteLength + slices.byteLength);
      payload.set(c.raw, 0);
      payload.set(slices, c.raw.byteLength);
    }
    this.#awaitingKeyframe = false;
    this.#decode(payload, "key", seq);
  }

  #decode(payload: Uint8Array, type: EncodedVideoChunkType, seq: bigint): void {
    const d = this.#ensureDecoder();
    const ts = this.#nextTimestamp++;
    this.#pending.set(ts, seq);
    this.maxPending = Math.max(this.maxPending, this.#pending.size);
    try {
      d.decode(new EncodedVideoChunk({ type, timestamp: ts, data: payload }));
      this.maxQueue = Math.max(this.maxQueue, d.decodeQueueSize);
    } catch (err) {
      this.#pending.delete(ts);
      this.#finish(seq);
      this.#hooks.onError(`decode: ${err instanceof Error ? err.message : String(err)}`);
    }
  }

  #onOutput(frame: globalThis.VideoFrame): void {
    const seq = this.#pending.get(frame.timestamp);
    if (this.#disposed || seq === undefined) {
      // A late output of a reset or retired decoder: never drawn.
      frame.close();
      return;
    }
    this.#pending.delete(frame.timestamp);
    if (this.#drawing) {
      if (this.#next) {
        this.#next.frame.close();
        this.framesReplaced++;
        this.#finish(this.#next.seq);
      }
      this.#next = { frame, seq };
      return;
    }
    void this.#draw(frame, seq);
  }

  async #draw(frame: globalThis.VideoFrame, seq: bigint): Promise<void> {
    this.#drawing = true;
    try {
      let cur: { frame: globalThis.VideoFrame; seq: bigint } | null = { frame, seq };
      while (cur) {
        if (this.#disposed) {
          cur.frame.close();
          break;
        }
        const w = cur.frame.displayWidth;
        const h = cur.frame.displayHeight;
        if (w !== this.#width || h !== this.#height) {
          this.#width = w;
          this.#height = h;
          this.#sink.setSize(w, h);
        }
        try {
          await this.#sink.draw(cur.frame);
        } finally {
          cur.frame.close();
        }
        this.framesDrawn++;
        this.#finish(cur.seq);
        this.#hooks.onDrawn();
        cur = this.#next;
        this.#next = null;
      }
    } catch (err) {
      this.#hooks.onError(`draw: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      this.#drawing = false;
    }
  }
}
