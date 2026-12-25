#!/usr/bin/env python3
"""Records how soon a lease shows its first picture, and that a lease whose
screen nobody opened leaves nothing on the phone: `screen_prewarm` of
docs/evidence/perf-five.json.

Every lease is the shipped commands from outside, as in record-relay-start.py,
whose bench and line this uses: `lend offer`, then `borrow claim --hold`, then
the screen over the lease's screen.sock as record-field.py opens it.
first_picture_ms runs from asking for the screen to the first picture. direct is
a direct_lan lease between two processes of one Mac, and relay_400ms one over a
`broker serve` with a round trip of 400 ms between the two sides. There the
screen is asked for 2 s after the claim's envelope; the rows at_once ask as soon
as that is there. The two builds take turns in random order, and four leases run
at a time, each with a phone of its own. p95 is of all runs, a failed one being
over every time.

The phone is a fake one behind a fake adb server. What it charges is measured on
a Pixel 9 over USB (docs/evidence/v230-04-encoder.json): the push of the jar 45
ms (86 with its read-back), a read-back 41 ms, 367 ms from the launch of a server
until it listens, and from the second connection to the first keyframe 159 ms on
a server that has just been launched (566.5 - 41 - 367) and 254.5 ms on one that
has waited for half a second or more. A cleanup command takes 759 ms, which there
is the whole end of a capture, so it is an upper bound. A shell command and the
way over USB cost nothing, and the parts do not slow each other down as they may
on a phone.

steps are of the relay's rows, 2 s after the lease began, in ms after asking; a
negative one was done before. first_command_ms, of the rows at_once, is one shell
command sent beside the request for the screen.

no_screen_cleanup ends leases that never opened a screen, at a random moment of
the first 1.2 s where the end can be chosen. released: `borrow release`. stopped: `lend stop`. expired: at
the end of a lease of 10 s. dropped: the borrower is killed, and the lender gives
up after the 120 s that a lease lives without a route. killed: the lender's
worker is killed, a later slot command reaps its lease, and `unpark` cleans the
phone, which a killed worker cannot. leaked_jars and leaked_procs are what the
phone has afterwards; reached counts how far the preparation was when the lease
ended, and slot_free_ms is from that end until the lender's worker is gone.

`record` builds both versions from git. `leases` runs leases of any binaries and
prints one JSON line each. Run with python3 -I.
"""
import argparse, asyncio, hashlib, importlib.util, json, logging, os, random, shutil, signal, struct, subprocess, sys, tempfile, time

sys.dont_write_bytecode = True
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def script(name):
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), "%s/scripts/%s.py" % (ROOT, name))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


start, field = script("record-relay-start"), script("record-field")
SERIAL, PIPE, DEVNULL = start.SERIAL, asyncio.subprocess.PIPE, asyncio.subprocess.DEVNULL
FILE, KEY = ROOT + "/docs/evidence/perf-five.json", "screen_prewarm"
BASE = "4b666399c9db3d6a60510664013140e80c94aea7"
PUSH_S, READ_S, LISTEN_S, CLEANUP_S = 0.045, 0.041, 0.367, 0.759
ENCODER_S, ENCODER_WAITED_S, WAITED_S = 0.159, 0.2545, 0.5
WAIT_S, LATEST_END_S = 2, 1.2
AT_ONCE = 4  # leases at a time
ENDS = {"released": 900, "stopped": 900, "expired": 10, "dropped": 900, "killed": 900}  # and the lease's seconds
ROWS = {"direct": ("direct", 8), "relay_400ms": ("relay", 400)}  # --transport and the line's round trip
CONFIG = bytes.fromhex("000000016742c00ad9096c0440000003004000000a03c489920000000168cb83cb20")
KEYFRAME = bytes.fromhex("000000016588840cf118a000296b1c0004f6a38000840c9d75e0")


class Server:
    def __init__(self, args):
        self.args, self.listens, self.accepts = args, None, 0
        self.second, self.over = asyncio.Event(), asyncio.Event()


