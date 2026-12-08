import type { AckMessage, EndMessage, HelloMessage } from "./wire.js";

export interface MarkerObservation {
  presentedAt: number;
  pointerDownAt: number | null;
  pointerToDisplayedMs: number | null;
  rgb: [number, number, number];
  videoFrameCallbacks: number;
  mediaTime: number | null;
}

export interface ConsumerState {
  connected: boolean;
  rendererKind: "insertable-stream-video" | "bitmap-canvas";
  hello: HelloMessage | null;
  videoPackets: number;
  decodedFrames: number;
  videoFrameCallbacks: number;
  echoRttMs: number | null;
  lastPixelRGB: [number, number, number] | null;
  lastPointerDownAt: number | null;
  lastFramePresentedAt: number | null;
  lastInputAck: AckMessage | null;
  end: EndMessage | null;
  errors: string[];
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
}

export interface ScreenConsumerHandle {
  getState: () => ConsumerState;
  samplePixel: (nx?: number, ny?: number) => [number, number, number] | null;
  measureEcho: () => Promise<{ nonce: number; rttMs: number }>;
  waitForPixelMarker: (filter: PixelFilter, timeoutMs?: number) => Promise<MarkerObservation>;
  waitForNextMarkerAfterPointerDown: (
    filter: PixelFilter,
    timeoutMs?: number,
  ) => Promise<MarkerObservation>;
  close: () => void;
}

declare global {
  interface Window {
    __dsScreen?: ScreenConsumerHandle;
  }
}
