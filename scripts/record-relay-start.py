#!/usr/bin/env python3
"""Records how fast a lease starts over the relay, also on a bad line:
docs/evidence/relay-start.json.

Every start is the shipped commands from outside, as in record-relay-setup.py,
whose bench this uses: `lend offer`, then `borrow claim --hold --transport
relay`. setup_ms runs from the start of `borrow claim` to its hold envelope.
All versions share one `broker serve` of v2.4.0. Between a side and the broker
is a TCP path with a delay: a round trip between the two sides crosses it four
times, and a new connection takes two round trips to the broker more, for TCP
and TLS, before its request goes out.

A disturbed row disturbs the connections that either side makes from the start
of `borrow claim` on, whatever they are for, one in eight at random:
  no-answer  the request gets no answer; the broker gets every other one of them
  silent     the socket opens, and then carries nothing either way
  cut        the connection ends during its TLS handshake
A disturbed connection stays open until its client closes it, and then ends for
the broker too. The row `cut` speaks real TLS to the path. For that its binaries
are built with one change, a certificate authority that they trust besides
(--tls), and calm_ms_median is of the same binaries. slow_broker answers every
request 11 s late, and gets every other one of them 11 s late as well.

After a start that failed, a second `borrow claim` of the same link from another
state root shows whether the link was burnt: it gave no lease and gives none any
more. leases_per_link counts the grants in the owner's audit log.

`starts` runs starts of any binaries and prints one JSON line each. Run with
python3 -I.
"""
import argparse, asyncio, importlib.util, json, os, random, shutil, signal, ssl, subprocess, sys, time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
_spec = importlib.util.spec_from_file_location("relay_setup", ROOT + "/scripts/record-relay-setup.py")
setup = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(setup)
SERIAL, ONE_IN, SLOW_S = setup.SERIAL, 8, 11
PIPE = asyncio.subprocess.PIPE


