// Shared HTTP, Go-compatible JSON, ID validation, and WebSocket helpers.

/** Error codes from internal/envelope used on the broker HTTP surface. */
export const Code = {
  InvalidInput: "invalid_input",
  NotFound: "not_found",
  ResourceLocked: "resource_locked",
  TicketInvalid: "ticket_invalid",
  BrokerUnreachable: "broker_unreachable",
} as const;

const ID_RE = /^[A-Za-z0-9_:@+][A-Za-z0-9._:@+-]*$/;

/**
 * Port of sanitize.Check(sanitize.ID, v): 1..128 characters
 * [A-Za-z0-9._:@+-] starting with [A-Za-z0-9_:@+], and no "..".
 */
export function isValidID(v: string): boolean {
  if (v.length < 1 || v.length > 128) return false;
  if (v.includes("..")) return false;
  return ID_RE.test(v);
}

const HTML_ESCAPES: Record<string, string> = {
  "<": "\\u003c",
  ">": "\\u003e",
  "&": "\\u0026",
  "\u2028": "\\u2028",
  "\u2029": "\\u2029",
};

/** Encode a string exactly as Go's json.Marshal does (HTML-escaped). */
export function goString(s: string): string {
  return JSON.stringify(s).replace(/[<>&\u2028\u2029]/g, (c) => HTML_ESCAPES[c]!);
}

/** A JSON object writer that emits keys in insertion order, mirroring a Go struct encoding. */
export class ObjWriter {
  private parts: string[] = [];

  str(key: string, v: string, omitempty = false): this {
    if (omitempty && v === "") return this;
    this.parts.push(`${goString(key)}:${goString(v)}`);
    return this;
  }

  num(key: string, v: number | bigint, omitempty = false): this {
    if (omitempty && (v === 0 || v === 0n)) return this;
    this.parts.push(`${goString(key)}:${v.toString()}`);
    return this;
  }

  done(): string {
    return `{${this.parts.join(",")}}`;
  }
}

/** Pre-encoded JSON embedded verbatim by goMapJSON (e.g. a struct encoding). */
export class RawJSON {
  constructor(readonly json: string) {}
}

/**
 * Encode a plain JS value the way Go encodes a map[string]any: object keys
 * sorted, strings HTML-escaped.
 */
export function goMapJSON(v: unknown): string {
  if (v === null || v === undefined) return "null";
  if (typeof v === "string") return goString(v);
  if (typeof v === "number" || typeof v === "bigint") return v.toString();
  if (typeof v === "boolean") return v ? "true" : "false";
  if (v instanceof RawJSON) return v.json;
  if (Array.isArray(v)) return `[${v.map(goMapJSON).join(",")}]`;
  const obj = v as Record<string, unknown>;
  const keys = Object.keys(obj).sort();
  return `{${keys.map((k) => `${goString(k)}:${goMapJSON(obj[k])}`).join(",")}}`;
}

export function jsonResponse(status: number, body: unknown): Response {
  return new Response(goMapJSON(body) + "\n", {
    status,
    headers: { "Content-Type": "application/json", "Cache-Control": "no-store" },
  });
}

/** Go's http.Error: text/plain body with a trailing newline. */
export function textError(status: number, text: string, extra: Record<string, string> = {}): Response {
  return new Response(text + "\n", {
    status,
    headers: { "Content-Type": "text/plain; charset=utf-8", "X-Content-Type-Options": "nosniff", ...extra },
  });
}

/** Validates the Upgrade handshake the way coder/websocket's Accept does. */
export function rejectNonWebSocket(request: Request): Response | null {
  if (request.method !== "GET") {
    return textError(405, "WebSocket protocol violation: handshake request method is not GET");
  }
  const conn = request.headers.get("Connection") ?? "";
  if (!conn.toLowerCase().split(",").some((t) => t.trim() === "upgrade")) {
    return textError(426, `WebSocket protocol violation: Connection header ${goString(conn)} does not contain Upgrade`, {
      Connection: "Upgrade",
      Upgrade: "websocket",
    });
  }
  const up = request.headers.get("Upgrade") ?? "";
  if (!up.toLowerCase().split(",").some((t) => t.trim() === "websocket")) {
    return textError(426, `WebSocket protocol violation: Upgrade header ${goString(up)} does not contain websocket`, {
      Connection: "Upgrade",
      Upgrade: "websocket",
    });
  }
  return null;
}

const encoder = new TextEncoder();

export function frameBytes(message: string | ArrayBuffer): number {
  return typeof message === "string" ? encoder.encode(message).length : message.byteLength;
}

export function randomHex(nBytes: number): string {
  const bytes = crypto.getRandomValues(new Uint8Array(nBytes));
  let out = "";
  for (const x of bytes) out += x.toString(16).padStart(2, "0");
  return out;
}
