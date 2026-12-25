import {
  BitmapVideoFrameRenderer,
  InsertableStreamVideoFrameRenderer,
} from "@yume-chan/scrcpy-decoder-webcodecs";
import { ScreenDecoder, type FrameSink } from "./decoder.js";
import {
  MJPEGDecoder,
  createMJPEGCanvasSink,
  type MJPEGCanvasSink,
} from "./mjpeg_decoder.js";
import type {
  ConsumerState,
  MarkerObservation,
  PixelFilter,
  RendererKind,
  SerializedAckMessage,
  VectorDecodeResult,
} from "./types.js";
import {
  CONSUMED_ACK_DELAY_MS,
  ConsumedWatermark,
  WIRE_PROTOCOL,
  decodeRawRecord,
  decodeRecord,
  encodeAckRecord,
  encodeControlRecord,
  encodeInputRecord,
  type AckMessage,
  type EndMessage,
  type HelloMessage,
  type InputMessageInput,
  type VideoFrame,
  type StatusMessage,
} from "./wire.js";
import {
  MAX_SCROLL,
  MAX_TEXT_BYTES,
  RTT_PROBE_INTERVAL_MS,
  WHEEL_PIXELS_PER_UNIT,
  isRetryableWsCloseCode,
  nextWsReconnectDelayMs,
  splitUTF8,
  validateHelloTransition,
  wheelToScroll,
} from "./shell.js";

/**
 * Test-only pixel probes (spec §12: zero production readback). Playwright
 * sets `window.__dsScreenProbes` before the page loads; production never
 * reads pixels back.
 */
function pixelProbesEnabled(): boolean {
  return typeof window !== "undefined" && window.__dsScreenProbes === true;
}

/** Fresh keyframe requests after an overflow are spaced at least this far apart. */
const KEYFRAME_REQUEST_INTERVAL_MS = 1000;

interface PendingMarkerWaiter {
  filter: PixelFilter;
  minPresentedAt: number;
  requiredPointerDownSeq: number | null;
  resolve: (obs: MarkerObservation) => void;
  reject: (err: Error) => void;
  timer: number;
}

interface DevicePoint {
  x: number;
  y: number;
  width: number;
  height: number;
  epoch: number;
}

/** The least time between two raw moves of one pointer (at most 125 Hz on the wire). */
const RAW_MOVE_INTERVAL_MS = 8;

