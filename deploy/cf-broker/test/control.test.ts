import { evictDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { BASE, connect, controlStub, eventually, loginToken, newKey, Peer, sign, status } from "./helpers";
import { helloSigningPayload } from "../src/crypto";

const SLOT = { id: "SER1", serial: "SER1", platform: "android", kind: "physical", role: "device", state: "free", fence: 3 };

async function hostWithSlots(id: string, slots: unknown[] = [SLOT]) {
  const key = await newKey();
  const h = await connect("host", id, key);
  expect(h.welcome).toEqual({ type: "welcome", broker_id: h.brokerID, ok: true });
  h.peer.send({ type: "host_announce", host_id: "spoofed", slots });
  await eventually(async () => (await status()).hosts.some((x: any) => x.host_id === id && x.slots !== null));
  return { ...h, key };
}

async function caller(principal = "alice") {
  const key = await newKey();
  const token = await loginToken(key, principal);
  const c = await connect("caller", principal, key, token);
  expect(c.welcome.ok).toBe(true);
  return { ...c, key, token };
}

describe("control WebSocket handshake", () => {
  it("sends a challenge and refuses a non-hello first frame", async () => {
    const p = await Peer.open();
    const ch = await p.nextJSON();
    expect(Object.keys(ch)).toEqual(["type", "broker_id", "nonce"]);
    expect(ch.nonce).toMatch(/^[0-9a-f]{64}$/);
    p.send({ type: "list_slots" });
    expect(await p.next()).toBe('{"type":"welcome","code":"ticket_invalid","error":"expected hello"}');
    await p.waitClosed();
  });

  it("refuses a bad host signature, a bad id, and an unknown role", async () => {
    const k = await newKey();
    const other = await newKey();
    const p = await Peer.open();
    const ch = await p.nextJSON();
    p.send({ type: "hello", role: "host", id: "h1", pub_key: k.pubB64, sig: await sign(other, helloSigningPayload(ch.broker_id, ch.nonce, "host", "h1")) });
    expect(await p.nextJSON()).toEqual({ type: "welcome", code: "ticket_invalid", error: "host challenge signature failed" });

    expect((await connect("host", "../h", k)).welcome).toEqual({ type: "welcome", code: "invalid_input", error: "invalid host id" });
    const q = await Peer.open();
    await q.nextJSON();
    q.send({ type: "hello", role: "admin" });
    expect(await q.nextJSON()).toEqual({ type: "welcome", code: "invalid_input", error: "unknown control role" });
  });

  it("requires a valid broker session for named callers and binds it to the key", async () => {
    const k = await newKey();
    expect((await connect("caller", "alice", k)).welcome).toEqual({
      type: "welcome",
      code: "ticket_invalid",
      error: "broker auth session invalid or revoked",
    });
    const token = await loginToken(k, "alice");
    const thief = await newKey();
    expect((await connect("caller", "alice", thief, token)).welcome.code).toBe("ticket_invalid");
    expect((await connect("caller", "bob", k, token)).welcome.code).toBe("ticket_invalid");
    expect((await connect("caller", "alice", k, token)).welcome.ok).toBe(true);
  });

  it("admits diskless callers only without principal or token", async () => {
    expect((await connect("diskless_caller", "", null)).welcome.ok).toBe(true);
    expect((await connect("diskless_caller", "alice", null)).welcome).toEqual({
      type: "welcome",
      code: "invalid_input",
      error: "diskless caller must not present principal or token",
    });
  });

  it("closes a socket that sends an oversized frame", async () => {
    const c = await caller();
    c.peer.send("x".repeat(512 * 1024 + 1));
    await c.peer.waitClosed();
    expect(c.peer.closeCode).toBe(1009);
  });
});

describe("host routes", () => {
  it("records announced slots under the authenticated host id", async () => {
    const h = await hostWithSlots("mac-01");
    const st = await status();
    expect(st.connected_hosts).toBe(1);
    expect(st.hosts[0]).toMatchObject({ host_id: "mac-01", host_pub: h.key.pubB64 });
    expect(st.hosts[0].slots).toEqual([{ host_id: "mac-01", ...SLOT }]);
    expect(st.hosts[0].updated_at).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/);
    h.peer.close();
    await eventually(async () => (await status()).connected_hosts === 0);
  });

  it("keeps a host route bound to its key after disconnect", async () => {
    const h = await hostWithSlots("mac-own");
    h.peer.close();
    await eventually(async () => (await status()).connected_hosts === 0);
    const thief = await newKey();
    expect((await connect("host", "mac-own", thief)).welcome).toEqual({
      type: "welcome",
      code: "held_by_other",
      error: "host route mac-own is owned by another key",
    });
    const back = await connect("host", "mac-own", h.key);
    expect(back.welcome.ok).toBe(true);
  });

  it("releases a disconnected host's route after HOST_OWNER_TTL_SEC and evicts the oldest at MAX_HOST_OWNERS", async () => {
    const { runInDurableObject } = await import("cloudflare:test");
    const h = await hostWithSlots("mac-ttl");
    h.peer.close();
    await eventually(async () => (await status()).connected_hosts === 0);
    await runInDurableObject(controlStub(), (_i, state) => {
      state.storage.sql.exec("UPDATE host_owners SET last_seen_ms = ?", Date.now() - 3601_000);
    });
    const next = await newKey();
    expect((await connect("host", "mac-ttl", next)).welcome.ok).toBe(true);

    // At the cap, the least recently seen disconnected owner makes room.
    const owners = (state: DurableObjectState) =>
      state.storage.sql.exec<{ host_id: string }>("SELECT host_id FROM host_owners ORDER BY host_id").toArray().map((r) => r.host_id);
    await runInDurableObject(controlStub(), (_i, state) => {
      const now = Date.now();
      for (let i = 0; i < 1023; i++) {
        state.storage.sql.exec("INSERT INTO host_owners VALUES (?, 'k', ?)", `fill-${String(i).padStart(4, "0")}`, now - 1000 + i);
      }
    });
    expect((await connect("host", "mac-cap", await newKey())).welcome.ok).toBe(true);
    const after = await runInDurableObject(controlStub(), (_i, state) => owners(state));
    expect(after.length).toBe(1024);
    expect(after).not.toContain("fill-0000");
    expect(after).toContain("fill-0001");
    expect(after).toEqual(expect.arrayContaining(["mac-ttl", "mac-cap"]));
  });

  it("replaces an older socket of the same host", async () => {
    const h = await hostWithSlots("mac-re");
    const again = await connect("host", "mac-re", h.key);
    expect(again.welcome.ok).toBe(true);
    await h.peer.waitClosed();
    const st = await status();
    expect(st.connected_hosts).toBe(1);
    expect(st.hosts[0].slots).toBeNull();
  });
});

