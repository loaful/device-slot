/**
 * Test-only loopback HTTP + WebSocket bridge connecting a browser running the
 * reference WebCodecs consumer to an existing `device-slot` `screen.sock`
 * AF_UNIX socket.
 *
 * Security hardening (test-only loopback bridge):
 *   - Strictly binds `127.0.0.1` only.
 *   - Enforces exact `Host: 127.0.0.1:<port>` on every HTTP request and WS upgrade.
 *   - Mints a per-instance 256-bit random session token; `/ws` upgrade requires
 *     BOTH exact `Origin: http://127.0.0.1:<port>` AND constant-time matching
 *     `token` before dialing `screen.sock`.
 *   - `/healthz` returns strictly `{"ok":true}` without exposing filesystem paths.
 *
 * Usable both programmatically (Playwright E2E tests) and as a standalone CLI
 * (Goal 05 real-device Direction B browser acceptance runs):
 *
 *   node dist/src/bridge.js --socket /path/to/screen.sock [--port 0]
 *   DEVICE_SLOT_SCREEN_SOCKET=/path/to/screen.sock node dist/src/bridge.js
 */

import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { WebSocket, WebSocketServer } from "ws";
import { RecordFrameReader, encodeRawRecord, type RecordTypeValue } from "./wire.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
// Compiled location is dist/src/bridge.js -> consumer bundle is dist/consumer.js
const DEFAULT_BUNDLE_PATH = path.resolve(__dirname, "..", "consumer.js");

const INDEX_HTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <title>device-slot screen reference consumer</title>
  <style>
    html, body {
      margin: 0;
      padding: 0;
      background: #111;
      color: #eee;
      font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
      font-size: 12px;
    }
    #screen-mount {
      display: inline-block;
      line-height: 0;
    }
    #screen-status {
      padding: 6px 8px;
      white-space: pre;
    }
  </style>
</head>
<body>
  <div id="screen-mount"></div>
  <div id="screen-status">booting...</div>
  <script type="module" src="/consumer.js"></script>
</body>
</html>
`;

export interface BridgeOptions {
  socketPath: string;
  port?: number;
  bundlePath?: string;
}

export interface RunningBridge {
  /** Authenticated page URL carrying the per-instance token in the URL fragment (`#token=...`). */
  url: string;
  /** Origin (`http://127.0.0.1:<port>`). */
  origin: string;
  /** Authenticated WebSocket URL (`ws://127.0.0.1:<port>/ws?token=...`). */
  wsUrl: string;
  /** Per-instance 256-bit hex session token. */
  token: string;
  port: number;
  socketPath: string;
  close: () => Promise<void>;
}

function timingSafeTokenEqual(got: string | null, expected: string): boolean {
  if (!got) return false;
  const a = Buffer.from(got, "utf8");
  const b = Buffer.from(expected, "utf8");
  if (a.byteLength !== b.byteLength) return false;
  return crypto.timingSafeEqual(a, b);
}

