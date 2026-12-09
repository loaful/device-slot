import {
  BitmapVideoFrameRenderer,
  InsertableStreamVideoFrameRenderer,
  WebCodecsVideoDecoder,
} from "@yume-chan/scrcpy-decoder-webcodecs";
import type {
  ConsumerState,
  MarkerObservation,
  PixelFilter,
  SerializedAckMessage,
  VectorDecodeResult,
} from "./types.js";
import {
  CreditPacer,
  FlagVideoConfig,
  FlagVideoKeyFrame,
  STANDALONE_CREDIT_INTERVAL_MS,
  WIRE_PROTOCOL,
  bytesEqual,
  decodeRawRecord,
  decodeRecord,
  encodeAckRecord,
  encodeControlRecord,
  encodeInputRecord,
  splitAnnexBParameterSets,
  type AckMessage,
  type EndMessage,
  type HelloMessage,
  type VideoFrame,
} from "./wire.js";

// H.264 FourCC ("h264") matching ScrcpyVideoCodecId.H264 without importing @yume-chan/scrcpy.
const CODEC_H264 = 0x68323634 as unknown as WebCodecsVideoDecoder.Options["codec"];

interface PendingMarkerWaiter {
  filter: PixelFilter;
  minPresentedAt: number;
  requiredPointerDownSeq: number | null;
  resolve: (obs: MarkerObservation) => void;
  reject: (err: Error) => void;
  timer: number;
}

function matchesFilter(rgb: [number, number, number], f: PixelFilter): boolean {
  const [r, g, b] = rgb;
  if (f.minR !== undefined && r < f.minR) return false;
  if (f.maxR !== undefined && r > f.maxR) return false;
  if (f.minG !== undefined && g < f.minG) return false;
  if (f.maxG !== undefined && g > f.maxG) return false;
  if (f.minB !== undefined && b < f.minB) return false;
  if (f.maxB !== undefined && b > f.maxB) return false;
  return true;
}

function serializeAck(ack: AckMessage): SerializedAckMessage {
  const out: SerializedAckMessage = { ok: ack.ok };
  if (ack.id !== undefined) out.id = ack.id.toString(10);
  if (ack.seq !== undefined) out.seq = ack.seq.toString(10);
  if (ack.code !== undefined) out.code = ack.code;
  if (ack.message !== undefined) out.message = ack.message;
  if (ack.coalesced !== undefined) out.coalesced = ack.coalesced;
  if (ack.echo_nonce !== undefined) out.echo_nonce = ack.echo_nonce.toString(10);
  return out;
}