class Phone:
    """An adb server with one phone that can run the screen's server."""

    def __init__(self):
        self.jars, self.servers, self.at, self.pushes, self.tasks = {}, {}, {}, 0, set()

    async def start(self):
        self.server = await asyncio.start_server(self.serve, "127.0.0.1", 0)
        self.port = self.server.sockets[0].getsockname()[1]
        return self

    async def close(self):
        self.server.close()
        for t in list(self.tasks):
            t.cancel()
        await asyncio.gather(*self.tasks, return_exceptions=True)

    def step(self, name):
        """When something was done the first time for the picture that came."""
        self.at.setdefault(name, time.monotonic())

    def reached(self):
        if any(s.listens for s in self.servers.values()):
            return "waiting"
        return "launched" if self.servers else "pushed" if self.jars else "nothing"

    async def serve(self, r, w):
        task = asyncio.current_task()
        self.tasks.add(task)
        try:
            await self.request(r, w)
        except (OSError, ValueError, asyncio.IncompleteReadError, asyncio.CancelledError):
            pass
        finally:
            self.tasks.discard(task)
            w.close()

    async def request(self, r, w):
        message = lambda s: b"OKAY%04x" % len(s) + s.encode()
        ask = lambda: self.ask(r)
        req = await ask()
        if not req.startswith("host:tport:"):
            w.write(message({"host:version": "0029", "host:devices": SERIAL + "\tdevice\n"}.get(req, "device" if req.endswith("get-state") else "cmd")))
            await w.drain()
            return
        w.write(b"OKAY" + (17).to_bytes(8, "little"))
        req = await ask()
        if req.startswith("localabstract:scrcpy_"):
            await self.connect(req.rpartition("_")[2], r, w)
            return
        w.write(message("") if req == "reverse:list-forward" else b"OKAY")
        await w.drain()
        if req == "sync:":
            await self.sync(r, w)
        elif "DS_SCREEN_CLEAN=1" in req:
            await self.clean(req, w)
        elif "com.genymobile.scrcpy.Server " in req:
            await self.launch(req, r, w)
        elif req.startswith("shell:"):
            w.write(b"37\n")
        await w.drain()

    @staticmethod
    async def ask(r):
        return (await r.readexactly(int(await r.readexactly(4), 16))).decode()

    async def sync(self, r, w):
        while True:
            kind, n = struct.unpack("<4sI", await r.readexactly(8))
            if kind == b"SEND":
                name, data = (await r.readexactly(n)).decode().rpartition(",")[0], b""
                self.jars[name] = data  # a push that breaks off leaves a part
                self.pushes += 1
                while (part := struct.unpack("<4sI", await r.readexactly(8)))[0] == b"DATA":
                    data += await r.readexactly(part[1])
                    self.jars[name] = data
                await asyncio.sleep(PUSH_S)
                w.write(b"OKAY" + bytes(4))
            elif kind == b"RECV":
                data = self.jars.get((await r.readexactly(n)).decode())
                if data is None:
                    w.write(b"FAIL" + struct.pack("<I", 4) + b"gone")
                    continue
                await asyncio.sleep(READ_S)
                for at in range(0, len(data), 65536):
                    part = data[at:at + 65536]
                    w.write(b"DATA" + struct.pack("<I", len(part)) + part)
                w.write(b"DONE" + bytes(4))
                self.step("jar")
            else:
                return
            await w.drain()

    @staticmethod
    def names(cmd):
        """The jar and the scid that a command of the Host is about."""
        jar = cmd.split("JAR='", 1)[1].split("'", 1)[0]
        a, b = cmd.split("SCID='scid=''", 1)[1].split("'; ", 1)[0].split("''")
        return jar, a + b

    async def launch(self, cmd, r, w):
        jar, scid = self.names(cmd)
        data = self.jars.get(jar)
        s = self.servers[scid] = Server(cmd)
        self.step("launched")
        w.write(b"DS_SCREEN_PID=%d\n" % (4000 + len(self.servers)))
        await w.drain()
        if data is None or hashlib.sha256(data).digest() != hashlib.sha256(await self.pinned()).digest():
            raise ValueError("a server from a jar that is not the pinned one")

        async def listen():
            await asyncio.sleep(LISTEN_S)
            s.listens = time.monotonic()
            self.step("listens")

        up = asyncio.ensure_future(listen())
        try:
            while await r.read(65536):  # the wrapper lives as long as its input
                pass
        finally:
            up.cancel()
            self.end(scid)

    @staticmethod
    async def pinned():
        with open(ROOT + "/internal/screen/assets/scrcpy-server-v5.0.1", "rb") as f:
            return f.read()

    def end(self, scid):
        if s := self.servers.pop(scid, None):
            s.over.set()

    async def clean(self, cmd, w):
        await asyncio.sleep(CLEANUP_S)
        jar, scid = self.names(cmd)
        if "kill -TERM" in cmd:
            self.end(scid)
        if 'rm -f "$JAR"' in cmd:
            self.jars.pop(jar, None)
        left = scid in self.servers or '[ -e "$JAR" ]' in cmd and jar in self.jars
        w.write(b"DS_SCREEN_DIRTY=left\n" if left else b"DS_SCREEN_CLEAN=1\n")

    async def connect(self, scid, r, w):
        s = self.servers.get(scid)
        if not s or not s.listens or s.accepts == 2:
            w.write(b"FAIL0006closed")
            await w.drain()
            return
        s.accepts += 1
        w.write(b"OKAY")
        if s.accepts == 2:
            s.second.set()
            while await r.read(65536):
                pass
            return
        waited = time.monotonic() - s.listens >= WAITED_S
        w.write(b"\0")
        await w.drain()
        await s.second.wait()
        self.step("connected")
        await asyncio.sleep(ENCODER_WAITED_S if waited else ENCODER_S)
        w.write(b"Bench".ljust(64, b"\0") + b"h264" + struct.pack(">III", 1 << 31, 1080, 2400))
        packet = lambda flags, data: struct.pack(">QI", flags, len(data)) + data
        w.write(packet(1 << 62, CONFIG) + packet(1 << 61 | 1000, KEYFRAME.ljust(24 << 10, b"\xaa")))
        await w.drain()
        self.step("keyframe")
        await s.over.wait()


