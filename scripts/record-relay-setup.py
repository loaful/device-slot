#!/usr/bin/env python3
"""Records how fast a lease starts on the relay: docs/evidence/relay-setup.json.

Every lease is the shipped commands from outside: `lend offer`, then `borrow
claim --hold --transport relay`, each version against its own `broker serve`.
Between them and the broker stands a TCP path with a delay: a round trip
between the two sides crosses it four times, and a new connection takes two
round trips to the broker more, for TCP and TLS. setup_ms runs from the start
of `borrow claim` to its hold envelope: the lease can be used.

The path also reads the room. A start waits for a repeated first flight when
the first packet that the Host gets on one of the three connections is not,
byte for byte, one that the Caller sent there within 100 ms of its first: QUIC
sends a lost flight again after 200 ms, in new packets. The control is the new
version with its own repetition taken out, which must show such starts.

`record` builds the versions from git and records the parts it is told, or all
of them, some minutes each. A part is written as soon as it is done, beside the
parts already recorded of the same code. `leases` runs leases of any binaries
and prints one JSON line each. Run with python3 -I.
"""
import argparse, asyncio, datetime, json, os, shutil, signal, statistics, subprocess, sys, tempfile, time

BASE, V220 = "c222468", "v2.2.0"
CODE = ("cmd", "internal", "go.mod", "go.sum", "third_party")
PARTS = {"setup": ("base", "v220", "after"), "order": ("after", "control"), "short": ("base", "after"), "auto": ("base", "after")}
BENCHES = 2  # at once
FIRST_FLIGHT_S = 0.1  # internal/leaseconn/flight.go: flightWritten
FRAME_HEADER = 25  # internal/route/frame.go: headerBytes
SERIAL = "USB-SETUP-1"
CONNECT_RTTS = 2  # TCP and TLS 1.3, which a loopback connection does not have
LANES = ("interactive", "picture", "bulk")