function hexToBytes(hex: string): Uint8Array {
  if (hex.length % 2 !== 0) {
    throw new Error(`odd-length hex string (${hex.length})`);
  }
  const out = new Uint8Array(hex.length / 2);
  for (let i = 0; i < out.byteLength; i++) {
    out[i] = Number.parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

/**
 * Feeds one `device-slot-screen/1` `VideoFrame` into a `@yume-chan/scrcpy-decoder-webcodecs`
 * writer, enforcing epoch/config invariants and handling same-epoch repeat SPS/PPS safely.
 */
interface DecoderFeedState {
  configuredEpoch: number;
  configuredParams: Uint8Array | null;
  awaitingKeyframe: boolean;
}

function feedVideoFrameToWebCodecs(
  frame: VideoFrame,
  state: DecoderFeedState,
  writer: WritableStreamDefaultWriter<unknown>,
  onError: (msg: string) => void,
): void {
  const isConfig = (frame.flags & FlagVideoConfig) !== 0;
  const isKey = (frame.flags & FlagVideoKeyFrame) !== 0;

  const sendConfig = (epoch: number, configBytes: Uint8Array) => {
    const copy = new Uint8Array(configBytes.byteLength);
    copy.set(configBytes);
    state.configuredEpoch = epoch;
    state.configuredParams = copy;
    // WebCodecs H26xDecoder resets `#configured = false` on every `configuration`
    // packet, so the next media chunk MUST be a keyframe.
    state.awaitingKeyframe = true;
    void writer.write({ type: "configuration", data: copy }).catch((err) => onError(String(err)));
  };

  if (isConfig) {
    // Same-epoch identical repeat SPS/PPS (e.g. host emitting standalone config
    // while already decoding that epoch) must NOT reset the decoder mid-GOP.
    if (
      frame.epoch === state.configuredEpoch &&
      state.configuredParams !== null &&
      bytesEqual(frame.annexb, state.configuredParams) &&
      !state.awaitingKeyframe
    ) {
      return;
    }
    sendConfig(frame.epoch, frame.annexb);
    return;
  }

  if (isKey) {
    const { config, slices } = splitAnnexBParameterSets(frame.annexb);
    const needsConfigure =
      state.configuredEpoch !== frame.epoch ||
      state.configuredParams === null ||
      (config !== null && !bytesEqual(config, state.configuredParams));

    if (needsConfigure && config !== null) {
      sendConfig(frame.epoch, config);
      if (slices.byteLength === 0) {
        return;
      }
      state.awaitingKeyframe = false;
      void writer
        .write({
          type: "data",
          keyframe: true,
          pts: frame.ptsUs,
          data: slices,
        })
        .catch((err) => onError(String(err)));
      return;
    }

    if (state.configuredParams === null) {
      return;
    }
    state.awaitingKeyframe = false;
    void writer
      .write({
        type: "data",
        keyframe: true,
        pts: frame.ptsUs,
        data: slices.byteLength > 0 ? slices : frame.annexb,
      })
      .catch((err) => onError(String(err)));
    return;
  }

  if (state.awaitingKeyframe || state.configuredParams === null) {
    return;
  }
  void writer
    .write({
      type: "data",
      keyframe: false,
      pts: frame.ptsUs,
      data: frame.annexb,
    })
    .catch((err) => onError(String(err)));
}

/**
 * Standalone conformance verifier: decodes raw `device-slot-screen/1` wire
 * record hex strings directly with `@yume-chan/scrcpy-decoder-webcodecs` in
 * Chromium and returns the decoded dimensions, frame count, and center RGB.
 */
async function decodeConformanceVideoVectors(
  wireHexRecords: string[],
): Promise<VectorDecodeResult> {
  const errors: string[] = [];
  const canvas = document.createElement("canvas");
  const ctx2d = canvas.getContext("2d", { willReadFrequently: true });
  if (!ctx2d) {
    throw new Error("failed to create 2D canvas context for conformance decode");
  }
  let drawnFrames = 0;
  let lastWidth = 0;
  let lastHeight = 0;
  let lastRGB: [number, number, number] | null = null;

  const renderer = {
    setSize(width: number, height: number) {
      if (width > 0 && height > 0) {
        lastWidth = width;
        lastHeight = height;
        if (canvas.width !== width || canvas.height !== height) {
          canvas.width = width;
          canvas.height = height;
        }
      }
    },
    async draw(frame: globalThis.VideoFrame) {
      const w = frame.displayWidth;
      const h = frame.displayHeight;
      this.setSize(w, h);
      ctx2d.drawImage(frame, 0, 0, w, h);
      const px = ctx2d.getImageData(Math.floor(w / 2), Math.floor(h / 2), 1, 1).data;
      lastRGB = [px[0]!, px[1]!, px[2]!];
      drawnFrames++;
    },
  };

  const decoder = new WebCodecsVideoDecoder({
    codec: CODEC_H264,
    renderer,
  });
  const writer = decoder.writable.getWriter() as WritableStreamDefaultWriter<unknown>;
  const feedState: DecoderFeedState = {
    configuredEpoch: 0,
    configuredParams: null,
    awaitingKeyframe: true,
  };

  try {
    for (const hex of wireHexRecords) {
      const { record } = decodeRawRecord(hexToBytes(hex), 0);
      const decoded = decodeRecord(record);
      if (decoded.kind !== "video") {
        throw new Error(`expected video record, got ${decoded.kind}`);
      }
      feedVideoFrameToWebCodecs(decoded.value, feedState, writer, (msg) => errors.push(msg));
    }

    // Wait briefly for WebCodecs async output callbacks to flush drawn frames.
    const deadline = performance.now() + 5000;
    while (drawnFrames < 2 && errors.length === 0 && performance.now() < deadline) {
      await new Promise((r) => window.setTimeout(r, 20));
    }
    return {
      width: lastWidth,
      height: lastHeight,
      decodedFrames: drawnFrames,
      rgb: lastRGB,
      errors,
    };
  } finally {
    try {
      writer.releaseLock();
    } catch {
      // ignore
    }
    decoder.dispose();
  }
}

class ReferenceScreenConsumer {
  #ws: WebSocket;
  #decoder: WebCodecsVideoDecoder;
  #writer: WritableStreamDefaultWriter<unknown>;
  #videoEl: HTMLVideoElement | null = null;
  #displayEl: HTMLElement;
  #rendererKind: "insertable-stream-video" | "bitmap-canvas";
  #probeCanvas: HTMLCanvasElement;
  #probeCtx: CanvasRenderingContext2D;

  #pacer = new CreditPacer(() => performance.now());
  #creditTimer: number;
  #nextInputId = 0n;
  #nextEchoNonce = 1n;
  #pendingEchoes = new Map<
    bigint,
    { sentAt: number; resolve: (res: { nonce: string; rttMs: number }) => void; reject: (err: Error) => void }
  >();

  #hello: HelloMessage | null = null;
  #connected = false;
  #subscribed = false;
  #feedState: DecoderFeedState = {
    configuredEpoch: 0,
    configuredParams: null,
    awaitingKeyframe: true,
  };
  #videoPackets = 0;
  #videoFrameCallbacks = 0;
  #rafCallbacks = 0;
  #echoRttMs: number | null = null;
  #lastPixelRGB: [number, number, number] | null = null;
  #lastPointerDownAt: number | null = null;
  #pointerDownSeq = 0;
  #lastFramePresentedAt: number | null = null;
  #lastInputAck: SerializedAckMessage | null = null;
  #end: EndMessage | null = null;
  #errors: string[] = [];
  #waiters: PendingMarkerWaiter[] = [];
  #closed = false;
  #statusEl: HTMLElement | null;

  constructor(
    wsUrl: string,
    wsProtocols: string[],
    mountEl: HTMLElement,
    statusEl: HTMLElement | null,
  ) {
    this.#statusEl = statusEl;
    if (!WebCodecsVideoDecoder.isSupported) {
      throw new Error("WebCodecs VideoDecoder is not supported in this browser");
    }

    this.#probeCanvas = document.createElement("canvas");
    const probeCtx = this.#probeCanvas.getContext("2d", { willReadFrequently: true });
    if (!probeCtx) {
      throw new Error("failed to create 2D probe canvas context");
    }
    this.#probeCtx = probeCtx;

    let renderer: InsertableStreamVideoFrameRenderer | BitmapVideoFrameRenderer;
    if (InsertableStreamVideoFrameRenderer.isSupported) {
      const video = document.createElement("video");
      video.id = "screen-display";
      video.muted = true;
      video.autoplay = true;
      video.playsInline = true;
      video.style.display = "block";
      video.style.cursor = "crosshair";
      video.style.touchAction = "none";
      video.style.userSelect = "none";
      mountEl.appendChild(video);
      this.#videoEl = video;
      this.#displayEl = video;
      this.#rendererKind = "insertable-stream-video";
      renderer = new InsertableStreamVideoFrameRenderer(video);
    } else {
      const canvas = document.createElement("canvas");
      canvas.id = "screen-display";
      canvas.style.display = "block";
      canvas.style.cursor = "crosshair";
      canvas.style.touchAction = "none";
      canvas.style.userSelect = "none";
      mountEl.appendChild(canvas);
      this.#displayEl = canvas;
      this.#rendererKind = "bitmap-canvas";
      renderer = new BitmapVideoFrameRenderer(canvas);
    }

    this.#decoder = new WebCodecsVideoDecoder({
      codec: CODEC_H264,
      renderer,
    });
    this.#writer = this.#decoder.writable.getWriter() as WritableStreamDefaultWriter<unknown>;

    this.#bindPointerInput(this.#displayEl);
    this.#startFrameObserver();

    this.#ws = new WebSocket(wsUrl, wsProtocols);
    this.#ws.binaryType = "arraybuffer";
    this.#ws.addEventListener("open", () => {
      this.#connected = true;
      this.#updateStatus();
    });
    this.#ws.addEventListener("message", (ev) => {
      if (!(ev.data instanceof ArrayBuffer)) {
        this.#recordError("received non-binary WebSocket frame");
        return;
      }
      this.#onWireFrame(new Uint8Array(ev.data));
    });
    this.#ws.addEventListener("error", () => {
      this.#recordError("WebSocket transport error");
    });
    this.#ws.addEventListener("close", () => {
      this.#connected = false;
      for (const [, p] of this.#pendingEchoes) {
        p.reject(new Error("WebSocket closed before echo reply"));
      }
      this.#pendingEchoes.clear();
      this.#updateStatus();
    });

    this.#creditTimer = window.setInterval(() => {
      this.#flushStandaloneCredit();
    }, STANDALONE_CREDIT_INTERVAL_MS);
  }

  getState(): ConsumerState {
    return {
      connected: this.#connected,
      rendererKind: this.#rendererKind,
      hello: this.#hello,
      videoPackets: this.#videoPackets,
      decodedFrames: this.#decoder.framesRendered,
      videoFrameCallbacks: this.#videoFrameCallbacks,
      rafCallbacks: this.#rafCallbacks,
      echoRttMs: this.#echoRttMs,
      lastPixelRGB: this.#lastPixelRGB,
      lastPointerDownAt: this.#lastPointerDownAt,
      lastFramePresentedAt: this.#lastFramePresentedAt,
      lastInputAck: this.#lastInputAck,
      end: this.#end,
      errors: [...this.#errors],
    };
  }

  samplePixel(nx = 0.5, ny = 0.5): [number, number, number] | null {
    let srcW = 0;
    let srcH = 0;
    if (this.#videoEl) {
      srcW = this.#videoEl.videoWidth;
      srcH = this.#videoEl.videoHeight;
      if (srcW === 0 || srcH === 0) return null;
      if (this.#probeCanvas.width !== srcW || this.#probeCanvas.height !== srcH) {
        this.#probeCanvas.width = srcW;
        this.#probeCanvas.height = srcH;
      }
      this.#probeCtx.drawImage(this.#videoEl, 0, 0, srcW, srcH);
    } else if (this.#displayEl instanceof HTMLCanvasElement) {
      srcW = this.#displayEl.width;
      srcH = this.#displayEl.height;
      if (srcW === 0 || srcH === 0) return null;
      if (this.#probeCanvas.width !== srcW || this.#probeCanvas.height !== srcH) {
        this.#probeCanvas.width = srcW;
        this.#probeCanvas.height = srcH;
      }
      this.#probeCtx.drawImage(this.#displayEl, 0, 0, srcW, srcH);
    } else {
      return null;
    }

    const px = Math.min(srcW - 1, Math.max(0, Math.floor(nx * srcW)));
    const py = Math.min(srcH - 1, Math.max(0, Math.floor(ny * srcH)));
    const data = this.#probeCtx.getImageData(px, py, 1, 1).data;
    return [data[0]!, data[1]!, data[2]!];
  }

  measureEcho(): Promise<{ nonce: string; rttMs: number }> {
    const nonce = this.#nextEchoNonce++;
    const sentAt = performance.now();
    return new Promise((resolve, reject) => {
      if (this.#ws.readyState !== WebSocket.OPEN) {
        reject(new Error("WebSocket is not open"));
        return;
      }
      this.#pendingEchoes.set(nonce, { sentAt, resolve, reject });
      this.#ws.send(encodeControlRecord({ op: "echo", nonce }));
    });
  }

  waitForPixelMarker(filter: PixelFilter, timeoutMs = 10_000): Promise<MarkerObservation> {
    if (filter.afterNextPointerDown) {
      return this.#waitForMarker(filter, -Infinity, this.#pointerDownSeq + 1, timeoutMs);
    }
    return this.#waitForMarker(filter, -Infinity, null, timeoutMs);
  }

  waitForNextMarkerAfterPointerDown(
    filter: PixelFilter,
    timeoutMs = 10_000,
  ): Promise<MarkerObservation> {
    const minPresentedAt = this.#lastPointerDownAt ?? performance.now();
    const reqSeq = this.#lastPointerDownAt !== null ? this.#pointerDownSeq : this.#pointerDownSeq + 1;
    return this.#waitForMarker(filter, minPresentedAt, reqSeq, timeoutMs);
  }

  close(): void {
    if (this.#closed) return;
    this.#closed = true;
    window.clearInterval(this.#creditTimer);
    for (const w of this.#waiters) {
      window.clearTimeout(w.timer);
      w.reject(new Error("consumer closed"));
    }
    this.#waiters = [];
    try {
      this.#ws.close();
    } catch {
      // ignore
    }
    try {
      this.#decoder.dispose();
    } catch {
      // ignore
    }
  }

  #waitForMarker(
    filter: PixelFilter,
    minPresentedAt: number,
    requiredPointerDownSeq: number | null,
    timeoutMs: number,
  ): Promise<MarkerObservation> {
    return new Promise((resolve, reject) => {
      // Never reuse a stale cached frame when waiting on a post-pointerdown
      // marker transition; always resolve from a fresh frame callback!
      const timer = window.setTimeout(() => {
        const idx = this.#waiters.findIndex((w) => w.timer === timer);
        if (idx >= 0) this.#waiters.splice(idx, 1);
        reject(
          new Error(
            `timed out waiting for pixel marker after ${timeoutMs}ms (lastRGB=${JSON.stringify(this.#lastPixelRGB)}, rvfc=${this.#videoFrameCallbacks}, raf=${this.#rafCallbacks})`,
          ),
        );
      }, timeoutMs);

      this.#waiters.push({
        filter,
        minPresentedAt,
        requiredPointerDownSeq,
        resolve,
        reject,
        timer,
      });
    });
  }

  #startFrameObserver(): void {
    const video = this.#videoEl;
    if (video && typeof video.requestVideoFrameCallback === "function") {
      const onFrame: VideoFrameRequestCallback = (now, metadata) => {
        if (this.#closed) return;
        this.#videoFrameCallbacks++;
        const presentedAt =
          typeof metadata.presentationTime === "number" && Number.isFinite(metadata.presentationTime)
            ? metadata.presentationTime
            : now;
        this.#onPresentedFrame(presentedAt, metadata.mediaTime, true);
        video.requestVideoFrameCallback(onFrame);
      };
      video.requestVideoFrameCallback(onFrame);
      return;
    }

    const onRaf = (now: number) => {
      if (this.#closed) return;
      if (this.#decoder.framesRendered > 0) {
        this.#rafCallbacks++;
        this.#onPresentedFrame(now, null, false);
      }
      window.requestAnimationFrame(onRaf);
    };
    window.requestAnimationFrame(onRaf);
  }

  #onPresentedFrame(presentedAt: number, mediaTime: number | null, usedRVFC: boolean): void {
    const center = this.samplePixel(0.5, 0.5);
    if (!center) return;
    this.#lastPixelRGB = center;
    this.#lastFramePresentedAt = presentedAt;

    if (this.#waiters.length > 0) {
      const remaining: PendingMarkerWaiter[] = [];
      for (const w of this.#waiters) {
        if (w.requiredPointerDownSeq !== null) {
          if (this.#pointerDownSeq < w.requiredPointerDownSeq) {
            remaining.push(w);
            continue;
          }
          if (this.#lastPointerDownAt === null || presentedAt < this.#lastPointerDownAt) {
            remaining.push(w);
            continue;
          }
        }
        if (presentedAt < w.minPresentedAt) {
          remaining.push(w);
          continue;
        }
        const rgb =
          w.filter.nx === undefined && w.filter.ny === undefined
            ? center
            : this.samplePixel(w.filter.nx ?? 0.5, w.filter.ny ?? 0.5);
        if (rgb && matchesFilter(rgb, w.filter)) {
          window.clearTimeout(w.timer);
          w.resolve({
            presentedAt,
            pointerDownAt: this.#lastPointerDownAt,
            pointerToDisplayedMs:
              this.#lastPointerDownAt !== null ? presentedAt - this.#lastPointerDownAt : null,
            rgb,
            videoFrameCallbacks: this.#videoFrameCallbacks,
            rafCallbacks: this.#rafCallbacks,
            usedRequestVideoFrameCallback: usedRVFC,
            mediaTime,
          });
        } else {
          remaining.push(w);
        }
      }
      this.#waiters = remaining;
    }
    this.#updateStatus();
  }

  #onWireFrame(bytes: Uint8Array): void {
    try {
      const { record } = decodeRawRecord(bytes, 0);
      const decoded = decodeRecord(record);
      switch (decoded.kind) {
        case "hello":
          this.#onHello(decoded.value);
          break;
        case "video":
          this.#onVideo(decoded.value);
          break;
        case "ack":
          this.#onAck(decoded.value);
          break;
        case "end":
          this.#end = decoded.value;
          this.#updateStatus();
          break;
        default:
          break;
      }
    } catch (err) {
      this.#recordError(err instanceof Error ? err.message : String(err));
    }
  }

  #onHello(hello: HelloMessage): void {
    if (hello.protocol !== WIRE_PROTOCOL) {
      this.#recordError(`unsupported protocol ${hello.protocol}`);
      this.close();
      return;
    }
    const epochChanged = this.#hello !== null && this.#hello.epoch !== hello.epoch;
    this.#hello = hello;
    if (epochChanged) {
      this.#feedState.awaitingKeyframe = true;
    }
    if (!this.#subscribed) {
      this.#subscribed = true;
      void this.#bootstrapStream();
    }
    this.#updateStatus();
  }

  async #bootstrapStream(): Promise<void> {
    try {
      const echo = await this.measureEcho();
      this.#echoRttMs = echo.rttMs;
      if (this.#ws.readyState !== WebSocket.OPEN) return;
      this.#ws.send(encodeControlRecord({ op: "stream" }));
      this.#ws.send(
        encodeControlRecord({
          op: "credit",
          rtt_ms: Math.max(1, Math.round(echo.rttMs)),
        }),
      );
      if (this.#videoEl) {
        await this.#videoEl.play().catch(() => {
          // autoplay may already be playing
        });
      }
    } catch (err) {
      this.#recordError(err instanceof Error ? err.message : String(err));
    }
  }

  #onVideo(frame: VideoFrame): void {
    this.#videoPackets++;
    this.#pacer.noteReceived(frame.seq);
    this.#flushStandaloneCredit();
    feedVideoFrameToWebCodecs(frame, this.#feedState, this.#writer, (msg) =>
      this.#recordError(msg),
    );
  }

  #onAck(ack: AckMessage): void {
    if (ack.echo_nonce !== undefined) {
      const pending = this.#pendingEchoes.get(ack.echo_nonce);
      if (pending) {
        this.#pendingEchoes.delete(ack.echo_nonce);
        const rttMs = performance.now() - pending.sentAt;
        this.#echoRttMs = rttMs;
        pending.resolve({ nonce: ack.echo_nonce.toString(10), rttMs });
      }
      return;
    }
    this.#lastInputAck = serializeAck(ack);
    if (!ack.ok) {
      this.#recordError(`input ack failed (${ack.code ?? "unknown"}): ${ack.message ?? ""}`);
    }
    this.#updateStatus();
  }

  #flushStandaloneCredit(): void {
    if (this.#ws.readyState !== WebSocket.OPEN) return;
    const seq = this.#pacer.takeStandalone();
    if (seq !== null && seq > 0n) {
      this.#ws.send(encodeAckRecord({ seq, ok: true }));
    }
  }

  #bindPointerInput(el: HTMLElement): void {
    const activePointers = new Set<number>();
    // A view-rights session is read-only in the page too: no capture, no
    // pointer state, no input records (the bridge and host refuse them anyway).
    const inputAllowed = (): boolean =>
      this.#hello?.rights === "interact" || this.#hello?.rights === "debug";

    const sendTouch = (
      ev: PointerEvent,
      action: "down" | "move" | "up" | "cancel",
    ): void => {
      if (!this.#hello || !inputAllowed() || this.#ws.readyState !== WebSocket.OPEN) return;
      const rect = el.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return;

      const nx = Math.min(1, Math.max(0, (ev.clientX - rect.left) / rect.width));
      const ny = Math.min(1, Math.max(0, (ev.clientY - rect.top) / rect.height));
      const x = Math.round(nx * this.#hello.width);
      const y = Math.round(ny * this.#hello.height);

      if (action === "down") {
        this.#lastPointerDownAt = performance.now();
        this.#pointerDownSeq++;
      }
      const id = ++this.#nextInputId;
      const creditSeq = this.#pacer.takePiggyback();
      const record = encodeInputRecord({
        id,
        epoch: this.#hello.epoch,
        op: "touch",
        action,
        pointer_id: BigInt(ev.pointerId || 1),
        x,
        y,
        width: this.#hello.width,
        height: this.#hello.height,
        pressure: action === "down" || action === "move" ? 1 : 0,
        credit_seq: creditSeq > 0n ? creditSeq : undefined,
      });
      this.#ws.send(record);
    };

    el.addEventListener("pointerdown", (ev) => {
      if (!inputAllowed()) return;
      ev.preventDefault();
      activePointers.add(ev.pointerId);
      try {
        el.setPointerCapture(ev.pointerId);
      } catch {
        // ignore synthetic events without capture support
      }
      sendTouch(ev, "down");
    });

    el.addEventListener("pointermove", (ev) => {
      if (!activePointers.has(ev.pointerId)) return;
      ev.preventDefault();
      sendTouch(ev, "move");
    });

    el.addEventListener("pointerup", (ev) => {
      if (!activePointers.has(ev.pointerId)) return;
      ev.preventDefault();
      activePointers.delete(ev.pointerId);
      sendTouch(ev, "up");
    });

    el.addEventListener("pointercancel", (ev) => {
      if (!activePointers.has(ev.pointerId)) return;
      activePointers.delete(ev.pointerId);
      sendTouch(ev, "cancel");
    });
  }

  #recordError(msg: string): void {
    this.#errors.push(msg);
    this.#updateStatus();
  }

  #updateStatus(): void {
    if (!this.#statusEl) return;
    this.#statusEl.textContent = JSON.stringify({
      connected: this.#connected,
      renderer: this.#rendererKind,
      epoch: this.#hello?.epoch ?? null,
      size: this.#hello ? `${this.#hello.width}x${this.#hello.height}` : null,
      videoPackets: this.#videoPackets,
      videoFrameCallbacks: this.#videoFrameCallbacks,
      rafCallbacks: this.#rafCallbacks,
      rgb: this.#lastPixelRGB,
      errors: this.#errors.length,
    });
  }
}

