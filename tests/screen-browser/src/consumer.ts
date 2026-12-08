import {
  BitmapVideoFrameRenderer,
  InsertableStreamVideoFrameRenderer,
  WebCodecsVideoDecoder,
} from "@yume-chan/scrcpy-decoder-webcodecs";
import {
  CreditPacer,
  FlagVideoConfig,
  FlagVideoKeyFrame,
  RecordType,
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

import type {
  ConsumerState,
  MarkerObservation,
  PixelFilter,
} from "./types.js";

// H.264 FourCC ("h264") matching ScrcpyVideoCodecId.H264 without importing @yume-chan/scrcpy.
const CODEC_H264 = 0x68323634 as unknown as WebCodecsVideoDecoder.Options["codec"];

interface PendingMarkerWaiter {
  filter: PixelFilter;
  minPresentedAt: number;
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
  #nextInputId = 0;
  #nextEchoNonce = 1;
  #pendingEchoes = new Map<
    number,
    { sentAt: number; resolve: (res: { nonce: number; rttMs: number }) => void; reject: (err: Error) => void }
  >();

  #hello: HelloMessage | null = null;
  #connected = false;
  #subscribed = false;
  #configuredEpoch = 0;
  #configuredParams: Uint8Array | null = null;
  #awaitingKeyframe = true;
  #videoPackets = 0;
  #videoFrameCallbacks = 0;
  #echoRttMs: number | null = null;
  #lastPixelRGB: [number, number, number] | null = null;
  #lastPointerDownAt: number | null = null;
  #lastFramePresentedAt: number | null = null;
  #lastInputAck: AckMessage | null = null;
  #end: EndMessage | null = null;
  #errors: string[] = [];
  #waiters: PendingMarkerWaiter[] = [];
  #closed = false;
  #statusEl: HTMLElement | null;

  constructor(wsUrl: string, mountEl: HTMLElement, statusEl: HTMLElement | null) {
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

    this.#ws = new WebSocket(wsUrl);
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

  measureEcho(): Promise<{ nonce: number; rttMs: number }> {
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
    return this.#waitForMarker(filter, -Infinity, timeoutMs);
  }

  waitForNextMarkerAfterPointerDown(
    filter: PixelFilter,
    timeoutMs = 10_000,
  ): Promise<MarkerObservation> {
    const minPresentedAt = this.#lastPointerDownAt ?? performance.now();
    return this.#waitForMarker(filter, minPresentedAt, timeoutMs);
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
    timeoutMs: number,
  ): Promise<MarkerObservation> {
    return new Promise((resolve, reject) => {
      // Check current rendered frame if it already satisfies minPresentedAt.
      if (
        this.#lastFramePresentedAt !== null &&
        this.#lastFramePresentedAt >= minPresentedAt
      ) {
        const cur = this.samplePixel(filter.nx ?? 0.5, filter.ny ?? 0.5);
        if (cur && matchesFilter(cur, filter)) {
          resolve({
            presentedAt: this.#lastFramePresentedAt,
            pointerDownAt: this.#lastPointerDownAt,
            pointerToDisplayedMs:
              this.#lastPointerDownAt !== null
                ? this.#lastFramePresentedAt - this.#lastPointerDownAt
                : null,
            rgb: cur,
            videoFrameCallbacks: this.#videoFrameCallbacks,
            mediaTime: null,
          });
          return;
        }
      }

      const timer = window.setTimeout(() => {
        const idx = this.#waiters.findIndex((w) => w.timer === timer);
        if (idx >= 0) this.#waiters.splice(idx, 1);
        reject(
          new Error(
            `timed out waiting for pixel marker after ${timeoutMs}ms (lastRGB=${JSON.stringify(this.#lastPixelRGB)}, callbacks=${this.#videoFrameCallbacks})`,
          ),
        );
      }, timeoutMs);

      this.#waiters.push({
        filter,
        minPresentedAt,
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
        this.#onPresentedFrame(now, metadata.mediaTime);
        video.requestVideoFrameCallback(onFrame);
      };
      video.requestVideoFrameCallback(onFrame);
      return;
    }

    const onRaf = (now: number) => {
      if (this.#closed) return;
      if (this.#decoder.framesRendered > 0) {
        this.#videoFrameCallbacks++;
        this.#onPresentedFrame(now, null);
      }
      window.requestAnimationFrame(onRaf);
    };
    window.requestAnimationFrame(onRaf);
  }

  #onPresentedFrame(presentedAt: number, mediaTime: number | null): void {
    const center = this.samplePixel(0.5, 0.5);
    if (!center) return;
    this.#lastPixelRGB = center;
    this.#lastFramePresentedAt = presentedAt;

    if (this.#waiters.length > 0) {
      const remaining: PendingMarkerWaiter[] = [];
      for (const w of this.#waiters) {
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
      this.#awaitingKeyframe = true;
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

    const isConfig = (frame.flags & FlagVideoConfig) !== 0;
    const isKey = (frame.flags & FlagVideoKeyFrame) !== 0;

    if (isConfig) {
      this.#feedConfiguration(frame.epoch, frame.annexb);
      return;
    }

    if (isKey) {
      const { config, slices } = splitAnnexBParameterSets(frame.annexb);
      const needsConfigure =
        this.#configuredEpoch !== frame.epoch ||
        this.#configuredParams === null ||
        (config !== null && !bytesEqual(config, this.#configuredParams));

      if (needsConfigure && config !== null) {
        this.#feedConfiguration(frame.epoch, config);
        if (slices.byteLength === 0) {
          return;
        }
        this.#awaitingKeyframe = false;
        void this.#writer
          .write({
            type: "data",
            keyframe: true,
            pts: frame.ptsUs,
            data: slices,
          })
          .catch((err) => this.#recordError(String(err)));
        return;
      }

      if (this.#configuredParams === null) {
        return;
      }
      this.#awaitingKeyframe = false;
      void this.#writer
        .write({
          type: "data",
          keyframe: true,
          pts: frame.ptsUs,
          data: slices.byteLength > 0 ? slices : frame.annexb,
        })
        .catch((err) => this.#recordError(String(err)));
      return;
    }

    if (this.#awaitingKeyframe || this.#configuredParams === null) {
      return;
    }
    void this.#writer
      .write({
        type: "data",
        keyframe: false,
        pts: frame.ptsUs,
        data: frame.annexb,
      })
      .catch((err) => this.#recordError(String(err)));
  }

  #feedConfiguration(epoch: number, configBytes: Uint8Array): void {
    const copy = new Uint8Array(configBytes.byteLength);
    copy.set(configBytes);
    this.#configuredEpoch = epoch;
    this.#configuredParams = copy;
    void this.#writer
      .write({
        type: "configuration",
        data: copy,
      })
      .catch((err) => this.#recordError(String(err)));
  }

  #onAck(ack: AckMessage): void {
    if (ack.echo_nonce !== undefined) {
      const pending = this.#pendingEchoes.get(ack.echo_nonce);
      if (pending) {
        this.#pendingEchoes.delete(ack.echo_nonce);
        const rttMs = performance.now() - pending.sentAt;
        this.#echoRttMs = rttMs;
        pending.resolve({ nonce: ack.echo_nonce, rttMs });
      }
      return;
    }
    this.#lastInputAck = ack;
    if (!ack.ok) {
      this.#recordError(`input ack failed (${ack.code ?? "unknown"}): ${ack.message ?? ""}`);
    }
    this.#updateStatus();
  }

  #flushStandaloneCredit(): void {
    if (this.#ws.readyState !== WebSocket.OPEN) return;
    const seq = this.#pacer.takeStandalone();
    if (seq !== null && seq > 0) {
      this.#ws.send(encodeAckRecord({ seq, ok: true }));
    }
  }

  #bindPointerInput(el: HTMLElement): void {
    const activePointers = new Set<number>();

    const sendTouch = (
      ev: PointerEvent,
      action: "down" | "move" | "up" | "cancel",
    ): void => {
      if (!this.#hello || this.#ws.readyState !== WebSocket.OPEN) return;
      const rect = el.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return;

      const nx = Math.min(1, Math.max(0, (ev.clientX - rect.left) / rect.width));
      const ny = Math.min(1, Math.max(0, (ev.clientY - rect.top) / rect.height));
      const x = Math.round(nx * this.#hello.width);
      const y = Math.round(ny * this.#hello.height);

      if (action === "down") {
        this.#lastPointerDownAt = performance.now();
      }
      const id = ++this.#nextInputId;
      const creditSeq = this.#pacer.takePiggyback();
      const record = encodeInputRecord({
        id,
        epoch: this.#hello.epoch,
        op: "touch",
        action,
        pointer_id: ev.pointerId || 1,
        x,
        y,
        width: this.#hello.width,
        height: this.#hello.height,
        pressure: action === "down" || action === "move" ? 1 : 0,
        credit_seq: creditSeq > 0 ? creditSeq : undefined,
      });
      this.#ws.send(record);
    };

    el.addEventListener("pointerdown", (ev) => {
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
      rgb: this.#lastPixelRGB,
      errors: this.#errors.length,
    });
  }
}

function boot(): void {
  const mount = document.getElementById("screen-mount");
  const status = document.getElementById("screen-status");
  if (!mount) {
    throw new Error("missing #screen-mount container");
  }
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  const params = new URLSearchParams(window.location.search);
  const wsUrl = params.get("ws") || `${proto}//${window.location.host}/ws`;

  const consumer = new ReferenceScreenConsumer(wsUrl, mount, status);
  window.__dsScreen = {
    getState: () => consumer.getState(),
    samplePixel: (nx?: number, ny?: number) => consumer.samplePixel(nx, ny),
    measureEcho: () => consumer.measureEcho(),
    waitForPixelMarker: (filter: PixelFilter, timeoutMs?: number) =>
      consumer.waitForPixelMarker(filter, timeoutMs),
    waitForNextMarkerAfterPointerDown: (filter: PixelFilter, timeoutMs?: number) =>
      consumer.waitForNextMarkerAfterPointerDown(filter, timeoutMs),
    close: () => consumer.close(),
  };
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", boot, { once: true });
} else {
  boot();
}