class Bench(start.Bench):
    async def start(self, binaries, broker):
        await super().start(binaries, broker, None)
        self.turn = 0
        return self

    def alive(self, pid):
        try:
            os.kill(pid, 0)
            return True
        except OSError:
            return False

    async def run(self, binary, env, *args, limit=30):
        p = await asyncio.create_subprocess_exec(binary, "--json", *args, env=env, stdout=PIPE, stderr=DEVNULL, start_new_session=True)
        out, _ = await asyncio.wait_for(p.communicate(), limit)
        return json.loads(out)

    async def lease(self, version, row, how):
        """One lease; how is "at_once", "later", or one of ENDS."""
        binary, (transport, rtt) = self.binaries[version], ROWS[row]
        phone = await Phone().start()
        line = await start.Line(self.brokers["broker"][1], rtt).start()
        self.turn += 1
        envs = []
        for side in ("owner", "caller"):
            name = "%s-%d" % (side, self.turn)
            self.env(name)
            env = await self.state(name, line.url)
            with open(env["DEVICE_SLOT_STATE_DIR"] + "/lend/config.json", "w") as f:
                json.dump({"version": 1, "brokers": [line.url], "transport": transport}, f)
            envs.append(env | {"DEVICE_SLOT_ADB_PORT": str(phone.port)})
        out, screen, claim, worker = {"version": version, "row": row, "how": how}, None, None, None
        try:
            offer = await self.run(binary, envs[0], "lend", "offer", "--platform", "android", "--kind", "physical", "--rights", "debug",
                                   "--ttl", "%ds" % ENDS.get(how, 900), "--no-stun", "--transport", transport)
            stop = [str(a) for a in offer["data"]["stop_argv"][1:]]
            with open(envs[0]["DEVICE_SLOT_STATE_DIR"] + "/leases/" + SERIAL + ".json") as f:
                worker = json.load(f)["pid"]
            await asyncio.sleep(max(0.3, 6 * line.oneway))  # the offer waits at the broker
            claim = await asyncio.create_subprocess_exec(binary, "--json", "borrow", "claim", "--hold", "--no-stun", "--transport", transport, env=envs[1],
                                                         stdin=PIPE, stdout=PIPE, stderr=DEVNULL, start_new_session=True)
            claim.stdin.write((offer["data"]["claim_url"] + "\n").encode())
            claim.stdin.close()
            held = json.loads(await asyncio.wait_for(claim.stdout.readline(), 40))["data"]
            if held["path"] != {"direct": "direct_lan"}.get(transport, transport):
                raise ValueError("the lease is on " + held["path"])
            if how in ENDS:
                await asyncio.sleep(LATEST_END_S * (1 if how in ("expired", "dropped") else random.random()))
                out |= await self.no_screen(how, binary, envs, held, stop, phone, claim, worker)
                return out
            await asyncio.sleep(0 if how == "at_once" else WAIT_S)
            out |= await asyncio.to_thread(self.look, held, how)
            asked = out.pop("asked")
            out["steps"] = {k: round((at - asked) * 1000, 1) for k, at in phone.at.items()}
            await self.run(binary, envs[1], "borrow", "release", "--lease", held["device_slot_lease"])
            await self.gone(worker, 30)
            out["left"] = len(phone.jars) + len(phone.servers)
        except (ValueError, KeyError, TypeError, OSError, asyncio.TimeoutError) as err:
            out["failed"] = repr(err)[:200].replace(line.url, "<broker>")
        finally:
            await self.end(claim)
            if worker and self.alive(worker):
                os.kill(worker, signal.SIGKILL)
            await line.close()
            await phone.close()
        return out

    @staticmethod
    def look(held, how):
        """Opens the screen as record-field.py does, and sends a command beside it."""
        out, command = {}, None
        if how == "at_once":
            adb = field.Adb(held["adb_server_socket"].partition(":")[2], held["android_serial"])
            began = time.monotonic()
            command = field.threading.Thread(target=lambda: adb.shell("getprop ro.product.model") and out.update(first_command_ms=round((time.monotonic() - began) * 1000, 1)))
            command.start()
        screen = field.Screen(held["device_slot_screen_socket"])
        try:
            asked = time.monotonic()
            screen.watch(asked + 20, lambda: len(screen.pictures) > 0)
            if not screen.pictures:
                raise ValueError("no picture")
            out |= {"asked": asked, "first_picture_ms": round((screen.pictures[0] - asked) * 1000, 1)}
        finally:
            screen.sock.close()
        if command:
            command.join(20)
        return out

    async def gone(self, pid, limit):
        began = time.monotonic()
        while self.alive(pid):
            if time.monotonic() - began > limit:
                raise ValueError("the lender's worker did not end")
            await asyncio.sleep(0.02)
        return time.monotonic()

    async def no_screen(self, how, binary, envs, held, stop, phone, claim, worker):
        out = {"reached": phone.reached()}
        ended = time.monotonic()
        if how == "released":
            await self.run(binary, envs[1], "borrow", "release", "--lease", held["device_slot_lease"])
        elif how == "stopped":
            await self.run(binary, envs[0], *stop)
        elif how == "dropped":
            claim.kill()
        elif how == "killed":
            os.kill(worker, signal.SIGKILL)
        done = await self.gone(worker, 160)
        if how != "expired":
            out["slot_free_ms"] = round((done - ended) * 1000, 1)
        if how == "killed":
            await asyncio.sleep(0.1)  # the phone sees the connection end
            out["left_by_the_kill"] = {"jars": len(phone.jars), "procs": len(phone.servers)}
            await self.run(binary, envs[0], "release", SERIAL, "--owner", "bench")
            if out["left_by_the_kill"]["jars"]:
                answer = await self.run(binary, envs[0], "unpark", SERIAL)
                if not answer["ok"]:
                    raise ValueError("unpark: " + answer["error"]["code"])
        state = envs[0]["DEVICE_SLOT_STATE_DIR"]
        listed = lambda d: [f for f in (os.listdir(state + "/" + d) if os.path.isdir(state + "/" + d) else ())]
        return out | {"jars": len(phone.jars), "procs": len(phone.servers), "pushes": phone.pushes, "parked": bool(listed("cleanup_pending") or listed("screen_journals"))}


