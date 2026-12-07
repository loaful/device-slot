// Go encoding/json compatibility helpers.
//
// The broker must decode and re-encode control messages exactly the way the
// Go reference broker (internal/broker) does: struct field order,
// `omitempty`, HTML-escaped strings, uint64 numbers that survive above 2^53,
// `json.RawMessage` payloads passed through compacted but otherwise
// byte-for-byte, and json.Unmarshal's assignment rules. JSON.parse can do none
// of the last three, so this module carries a small strict parser that keeps
// number literals and raw value spans.

export type JNode =
  | { k: "null"; s: number; e: number }
  | { k: "bool"; v: boolean; s: number; e: number }
  | { k: "num"; raw: string; s: number; e: number }
  | { k: "str"; v: string; s: number; e: number }
  | { k: "arr"; items: JNode[]; s: number; e: number }
  | { k: "obj"; entries: [string, JNode][]; s: number; e: number };

export class JSONSyntaxError extends Error {}
export class JSONTypeError extends Error {}
/** The input ended inside a value: more bytes could still make it valid. */
export class JSONIncompleteError extends JSONSyntaxError {}

/** encoding/json's maxNestingDepth. */
const MAX_DEPTH = 10000;
const WS = new Set([" ", "\t", "\n", "\r"]);
const NUMBER_RE = /-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?/y;

type Container = { k: "arr"; items: JNode[]; s: number; e: number } | { k: "obj"; entries: [string, JNode][]; s: number; e: number };

/**
 * Parse one JSON document without recursion (nesting is limited only by
 * Go's 10,000 levels, not the JS stack). With `allowTrailing`, behaves like
 * json.Decoder.Decode (reads the first value, ignores what follows); without
 * it, like json.Unmarshal (only whitespace may follow).
 */