export async function startLoopbackBridge(opts: BridgeOptions): Promise<RunningBridge> {
  if (!opts.socketPath) {
    throw new Error("bridge requires a non-empty screen.sock path");
  }
  const bundlePath = opts.bundlePath ?? DEFAULT_BUNDLE_PATH;
  const bundleSource = fs.readFileSync(bundlePath, "utf8");
  const token = crypto.randomBytes(32).toString("hex");

  const activeSockets = new Set<net.Socket>();
  const activeWs = new Set<WebSocket>();
  let expectedHost = "";
  let expectedOrigin = "";

  const server = http.createServer((req, res) => {
    if (req.headers.host !== expectedHost) {
      res.writeHead(403, { "Content-Type": "text/plain; charset=utf-8" });
      res.end("forbidden host");
      return;
    }
    let reqUrl: URL;
    try {
      reqUrl = new URL(req.url ?? "/", expectedOrigin);
    } catch {
      res.writeHead(400, { "Content-Type": "text/plain; charset=utf-8" });
      res.end("bad request");
      return;
    }
    const commonHeaders = {
      "Cache-Control": "no-store",
      "Referrer-Policy": "no-referrer",
      "X-Content-Type-Options": "nosniff",
    };

    if (reqUrl.pathname === "/" || reqUrl.pathname === "/index.html") {
      res.writeHead(200, {
        ...commonHeaders,
        "Content-Type": "text/html; charset=utf-8",
        "Content-Security-Policy": `default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src ws://${expectedHost}; frame-ancestors 'none'`,
      });
      res.end(INDEX_HTML);
      return;
    }
    if (reqUrl.pathname === "/consumer.js") {
      res.writeHead(200, {
        ...commonHeaders,
        "Content-Type": "application/javascript; charset=utf-8",
      });
      res.end(bundleSource);
      return;
    }
    if (reqUrl.pathname === "/healthz") {
      res.writeHead(200, {
        ...commonHeaders,
        "Content-Type": "application/json",
      });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404, commonHeaders);
    res.end("not found");
  });

  const wss = new WebSocketServer({ noServer: true, maxPayload: 256 * 1024 });

  server.on("upgrade", (req, socket, head) => {
    const rejectUpgrade = (status: number, text: string) => {
      socket.write(
        `HTTP/1.1 ${status} ${text}\r\nConnection: close\r\nContent-Type: text/plain\r\n\r\n${text}`,
      );
      socket.destroy();
    };

    if (req.headers.host !== expectedHost) {
      rejectUpgrade(403, "Forbidden Host");
      return;
    }
    if (req.headers.origin !== expectedOrigin) {
      rejectUpgrade(403, "Forbidden Origin");
      return;
    }
    let reqUrl: URL;
    try {
      reqUrl = new URL(req.url ?? "/", expectedOrigin);
    } catch {
      rejectUpgrade(400, "Bad Request");
      return;
    }
    if (reqUrl.pathname !== "/ws") {
      rejectUpgrade(404, "Not Found");
      return;
    }
    if (!timingSafeTokenEqual(reqUrl.searchParams.get("token"), token)) {
      rejectUpgrade(401, "Unauthorized");
      return;
    }

    wss.handleUpgrade(req, socket, head, (ws) => {
      wss.emit("connection", ws, req);
    });
  });

  wss.on("connection", (ws) => {
    activeWs.add(ws);
    const unixSock = net.createConnection({ path: opts.socketPath });
    activeSockets.add(unixSock);
    const reader = new RecordFrameReader();

    unixSock.on("data", (chunk: Buffer) => {
      try {
        const records = reader.push(new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength));
        for (const rec of records) {
          if (ws.readyState === WebSocket.OPEN) {
            ws.send(encodeRawRecord(rec.type as RecordTypeValue, rec.body), { binary: true });
          }
        }
      } catch {
        unixSock.destroy();
        ws.close(1002, "wire framing error");
      }
    });

    unixSock.on("error", () => {
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close(1011, "screen.sock error");
      }
    });

    unixSock.on("close", () => {
      activeSockets.delete(unixSock);
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close(1000, "screen.sock closed");
      }
    });

    ws.on("message", (data, isBinary) => {
      if (!isBinary) {
        ws.close(1003, "binary frames only");
        unixSock.destroy();
        return;
      }
      const buf = Buffer.isBuffer(data)
        ? data
        : Array.isArray(data)
          ? Buffer.concat(data)
          : Buffer.from(data);
      if (!unixSock.destroyed) {
        unixSock.write(buf);
      }
    });

    ws.on("close", () => {
      activeWs.delete(ws);
      if (!unixSock.destroyed) {
        unixSock.destroy();
      }
    });

    ws.on("error", () => {
      if (!unixSock.destroyed) {
        unixSock.destroy();
      }
    });
  });

  const port = opts.port ?? 0;
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(port, "127.0.0.1", () => {
      server.removeListener("error", reject);
      resolve();
    });
  });

  const addr = server.address();
  if (!addr || typeof addr === "string") {
    throw new Error("unexpected server address");
  }
  const boundPort = addr.port;
  expectedHost = `127.0.0.1:${boundPort}`;
  expectedOrigin = `http://${expectedHost}`;
  const url = `${expectedOrigin}/#token=${token}`;
  const wsUrl = `ws://${expectedHost}/ws?token=${token}`;

  let closing: Promise<void> | null = null;
  const close = (): Promise<void> => {
    if (closing) return closing;
    closing = (async () => {
      for (const ws of activeWs) {
        try {
          ws.terminate();
        } catch {
          // ignore
        }
      }
      activeWs.clear();
      for (const sock of activeSockets) {
        try {
          sock.destroy();
        } catch {
          // ignore
        }
      }
      activeSockets.clear();
      await new Promise<void>((resolve) => wss.close(() => resolve()));
      await new Promise<void>((resolve) => server.close(() => resolve()));
    })();
    return closing;
  };

  return {
    url,
    origin: expectedOrigin,
    wsUrl,
    token,
    port: boundPort,
    socketPath: opts.socketPath,
    close,
  };
}

function parseCLIArgs(argv: string[]): { socketPath: string; port: number } {
  let socketPath = process.env.DEVICE_SLOT_SCREEN_SOCKET ?? "";
  let port = 0;

  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]!;
    if (arg === "--socket" && i + 1 < argv.length) {
      socketPath = argv[++i]!;
    } else if (arg.startsWith("--socket=")) {
      socketPath = arg.slice("--socket=".length);
    } else if (arg === "--port" && i + 1 < argv.length) {
      port = Number.parseInt(argv[++i]!, 10);
    } else if (arg.startsWith("--port=")) {
      port = Number.parseInt(arg.slice("--port=".length), 10);
    } else if (arg === "--help" || arg === "-h") {
      console.error(
        "Usage: node dist/src/bridge.js --socket <path/to/screen.sock> [--port 0]\n" +
          "  Also accepts DEVICE_SLOT_SCREEN_SOCKET env var. Binds 127.0.0.1 only.",
      );
      process.exit(0);
    }
  }
  if (!socketPath) {
    console.error("error: --socket <path> or DEVICE_SLOT_SCREEN_SOCKET is required");
    process.exit(2);
  }
  if (!Number.isInteger(port) || port < 0 || port > 65535) {
    console.error(`error: invalid --port ${port}`);
    process.exit(2);
  }
  return { socketPath, port };
}

const isMain =
  process.argv[1] !== undefined &&
  path.resolve(process.argv[1]) === fileURLToPath(import.meta.url);

if (isMain) {
  const { socketPath, port } = parseCLIArgs(process.argv.slice(2));
  const bridge = await startLoopbackBridge({ socketPath, port });
  process.stdout.write(
    JSON.stringify({
      url: bridge.url,
      origin: bridge.origin,
      ws_url: bridge.wsUrl,
      token: bridge.token,
      port: bridge.port,
    }) + "\n",
  );

  const shutdown = () => {
    void bridge.close().finally(() => process.exit(0));
  };
  process.once("SIGINT", shutdown);
  process.once("SIGTERM", shutdown);
}