async def leases(a):
    """Runs every row of a.row (row:how) a.runs times with each binary."""
    logging.getLogger("asyncio").setLevel(logging.ERROR)  # it warns of writes to a side that has left
    bench = await Bench().start(dict(b.split("=", 1) for b in a.bin), a.broker)
    jobs = [(v, *r.split(":")) for r in a.row for v in bench.binaries for _ in range(a.runs)]
    random.shuffle(jobs)

    async def lane():
        while jobs:
            print(json.dumps(await bench.lease(*jobs.pop())), flush=True)

    try:
        await asyncio.gather(*(lane() for _ in range(a.lanes)))
    finally:
        await bench.close()


STEPS = [
    ("jar", "the jar is on the phone and read back"),
    ("launched", "a server is launched"),
    ("listens", "it listens"),
    ("connected", "the Host is connected to it, and its encoder starts"),
    ("keyframe", "the phone has sent the first keyframe"),
]


def summary(rows, key="first_picture_ms"):
    ok = [r[key] for r in rows if key in r]
    return {"failed": len(rows) - len(ok), key + "_median": start.median(ok), "p95": start.p95(ok, len(rows))}


def record(a):
    if start.git("status", "--porcelain", "--", *start.setup.CODE):
        sys.exit("commit the code first: the record names its commit")
    after = start.git("log", "-1", "--format=%H", "--", *start.setup.CODE).decode().strip()
    work = os.path.realpath(tempfile.mkdtemp(prefix="ds-first-picture-", dir="/tmp"))
    try:
        for name, rev in (("before", BASE), ("after", after)):
            src = work + "/src-" + name
            os.mkdir(src)
            subprocess.run(["tar", "-x", "-C", src], input=start.git("archive", rev), check=True)
            subprocess.run(["go", "build", "-trimpath", "-o", work + "/" + name, "./cmd/device-slot"], cwd=src, check=True)

        def run(names, rows, lanes):
            cmd = [sys.executable, "-I", os.path.abspath(__file__), "leases", "--broker", work + "/before", "--runs", str(a.runs), "--lanes", str(lanes)]
            cmd += [x for n in names for x in ("--bin", "%s=%s/%s" % (n, work, n))] + [x for r in rows for x in ("--row", r)]
            got = subprocess.run(cmd, check=True, stdout=subprocess.PIPE, text=True).stdout
            return [json.loads(l) for l in got.splitlines()]

        pictures = run(("before", "after"), [r + ":" + how for r in ROWS for how in ("later", "at_once")], AT_ONCE)
        ends = run(("after",), ["direct:" + how for how in ENDS], AT_ONCE * 5)
    finally:
        shutil.rmtree(work, ignore_errors=True)
    of = lambda row, how, v: [r for r in pictures if (r["row"], r["how"], r["version"]) == (row, how, v)]
    out = {"recorder": "python3 -I scripts/record-first-picture.py record", "definitions": " ".join(__doc__.split("\n\n", 1)[1].split("\n\n`record`")[0].split())}
    for how, suffix in (("later", ""), ("at_once", "_at_once")):
        for row in ROWS:
            out[row + suffix] = {"runs": a.runs} | {v: summary(of(row, how, v)) for v in ("before", "after")}
            if how == "at_once":
                for v in ("before", "after"):
                    out[row + suffix][v]["first_command_ms_median"] = summary(of(row, how, v), "first_command_ms")["first_command_ms_median"]
    out["steps"] = []
    for step, what in STEPS + [("picture", "the borrower has the picture")]:
        at = lambda v: start.median([r["first_picture_ms"] if step == "picture" else r["steps"][step] for r in of("relay_400ms", "later", v) if "first_picture_ms" in r])
        out["steps"].append({"step": step, "what": what, "before_ms_median": at("before"), "after_ms_median": at("after")})
    bad = [r for r in pictures + ends if "failed" in r]
    good = [r for r in ends if "failed" not in r]
    out["no_screen_cleanup"] = {
        "runs": len(ends), "failed": len(ends) - len(good),
        "ends": [{
            "end": how, "runs": len(rows), "leaked_jars": sum(r["jars"] for r in rows), "leaked_procs": sum(r["procs"] for r in rows), "parked": sum(r["parked"] for r in rows),
            "reached": {k: n for k in ("nothing", "pushed", "launched", "waiting") if (n := sum(r["reached"] == k for r in rows))},
            "slot_free_ms_median": start.median([r["slot_free_ms"] for r in rows if "slot_free_ms" in r]),
        } | ({"jars_before_unpark": sum(r["left_by_the_kill"]["jars"] for r in rows), "procs_before_unpark": sum(r["left_by_the_kill"]["procs"] for r in rows)} if how == "killed" else {})
            for how in ENDS for rows in [[r for r in good if r["how"] == how]]],
        "leaked_jars": sum(r["jars"] for r in good), "leaked_procs": sum(r["procs"] for r in good),
    }
    out |= {"errors": [r["failed"] for r in bad], "left_after_a_screen": sum(r.get("left", 0) for r in pictures),
            "commits": {"before": BASE, "after": after}, "recorded_at": start.now()}
    whole = {}
    if os.path.exists(FILE):
        with open(FILE) as f:
            whole = json.load(f)
    whole[KEY] = out
    with open(FILE + ".new", "w") as f:
        f.write(json.dumps(whole, indent=1) + "\n")
    os.replace(FILE + ".new", FILE)


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("record")
    r.add_argument("--runs", type=int, default=12)
    l = sub.add_parser("leases")
    l.add_argument("--bin", action="append", required=True, metavar="NAME=PATH")
    l.add_argument("--broker", required=True)
    l.add_argument("--row", action="append", required=True, metavar="ROW:HOW")
    l.add_argument("--runs", type=int, default=1)
    l.add_argument("--lanes", type=int, default=1)
    a = p.parse_args()
    if a.cmd == "record":
        record(a)
    else:
        asyncio.run(leases(a))


if __name__ == "__main__":
    main()