export function parseJSON(t: string, allowTrailing = false): JNode {
  let i = 0;
  const fail = (msg: string): never => {
    if (i >= t.length) throw new JSONIncompleteError(`unexpected end of JSON input (${msg})`);
    throw new JSONSyntaxError(`${msg} at offset ${i}`);
  };
  /** Fails as incomplete when the rest of the input is a prefix of `want`. */
  const failUnlessPrefix = (want: RegExp, msg: string): never => {
    if (want.test(t.slice(i))) i = t.length;
    return fail(msg);
  };
  const ws = () => {
    while (i < t.length && WS.has(t[i]!)) i++;
  };
  const lit = (word: string) => {
    if (!t.startsWith(word, i)) {
      if (word.startsWith(t.slice(i))) i = t.length;
      fail(`invalid literal, expected ${word}`);
    }
    i += word.length;
  };
  const str = (): string => {
    i++; // opening quote
    let out = "";
    for (;;) {
      if (i >= t.length) fail("unterminated string");
      const c = t[i]!;
      if (c === '"') {
        i++;
        return out;
      }
      if (c.charCodeAt(0) < 0x20) fail("control character in string");
      if (c !== "\\") {
        out += c;
        i++;
        continue;
      }
      const esc = t[i + 1];
      i += 2;
      switch (esc) {
        case '"':
        case "\\":
        case "/":
          out += esc;
          break;
        case "b":
          out += "\b";
          break;
        case "f":
          out += "\f";
          break;
        case "n":
          out += "\n";
          break;
        case "r":
          out += "\r";
          break;
        case "t":
          out += "\t";
          break;
        case "u": {
          const u4 = (at: number): number => (/^[0-9a-fA-F]{4}$/.test(t.slice(at, at + 4)) ? parseInt(t.slice(at, at + 4), 16) : -1);
          const cu = u4(i);
          if (cu < 0) failUnlessPrefix(/^[0-9a-fA-F]{0,3}$/, "invalid unicode escape");
          i += 4;
          // A high surrogate may be completed by an escape still to come.
          if (cu >= 0xd800 && cu <= 0xdbff && i + 6 > t.length && /^(\\(u[0-9a-fA-F]{0,3})?)?$/.test(t.slice(i))) {
            i = t.length;
            fail("unterminated string");
          }
          if (cu >= 0xd800 && cu <= 0xdfff) {
            // Go: a valid escaped surrogate pair decodes to one rune; any
            // other surrogate escape becomes U+FFFD.
            const lo = t[i] === "\\" && t[i + 1] === "u" ? u4(i + 2) : -1;
            if (cu <= 0xdbff && lo >= 0xdc00 && lo <= 0xdfff) {
              out += String.fromCharCode(cu, lo);
              i += 6;
            } else {
              out += "�";
            }
          } else {
            out += String.fromCharCode(cu);
          }
          break;
        }
        default:
          fail("invalid escape");
      }
    }
  };
  const key = (): string => {
    ws();
    if (t[i] !== '"') fail("expected object key");
    const k = str();
    ws();
    if (t[i] !== ":") fail("expected : after object key");
    i++;
    return k;
  };

  const stack: { c: Container; key: string }[] = [];
  let result: JNode | undefined;
  outer: for (;;) {
    ws();
    const s = i;
    const c = t[i];
    let node: JNode;
    if (c === "{" || c === "[") {
      i++;
      const container: Container = c === "{" ? { k: "obj", entries: [], s, e: -1 } : { k: "arr", items: [], s, e: -1 };
      if (stack.length + 1 > MAX_DEPTH) fail("exceeded max depth");
      ws();
      if (t[i] === (c === "{" ? "}" : "]")) {
        i++;
        container.e = i;
        node = container;
      } else {
        stack.push({ c: container, key: c === "{" ? key() : "" });
        continue;
      }
    } else if (c === '"') {
      const v = str();
      node = { k: "str", v, s, e: i };
    } else if (c === "t") {
      lit("true");
      node = { k: "bool", v: true, s, e: i };
    } else if (c === "f") {
      lit("false");
      node = { k: "bool", v: false, s, e: i };
    } else if (c === "n") {
      lit("null");
      node = { k: "null", s, e: i };
    } else {
      NUMBER_RE.lastIndex = i;
      const m = NUMBER_RE.exec(t);
      if (!m) failUnlessPrefix(/^-$/, "invalid character");
      i += m![0].length;
      // "1." or "1e" at the end of the input may still become a number.
      if (/^(\.|[eE][+-]?)$/.test(t.slice(i))) failUnlessPrefix(/^/, "invalid number");
      node = { k: "num", raw: m![0], s, e: i };
    }
    // Attach the finished value, then close every container it completes.
    for (;;) {
      const top = stack[stack.length - 1];
      if (!top) {
        result = node;
        break outer;
      }
      if (top.c.k === "arr") top.c.items.push(node);
      else top.c.entries.push([top.key, node]);
      ws();
      const d = t[i];
      if (d === ",") {
        i++;
        if (top.c.k === "obj") top.key = key();
        continue outer;
      }
      if (d === (top.c.k === "arr" ? "]" : "}")) {
        i++;
        top.c.e = i;
        stack.pop();
        node = top.c;
        continue;
      }
      fail(top.c.k === "arr" ? "expected , or ] in array" : "expected , or } in object");
    }
  }
  if (!allowTrailing) {
    ws();
    if (i !== t.length) fail("invalid character after top-level value");
  }
  return result!;
}

// ---- Go-style decoding into typed fields ----
//
// A decoder takes a JSON node and the field's current value and returns the
// new value, like encoding/json assigning into an existing struct: keys are
// applied in input order (later duplicates win), each key binds to the field
// of the same name or, failing that, case-insensitively; null leaves scalars
// and structs as they were and sets slices to nil; arrays decode into the
// existing elements; any type mismatch makes the whole decode fail.

export type Dec<T> = (n: JNode, prev: T) => T;

function typeError(n: JNode, want: string): never {
  throw new JSONTypeError(`cannot unmarshal ${n.k === "num" ? `number ${n.raw}` : n.k} into Go value of type ${want}`);
}

export const dString: Dec<string> = (n, prev) => (n.k === "null" ? prev : n.k === "str" ? n.v : typeError(n, "string"));

export const dBool: Dec<boolean> = (n, prev) => (n.k === "null" ? prev : n.k === "bool" ? n.v : typeError(n, "bool"));

const UINT64_MAX = (1n << 64n) - 1n;
const INT64_MAX = (1n << 63n) - 1n;
const INT64_MIN = -(1n << 63n);

export const dUint64: Dec<bigint> = (n, prev) => {
  if (n.k === "null") return prev;
  if (n.k !== "num" || !/^(0|[1-9][0-9]*)$/.test(n.raw)) return typeError(n, "uint64");
  const v = BigInt(n.raw);
  return v > UINT64_MAX ? typeError(n, "uint64") : v;
};

