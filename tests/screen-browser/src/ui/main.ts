/** Entry point of the embedded preview page. */
import { ReferenceScreenConsumer, decodeConformanceVideoVectors } from "../consumer.js";
import type { PixelFilter } from "../types.js";
import { ScreenPage, showFatal } from "./page.js";
import {
  clearStoredSession,
  exchangeBootToken,
  extractBootToken,
  readStoredSession,
  verifyStoredSession,
  writeStoredSession,
} from "./session.js";

/** WebSocket subprotocol negotiated with the Go loopback bridge (internal/screenui). */
const WS_SUBPROTOCOL = "device-slot-screen.v2";

/** Resolves this tab's session token, or shows why there is none. */
async function openSession(): Promise<string | null> {
  const boot = extractBootToken();
  if (boot) {
    try {
      const session = await exchangeBootToken(boot);
      writeStoredSession(session);
      return session;
    } catch (err) {
      showFatal(
        "exchange_failed",
        `Could not start the screen session: ${err instanceof Error ? err.message : String(err)}`,
      );
      return null;
    }
  }
  const stored = readStoredSession();
  const check = stored ? await verifyStoredSession(stored) : "invalid";
  if (check === "active") return stored;
  clearStoredSession();
  if (check === "released") {
    showFatal("released", "Lease released. You can close this tab.");
  } else if (check === "unreachable") {
    showFatal(
      "unreachable",
      "This screen session is no longer running. Run `device-slot screen ui` again for a fresh link.",
    );
  } else {
    showFatal(
      "already_used",
      "This page link was already used. Run `device-slot screen ui` again for a fresh link.",
    );
  }
  return null;
}

async function boot(): Promise<void> {
  const session = await openSession();
  if (session === null) return;
  const consumer = new ReferenceScreenConsumer(
    `ws://${window.location.host}/ws`,
    [WS_SUBPROTOCOL, `auth.${session}`],
    document.getElementById("screen-mount")!,
    document.getElementById("screen-status"),
  );
  new ScreenPage(consumer, session);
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

// A module script runs after the document is parsed.
void boot().catch((err: unknown) => {
  showFatal("exchange_failed", err instanceof Error ? err.message : String(err));
});