def certificate(d):
    """A certificate for 127.0.0.1 that signs itself: (its file, its key)."""
    crt, key = d + "/tls.crt", d + "/tls.key"
    if not os.path.exists(crt):
        subprocess.run(["/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", "/CN=bench", "-addext", "subjectAltName=IP:127.0.0.1",
                        "-keyout", key, "-out", crt], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return crt, key


class Line:
    """The way of both sides to the broker, and what is wrong with it."""

    def __init__(self, port, rtt_ms, fault="", tls=None):
        self.port, self.oneway, self.fault, self.tls = port, rtt_ms / 4000, fault, tls
        self.bad, self.t0, self.turn = False, 0, random.random() < 0.5
        self.requests, self.faults, self.seen = {}, 0, {}
        self.tasks = set()

    async def start(self):
        self.far = await asyncio.start_server(self.keep(self.broker_end), "127.0.0.1", 0, ssl=self.tls)
        self.near = await asyncio.start_server(self.keep(self.client_end), "127.0.0.1", 0)
        port = lambda s: s.sockets[0].getsockname()[1]
        self.far_port = port(self.far)
        self.url = "%s://127.0.0.1:%d/slot" % ("https" if self.tls else "http", port(self.near))
        return self

    def keep(self, serve):
        async def run(r, w):
            task = asyncio.current_task()
            self.tasks.add(task)
            try:
                await serve(r, w)
            except (OSError, ssl.SSLError, asyncio.IncompleteReadError, asyncio.CancelledError):
                pass
            finally:
                self.tasks.discard(task)
                w.close()
        return run

    async def close(self):
        self.near.close()
        self.far.close()
        for t in list(self.tasks):
            t.cancel()
        await asyncio.sleep(0)

    def hit(self):
        """Whether this connection is a disturbed one."""
        if not self.bad or random.randrange(ONE_IN):
            return False
        self.faults += 1
        return True

    def step(self, name):
        if self.bad:
            self.seen.setdefault(name, []).append(round((time.monotonic() - self.t0) * 1000, 1))

    async def client_end(self, cr, cw):
        """The delay. With real TLS only the TCP connect has to be added."""
        ready = time.monotonic() + (2 if self.tls else 4) * self.oneway
        cut = self.fault == "cut" and self.hit()
        fr, fw = await asyncio.open_connection("127.0.0.1", self.far_port)
        try:
            if cut:  # the server's first flight never comes back
                first = await cr.read(1)
                await asyncio.sleep(max(0, ready - time.monotonic()) + 2 * self.oneway)
                return first
            await self.until_one_ends(self.delayed(cr, fw, ready), self.delayed(fr, cw, 0))
        finally:
            fw.close()

    @staticmethod
    async def until_one_ends(*ways):
        """Runs both ways; the end of one ends the connection."""
        tasks = [asyncio.ensure_future(w) for w in ways]
        try:
            await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
        finally:
            for t in tasks:
                t.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)

    async def delayed(self, r, w, ready):
        """Copies r to w one way later; nothing leaves before ready."""
        q = asyncio.Queue()

        async def write():
            while (item := await q.get())[1]:
                if (d := item[0] - time.monotonic()) > 0:
                    await asyncio.sleep(d)
                w.write(item[1])
                await w.drain()
            if (d := item[0] - time.monotonic()) > 0:
                await asyncio.sleep(d)

        t = asyncio.ensure_future(write())
        try:
            while True:
                try:
                    data = await r.read(65536)
                except OSError:
                    data = b""
                q.put_nowait((max(ready, time.monotonic()) + self.oneway, data))
                if not data:
                    break
            await t
        finally:
            t.cancel()

    async def broker_end(self, cr, cw):
        head = await cr.readuntil(b"\r\n\r\n")
        url = head.split(b" ", 2)[1].decode()
        q = dict(p.split("=", 1) for p in url.partition("?")[2].split("&") if "=" in p)
        what = ("room-" if url.partition("?")[0].endswith("/room") else "") + q.get("role", "")
        if self.bad:
            self.requests[what] = self.requests.get(what, 0) + 1
        self.step(what + "_asked")
        fault = self.fault if self.fault in ("no-answer", "silent") and self.hit() else ""
        slow = self.fault == "slow" and self.bad
        self.turn = not self.turn
        if slow and self.turn:
            await asyncio.sleep(SLOW_S)
        if fault == "no-answer" and self.turn:
            await self.drain(cr)
            return
        br, bw = await asyncio.open_connection("127.0.0.1", self.port)
        try:
            bw.write(head)
            if fault == "no-answer":
                await self.until_one_ends(self.drain(cr), self.drain(br))
                return
            answer = await br.readuntil(b"\r\n\r\n")
            if slow and not self.turn:
                await asyncio.sleep(SLOW_S)
            if b" 101 " in answer.split(b"\r\n", 1)[0]:
                self.step(what + "_open")
            cw.write(answer)
            await cw.drain()
            if fault == "silent":
                await self.until_one_ends(self.drain(cr), self.drain(br))
                return
            await self.until_one_ends(self.copy(cr, bw), self.copy(br, cw))
        finally:
            bw.close()

    async def drain(self, r):
        while await r.read(65536):
            pass

    async def copy(self, r, w):
        while data := await r.read(65536):
            w.write(data)
            await w.drain()