/** WebSocket subprotocol negotiated with the Go loopback bridge (internal/screenui). */
const WS_SUBPROTOCOL = "device-slot-screen.v1";

/**
 * Reads the single-use `#boot=` fragment and scrubs it from the address bar
 * before any network request, so a reload or history entry never replays it.
 */
function extractBootToken(): string {
  const hash = window.location.hash.startsWith("#")
    ? window.location.hash.slice(1)
    : window.location.hash;
  const boot = new URLSearchParams(hash).get("boot") ?? "";
  if (window.location.hash !== "") {
    window.history.replaceState(null, "", window.location.pathname + window.location.search);
  }
  return boot;
}

/** Exchanges the single-use boot token for an in-memory session token. */
async function exchangeBootToken(boot: string): Promise<string> {
  const res = await fetch("/api/session", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ boot }),
    credentials: "omit",
    cache: "no-store",
  });
  const body = (await res.json().catch(() => ({}))) as { token?: unknown; error?: unknown };
  if (!res.ok || typeof body.token !== "string" || body.token === "") {
    throw new Error(
      typeof body.error === "string" ? body.error : `session exchange failed (HTTP ${res.status})`,
    );
  }
  return body.token;
}

function showFatal(statusEl: HTMLElement | null, msg: string): void {
  if (statusEl) statusEl.textContent = msg;
}