interface PendingTouchMove extends DevicePoint {
  wirePointerId: bigint;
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
 * Standalone conformance verifier: decodes raw `device-slot-screen/1` wire
 * record hex strings directly with `@yume-chan/scrcpy-decoder-webcodecs` in
 * Chromium and returns the decoded dimensions, frame count, and center RGB.
 */
export async function decodeConformanceVideoVectors(
  wireHexRecords: string[],
): Promise<VectorDecodeResult> {
  if (!pixelProbesEnabled()) {
    throw new Error("pixel probes are disabled (test-only)");
  }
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

  const decoder = new ScreenDecoder(renderer, {
    onConsumed: () => {},
    onDrawn: () => {},
    onNeedKeyframe: () => {},
    onError: (msg) => errors.push(msg),
  });

  try {
    for (const hex of wireHexRecords) {
      const { record } = decodeRawRecord(hexToBytes(hex), 0);
      const decoded = decodeRecord(record);
      if (decoded.kind !== "video") {
        throw new Error(`expected video record, got ${decoded.kind}`);
      }
      decoder.feed(decoded.value);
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
    decoder.dispose();
  }
}

/** An owed request lost with a screen lane (ack `interrupted`): not an error. */
export class InterruptedError extends Error {
  constructor() {
    super("interrupted by a screen lane switch");
    this.name = "InterruptedError";
  }
}

export class ReferenceScreenConsumer {
  #wsUrl: string;
  #wsProtocols: string[];
  #ws!: WebSocket;
  #mountEl: HTMLElement;
  #h264Decoder: ScreenDecoder | null = null;
  #mjpegDecoder: MJPEGDecoder | null = null;
  #mjpegSink: MJPEGCanvasSink | null = null;
  #mountedCodec: "h264" | "mjpeg" | null = null;
  #videoEl: HTMLVideoElement | null = null;
  #displayEl: HTMLElement | null = null;
  #rendererKind: RendererKind = "pending";
  #probeCanvas: HTMLCanvasElement | null = null;
  #probeCtx: CanvasRenderingContext2D | null = null;
  #pendingDisplaySize: { width: number; height: number } | null = null;

  #water = new ConsumedWatermark(() => performance.now());
  #creditTimer: number;
  #rttTimer: number;
  #onVisibilityChange: () => void;
  #probes = pixelProbesEnabled();
  #keyframeRequests = 0;
  #lastKeyframeRequestAt = -Infinity;
  #nextInputId = 0n;
  #nextEchoNonce = 1n;
  #pendingEchoes = new Map<
    bigint,
    { sentAt: number; resolve: (res: { nonce: string; rttMs: number }) => void; reject: (err: Error) => void }
  >();

  #hello: HelloMessage | null = null;
  #connected = false;
  #everOpened = false;
  #socketOpenedAt: number | null = null;
  #socketHasHello = false;
  #reconnecting = false;
  #reconnectTimer: number | null = null;
  #reconnectAttempt = 0;
  #reconnectEpisodeStartMs: number | null = null;
  #wsReconnects = 0;
  #wsDisconnects = 0;
  #transportClosed = false;
  #subscribed = false;
  #videoPackets = 0;
  #videoFrameCallbacks = 0;
  #rafCallbacks = 0;
  #echoRttMs: number | null = null;
  #lastPixelRGB: [number, number, number] | null = null;
  #pixelDirty = false;
  #lastPointerDownAt: number | null = null;
  #pointerDownSeq = 0;
  #lastFramePresentedAt: number | null = null;
  #lastInputAck: SerializedAckMessage | null = null;
  #end: EndMessage | null = null;
  /** Transient carrier/boot status (record 0x07); null until the first one. */
  #carrierStatus: StatusMessage | null = null;
  /** Input is held from a reconnect until the new generation renders a frame. */
  #inputHeld = false;
  /**
   * Whether the current stream generation has a frame on screen. Each
   * generation decodes on its own decoder, so a draw by the current decoder
   * is by construction a frame of the current generation (never a frame still
   * queued from the previous one).
   */
  #genRendered = true;
  /**
   * On the video element path a drawn frame is only handed to the track:
   * input waits until the element presents a frame submitted after the
   * current generation's first draw started (presentation time on the same
   * clock), never a frame of the previous generation still on screen.
   */
  #genPresented = true;
  #genDrawStart = 0;
  #decoderGen = 0;
  /** Cumulative stats from retired generation decoders. */
  #framesBase = 0;
  #mjpegMaxInFlight = 0;
  #mjpegBitmapsClosedBase = 0;
  #mjpegStaleDroppedBase = 0;
  #renderer: InsertableStreamVideoFrameRenderer | BitmapVideoFrameRenderer | null = null;
  #streamGenChanges = 0;
  #interruptedAcks = 0;
  #errors: string[] = [];
  #waiters: PendingMarkerWaiter[] = [];
  #closed = false;
  #statusEl: HTMLElement | null;
  #statusDirty = false;
  #statusRafId: number | null = null;
  #pointerMoveRafId: number | null = null;
  #wheelRafId: number | null = null;
  #resetInputState: (() => void) | null = null;
  /** Called after every state change the UI shell may render. */
  onChange: (() => void) | null = null;

  constructor(
    wsUrl: string,
    wsProtocols: string[],
    mountEl: HTMLElement,
    statusEl: HTMLElement | null,
  ) {
    // Lazy renderer mount (v1.0.0 spec §6): neither WebCodecs VideoDecoder nor
    // Canvas2D is constructed until the host's RecordHello names `codec`.
    this.#wsUrl = wsUrl;
    this.#wsProtocols = [...wsProtocols];
    this.#mountEl = mountEl;
    this.#statusEl = statusEl;

    this.#connectWebSocket(false);

    this.#creditTimer = window.setInterval(() => {
      this.#flushStandaloneCredit();
    }, CONSUMED_ACK_DELAY_MS / 4);

    this.#rttTimer = window.setInterval(() => {
      this.#maybePeriodicRttProbe();
    }, RTT_PROBE_INTERVAL_MS);

    // A visibility resume fast-forwards to live (spec §12).
    this.#onVisibilityChange = () => {
      if (document.visibilityState === "visible") this.#requestKeyframe(true);
    };
    document.addEventListener("visibilitychange", this.#onVisibilityChange);
  }

  #cancelReconnect(): void {
    if (this.#reconnectTimer !== null) {
      window.clearTimeout(this.#reconnectTimer);
      this.#reconnectTimer = null;
    }
  }

  #connectWebSocket(isReconnect: boolean): void {
    if (this.#closed || this.#end !== null) return;
    if (isReconnect) {
      this.#wsReconnects++;
    }
    this.#socketOpenedAt = null;
    this.#socketHasHello = false;
    const ws = new WebSocket(this.#wsUrl, this.#wsProtocols);
    ws.binaryType = "arraybuffer";
    this.#ws = ws;

    ws.addEventListener("open", () => {
      if (ws !== this.#ws || this.#closed) return;
      this.#everOpened = true;
      this.#socketOpenedAt = performance.now();
      this.#connected = true;
      if (this.#hello === null) {
        this.#reconnecting = false;
      }
      this.#scheduleStatusUpdate();
    });

    ws.addEventListener("message", (ev) => {
      if (ws !== this.#ws || this.#closed) return;
      if (!(ev.data instanceof ArrayBuffer)) {
        this.#recordError("received non-binary WebSocket frame");
        return;
      }
      this.#onWireFrame(new Uint8Array(ev.data));
    });

    ws.addEventListener("error", () => {
      // Transient drops fire "error" right before "close"; retry vs terminal
      // state is handled in "close" without polluting consumer errors.
    });

    ws.addEventListener("close", (ev) => {
      if (ws !== this.#ws) return;
      this.#connected = false;
      this.#subscribed = false;
      const openedAt = this.#socketOpenedAt;
      this.#socketOpenedAt = null;
      this.#wsDisconnects++;

      for (const [, p] of this.#pendingEchoes) {
        p.reject(new Error("WebSocket closed before echo reply"));
      }
      this.#pendingEchoes.clear();

      if (
        this.#closed ||
        this.#end !== null ||
        !this.#everOpened ||
        !isRetryableWsCloseCode(ev.code)
      ) {
        this.#cancelReconnect();
        this.#reconnecting = false;
        this.#transportClosed = true;
        this.#flushStatusNow();
        return;
      }

      const now = performance.now();
      if (
        this.#reconnectEpisodeStartMs === null ||
        (openedAt !== null && now - openedAt >= 5_000)
      ) {
        this.#reconnectEpisodeStartMs = now;
        this.#reconnectAttempt = 0;
      }
      const elapsedMs = now - this.#reconnectEpisodeStartMs;
      const delayMs = nextWsReconnectDelayMs(this.#reconnectAttempt, elapsedMs);
      if (delayMs === null) {
        this.#cancelReconnect();
        this.#reconnecting = false;
        this.#transportClosed = true;
        this.#flushStatusNow();
        return;
      }

      this.#reconnectAttempt++;
      this.#resetInputState?.();
      if (this.#hello !== null) {
        this.#inputHeld = true;
      }
      this.#reconnecting = true;
      this.#transportClosed = false;
      this.#cancelReconnect();
      this.#reconnectTimer = window.setTimeout(() => {
        this.#reconnectTimer = null;
        this.#connectWebSocket(true);
      }, delayMs);
      this.#flushStatusNow();
    });
  }

  #currentFramesDrawn(): number {
    return this.#framesBase + (this.#h264Decoder?.framesDrawn ?? this.#mjpegDecoder?.framesDrawn ?? 0);
  }

  /** Takes the picture of the codec before off the page; the next one mounts anew. */
  #unmountRenderer(): void {
    this.#resetInputState?.();
    this.#resetInputState = null;
    this.#framesBase = this.#currentFramesDrawn();
    this.#h264Decoder?.dispose();
    this.#h264Decoder = null;
    if (this.#mjpegDecoder) {
      this.#mjpegDecoder.dispose();
      this.#mjpegMaxInFlight = Math.max(this.#mjpegMaxInFlight, this.#mjpegDecoder.maxInFlight);
      this.#mjpegBitmapsClosedBase += this.#mjpegDecoder.bitmapsClosed;
      this.#mjpegStaleDroppedBase += this.#mjpegDecoder.staleDropped;
      this.#mjpegDecoder = null;
    }
    this.#decoderGen++;
    this.#displayEl?.remove();
    this.#displayEl = null;
    this.#videoEl = null;
    this.#renderer = null;
    this.#mjpegSink = null;
    this.#mountedCodec = null;
  }

  #mountRenderer(hello: HelloMessage): void {
    if (this.#mountedCodec !== null) return;
    if (hello.codec === "h264") {
      if (typeof VideoDecoder === "undefined") {
        throw new Error("WebCodecs VideoDecoder is not supported in this browser");
      }
      let renderer: InsertableStreamVideoFrameRenderer | BitmapVideoFrameRenderer;
      if (InsertableStreamVideoFrameRenderer.isSupported) {
        const video = document.createElement("video");
        video.id = "screen-display";
        video.muted = true;
        video.autoplay = true;
        video.playsInline = true;
        this.#mountEl.appendChild(video);
        this.#videoEl = video;
        this.#displayEl = video;
        this.#rendererKind = "insertable-stream-video";
        renderer = new InsertableStreamVideoFrameRenderer(video);
      } else {
        const canvas = document.createElement("canvas");
        canvas.id = "screen-display";
        this.#mountEl.appendChild(canvas);
        this.#displayEl = canvas;
        this.#rendererKind = "bitmap-canvas";
        renderer = new BitmapVideoFrameRenderer(canvas);
      }
      this.#renderer = renderer;
      this.#mountedCodec = "h264";
      this.#h264Decoder = this.#newH264Decoder();
    } else if (hello.codec === "mjpeg") {
      const canvas = document.createElement("canvas");
      canvas.id = "screen-display";
      this.#mjpegSink = createMJPEGCanvasSink(canvas);
      this.#mountEl.appendChild(canvas);
      this.#displayEl = canvas;
      this.#rendererKind = "mjpeg-canvas";
      this.#mountedCodec = "mjpeg";
      this.#mjpegDecoder = this.#newMJPEGDecoder(hello.epoch);
    } else {
      throw new Error(`unsupported screen codec ${hello.codec}`);
    }

    if (this.#pendingDisplaySize && this.#displayEl) {
      this.#displayEl.style.width = `${this.#pendingDisplaySize.width}px`;
      this.#displayEl.style.height = `${this.#pendingDisplaySize.height}px`;
    }
    this.#bindPointerInput(this.#displayEl!);
    this.#startFrameObserver();
  }

  getState(resolvePixel = true): ConsumerState {
    if (
      resolvePixel &&
      this.#probes &&
      (this.#pixelDirty || (this.#lastPixelRGB === null && this.#lastFramePresentedAt !== null))
    ) {
      this.#refreshCenterPixel();
    }
    const activeH264 = this.#h264Decoder;
    const activeMJPEG = this.#mjpegDecoder;
    return {
      connected: this.#connected,
      reconnecting: this.#reconnecting,
      wsReconnects: this.#wsReconnects,
      wsDisconnects: this.#wsDisconnects,
      transportClosed: this.#transportClosed,
      rendererKind: this.#rendererKind,
      hello: this.#hello,
      videoPackets: this.#videoPackets,
      decodedFrames: this.#currentFramesDrawn(),
      videoFrameCallbacks: this.#videoFrameCallbacks,
      rafCallbacks: this.#rafCallbacks,
      echoRttMs: this.#echoRttMs,
      lastPixelRGB: this.#lastPixelRGB,
      lastPointerDownAt: this.#lastPointerDownAt,
      lastFramePresentedAt: this.#lastFramePresentedAt,
      lastInputAck: this.#lastInputAck,
      end: this.#end,
      errors: [...this.#errors],
      streamGen: this.#hello?.stream_gen ?? null,
      streamGenChanges: this.#streamGenChanges,
      carrierStatus: this.#carrierStatus,
      inputHeld: this.#inputHeld,
      interruptedAcks: this.#interruptedAcks,
      consumedSeq: this.#water.consumed.toString(10),
      decoderMaxQueue: activeH264?.maxQueue ?? activeMJPEG?.maxQueue ?? 0,
      decoderMaxPending: activeH264?.maxPending ?? activeMJPEG?.maxPending ?? 0,
      decoderMaxIngress: activeH264?.maxIngress ?? activeMJPEG?.maxIngress ?? 0,
      framesDropped: activeH264?.framesDropped ?? activeMJPEG?.framesDropped ?? 0,
      keyframeRequests: this.#keyframeRequests,
      mjpegMaxInFlight: Math.max(this.#mjpegMaxInFlight, activeMJPEG?.maxInFlight ?? 0),
      mjpegBitmapsClosed: this.#mjpegBitmapsClosedBase + (activeMJPEG?.bitmapsClosed ?? 0),
      mjpegStaleDropped: this.#mjpegStaleDroppedBase + (activeMJPEG?.staleDropped ?? 0),
      pixelProbes: this.#probes,
    };
  }

  /** The latest host hello, or null before the first one. */
  hello(): HelloMessage | null {
    return this.#hello;
  }

  /**
   * True while the stream is open and the host granted input rights. A
   * `view` session never sends input records (the bridge and host refuse
   * them too).
   */
  canInput(): boolean {
    const rights = this.#hello?.rights;
    return (
      (rights === "interact" || rights === "debug") &&
      this.#end === null &&
      !this.#inputHeld &&
      this.#ws.readyState === WebSocket.OPEN
    );
  }

  /** Sizes the display element in CSS pixels (the video keeps its aspect). */
  setDisplaySize(width: number, height: number): void {
    if (width <= 0 || height <= 0) return;
    this.#pendingDisplaySize = { width, height };
    if (!this.#displayEl) return;
    this.#displayEl.style.width = `${width}px`;
    this.#displayEl.style.height = `${height}px`;
  }

  /** Sends one discrete iOS hardware button op (home | volume_up | volume_down | lock). */
  sendIOSButton(op: "home" | "volume_up" | "volume_down" | "lock"): boolean {
    return this.#sendInput({ op });
  }

  /** Presses and releases one Android keycode. */
  sendKey(keycode: number, metaState = 0): boolean {
    return (
      this.#sendInput({ op: "key", action: "down", keycode, meta_state: metaState }) &&
      this.#sendInput({ op: "key", action: "up", keycode, meta_state: metaState })
    );
  }

  /** BACK, or screen-on when the display is off (scrcpy BACK_OR_SCREEN_ON). */
  sendBackOrScreenOn(): boolean {
    return (
      this.#sendInput({ op: "back_or_screen_on", action: "down" }) &&
      this.#sendInput({ op: "back_or_screen_on", action: "up" })
    );
  }

  /** Injects text, split into wire-sized UTF-8 chunks. */
  sendText(text: string): boolean {
    for (const chunk of splitUTF8(text, MAX_TEXT_BYTES)) {
      if (!this.#sendInput({ op: "text", text: chunk })) return false;
    }
    return true;
  }

  #sendInput(fields: Omit<InputMessageInput, "id" | "epoch" | "credit_seq">): boolean {
    const hello = this.#hello;
    if (!hello || !this.canInput()) return false;
    const creditSeq = this.#water.takePiggyback();
    this.#ws.send(
      encodeInputRecord({
        ...fields,
        id: ++this.#nextInputId,
        epoch: hello.epoch,
        credit_seq: creditSeq > 0n ? creditSeq : undefined,
        stream_gen: hello.stream_gen,
      }),
    );
    return true;
  }

  samplePixel(nx = 0.5, ny = 0.5): [number, number, number] | null {
    if (!this.#probes) return null;
    if (!Number.isFinite(nx) || !Number.isFinite(ny)) return null;
    let src: CanvasImageSource;
    let srcW = 0;
    let srcH = 0;
    if (this.#videoEl) {
      if (this.#videoEl.readyState < 2) return null;
      srcW = this.#videoEl.videoWidth;
      srcH = this.#videoEl.videoHeight;
      if (srcW <= 0 || srcH <= 0) return null;
      src = this.#videoEl;
    } else if (this.#displayEl instanceof HTMLCanvasElement) {
      srcW = this.#displayEl.width;
      srcH = this.#displayEl.height;
      if (srcW <= 0 || srcH <= 0) return null;
      src = this.#displayEl;
    } else {
      return null;
    }

    if (!this.#probeCanvas || !this.#probeCtx) {
      this.#probeCanvas = document.createElement("canvas");
      this.#probeCanvas.width = 1;
      this.#probeCanvas.height = 1;
      const ctx = this.#probeCanvas.getContext("2d", { willReadFrequently: true });
      if (!ctx) return null;
      ctx.globalCompositeOperation = "copy";
      this.#probeCtx = ctx;
    }
    const px = Math.min(srcW - 1, Math.max(0, Math.floor(nx * srcW)));
    const py = Math.min(srcH - 1, Math.max(0, Math.floor(ny * srcH)));
    this.#probeCtx.drawImage(src, px, py, 1, 1, 0, 0, 1, 1);
    const data = this.#probeCtx.getImageData(0, 0, 1, 1).data;
    return [data[0]!, data[1]!, data[2]!];
  }

  #hasPresentedFrameSource(): boolean {
    if (this.#videoEl) {
      return (
        this.#videoEl.readyState >= 2 &&
        this.#videoEl.videoWidth > 0 &&
        this.#videoEl.videoHeight > 0
      );
    }
    if (this.#displayEl instanceof HTMLCanvasElement) {
      return this.#displayEl.width > 0 && this.#displayEl.height > 0;
    }
    return false;
  }

  #refreshCenterPixel(): [number, number, number] | null {
    const rgb = this.samplePixel(0.5, 0.5);
    if (rgb !== null) {
      this.#lastPixelRGB = rgb;
      this.#pixelDirty = false;
    }
    return rgb;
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
      this.#ws.send(encodeControlRecord({ op: "echo", nonce, stream_gen: this.#hello?.stream_gen }));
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

  /** Immediately stops any active or pending `/ws` connection and marks transport closed. */
  terminate(): void {
    this.close();
  }

  close(): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#cancelReconnect();
    this.#reconnecting = false;
    this.#connected = false;
    this.#subscribed = false;
    this.#transportClosed = true;
    window.clearInterval(this.#creditTimer);
    window.clearInterval(this.#rttTimer);
    document.removeEventListener("visibilitychange", this.#onVisibilityChange);
    this.#resetInputState?.();
    if (this.#statusRafId !== null) {
      window.cancelAnimationFrame(this.#statusRafId);
      this.#statusRafId = null;
    }
    this.#statusDirty = false;
    for (const [, p] of this.#pendingEchoes) {
      p.reject(new Error("consumer closed"));
    }
    this.#pendingEchoes.clear();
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
      this.#h264Decoder?.dispose();
    } catch {
      // ignore
    }
    try {
      this.#mjpegDecoder?.dispose();
    } catch {
      // ignore
    }
    this.#flushStatusNow();
  }

  #waitForMarker(
    filter: PixelFilter,
    minPresentedAt: number,
    requiredPointerDownSeq: number | null,
    timeoutMs: number,
  ): Promise<MarkerObservation> {
    return new Promise((resolve, reject) => {
      if (!this.#probes) {
        reject(new Error("pixel probes are disabled (test-only)"));
        return;
      }
      // Never reuse a stale cached frame when waiting on a post-pointerdown
      // marker transition; always resolve from a fresh frame callback!
      const timer = window.setTimeout(() => {
        const idx = this.#waiters.findIndex((w) => w.timer === timer);
        if (idx >= 0) this.#waiters.splice(idx, 1);
        if (this.#pixelDirty || (this.#lastPixelRGB === null && this.#lastFramePresentedAt !== null)) {
          this.#refreshCenterPixel();
        }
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
    const el = this.#displayEl; // of one mount
    const video = this.#videoEl;
    if (video && typeof video.requestVideoFrameCallback === "function") {
      const onFrame: VideoFrameRequestCallback = (now, metadata) => {
        if (this.#closed || this.#displayEl !== el) return;
        this.#videoFrameCallbacks++;
        const presentedAt =
          typeof metadata.presentationTime === "number" && Number.isFinite(metadata.presentationTime)
            ? metadata.presentationTime
            : now;
        this.#onPresentedFrame(presentedAt, metadata.mediaTime, true);
        if (!this.#genPresented && this.#genDrawStart > 0 && presentedAt >= this.#genDrawStart) {
          this.#genPresented = true;
          this.#maybeReleaseInput();
        }
        video.requestVideoFrameCallback(onFrame);
      };
      video.requestVideoFrameCallback(onFrame);
      return;
    }

    const onRaf = (now: number) => {
      if (this.#closed || this.#displayEl !== el) return;
      if (this.#currentFramesDrawn() > 0) {
        this.#rafCallbacks++;
        this.#onPresentedFrame(now, null, false);
      }
      window.requestAnimationFrame(onRaf);
    };
    window.requestAnimationFrame(onRaf);
  }

  #onPresentedFrame(presentedAt: number, mediaTime: number | null, usedRVFC: boolean): void {
    if (!this.#hasPresentedFrameSource()) return;
    this.#lastFramePresentedAt = presentedAt;
    this.#pixelDirty = this.#probes;

    if (this.#probes && this.#waiters.length > 0) {
      let centerSampled = false;
      let center: [number, number, number] | null = null;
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
        const nx = w.filter.nx ?? 0.5;
        const ny = w.filter.ny ?? 0.5;
        let rgb: [number, number, number] | null;
        if (nx === 0.5 && ny === 0.5) {
          if (!centerSampled) {
            center = this.#refreshCenterPixel();
            centerSampled = true;
          }
          rgb = center;
        } else {
          rgb = this.samplePixel(nx, ny);
        }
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
    this.#scheduleStatusUpdate();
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
          this.#cancelReconnect();
          this.#reconnecting = false;
          this.#flushStatusNow();
          break;
        case "status":
          this.#onStatus(decoded.value);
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
    if (hello.codec !== "h264" && hello.codec !== "mjpeg") {
      this.#recordError(`unsupported codec ${hello.codec}`);
      this.close();
      return;
    }
    const isSocketFirstHello = !this.#socketHasHello;
    const transition = validateHelloTransition(this.#hello, hello, isSocketFirstHello);
    if (!transition.ok) {
      this.#recordError(transition.error);
      this.close();
      return;
    }
    const remount = this.#mountedCodec !== hello.codec;
    if (remount) {
      try {
        this.#unmountRenderer();
        this.#mountRenderer(hello);
      } catch (err) {
        this.#recordError(err instanceof Error ? err.message : String(err));
        this.close();
        return;
      }
    }
    const wasReconnecting = this.#reconnecting;
    this.#socketHasHello = true;
    this.#reconnecting = false;
    this.#reconnectAttempt = 0;
    this.#reconnectEpisodeStartMs = null;

    const { genChanged, epochChanged, resetStreamState } = transition;
    this.#hello = hello;
    if (resetStreamState) {
      // A new stream generation or a reconnected `/ws` is a new attachment of
      // the capture (v0.9.0 §11, v1.0.0 §6): restart H.264 decoder or reset the
      // single MJPEG decode scheduler in place (preserving global <= 1
      // createImageBitmap concurrency across generations, S2-3), forget old
      // credits, and drop gestures the host already released.
      if (genChanged) {
        this.#streamGenChanges++;
      }
      if (isSocketFirstHello) {
        this.#carrierStatus = null;
      }
      if (remount) {
        // Its decoder is new already.
      } else if (this.#h264Decoder) {
        this.#framesBase += this.#h264Decoder.framesDrawn;
        this.#h264Decoder.dispose();
        this.#h264Decoder = this.#newH264Decoder();
      } else if (this.#mjpegDecoder) {
        this.#mjpegDecoder.resetGeneration(hello.epoch);
      }
      this.#genRendered = false;
      this.#genDrawStart = 0;
      // The canvas shows a frame once it is drawn; the video element only
      // once it presents one (see #genPresented).
      this.#genPresented = this.#videoEl === null;
      this.#water = new ConsumedWatermark(() => performance.now());
      this.#resetInputState?.();
      this.#inputHeld = true;
    } else if (epochChanged && this.#mjpegDecoder) {
      this.#mjpegDecoder.setEpoch(hello.epoch);
    }
    if (!this.#subscribed) {
      this.#subscribed = true;
      void this.#bootstrapStream();
    } else if (genChanged) {
      void this.#probeAndReportRtt();
    }
    if (wasReconnecting) {
      this.#flushStatusNow();
    } else {
      this.#scheduleStatusUpdate();
    }
  }

  async #bootstrapStream(): Promise<void> {
    const ws = this.#ws;
    const targetGen = this.#hello?.stream_gen;
    try {
      if (this.#closed || ws !== this.#ws || ws.readyState !== WebSocket.OPEN) return;
      ws.send(encodeControlRecord({ op: "stream", stream_gen: targetGen }));
      if (this.#videoEl) {
        void this.#videoEl.play().catch(() => {
          // autoplay may already be playing
        });
      }
      await this.#probeAndReportRtt(ws, targetGen);
    } catch (err) {
      if (
        this.#closed ||
        this.#end !== null ||
        err instanceof InterruptedError ||
        this.#ws !== ws ||
        ws.readyState !== WebSocket.OPEN
      ) {
        return;
      }
      this.#recordError(err instanceof Error ? err.message : String(err));
    }
  }

  async #probeAndReportRtt(ws = this.#ws, targetGen = this.#hello?.stream_gen): Promise<void> {
    try {
      if (this.#closed || this.#end !== null || ws !== this.#ws || ws.readyState !== WebSocket.OPEN) {
        return;
      }
      const echo = await this.measureEcho();
      this.#echoRttMs = echo.rttMs;
      if (
        this.#closed ||
        this.#end !== null ||
        ws !== this.#ws ||
        ws.readyState !== WebSocket.OPEN ||
        this.#hello?.stream_gen !== targetGen
      ) {
        return;
      }
      ws.send(
        encodeControlRecord({
          op: "credit",
          rtt_ms: Math.max(1, Math.round(echo.rttMs)),
          stream_gen: targetGen,
        }),
      );
    } catch (err) {
      if (
        this.#closed ||
        this.#end !== null ||
        err instanceof InterruptedError ||
        this.#ws !== ws ||
        ws.readyState !== WebSocket.OPEN
      ) {
        return;
      }
      this.#recordError(err instanceof Error ? err.message : String(err));
    }
  }

  #maybePeriodicRttProbe(): void {
    if (
      this.#closed ||
      this.#end !== null ||
      !this.#subscribed ||
      !this.#connected ||
      this.#reconnecting ||
      this.#hello === null ||
      this.#ws.readyState !== WebSocket.OPEN ||
      this.#pendingEchoes.size > 0
    ) {
      return;
    }
    const carrier = this.#carrierStatus?.state;
    if (carrier !== undefined && carrier !== "live") return;
    void this.#probeAndReportRtt();
  }

  #onVideo(frame: VideoFrame): void {
    this.#videoPackets++;
    if (this.#h264Decoder) {
      this.#h264Decoder.feed(frame);
    } else if (this.#mjpegDecoder) {
      this.#mjpegDecoder.feed(frame);
    }
  }

  /** An H.264 decoder bound to the next generation, drawing through the shared renderer. */
  #newH264Decoder(): ScreenDecoder {
    const gen = ++this.#decoderGen;
    const inner = this.#renderer!;
    const sink: FrameSink = {
      setSize: (width: number, height: number) => {
        if (gen === this.#decoderGen) inner.setSize(width, height);
      },
      draw: async (frame: globalThis.VideoFrame) => {
        if (gen !== this.#decoderGen) return;
        if (this.#genDrawStart === 0) this.#genDrawStart = performance.now();
        await inner.draw(frame);
      },
    };
    return new ScreenDecoder(sink, {
      onConsumed: (seq) => {
        if (gen !== this.#decoderGen) return;
        const report = this.#water.consume(seq);
        if (report !== null) this.#sendCredit(report);
      },
      onDrawn: () => this.#onDrawn(gen),
      onNeedKeyframe: () => {
        if (gen === this.#decoderGen) this.#requestKeyframe(false);
      },
      onError: (msg) => {
        // A retired generation's decoder failing is not an error of this page.
        if (gen === this.#decoderGen) this.#recordError(msg);
      },
    });
  }

  /** An MJPEG decoder bound to the next generation, drawing through the Canvas2D sink. */
  #newMJPEGDecoder(initialEpoch: number): MJPEGDecoder {
    const gen = ++this.#decoderGen;
    const inner = this.#mjpegSink!;
    const sink: MJPEGCanvasSink = {
      setSize: (width: number, height: number) => {
        if (gen === this.#decoderGen) inner.setSize(width, height);
      },
      drawBitmap: (bitmap: ImageBitmap) => {
        if (gen !== this.#decoderGen) return;
        if (this.#genDrawStart === 0) this.#genDrawStart = performance.now();
        inner.drawBitmap(bitmap);
      },
    };
    return new MJPEGDecoder(sink, initialEpoch, {
      onConsumed: (seq) => {
        if (gen !== this.#decoderGen) return;
        const report = this.#water.consume(seq);
        if (report !== null) this.#sendCredit(report);
      },
      onDrawn: () => this.#onDrawn(gen),
      onError: (msg) => {
        if (gen === this.#decoderGen) this.#recordError(msg);
      },
    });
  }

  /**
   * Asks for a fresh keyframe (a `stream` re-request with `fresh`), at most
   * once per KEYFRAME_REQUEST_INTERVAL_MS; a visibility resume always asks.
   */
  #requestKeyframe(resume: boolean): void {
    if (!this.#subscribed || this.#end !== null || this.#ws.readyState !== WebSocket.OPEN) return;
    const now = performance.now();
    if (!resume && now - this.#lastKeyframeRequestAt < KEYFRAME_REQUEST_INTERVAL_MS) return;
    this.#lastKeyframeRequestAt = now;
    this.#keyframeRequests++;
    this.#ws.send(encodeControlRecord({ op: "stream", fresh: true, stream_gen: this.#hello?.stream_gen }));
  }

  /**
   * A frame of decoder generation `gen` was drawn. Input held across a
   * reconnect is released only once the current generation has a frame on
   * screen and the carrier is live.
   */
  #onDrawn(gen: number): void {
    if (gen !== this.#decoderGen) return;
    this.#genRendered = true;
    this.#maybeReleaseInput();
    if (this.#mountedCodec === "mjpeg") {
      this.#onPresentedFrame(performance.now(), null, false);
    }
  }

  #maybeReleaseInput(): void {
    const st = this.#carrierStatus?.state;
    if (this.#inputHeld && this.#genRendered && this.#genPresented && (st === undefined || st === "live")) {
      this.#inputHeld = false;
      this.#scheduleStatusUpdate();
    }
  }

  /** A carrier status is transient: it never ends the screen or counts as an error. */
  #onStatus(st: StatusMessage): void {
    this.#reconnectAttempt = 0;
    this.#reconnectEpisodeStartMs = null;
    this.#carrierStatus = st;
    if (st.state !== "live") {
      // Gestures in flight were released by the host; nothing new is sent
      // until the next generation is live.
      this.#resetInputState?.();
      this.#inputHeld = true;
    } else {
      this.#maybeReleaseInput();
    }
    this.#flushStatusNow();
  }

  #onAck(ack: AckMessage): void {
    if (ack.interrupted) {
      // Lost with a screen lane: not an error. An owed echo is settled as
      // interrupted; an input is simply not retried (gestures were released).
      this.#interruptedAcks++;
      if (ack.echo_nonce !== undefined) {
        const pending = this.#pendingEchoes.get(ack.echo_nonce);
        if (pending) {
          this.#pendingEchoes.delete(ack.echo_nonce);
          pending.reject(new InterruptedError());
        }
      }
      this.#scheduleStatusUpdate();
      return;
    }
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
      return;
    }
    this.#scheduleStatusUpdate();
  }

  #flushStandaloneCredit(): void {
    const seq = this.#water.due();
    if (seq !== null) this.#sendCredit(seq);
  }

  #sendCredit(seq: bigint): void {
    if (this.#ws.readyState !== WebSocket.OPEN || seq <= 0n) return;
    this.#ws.send(encodeAckRecord({ seq, ok: true, stream_gen: this.#hello?.stream_gen }));
  }

  #bindPointerInput(el: HTMLElement): void {
    const lastSentCoords = new Map<number, { x: number; y: number; epoch: number }>();
    const pendingMoves = new Map<number, PendingTouchMove>();
    const lastMoveSentAt = new Map<number, number>();
    let pendingWheelDeltaX = 0;
    let pendingWheelDeltaY = 0;
    let pendingWheelPoint: DevicePoint | null = null;

    this.#resetInputState = () => {
      if (this.#pointerMoveRafId !== null) {
        window.cancelAnimationFrame(this.#pointerMoveRafId);
        this.#pointerMoveRafId = null;
      }
      if (this.#wheelRafId !== null) {
        window.cancelAnimationFrame(this.#wheelRafId);
        this.#wheelRafId = null;
      }
      for (const pointerId of lastSentCoords.keys()) {
        try {
          if (el.hasPointerCapture(pointerId)) el.releasePointerCapture(pointerId);
        } catch {
          // the pointer may already be gone
        }
      }
      lastSentCoords.clear();
      lastMoveSentAt.clear();
      pendingMoves.clear();
      pendingWheelDeltaX = 0;
      pendingWheelDeltaY = 0;
      pendingWheelPoint = null;
    };

    // A view-rights session is read-only in the page too: no capture, no
    // pointer state, no input records (the bridge and host refuse them anyway).
    const inputAllowed = (): boolean => this.canInput();

    /** Maps a client point to device pixels for the current hello geometry. */
    const devicePoint = (ev: MouseEvent): DevicePoint | null => {
      const hello = this.#hello;
      if (!hello) return null;
      const rect = el.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return null;
      const nx = Math.min(1, Math.max(0, (ev.clientX - rect.left) / rect.width));
      const ny = Math.min(1, Math.max(0, (ev.clientY - rect.top) / rect.height));
      return {
        x: Math.round(nx * hello.width),
        y: Math.round(ny * hello.height),
        width: hello.width,
        height: hello.height,
        epoch: hello.epoch,
      };
    };

    const sendMove = (pointerId: number, mv: PendingTouchMove): void => {
      const sent = lastSentCoords.get(pointerId);
      if (!sent) return;
      if (this.#hello?.epoch !== mv.epoch) return;
      if (mv.x === sent.x && mv.y === sent.y && mv.epoch === sent.epoch) return;
      if (
        this.#sendInput({
          op: "touch",
          action: "move",
          pointer_id: mv.wirePointerId,
          x: mv.x,
          y: mv.y,
          width: mv.width,
          height: mv.height,
          pressure: 1,
        })
      ) {
        lastSentCoords.set(pointerId, { x: mv.x, y: mv.y, epoch: mv.epoch });
        lastMoveSentAt.set(pointerId, performance.now());
      }
    };

    const flushPendingMoves = (): void => {
      this.#pointerMoveRafId = null;
      if (this.#closed || pendingMoves.size === 0) {
        pendingMoves.clear();
        return;
      }
      for (const [pointerId, mv] of pendingMoves) {
        pendingMoves.delete(pointerId);
        sendMove(pointerId, mv);
      }
    };

    const scheduleMoveFlush = (): void => {
      if (this.#closed || this.#pointerMoveRafId !== null) return;
      this.#pointerMoveRafId = window.requestAnimationFrame(flushPendingMoves);
    };

    const MAX_WHEEL_CHUNKS_PER_FRAME = 4;
    const MAX_CHUNK_WHEEL_PX = MAX_SCROLL * WHEEL_PIXELS_PER_UNIT;
    const MAX_ACCUM_WHEEL_PX = MAX_WHEEL_CHUNKS_PER_FRAME * MAX_CHUNK_WHEEL_PX;

    const flushPendingWheel = (): void => {
      this.#wheelRafId = null;
      const pt = pendingWheelPoint;
      let remX = pendingWheelDeltaX;
      let remY = pendingWheelDeltaY;
      pendingWheelPoint = null;
      pendingWheelDeltaX = 0;
      pendingWheelDeltaY = 0;
      if (this.#closed || !pt || !inputAllowed()) return;
      if (this.#hello?.epoch !== pt.epoch) return;

      for (let chunk = 0; chunk < MAX_WHEEL_CHUNKS_PER_FRAME; chunk++) {
        if (remX === 0 && remY === 0) break;
        const stepX = Math.max(-MAX_CHUNK_WHEEL_PX, Math.min(MAX_CHUNK_WHEEL_PX, remX));
        const stepY = Math.max(-MAX_CHUNK_WHEEL_PX, Math.min(MAX_CHUNK_WHEEL_PX, remY));
        remX -= stepX;
        remY -= stepY;
        const { h, v } = wheelToScroll(stepX, stepY);
        if (h === 0 && v === 0) break;
        if (
          !this.#sendInput({
            op: "scroll",
            x: pt.x,
            y: pt.y,
            width: pt.width,
            height: pt.height,
            h_scroll: h,
            v_scroll: v,
          })
        ) {
          break;
        }
      }
    };

    el.addEventListener(
      "wheel",
      (ev) => {
        ev.preventDefault();
        if (!inputAllowed() || this.#hello?.platform === "ios") return;
        const pt = devicePoint(ev);
        if (!pt) return;
        const unit =
          ev.deltaMode === WheelEvent.DOM_DELTA_LINE
            ? 40
            : ev.deltaMode === WheelEvent.DOM_DELTA_PAGE
              ? el.getBoundingClientRect().height
              : 1;
        const dx = ev.deltaX * unit;
        const dy = ev.deltaY * unit;
        if (!Number.isFinite(dx) || !Number.isFinite(dy) || (dx === 0 && dy === 0)) return;
        if (pendingWheelPoint && pendingWheelPoint.epoch !== pt.epoch) {
          pendingWheelDeltaX = 0;
          pendingWheelDeltaY = 0;
        }
        pendingWheelPoint = pt;
        pendingWheelDeltaX = Math.max(
          -MAX_ACCUM_WHEEL_PX,
          Math.min(MAX_ACCUM_WHEEL_PX, pendingWheelDeltaX + dx),
        );
        pendingWheelDeltaY = Math.max(
          -MAX_ACCUM_WHEEL_PX,
          Math.min(MAX_ACCUM_WHEEL_PX, pendingWheelDeltaY + dy),
        );
        if (this.#wheelRafId === null && !this.#closed) {
          this.#wheelRafId = window.requestAnimationFrame(flushPendingWheel);
        }
      },
      { passive: false },
    );

    el.addEventListener("pointerdown", (ev) => {
      if (!inputAllowed()) return;
      ev.preventDefault();
      pendingMoves.delete(ev.pointerId);
      if (pendingMoves.size === 0 && this.#pointerMoveRafId !== null) {
        window.cancelAnimationFrame(this.#pointerMoveRafId);
        this.#pointerMoveRafId = null;
      }
      const pt = devicePoint(ev);
      if (!pt) {
        lastSentCoords.delete(ev.pointerId);
        return;
      }
      try {
        el.setPointerCapture(ev.pointerId);
      } catch {
        // ignore synthetic events without capture support
      }
      this.#lastPointerDownAt = performance.now();
      this.#pointerDownSeq++;
      const wirePointerId = BigInt(ev.pointerId || 1);
      if (
        this.#sendInput({
          op: "touch",
          action: "down",
          pointer_id: wirePointerId,
          x: pt.x,
          y: pt.y,
          width: pt.width,
          height: pt.height,
          pressure: 1,
        })
      ) {
        lastSentCoords.set(ev.pointerId, { x: pt.x, y: pt.y, epoch: pt.epoch });
      } else {
        lastSentCoords.delete(ev.pointerId);
      }
    });

    // pointermove is aligned to the next animation frame. A raw update leaves
    // at once, at most every RAW_MOVE_INTERVAL_MS per pointer; the points in
    // between stay pending for that frame. Browsers without the event keep
    // the per-frame path.
    el.addEventListener("pointerrawupdate", (raw) => {
      const ev = raw as PointerEvent;
      if (!lastSentCoords.has(ev.pointerId)) return;
      const pt = devicePoint(ev);
      if (!pt) return;
      const mv = { wirePointerId: BigInt(ev.pointerId || 1), ...pt };
      if (performance.now() - (lastMoveSentAt.get(ev.pointerId) ?? -Infinity) < RAW_MOVE_INTERVAL_MS) {
        pendingMoves.set(ev.pointerId, mv);
        scheduleMoveFlush();
        return;
      }
      pendingMoves.delete(ev.pointerId);
      sendMove(ev.pointerId, mv);
    });

    el.addEventListener("pointermove", (ev) => {
      const sent = lastSentCoords.get(ev.pointerId);
      if (!sent) return;
      ev.preventDefault();
      const pt = devicePoint(ev);
      if (!pt) return;
      if (pt.x === sent.x && pt.y === sent.y && pt.epoch === sent.epoch) {
        pendingMoves.delete(ev.pointerId);
        if (pendingMoves.size === 0 && this.#pointerMoveRafId !== null) {
          window.cancelAnimationFrame(this.#pointerMoveRafId);
          this.#pointerMoveRafId = null;
        }
        return;
      }
      const pending = pendingMoves.get(ev.pointerId);
      if (pending && pending.x === pt.x && pending.y === pt.y && pending.epoch === pt.epoch) {
        return;
      }
      pendingMoves.set(ev.pointerId, {
        wirePointerId: BigInt(ev.pointerId || 1),
        ...pt,
      });
      scheduleMoveFlush();
    });

    const finishPointer = (ev: PointerEvent, action: "up" | "cancel"): void => {
      const sent = lastSentCoords.get(ev.pointerId);
      if (!sent) return;
      if (action === "up") {
        ev.preventDefault();
      }
      lastSentCoords.delete(ev.pointerId);
      lastMoveSentAt.delete(ev.pointerId);
      const pending = pendingMoves.get(ev.pointerId);
      pendingMoves.delete(ev.pointerId);
      if (pendingMoves.size === 0 && this.#pointerMoveRafId !== null) {
        window.cancelAnimationFrame(this.#pointerMoveRafId);
        this.#pointerMoveRafId = null;
      }
      const pt = devicePoint(ev);
      if (!pt) return;
      const wirePointerId = BigInt(ev.pointerId || 1);
      if (
        pending &&
        pending.epoch === pt.epoch &&
        (pending.x !== pt.x || pending.y !== pt.y) &&
        (pending.x !== sent.x || pending.y !== sent.y || pending.epoch !== sent.epoch)
      ) {
        this.#sendInput({
          op: "touch",
          action: "move",
          pointer_id: pending.wirePointerId,
          x: pending.x,
          y: pending.y,
          width: pending.width,
          height: pending.height,
          pressure: 1,
        });
      }
      this.#sendInput({
        op: "touch",
        action,
        pointer_id: wirePointerId,
        x: pt.x,
        y: pt.y,
        width: pt.width,
        height: pt.height,
        pressure: 0,
      });
    };

    el.addEventListener("pointerup", (ev) => finishPointer(ev, "up"));
    el.addEventListener("pointercancel", (ev) => finishPointer(ev, "cancel"));
  }

  #recordError(msg: string): void {
    this.#errors.push(msg);
    this.#flushStatusNow();
  }

  #scheduleStatusUpdate(): void {
    if (this.#closed) return;
    this.#statusDirty = true;
    if (this.#statusRafId !== null) return;
    this.#statusRafId = window.requestAnimationFrame(() => {
      this.#statusRafId = null;
      if (this.#closed || !this.#statusDirty) return;
      this.#flushStatusNow();
    });
  }

  #flushStatusNow(): void {
    if (this.#statusRafId !== null) {
      window.cancelAnimationFrame(this.#statusRafId);
      this.#statusRafId = null;
    }
    this.#statusDirty = false;
    this.onChange?.();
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
      streamGen: this.#hello?.stream_gen ?? null,
      carrier: this.#carrierStatus?.state ?? null,
      endCode: this.#end?.code ?? null,
      endMessage: this.#end?.message ?? null,
    });
  }
}
