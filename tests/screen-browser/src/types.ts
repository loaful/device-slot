import type { HelloMessage, StatusMessage } from "./wire.js";

export interface SerializedAckMessage {
  id?: string;
  seq?: string;
  ok: boolean;
  code?: string;
  message?: string;
  coalesced?: boolean;
  echo_nonce?: string;
  stream_gen?: string;
  interrupted?: boolean;
}

export interface MarkerObservation {
  presentedAt: number;
  pointerDownAt: number | null;
  pointerToDisplayedMs: number | null;
  rgb: [number, number, number];
  videoFrameCallbacks: number;
  rafCallbacks: number;
  usedRequestVideoFrameCallback: boolean;
  mediaTime: number | null;
}

export type RendererKind =
  | "pending"
  | "insertable-stream-video"
  | "bitmap-canvas"
  | "mjpeg-canvas";

export interface ConsumerState {
  connected: boolean;
  reconnecting: boolean;
  wsReconnects: number;
  wsDisconnects: number;
  transportClosed: boolean;
  rendererKind: RendererKind;
  hello: HelloMessage | null;
  videoPackets: number;
  decodedFrames: number;
  videoFrameCallbacks: number;
  rafCallbacks: number;
  echoRttMs: number | null;
  lastPixelRGB: [number, number, number] | null;
  lastPointerDownAt: number | null;
  lastFramePresentedAt: number | null;
  lastInputAck: SerializedAckMessage | null;
  end: { code: string; message?: string } | null;
  errors: string[];
  /** The current Hello's stream generation. */
  streamGen: string | null;
  /** How many times a new stream generation replaced the previous one. */
  streamGenChanges: number;
  carrierStatus: StatusMessage | null;
  inputHeld: boolean;
  interruptedAcks: number;
  /** The consumed watermark (presented or dropped), as a decimal string. */
  consumedSeq: string;
  /** The largest decoder queue (`decodeQueueSize`) of the current decoder (spec §12: ≤2). */
  decoderMaxQueue: number;
  /** Most frames ever submitted and not yet output by the current decoder (≤4). */
  decoderMaxPending: number;
  /** The longest the page's ingress queue in front of the decoder got (≤120). */
  decoderMaxIngress: number;
  /** Deltas or replaced frames dropped by the decoder. */
  framesDropped: number;
  /** Fresh keyframes the page asked for after an overflow or a resume. */
  keyframeRequests: number;
  /** MJPEG: max concurrent createImageBitmap calls observed (spec §6: <= 1). */
  mjpegMaxInFlight: number;
  /** MJPEG: total ImageBitmaps explicitly closed via bitmap.close(). */
  mjpegBitmapsClosed: number;
  /** MJPEG: frames discarded due to stale epoch/generation or invalid flags. */
  mjpegStaleDropped: number;
  /** Whether test-only pixel probes are enabled (never in production). */
  pixelProbes: boolean;
}

export interface PixelFilter {
  /** Normalized sample X in [0, 1], default 0.5 */
  nx?: number;
  /** Normalized sample Y in [0, 1], default 0.5 */
  ny?: number;
  minR?: number;
  maxR?: number;
  minG?: number;
  maxG?: number;
  minB?: number;
  maxB?: number;
  /**
   * When true, ignores any currently displayed frame and waits strictly for a
   * fresh frame callback presented AFTER the next pointerdown event.
   */
  afterNextPointerDown?: boolean;
}

export interface VectorDecodeResult {
  width: number;
  height: number;
  decodedFrames: number;
  rgb: [number, number, number] | null;
  errors: string[];
}

export interface ScreenConsumerHandle {
  getState: () => ConsumerState;
  samplePixel: (nx?: number, ny?: number) => [number, number, number] | null;
  measureEcho: () => Promise<{ nonce: string; rttMs: number }>;
  waitForPixelMarker: (filter: PixelFilter, timeoutMs?: number) => Promise<MarkerObservation>;
  waitForNextMarkerAfterPointerDown: (
    filter: PixelFilter,
    timeoutMs?: number,
  ) => Promise<MarkerObservation>;
  decodeConformanceVideoVectors: (wireHexRecords: string[]) => Promise<VectorDecodeResult>;
  close: () => void;
}

declare global {
  interface Window {
    __dsScreen?: ScreenConsumerHandle;
    /**
     * Test-only: set before the page loads (Playwright `addInitScript`) to
     * enable the pixel probes. Production never reads pixels back.
     */
    __dsScreenProbes?: boolean;
  }
}