class Bench(setup.Bench):
    async def start(self, binaries, broker, tls):
        await super().start({"broker": broker})
        self.binaries = binaries
        self.tls = None
        if tls:
            self.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            self.tls.load_cert_chain(*certificate(tls))
            self.base_env["DS_BENCH_CA"] = tls + "/tls.crt"
        return self

    async def state(self, name, url):
        env = self.env(name)
        d = env["DEVICE_SLOT_STATE_DIR"]
        shutil.rmtree(d)
        os.makedirs(d + "/lend", 0o700)
        with open(os.open(d + "/lend/config.json", os.O_WRONLY | os.O_CREAT, 0o600), "w") as f:
            json.dump({"version": 1, "brokers": [url], "transport": "relay"}, f)
        return env

    async def claim(self, binary, env, link, limit):
        """Runs `borrow claim`; returns the process and its envelope, or None."""
        p = await asyncio.create_subprocess_exec(binary, "--json", "borrow", "claim", "--hold", "--transport", "relay", env=env, stdin=PIPE, stdout=PIPE,
                                                 stderr=asyncio.subprocess.DEVNULL, start_new_session=True)
        p.stdin.write((link + "\n").encode())
        p.stdin.close()
        try:
            return p, json.loads(await asyncio.wait_for(p.stdout.readline(), limit))
        except (ValueError, asyncio.TimeoutError):
            return p, None

    async def end(self, p):
        if p and p.returncode is None:
            p.kill()
            await p.wait()

    async def lease(self, version, rtt_ms, fault):
        """One start. version is a binary, or owner+caller."""
        owner, _, caller = version.partition("+")
        owner, caller = self.binaries[owner], self.binaries[caller or owner]
        line = await Line(self.brokers["broker"][1], rtt_ms, fault, self.tls).start()
        envs = [await self.state(s, line.url) for s in ("owner", "caller")]
        own = envs[0]["DEVICE_SLOT_STATE_DIR"]
        out = {"version": version, "rtt_ms": rtt_ms, "fault": fault}
        worker = claim = again = None
        try:
            offer = await asyncio.create_subprocess_exec(owner, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--rights", "debug", env=envs[0],
                                                         stdout=PIPE, stderr=asyncio.subprocess.DEVNULL, start_new_session=True)
            offered = json.loads((await asyncio.wait_for(offer.communicate(), 30))[0])
            link = offered["data"]["claim_url"]
            with open(own + "/leases/" + SERIAL + ".json") as f:
                worker = json.load(f).get("pid")
            await asyncio.sleep(max(0.3, 6 * line.oneway))  # the offer waits at the broker
            line.bad, line.t0 = True, time.monotonic()
            claim, held = await self.claim(caller, envs[1], link, 90)
            took = time.monotonic() - line.t0
            out |= {"requests": sum(line.requests.values()), "faults": line.faults, "asked": line.requests, "steps": line.seen}
            line.bad = False
            if held and held["ok"] and held["data"].get("path") == "relay":
                out["setup_ms"] = round(took * 1000, 1)
                rel = await asyncio.create_subprocess_exec(caller, "--json", "borrow", "release", "--lease", held["data"]["device_slot_lease"], env=envs[1],
                                                           stdout=asyncio.subprocess.DEVNULL, stderr=asyncio.subprocess.DEVNULL)
                await asyncio.wait_for(rel.wait(), 20)
                await asyncio.wait_for(claim.wait(), 20)
            else:
                out["failed"] = str((held or {}).get("error", "no envelope")).replace(line.url, "<broker>")[:300]
                out["failed_ms"] = round(took * 1000, 1)
                await self.end(claim)
                await asyncio.sleep(3)
                again, held = await self.claim(caller, await self.state("again", line.url), link, 40)
                out["burnt"] = not (held and held["ok"])
            with open(own + "/audit.jsonl") as f:
                out["leases"] = f.read().count('"lend_granted"')
        except (ValueError, KeyError, TypeError, OSError, asyncio.TimeoutError) as err:
            out["broken"] = repr(err)[:300]  # the bench itself, not a start
        finally:
            await self.end(claim)
            await self.end(again)
            for i in range(120):
                if not worker:
                    break
                try:
                    os.kill(worker, 0 if i % 60 else (signal.SIGTERM if i == 0 else signal.SIGKILL))
                except OSError:
                    break
                await asyncio.sleep(0.05)
            await line.close()
        return out


async def starts(a):
    bench = await Bench().start(dict(b.split("=", 1) for b in a.bin), a.broker, a.tls)
    names = a.pair or list(bench.binaries)
    try:
        for i in range(a.runs):
            for v in names[i % len(names):] + names[: i % len(names)]:
                print(json.dumps(await bench.lease(v, a.rtt, a.fault)), flush=True)
    finally:
        await bench.close()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(required=True)
    s = sub.add_parser("starts")
    s.add_argument("--bin", action="append", required=True, help="version=path")
    s.add_argument("--broker", required=True, help="the binary that serves the broker")
    s.add_argument("--pair", action="append", help="version, or owner+caller")
    s.add_argument("--rtt", type=int, default=400)
    s.add_argument("--runs", type=int, default=5)
    s.add_argument("--fault", default="", choices=["", "no-answer", "silent", "cut", "slow"])
    s.add_argument("--tls", default="", help="a directory with tls.crt and tls.key, made if they are missing")
    s.set_defaults(do=lambda a: asyncio.run(starts(a)))
    a = ap.parse_args()
    a.do(a)


if __name__ == "__main__":
    main()