class Frames:
    """The QUIC packets of the room messages in one direction."""

    def __init__(self):
        self.buf = b""

    def feed(self, data):
        self.buf += data
        out = []
        while len(self.buf) >= 2:
            b, n, at = self.buf, self.buf[1] & 0x7F, 2
            if n == 126:
                n, at = int.from_bytes(b[2:4], "big"), 4
            elif n == 127:
                n, at = int.from_bytes(b[2:10], "big"), 10
            masked = b[1] & 0x80
            end = at + (4 if masked else 0) + n
            if len(b) < end:
                break
            body = b[end - n:end]
            if masked:
                key = (b[at:at + 4] * (n // 4 + 1))[:n]
                body = (int.from_bytes(body, "big") ^ int.from_bytes(key, "big")).to_bytes(n, "big")
            # 10ttccah, type 0 is data: packets, each behind its length.
            if b[0] & 0x0F == 2 and n > FRAME_HEADER and body[0] & 0xF0 == 0x80:
                body = body[FRAME_HEADER:]
                while len(body) > 2:
                    size = int.from_bytes(body[:2], "big")
                    out.append(body[2:2 + size])
                    body = body[2 + size:]
            self.buf = b[end:]
        return out


class Path:
    """The TCP way of both sides to one broker."""

    def __init__(self, port, rtt_ms, hold_ms):
        self.port, self.hold = port, {k: v / 1000 for k, v in hold_ms.items()}
        self.oneway = rtt_ms / 4000  # a round trip of the lease crosses four
        self.seat, self.sent, self.got = {}, {}, {}

    async def start(self):
        self.server = await asyncio.start_server(self.serve, "127.0.0.1", 0)
        self.url = "http://127.0.0.1:%d/slot" % self.server.sockets[0].getsockname()[1]
        return self

    async def serve(self, cr, cw):
        bw = None
        try:
            came = time.monotonic()
            head = await cr.readuntil(b"\r\n\r\n")
            url = head.split(b" ", 2)[1].decode()
            q = dict(p.split("=", 1) for p in url.partition("?")[2].split("&") if "=" in p)
            role, lane = q.get("role", ""), q.get("lane", q.get("channel", ""))
            what = url.partition("?")[0].rpartition("/")[2]
            room = what == "room"
            extra = CONNECT_RTTS * 2 * self.oneway + (self.hold.get(role, 0) if room else 0)
            br, bw = await asyncio.open_connection("127.0.0.1", self.port)

            def up(data, frames=Frames()):
                if room and role == "caller" and lane not in self.got:
                    for p in frames.feed(data):
                        at, flight = self.sent.setdefault(lane, (time.monotonic(), []))
                        if time.monotonic() < at + FIRST_FLIGHT_S:
                            flight.append(p)

            def down(data, state={"head": b"", "frames": Frames()}):
                if state["head"] is not None:
                    state["head"] += data
                    top, sep, data = state["head"].partition(b"\r\n\r\n")
                    if not sep:
                        return
                    state["head"] = None
                    if room:
                        self.seat[role, lane] = time.monotonic()
                if room and role == "host" and lane not in self.got and (p := state["frames"].feed(data)):
                    self.got[lane] = (time.monotonic(), p[0])

            await asyncio.gather(
                self.pipe(cr, bw, up, None, (came + extra, head)),
                self.pipe(br, cw, None, down, None),
            )
        except (OSError, asyncio.IncompleteReadError):
            pass
        finally:
            for w in (cw, bw):
                if w:
                    w.close()

    async def pipe(self, r, w, leaving, coming, first):
        q = asyncio.Queue()
        notbefore = 0
        if first:
            notbefore = first[0] + self.oneway
            q.put_nowait((notbefore, first[1], True))

        async def write():
            while (item := await q.get()) is not None:
                at, data, is_head = item
                if (d := at - time.monotonic()) > 0:
                    await asyncio.sleep(d)
                w.write(data)
                if leaving and not is_head:
                    leaving(data)
                await w.drain()
            if w.can_write_eof():
                w.write_eof()

        t = asyncio.ensure_future(write())
        try:
            while data := await r.read(65536):
                if coming:
                    coming(data)
                q.put_nowait((max(notbefore, time.monotonic() + self.oneway), data, False))
        except OSError:
            pass
        q.put_nowait(None)
        try:
            await t
        except OSError:
            pass

    def starts(self):
        """What the room saw of the three connections."""
        late = [self.got[k][0] - max(self.sent[k][0], self.seat["host", k]) for k in LANES]
        return {
            "repeats": sum(self.got[k][1] not in self.sent[k][1] for k in LANES),
            "first_flight_late_ms": round(max(late) * 1000, 1),
            "caller_ahead_ms": round((self.seat["host", LANES[0]] - self.seat["caller", LANES[0]]) * 1000, 1),
        }


async def adb(r, w):
    """An adb server with one phone, as far as a grant and one shell command ask."""
    msg = lambda s: b"OKAY" + b"%04x" % len(s) + s.encode()
    selected = False
    try:
        while True:
            req = (await r.readexactly(int(await r.readexactly(4), 16))).decode()
            if req.startswith("host:tport:"):
                w.write(b"OKAY" + (17).to_bytes(8, "little"))
                selected = True
                continue
            if selected:
                w.write(b"OKAY" + (b"37\n" if req.startswith("shell") else b""))
            else:
                w.write(msg({"host:version": "0029", "host:devices": SERIAL + "\tdevice\n"}.get(req, "device" if req.endswith("get-state") else "cmd")))
            break
        await w.drain()
    except (OSError, ValueError, asyncio.IncompleteReadError):
        pass
    finally:
        w.close()


async def broker(binary, env):
    s = await asyncio.start_server(lambda r, w: None, "127.0.0.1", 0)
    port = s.sockets[0].getsockname()[1]
    s.close()
    p = await asyncio.create_subprocess_exec(binary, "broker", "serve", "--listen", "127.0.0.1:%d" % port, env=env,
                                             stdout=asyncio.subprocess.DEVNULL, stderr=asyncio.subprocess.DEVNULL)
    for _ in range(200):
        try:
            (await asyncio.open_connection("127.0.0.1", port))[1].close()
            return p, port
        except OSError:
            await asyncio.sleep(0.05)
    sys.exit("no broker from " + binary)


class Bench:
    async def start(self, binaries):
        self.dir = tempfile.mkdtemp(prefix="ds-setup-", dir="/tmp")
        self.binaries = binaries
        fake = self.dir + "/bin"
        os.mkdir(fake)
        for name, body in {
            "adb": 'case "$*" in *devices*) printf "List of devices attached\\n%s device product:p model:Lab device:d transport_id:17\\n";; *) exit 1;; esac' % SERIAL,
            "xcrun": "exit 1",
        }.items():
            with open(fake + "/" + name, "w") as f:
                f.write("#!/bin/sh\n" + body + "\n")
            os.chmod(fake + "/" + name, 0o755)
        self.adb = await asyncio.start_server(adb, "127.0.0.1", 0)
        self.base_env = {"HOME": self.dir + "/home", "XDG_CONFIG_HOME": self.dir + "/xdg", "PATH": fake + ":/usr/bin:/bin", "ADB_PATH": fake + "/adb",
                         "DEVICE_SLOT_ADB_PORT": str(self.adb.sockets[0].getsockname()[1]), "DEVICE_SLOT_SIMULATOR_SET": self.dir + "/sims"}
        for d in ("home", "xdg", "sims"):
            os.mkdir(self.dir + "/" + d)
        self.brokers = {}
        for name, b in binaries.items():
            self.brokers[name] = await broker(b, self.env("b-" + name))
        return self

    def env(self, state):
        d = self.dir + "/" + state
        os.makedirs(d, 0o700, exist_ok=True)
        return self.base_env | {"DEVICE_SLOT_STATE_DIR": d}

    async def close(self):
        for p, _ in self.brokers.values():
            p.terminate()
            await p.wait()
        shutil.rmtree(self.dir, ignore_errors=True)

    async def lease(self, version, rtt_ms, hold_ms):
        binary = self.binaries[version]
        path = await Path(self.brokers[version][1], rtt_ms, hold_ms).start()
        envs = [self.env(s) for s in ("owner", "caller")]
        out = {"version": version, "rtt_ms": rtt_ms}
        for e in envs:
            shutil.rmtree(e["DEVICE_SLOT_STATE_DIR"])
            os.makedirs(e["DEVICE_SLOT_STATE_DIR"] + "/lend", 0o700)
            with open(os.open(e["DEVICE_SLOT_STATE_DIR"] + "/lend/config.json", os.O_WRONLY | os.O_CREAT, 0o600), "w") as f:
                json.dump({"version": 1, "brokers": [path.url], "transport": "relay"}, f)
        run = lambda env, *args, **kw: asyncio.create_subprocess_exec(binary, "--json", *args, env=env, stdout=asyncio.subprocess.PIPE, start_new_session=True, **kw)
        worker = claim = None
        try:
            offer = await run(envs[0], "lend", "offer", "--platform", "android", "--kind", "physical", "--rights", "debug", stderr=asyncio.subprocess.PIPE)
            o, e = await asyncio.wait_for(offer.communicate(), 30)
            offered = json.loads(o)
            if not offered["ok"]:
                raise RuntimeError(str(offered["error"]))
            with open(envs[0]["DEVICE_SLOT_STATE_DIR"] + "/leases/" + SERIAL + ".json") as f:
                worker = json.load(f).get("pid")
            await asyncio.sleep(max(0.3, 6 * path.oneway))  # the offer waits at the broker
            claim = await run(envs[1], "borrow", "claim", "--hold", "--transport", "relay", stdin=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
            t0 = time.monotonic()
            claim.stdin.write((offered["data"]["claim_url"] + "\n").encode())
            claim.stdin.close()
            held = json.loads(await asyncio.wait_for(claim.stdout.readline(), 40))
            took = time.monotonic() - t0
            if not held["ok"]:
                raise RuntimeError(str(held["error"]))
            if held["data"].get("path") != "relay":
                raise RuntimeError("path " + str(held["data"].get("path")))
            out["setup_ms"] = round(took * 1000, 1)
            if version != "v220":  # its relay has no room
                out |= path.starts()
            rel = await run(envs[1], "borrow", "release", "--lease", held["data"]["device_slot_lease"], stderr=asyncio.subprocess.DEVNULL)
            await asyncio.wait_for(rel.communicate(), 20)
            await asyncio.wait_for(claim.wait(), 20)
        except (RuntimeError, ValueError, KeyError, OSError, asyncio.TimeoutError) as err:
            out["failed"] = repr(err)[:300]
        finally:
            if claim and claim.returncode is None:
                claim.kill()
                await claim.wait()
            if worker:
                for sig in (signal.SIGTERM, signal.SIGKILL):
                    for _ in range(60):
                        try:
                            os.kill(worker, 0 if _ else sig)
                        except OSError:
                            break
                        await asyncio.sleep(0.05)
            path.server.close()
        return out


async def leases(a):
    bench = await Bench().start(dict(b.split("=", 1) for b in a.bin))
    hold = {k: int(v) for k, v in (h.split("=") for h in a.hold)}
    names = list(bench.binaries)
    try:
        for i in range(a.runs):
            for v in names[i % len(names):] + names[: i % len(names)]:
                print(json.dumps(await bench.lease(v, a.rtt, hold)), flush=True)
    finally:
        await bench.close()


def without_copies(flight):
    with open(flight) as f:
        src = f.read()
    if src.count("range f.sent()") != 1:
        sys.exit("the control no longer fits flight.go")
    with open(flight, "w") as f:
        f.write(src.replace("range f.sent()", "range f.sent()[:0]"))


def record(a):
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    git = lambda *args: subprocess.run(["git", "-C", root, *args], check=True, stdout=subprocess.PIPE).stdout
    if git("status", "--porcelain", "--", *CODE):
        sys.exit("commit the code first: the record names its commit")
    after = git("log", "-1", "--format=%H", "--", *CODE).decode().strip()
    revs = {"base": BASE, "v220": V220, "after": after, "control": after}
    commits = {v: git("rev-parse", revs[v] + "^{commit}").decode().strip() for v in ("base", "v220", "after")}
    file = root + "/docs/evidence/relay-setup.json"
    out = {}
    if os.path.exists(file):
        with open(file) as f:
            out = json.load(f)
    if out.get("commits") != commits:
        out = {"recorder": "python3 -I scripts/record-relay-setup.py record", "definitions": " ".join(__doc__.split("\n\n", 1)[1].split("\n\n`record`")[0].split()),
               "commits": commits, "rtt_ms": 400, "recorded_at": {}}
    tmp = tempfile.mkdtemp(prefix="ds-relay-setup-")
    procs = []

    def each(cmds):
        """Runs the commands at once and returns their output."""
        procs[:] = [subprocess.Popen(c, stdout=subprocess.PIPE, text=True, **kw) for c, kw in cmds]
        out = [p.communicate()[0] for p in procs]
        if any(p.returncode for p in procs):
            sys.exit("failed: " + str([p.args for p in procs if p.returncode]))
        return out

    def run(versions, runs, rtt=400, hold=None):
        """runs leases of each version in turn, from BENCHES benches at once."""
        cmd = [sys.executable, "-I", os.path.abspath(__file__), "leases", "--rtt", str(rtt)]
        for v in versions:
            cmd += ["--bin", "%s=%s/%s" % (v, tmp, v)]
        for h in hold or []:
            cmd += ["--hold", h]
        n = [runs // BENCHES + (i < runs % BENCHES) for i in range(BENCHES)]
        got = [json.loads(l) for o in each([(cmd + ["--runs", str(k)], {}) for k in n if k]) for l in o.splitlines()]
        res = {}
        for v in versions:
            mine = [r for r in got if r["version"] == v]
            ok = [r for r in mine if "failed" not in r]
            res[v] = {"runs": len(mine), "failed": len(mine) - len(ok), "setup_ms_median": round(statistics.median(r["setup_ms"] for r in ok), 1)}
            if v != "v220":
                res[v] |= {"first_flight_repeats": sum(r["repeats"] > 0 for r in ok),
                           "first_flight_late_ms_max": max(r["first_flight_late_ms"] for r in ok),
                           "caller_ahead_ms_median": statistics.median(r["caller_ahead_ms"] for r in ok)}
            res[v]["setup_ms"] = [r["setup_ms"] for r in ok]
            if len(mine) > len(ok):
                res[v]["errors"] = [r["failed"] for r in mine if "failed" in r]
        print(rtt, hold or "", {v: (r["setup_ms_median"], r["failed"], r.get("first_flight_repeats")) for v, r in res.items()}, file=sys.stderr)
        return res

    def auto():
        test = "/internal/cli/relay_auto_test.go"
        shutil.copy(tmp + "/src-after" + test, tmp + "/src-base" + test)
        got = {}
        for v in PARTS["auto"]:
            src, res = tmp + "/src-" + v, tmp + "/auto-" + v + ".json"
            each([(["go", "test", "-trimpath", "-count=1", "-run", "^TestRelaySetupAuto$", "./internal/cli"], {"cwd": src, "env": os.environ | {"DEVICE_SLOT_RELAY_AUTO": res}})])
            with open(res) as f:
                got[v] = json.load(f)
        direct = {v: sum(r["path"].startswith("direct") for r in rs) for v, rs in got.items()}
        print("auto, on direct", direct, file=sys.stderr)
        return {"what": "TestRelaySetupAuto in internal/cli: auto mode, the Host's round begins late_ms late", "runs": min(map(len, got.values())),
                "started_direct_base": direct["base"], "started_direct_after": direct["after"], **got}

    try:
        for v in ("base", "v220", "after", "control"):
            if any(v in PARTS[p] for p in a.parts):
                os.mkdir(tmp + "/src-" + v)
                subprocess.run(["tar", "-x", "-C", tmp + "/src-" + v], input=git("archive", revs[v]), check=True)
                if v == "control":
                    without_copies(tmp + "/src-control/internal/leaseconn/flight.go")
                each([(["go", "build", "-trimpath", "-o", tmp + "/" + v, "./cmd/device-slot"], {"cwd": tmp + "/src-" + v})])
        for part in a.parts:
            if part == "setup":
                out |= run(PARTS[part], a.runs)
            elif part == "order":
                out["order"] = [{"id": i, "hold_ms": h} | run(["after"], a.runs, hold=[h])["after"] for i, h in (("caller-first", "host=300"), ("host-first", "caller=600"))]
                out["control"] = {"hold_ms": "host=300"} | run(["control"], a.runs, hold=["host=300"])["control"]
            elif part == "short":
                out["short"] = []
                for rtt in (20, 100):
                    r = run(PARTS[part], a.runs, rtt)
                    out["short"].append({"rtt_ms": rtt, "runs": min(x["runs"] for x in r.values()), "base_ms_median": r["base"]["setup_ms_median"], "after_ms_median": r["after"]["setup_ms_median"], **r})
            else:
                out["auto"] = auto()
            out["recorded_at"][part] = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
            with open(file + ".new", "w") as f:
                f.write(json.dumps(out, indent=1) + "\n")
            os.replace(file + ".new", file)
    finally:
        for p in procs:
            if p.poll() is None:
                p.terminate()
                p.wait()
        shutil.rmtree(tmp, ignore_errors=True)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(required=True)
    r = sub.add_parser("record")
    r.add_argument("parts", nargs="*", default=list(PARTS), help=" ".join(PARTS))
    r.add_argument("--runs", type=int, default=24, help="of each version")
    r.set_defaults(do=record)
    l = sub.add_parser("leases")
    l.add_argument("--bin", action="append", required=True, help="version=path")
    l.add_argument("--rtt", type=int, default=400)
    l.add_argument("--runs", type=int, default=5)
    l.add_argument("--hold", action="append", default=[], help="role=ms added to that side's room sockets")
    l.set_defaults(do=lambda a: asyncio.run(leases(a)))
    a = ap.parse_args()
    if set(getattr(a, "parts", [])) - set(PARTS):
        ap.error("parts are " + " ".join(PARTS))
    a.do(a)


if __name__ == "__main__":
    main()