describe("routing", () => {
  it("routes a request to the host with a broker correlation id and returns the reply", async () => {
    const h = await hostWithSlots("mac-r1");
    const c = await caller("alice");

    c.peer.send({ type: "list_slots", request_id: "req-1" });
    const ls = await c.peer.nextJSON();
    expect(ls).toMatchObject({ type: "list_slots_resp", ok: true, request_id: "req-1" });
    expect(ls.slots).toEqual([{ host_id: "mac-r1", ...SLOT }]);
    expect(ls.hosts[0].host_id).toBe("mac-r1");

    c.peer.send(
      '{"type":"route_req","request_id":"req-2","kind":"lease_acquire","sender_id":"forged","payload":{"fence":18446744073709551615, "note":"<x>"}}',
    );
    const fwdText = (await h.peer.next())!;
    const fwd = JSON.parse(fwdText);
    expect(fwd.request_id).toMatch(/^bcorr-[0-9a-f]{16}$/);
    expect(fwd.sender_role).toBe("caller");
    expect(fwd.sender_id).toBe("alice");
    expect(fwdText).toContain('"payload":{"fence":18446744073709551615,"note":"\\u003cx\\u003e"}');

    h.peer.send(`{"type":"route_resp","request_id":"${fwd.request_id}","ok":true,"payload":{"lease_id":"sl-9"}}`);
    expect(await c.peer.next()).toBe('{"type":"route_resp","ok":true,"request_id":"req-2","payload":{"lease_id":"sl-9"}}');
  });

  it("keeps routing across hibernation of the Durable Object", async () => {
    const h = await hostWithSlots("mac-hib");
    const c = await caller("alice");
    await evictDurableObject(controlStub(), { webSockets: "hibernate" });

    const st = await status();
    expect(st.hosts.map((x: any) => x.host_id)).toEqual(["mac-hib"]);
    c.peer.send({ type: "route_req", request_id: "req-h", kind: "k", payload: {} });
    const fwd = await h.peer.nextJSON();
    expect(fwd.sender_id).toBe("alice");
    h.peer.send({ type: "route_resp", request_id: fwd.request_id, ok: true });
    expect(await c.peer.nextJSON()).toEqual({ type: "route_resp", ok: true, request_id: "req-h" });

    // Hibernate again with both peers idle; the host's announce, the caller's
    // session binding, and host-side preempt fan-out all come back from
    // attachments and SQLite.
    await evictDurableObject(controlStub(), { webSockets: "hibernate" });
    h.peer.send({ type: "preempt_notice", lease_id: "sl-1", fence: 2 });
    expect(await c.peer.nextJSON()).toEqual({ type: "preempt_notice", lease_id: "sl-1", fence: 2 });
    await evictDurableObject(controlStub(), { webSockets: "hibernate" });
    c.peer.send({ type: "list_slots", request_id: "ls" });
    expect((await c.peer.nextJSON()).slots).toEqual([{ host_id: "mac-hib", ...SLOT }]);
  });

  it("answers routing failures with Go's codes", async () => {
    const c = await caller("alice");
    c.peer.send({ type: "route_req", request_id: "a", kind: "k" });
    expect(await c.peer.nextJSON()).toEqual({
      type: "route_resp",
      code: "slot_offline",
      error: "no device host is connected to broker",
      request_id: "a",
    });
    const h1 = await hostWithSlots("mac-a");
    c.peer.send({ type: "route_req", request_id: "b", target_host: "mac-zz", kind: "k" });
    expect(await c.peer.nextJSON()).toEqual({
      type: "route_resp",
      code: "not_found",
      error: "target host mac-zz is not connected",
      request_id: "b",
    });
    await hostWithSlots("mac-b");
    c.peer.send({ type: "route_req", request_id: "c", kind: "k" });
    expect((await c.peer.nextJSON()).code).toBe("ambiguous_slot");

    c.peer.send({ type: "route_req", request_id: "d", target_host: "mac-a", kind: "k" });
    await h1.peer.nextJSON();
    h1.peer.close();
    expect(await c.peer.nextJSON()).toEqual({
      type: "route_resp",
      code: "broker_unreachable",
      error: "host disconnected before replying",
      request_id: "d",
    });
  });

  it("broadcasts preempt notices to callers and never accepts replies from another host", async () => {
    const h1 = await hostWithSlots("mac-p1");
    const h2 = await hostWithSlots("mac-p2");
    const c = await caller("alice");
    const d = await connect("diskless_caller", "", null);
    h1.peer.send({ type: "preempt_notice", host_id: "mac-p1", lease_id: "sl-1", fence: 7, reason: "preempted" });
    const want = { type: "preempt_notice", host_id: "mac-p1", lease_id: "sl-1", fence: 7, reason: "preempted" };
    expect(await c.peer.nextJSON()).toEqual(want);
    expect(await d.peer.nextJSON()).toEqual(want);

    c.peer.send({ type: "route_req", request_id: "x", target_host: "mac-p1", kind: "k" });
    const fwd = await h1.peer.nextJSON();
    h2.peer.send({ type: "route_resp", request_id: fwd.request_id, ok: true, error: "forged" });
    h1.peer.send({ type: "route_resp", request_id: fwd.request_id, ok: true });
    expect(await c.peer.nextJSON()).toEqual({ type: "route_resp", ok: true, request_id: "x" });
  });

  it("revokes a hibernated caller's socket on logout", async () => {
    const c = await caller("alice");
    await evictDurableObject(controlStub(), { webSockets: "hibernate" });
    const r = await SELF.fetch(`${BASE}/v1/auth/logout`, { method: "POST", body: JSON.stringify({ token: c.token }) });
    expect(await r.json()).toEqual({ ok: true, revoked: true });
    await c.peer.waitClosed();
  });

  it("revokes live callers on logout and rechecks the session on every request", async () => {
    await hostWithSlots("mac-l");
    const c = await caller("alice");
    const r = await SELF.fetch(`${BASE}/v1/auth/logout`, { method: "POST", body: JSON.stringify({ token: c.token }) });
    expect(await r.json()).toEqual({ ok: true, revoked: true });
    await c.peer.waitClosed();

    // A session that expires while the socket is open fails the next request.
    const c2 = await caller("bob");
    const { runInDurableObject } = await import("cloudflare:test");
    await runInDurableObject(controlStub(), (_i, state) => {
      state.storage.sql.exec("UPDATE auth_sessions SET expires_at = 1");
    });
    c2.peer.send({ type: "list_slots", request_id: "z" });
    expect(await c2.peer.nextJSON()).toEqual({
      type: "list_slots_resp",
      code: "ticket_invalid",
      error: "broker auth session expired or revoked",
      request_id: "z",
    });
    await c2.peer.waitClosed();
  });

  it("handles one routed request per caller at a time, like the Go read loop", async () => {
    const h = await hostWithSlots("mac-o");
    const c = await caller("alice");
    c.peer.send({ type: "route_req", request_id: "r1", kind: "k" });
    c.peer.send({ type: "route_req", request_id: "r2", kind: "k" });
    c.peer.send({ type: "list_slots", request_id: "ls" });
    const f1 = await h.peer.nextJSON();
    // Neither the second route nor the list_slots reply overtakes route #1.
    await expect(h.peer.next(300)).rejects.toThrow(/timed out/);
    await expect(c.peer.next(50)).rejects.toThrow(/timed out/);
    h.peer.send({ type: "route_resp", request_id: f1.request_id, ok: true });
    expect(await c.peer.nextJSON()).toEqual({ type: "route_resp", ok: true, request_id: "r1" });
    const f2 = await h.peer.nextJSON();
    expect(f2.request_id).not.toBe(f1.request_id);
    h.peer.send({ type: "route_resp", request_id: f2.request_id, ok: true });
    expect(await c.peer.nextJSON()).toEqual({ type: "route_resp", ok: true, request_id: "r2" });
    expect((await c.peer.nextJSON()).type).toBe("list_slots_resp");

    // A host that disconnects releases the caller's next frame too.
    c.peer.send({ type: "route_req", request_id: "r3", kind: "k" });
    c.peer.send({ type: "list_slots", request_id: "ls2" });
    await h.peer.nextJSON();
    h.peer.close();
    expect((await c.peer.nextJSON()).code).toBe("broker_unreachable");
    expect((await c.peer.nextJSON()).request_id).toBe("ls2");
  });

  it("closes a caller that queues too many frames behind a routed request", async () => {
    const h = await hostWithSlots("mac-q");
    const c = await caller("alice");
    c.peer.send({ type: "route_req", request_id: "r0", kind: "k" });
    await h.peer.nextJSON();
    for (let i = 0; i < 40; i++) c.peer.send({ type: "list_slots", request_id: `q${i}` });
    await c.peer.waitClosed();
    expect(c.peer.closeCode).toBe(1008);
  });

  it("applies Go's duplicate-key rules to control frames", async () => {
    const c = await caller("alice");
    c.peer.send('{"type":"list_slots","type":null,"request_id":"n"}');
    expect(await c.peer.nextJSON()).toMatchObject({ type: "list_slots_resp", ok: true, request_id: "n" });
    c.peer.send('{"type":123,"type":"list_slots","request_id":"m"}');
    await c.peer.waitClosed();
  });

  it("bounds control connections with a pre-upgrade 429", async () => {
    const open: Peer[] = [];
    let refused: Response | null = null;
    for (let i = 0; i < 64 && !refused; i++) {
      const r = await SELF.fetch(`${BASE}/v1/control`, { headers: { Upgrade: "websocket", Connection: "Upgrade" } });
      if (r.status === 101) open.push(new Peer(r.webSocket!));
      else refused = r;
    }
    expect(open.length).toBe(16); // MAX_CONTROL_CONNS in vitest.config.ts
    expect(refused?.status).toBe(429);
    expect(await refused!.json()).toEqual({
      ok: false,
      code: "resource_locked",
      error: "broker control connection limit reached",
    });
    // Closing one frees its place.
    open.shift()!.close();
    await eventually(async () => {
      const r = await SELF.fetch(`${BASE}/v1/control`, { headers: { Upgrade: "websocket", Connection: "Upgrade" } });
      if (r.status !== 101) {
        await r.body?.cancel();
        return false;
      }
      open.push(new Peer(r.webSocket!));
      return true;
    });
    for (const p of open) p.close();
  });
});