export const dInt64: Dec<bigint> = (n, prev) => {
  if (n.k === "null") return prev;
  if (n.k !== "num" || !/^-?(0|[1-9][0-9]*)$/.test(n.raw)) return typeError(n, "int64");
  const v = BigInt(n.raw);
  return v > INT64_MAX || v < INT64_MIN ? typeError(n, "int64") : v;
};

/**
 * The backing array behind each decoded slice, holding elements past its
 * length that a later duplicate key can bring back, as with a Go slice's
 * capacity.
 */
const backing = new WeakMap<object, unknown[]>();

export function dSlice<T>(elem: Dec<T>, zero: () => T): Dec<T[] | null> {
  return (n, prev) => {
    if (n.k === "null") return null;
    if (n.k !== "arr") return typeError(n, "slice");
    // encoding/json decodes element i into the existing element when i is
    // within the old capacity and appends past it; elements after the new
    // length stay in the backing array.
    // An empty array gets a fresh zero-capacity slice (decode.go array()).
    if (n.items.length === 0) return [];
    const old = prev === null ? [] : (backing.get(prev) as T[] | undefined) ?? prev;
    const items = n.items.map((it, idx) => elem(it, idx < old.length ? old[idx]! : zero()));
    const out = items.slice();
    backing.set(out, items.length >= old.length ? items : [...items, ...old.slice(items.length)]);
    return out;
  };
}

export function dStruct<T extends object>(fields: { [K in keyof T]?: Dec<T[K]> }): Dec<T> {
  const names = Object.keys(fields) as (keyof T & string)[];
  const exact = new Set<string>(names);
  const folded = new Map(names.map((f) => [f.toLowerCase(), f]));
  return (n, prev) => {
    if (n.k === "null") return prev;
    if (n.k !== "obj") return typeError(n, "struct");
    const out = { ...prev };
    for (const [k, node] of n.entries) {
      const name = (exact.has(k) ? k : folded.get(k.toLowerCase())) as (keyof T & string) | undefined;
      if (name === undefined) continue;
      out[name] = fields[name]!(node, out[name]);
    }
    return out;
  };
}

// ---- Encoding ----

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

/**
 * Go's json.Compact with HTML escaping, as applied by json.Marshal to a
 * json.RawMessage: drop insignificant whitespace, escape <, >, &, U+2028 and
 * U+2029 inside strings, and leave every other byte as it was.
 */
export function compactRaw(raw: string): string {
  let out = "";
  let inStr = false;
  let esc = false;
  for (const c of raw) {
    if (inStr) {
      if (esc) {
        esc = false;
        out += c;
      } else if (c === "\\") {
        esc = true;
        out += c;
      } else if (c === '"') {
        inStr = false;
        out += c;
      } else {
        out += HTML_ESCAPES[c] ?? c;
      }
      continue;
    }
    if (WS.has(c)) continue;
    if (c === '"') inStr = true;
    out += c;
  }
  return out;
}

/**
 * A JSON object writer that emits keys in insertion order, mirroring a Go
 * struct encoding. `omitempty` fields are skipped by the caller.
 */
export class ObjWriter {
  private parts: string[] = [];
  str(key: string, v: string, omitempty = false): this {
    if (omitempty && v === "") return this;
    this.parts.push(`${goString(key)}:${goString(v)}`);
    return this;
  }
  bool(key: string, v: boolean, omitempty = false): this {
    if (omitempty && !v) return this;
    this.parts.push(`${goString(key)}:${v}`);
    return this;
  }
  num(key: string, v: number | bigint, omitempty = false): this {
    if (omitempty && (v === 0 || v === 0n)) return this;
    this.parts.push(`${goString(key)}:${v.toString()}`);
    return this;
  }
  raw(key: string, rawJSON: string): this {
    this.parts.push(`${goString(key)}:${rawJSON}`);
    return this;
  }
  done(): string {
    return `{${this.parts.join(",")}}`;
  }
}

/**
 * Encode a plain JS value the way Go encodes a map[string]any: object keys
 * sorted, strings HTML-escaped. Used for the HTTP endpoints, whose Go handlers
 * write map literals.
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

/** Pre-encoded JSON embedded verbatim by goMapJSON (e.g. a struct encoding). */
export class RawJSON {
  constructor(readonly json: string) {}
}
