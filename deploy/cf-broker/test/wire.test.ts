import { describe, expect, it } from "vitest";
import { compactRaw, goMapJSON, goString, parseJSON } from "../src/gojson";
import { decodeControlMessage, encodeControlMessage, isValidID, msg } from "../src/wire";

describe("Go-compatible control message codec", () => {
  it("keeps uint64 fences above 2^53 exact", () => {
    const m = decodeControlMessage(
      '{"type":"preempt_notice","lease_id":"sl-1","fence":18446744073709551615,"slots":[{"id":"a","fence":9007199254740993}]}',
    );
    expect(m.fence).toBe(18446744073709551615n);
    expect(encodeControlMessage(m)).toBe(
      '{"type":"preempt_notice","slots":[{"host_id":"","id":"a","serial":"","platform":"","kind":"","role":"","state":"","fence":9007199254740993}],"lease_id":"sl-1","fence":18446744073709551615}',
    );
  });

  it("rejects values Go's json.Unmarshal rejects", () => {
    for (const bad of [
      '{"type":"x","fence":18446744073709551616}',
      '{"type":"x","fence":-1}',
      '{"type":"x","fence":1.5}',
      '{"type":"x","fence":"1"}',
      '{"type":1}',
      '{"type":"x","ok":"true"}',
      '{"type":"x","slots":{}}',
      '{"type":"x"} trailing',
      "[1,2",
    ]) {
      expect(() => decodeControlMessage(bad), bad).toThrow();
    }
  });

  it("passes payload through compacted and HTML-escaped like json.RawMessage", () => {
    const m = decodeControlMessage(
      '{"type":"route_req","payload": { "b" : [1, 2.50e3, 123456789012345678901234567890],\n "s":"<a&b> \\u00e9" } }',
    );
    expect(m.payload).toBe('{"b":[1,2.50e3,123456789012345678901234567890],"s":"\\u003ca\\u0026b\\u003e \\u00e9"}');
    expect(encodeControlMessage(m)).toBe(`{"type":"route_req","payload":${m.payload}}`);
  });

  it("binds keys like encoding/json: exact first, then case-insensitive, later wins", () => {
    const m = decodeControlMessage('{"TYPE":"a","Request_ID":"r1","request_id":"r2","unknown":{"x":1}}');
    expect(m.type).toBe("a");
    expect(m.request_id).toBe("r2");
  });

  it("encodes in Go struct order with omitempty", () => {
    expect(encodeControlMessage(msg("welcome", { ok: false, code: "ticket_invalid", error: "expected hello" }))).toBe(
      '{"type":"welcome","code":"ticket_invalid","error":"expected hello"}',
    );
    expect(encodeControlMessage(msg("welcome", { ok: true, broker_id: "brk-1" }))).toBe(
      '{"type":"welcome","broker_id":"brk-1","ok":true}',
    );
  });

  it("escapes strings like Go", () => {
    expect(goString("<x>&\u2028\n\u0001")).toBe('"\\u003cx\\u003e\\u0026\\u2028\\n\\u0001"');
    expect(goMapJSON({ ok: true, error: "a", code: "b" })).toBe('{"code":"b","error":"a","ok":true}');
    expect(compactRaw('{ "a" : "x y" }')).toBe('{"a":"x y"}');
    expect(parseJSON('{"a":1} junk', true).k).toBe("obj");
  });

  it("ports sanitize.ID", () => {
    for (const ok of ["mac-01", "SER1", "a.b", "_x", "user@host", "a:b+c"]) expect(isValidID(ok), ok).toBe(true);
    for (const bad of ["", "-x", ".x", "a..b", "a/b", "a b", "a%b", "a?b", "é", "x".repeat(129)]) {
      expect(isValidID(bad), bad).toBe(false);
    }
  });

  it("assigns duplicate keys in input order with Go's null and type-error rules", () => {
    // null leaves a string as it was; an earlier type error fails the decode
    // even when a later duplicate is valid.
    expect(decodeControlMessage('{"type":"list_slots","type":null}').type).toBe("list_slots");
    expect(() => decodeControlMessage('{"type":123,"type":"list_slots"}')).toThrow();
    expect(decodeControlMessage('{"slots":[{"id":"a"}],"slots":null}').slots).toBeNull();
    expect(decodeControlMessage('{"payload":{"a":1},"payload":null}').payload).toBe("null");
    // Top-level null and null struct elements decode to zero values.
    expect(decodeControlMessage("null")).toEqual(decodeControlMessage("{}"));
    const m = decodeControlMessage('{"type":"host_announce","slots":[null,{"id":"b","capabilities":[null,"x"]}]}');
    expect(m.slots?.map((s) => s.id)).toEqual(["", "b"]);
    expect(m.slots?.[1]?.capabilities).toEqual(["", "x"]);
  });

  it("decodes payloads nested to Go's 10,000-level limit without recursion", () => {
    const deep = (n: number) => "[".repeat(n) + "]".repeat(n);
    const m = decodeControlMessage(`{"type":"route_req","payload":${deep(8000)}}`);
    expect(m.payload).toBe(deep(8000));
    expect(() => decodeControlMessage(`{"type":"route_req","payload":${deep(9999)}}`)).not.toThrow();
    expect(() => decodeControlMessage(`{"type":"route_req","payload":${deep(10000)}}`)).toThrow(/max depth/);
  });

  it("decodes lone surrogate escapes in typed strings to U+FFFD and keeps raw payload text", () => {
    const m = decodeControlMessage('{"reason":"a\\ud800b\\udc00\\ud83d\\ude00","payload":"\\ud800"}');
    expect(m.reason).toBe("a�b�\u{1F600}");
    expect(m.payload).toBe('"\\ud800"');
  });

  it("keeps elements past a shrunken slice's length for a later duplicate, like Go's backing array", () => {
    const m = decodeControlMessage('{"slots":[{"id":"a"},{"id":"b"}],"slots":[{"fence":1}],"slots":[null,null]}');
    expect(m.slots?.map((s) => [s.id, s.fence])).toEqual([
      ["a", 1n],
      ["b", 0n],
    ]);
    expect(decodeControlMessage('{"slots":[{"id":"a"}],"slots":null,"slots":[null]}').slots?.[0]?.id).toBe("");
    expect(decodeControlMessage('{"slots":[{"id":"old"}],"slots":[],"slots":[null]}').slots?.[0]?.id).toBe("");
  });
});
