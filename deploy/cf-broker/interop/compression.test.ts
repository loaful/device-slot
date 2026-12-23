// permessage-deflate must never be negotiated (spec §7, H12). `wrangler dev`
// cannot show this: Miniflare's own entry worker sits in front of ours with
// compression on and accepts a client's offer itself. So this test runs the
// bundled Worker on the bare workerd binary, the runtime Cloudflare deploys,
// once with the tracked wrangler.toml flags and once with the
// no_web_socket_compression flag removed, to prove the probe can see a
// negotiation when one happens.

import WebSocket from "ws";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { bundleWorker, compatFlags, removeTempDirs, serveWorker, stopWorkers } from "./harness";
import { joinHeaders, joinPath, newRoomKeys } from "../test/roomtable";

let dir: string;

beforeAll(() => {
  dir = bundleWorker();
});

afterAll(() => {
  stopWorkers();
  removeTempDirs();
});

const serve = (flags: string[]): Promise<number> => serveWorker(dir, flags);

async function probe(port: number, path: string, headers: Record<string, string> = {}): Promise<{ extensions: string | undefined }> {
  const ws = new WebSocket(`ws://127.0.0.1:${port}${path}`, { perMessageDeflate: true, headers });
  const upgrade = await new Promise<{ headers: Record<string, string> }>((res, rej) => {
    ws.once("upgrade", res);
    ws.once("error", rej);
  });
  const out = { extensions: upgrade.headers["sec-websocket-extensions"] };
  ws.close();
  return out;
}

async function probeRoom(port: number): ReturnType<typeof probe> {
  const k = await newRoomKeys();
  return probe(port, `/slot${joinPath(k, "caller", "bulk")}`, joinHeaders(k, "caller"));
}

describe("WebSocket compression on the production runtime", () => {
  it("declares no_web_socket_compression in wrangler.toml", () => {
    expect(compatFlags).toContain("no_web_socket_compression");
  });

  it("never negotiates permessage-deflate with the tracked flags, even when offered", async () => {
    const port = await serve(compatFlags);
    const lendProbe = await probe(port, "/slot/v1/lend?id=00000000000000000000000000000001&role=caller");
    expect(lendProbe.extensions).toBeUndefined();
    expect((await probeRoom(port)).extensions).toBeUndefined();
  });

  it("would negotiate it without the flag (the probe can see a negotiation)", async () => {
    const port = await serve(compatFlags.filter((f) => f !== "no_web_socket_compression"));
    expect((await probeRoom(port)).extensions).toMatch(/^permessage-deflate/);
  });
});