async function boot(): Promise<void> {
  const mount = document.getElementById("screen-mount");
  const status = document.getElementById("screen-status");
  if (!mount) {
    throw new Error("missing #screen-mount container");
  }
  const bootToken = extractBootToken();
  if (!bootToken) {
    showFatal(status, "This page link was already used. Run `device-slot screen ui` again for a fresh link.");
    return;
  }
  let session: string;
  try {
    session = await exchangeBootToken(bootToken);
  } catch (err) {
    showFatal(status, `Could not start the screen session: ${err instanceof Error ? err.message : String(err)}`);
    return;
  }
  const wsUrl = `ws://${window.location.host}/ws`;
  const consumer = new ReferenceScreenConsumer(
    wsUrl,
    [WS_SUBPROTOCOL, `auth.${session}`],
    mount,
    status,
  );
  window.__dsScreen = {
    getState: () => consumer.getState(),
    samplePixel: (nx?: number, ny?: number) => consumer.samplePixel(nx, ny),
    measureEcho: () => consumer.measureEcho(),
    waitForPixelMarker: (filter: PixelFilter, timeoutMs?: number) =>
      consumer.waitForPixelMarker(filter, timeoutMs),
    waitForNextMarkerAfterPointerDown: (filter: PixelFilter, timeoutMs?: number) =>
      consumer.waitForNextMarkerAfterPointerDown(filter, timeoutMs),
    decodeConformanceVideoVectors,
    close: () => consumer.close(),
  };
}

function startBoot(): void {
  void boot().catch((err: unknown) => {
    showFatal(document.getElementById("screen-status"), err instanceof Error ? err.message : String(err));
  });
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", startBoot, { once: true });
} else {
  startBoot();
}
