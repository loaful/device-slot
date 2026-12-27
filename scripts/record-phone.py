#!/usr/bin/env python3
"""Records a release beside this code on a real phone: `field` of
docs/evidence/ios-h264.json.

Both sides of every lease run on this machine, which the phone is plugged into,
with one build, and meet over the deployed broker (`--transport relay`). before
is v2.4.0 and after this commit; within each part their leases come in random
order. The first lease only sees whether the phone can take part, and is in no
row.

relay_start: start_ms runs from the start of `borrow claim` to the output of the
one read-only adb command it is given, and the steps are those of the close
report. Just before each start two requests on connections of their own, a small
and a large one, say what the line does then.
first_picture: first_picture_ms runs from asking for the screen to the first
picture, asked as soon as the lease is there, as `borrow --ui` does, and in
first_picture.later 2 s after that. The leases ask for a relay picture of 60 fps
and 2 Mbit/s.
smooth_relay: in the leases that asked at once, the list of the system settings
is dragged up and down for 16 s, half a second each time. swipe_fps is the
pictures a second between the first picture that a drag can show and the last, a
round trip after the finger.
Medians are of the leases that did not fail, and p95 is of all, a failed one
being over every time.

The leases have a state of their own, and nothing here starts, stops or restarts
an adb server. The record holds figures only: no serial, address, broker or
lease. No lease begins after --minutes, and none lasts over that and 2; what is
missing then is not recorded.

`record` builds both versions from git, runs the session and records it.
`rehearse` runs the same with a fake phone, over the deployed broker, and prints
it. `check` (make hil) runs a short session of one built binary, records nothing,
and exits 1 when a lease failed; with --fake-phone it needs no phone. Run with
python3 -I.
"""
import argparse, asyncio, contextlib, importlib.util, json, os, random, shutil, signal, ssl, statistics, subprocess, sys, tempfile, time, urllib.parse

sys.dont_write_bytecode = True
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def script(name):
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), "%s/scripts/%s.py" % (ROOT, name))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


start, field, swipe = script("record-relay-start"), script("record-field"), script("record-relay-picture-phone")
PIPE, DEVNULL = asyncio.subprocess.PIPE, asyncio.subprocess.DEVNULL
RELEASED = "v2.4.0"
FILE = ROOT + "/docs/evidence/ios-h264.json"
ASKED = {"relay_max_fps": 60, "relay_bit_rate": 2000000}
LATER_S = 2
AWAKE = "input keyevent KEYCODE_WAKEUP 2>&1"
FAILURES = (RuntimeError, ValueError, KeyError, TypeError, IndexError, OSError, asyncio.TimeoutError)


class Held(Exception):
    """A lease may still hold the phone, so no other lease may begin."""


class Session:
    """The leases of one session, one after the other."""

    def __init__(self, builds, sides, url, serial, minutes):
        self.builds, self.sides, self.url, self.serial = builds, sides, url, serial
        self.last = time.monotonic() + minutes * 60  # when no other lease begins
        self.base = tempfile.mkdtemp(prefix="ds-phone-", dir="/tmp")
        self.rows, self.began = [], time.monotonic()

    def left(self, most):
        """Seconds that a step may take which takes most at most."""
        return max(0, min(most, self.last + 108 - time.monotonic()))

    async def wait(self, what, most):
        return await asyncio.wait_for(what, self.left(most))

    async def run(self, jobs):
        """Every job is (version, what); why it stopped early, or None."""
        try:
            for version, what in jobs:
                if time.monotonic() > self.last:
                    return "the time was over"
                row = {"version": version, "what": what, "at_s": round(time.monotonic() - self.began, 1), "load": round(os.getloadavg()[0], 1)}
                self.rows.append(row)
                try:
                    await self.lease(self.builds[version], what, row)
                except FAILURES as err:
                    row["failed"] = repr(err)[:400]
                    for hide in (self.url, urllib.parse.urlsplit(self.url).hostname, self.serial):
                        row["failed"] = row["failed"].replace(hide, "<hidden>")
                print(json.dumps(row), file=sys.stderr, flush=True)
        except Held as err:  # its state stays: it says who holds the phone
            print("STOP: %s; the lease's state is in %s" % (err, self.base), file=sys.stderr)
            self.base = None
            return str(err)
        return None

    def close(self):
        if self.base:
            shutil.rmtree(self.base, ignore_errors=True)

    async def lease(self, binary, what, row):
        async with self.offer(binary) as (link, env):
            if what == "start":
                await self.start(binary, link, env, row)
            else:
                await self.look(binary, link, env, what, row)

    @contextlib.asynccontextmanager
    async def offer(self, binary):
        """A claim link of the phone, and the environment of who claims it."""
        envs = []
        for side, env in self.sides.items():
            d = self.base + "/" + side
            shutil.rmtree(d, ignore_errors=True)
            os.makedirs(d + "/lend", 0o700)
            with open(os.open(d + "/lend/config.json", os.O_WRONLY | os.O_CREAT, 0o600), "w") as f:
                json.dump({"version": 1, "brokers": [self.url], "transport": "relay"}, f)
            envs.append(env | {"DEVICE_SLOT_STATE_DIR": d})
        offer = None
        try:
            offer = await asyncio.create_subprocess_exec(binary, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--device", self.serial, "--rights", "debug",
                                                         env=envs[0], stdout=PIPE, stderr=DEVNULL, start_new_session=True)
            offered = json.loads((await self.wait(offer.communicate(), 60))[0])
            if not offered["ok"]:
                raise RuntimeError("offer: " + str(offered["error"]))
            yield offered["data"]["claim_url"], envs[1]
        finally:
            if offer and offer.returncode is None:
                offer.kill()
                await offer.wait()
            back, ended = asyncio.ensure_future(self.give_back()), None
            while not back.done():  # a signal does not cut this short
                try:
                    await asyncio.shield(back)
                except asyncio.CancelledError as err:
                    ended = err
                except Held:
                    pass
            back.result()
            if ended:
                raise ended

    async def give_back(self):
        """Ends the lease's worker, which holds the phone also when the offer was
        not made in time. It gets the time that cleaning the phone takes."""
        try:
            with open("%s/owner/leases/%s.json" % (self.base, self.serial)) as f:
                worker = json.load(f).get("pid")
        except FileNotFoundError:
            return  # no lease: nothing holds the phone
        except (OSError, ValueError) as err:
            raise Held("the lease cannot be read: " + type(err).__name__) from None
        for sig, wait in ((0, 5), (signal.SIGTERM, 10), (signal.SIGKILL, 5)):  # after a lease that ended it goes by itself
            for i in range(wait * 20):
                try:
                    os.kill(worker, 0 if i else sig)
                except ProcessLookupError:
                    parked = self.base + "/owner/cleanup_pending"
                    if sig == signal.SIGKILL or os.path.isdir(parked) and os.listdir(parked):
                        raise Held("the phone may not be clean") from None
                    return
                except OSError as err:
                    raise Held("the worker cannot be ended: " + type(err).__name__) from None
                await asyncio.sleep(0.05)
        raise Held("the worker outlives SIGKILL")

    async def claim(self, binary, link, env, *args, stderr):
        p = await asyncio.create_subprocess_exec(binary, *args, env=env, stdin=PIPE, stdout=PIPE, stderr=stderr, start_new_session=True)
        p.stdin.write((link + "\n").encode())
        p.stdin.close()
        return p

    async def start(self, binary, link, env, row):
        row["line"], _ = await self.wait(asyncio.gather(probe_line(self.url), asyncio.sleep(1)), 12)
        began, claim = time.monotonic(), None
        try:
            claim = await self.claim(binary, link, env, "borrow", "claim", "--transport", "relay", "--", "adb", "shell", "getprop", "ro.build.version.sdk", stderr=PIPE)
            said = asyncio.ensure_future(claim.stderr.read())
            line = (await self.wait(claim.stdout.readline(), 90)).decode().strip()
            took = time.monotonic() - began
            await self.wait(claim.wait(), 30)
            end, history = {}, self.base + "/owner/lend/history.jsonl"
            for _ in range(100):
                if os.path.exists(history):
                    with open(history) as f:
                        end = json.loads(f.read().splitlines()[-1])
                    break
                await asyncio.sleep(0.05)
            if report := end.get("caller_attribution"):
                row["steps"] = {"negotiate_ms": report.get("negotiate_ms")} | (report.get("phases") or {})
            if claim.returncode or not line.isdigit():
                rest = await self.wait(asyncio.gather(claim.stdout.read(), said), 5)
                raise RuntimeError("exit %s: %s" % (claim.returncode, (line + b"".join(rest).decode())[-300:]))
            if end.get("path") != "relay":
                raise RuntimeError("the path was " + str(end.get("path")))
            row["start_ms"] = round(took * 1000, 1)
        except FAILURES:
            row["failed_ms"] = round((time.monotonic() - began) * 1000, 1)
            raise
        finally:
            if claim and claim.returncode is None:
                claim.kill()
                await claim.wait()

    async def look(self, binary, link, env, what, row):
        """A lease that opens the screen: "ready", "later" or "at_once"."""
        flags = ["--%s=%d" % (k.replace("_", "-"), v) for k, v in ASKED.items()]
        claim = await self.claim(binary, link, env, "--json", "borrow", "claim", "--hold", "--transport", "relay", *flags, stderr=DEVNULL)
        try:
            got = json.loads(await self.wait(claim.stdout.readline(), 60) or b'{"ok": false, "error": "no answer"}')
            if not got["ok"]:
                raise RuntimeError("claim: " + str(got["error"]))
            if got["data"]["path"] != "relay":
                raise RuntimeError("the path was " + got["data"]["path"])
            await asyncio.to_thread(self.watch, got["data"], what, row)
            if claim.returncode is not None:
                raise RuntimeError("the lease ended")
        finally:
            if claim.returncode is None:
                claim.send_signal(signal.SIGINT)
                try:
                    await asyncio.wait_for(claim.wait(), 15)
                except asyncio.TimeoutError:
                    claim.kill()
                    await claim.wait()

    def watch(self, held, what, row):
        adb = field.Adb(held["adb_server_socket"].partition(":")[2], held["android_serial"])
        if what == "ready":
            row["wake"] = adb.shell(AWAKE)[:200]
            row["locked"] = "mDreamingLockscreen=true" in adb.shell("dumpsys window | grep -o -E 'mDreamingLockscreen=[a-z]+'")
            time.sleep(1)
        elif what == "later":
            time.sleep(LATER_S)
        asked = time.monotonic()
        viewer = swipe.Viewer(held["device_slot_screen_socket"])
        try:
            while not viewer.pictures and not viewer.ended and time.monotonic() < asked + 20:
                viewer.watch(time.monotonic() + 0.05)
            if not viewer.pictures:
                raise RuntimeError("no picture")
            row["first_picture_ms"] = round((viewer.pictures[0] - asked) * 1000, 1)
            if what == "at_once":
                row["smooth"] = self.smooth(adb, viewer)
            adb.shell(AWAKE)  # the next lease finds the display on
        finally:
            viewer.sock.close()

    def smooth(self, adb, viewer):
        # One that begins anew stands at the top of its list.
        adb.shell("am start -W -f 0x10008000 -a android.settings.SETTINGS")
        viewer.watch(time.monotonic() + 1)
        viewer.pictures.clear()
        until = time.monotonic() + swipe.WATCH
        finger = swipe.threading.Thread(target=viewer.drag, args=(until,), daemon=True)
        finger.start()
        viewer.watch(until)
        broken = viewer.ended
        finger.join(5)
        if not broken:
            adb.shell("input keyevent KEYCODE_HOME")
        got = viewer.result() or {"failed": "no drag was answered"}
        if broken:
            got["failed"] = "the screen ended"
        return got | {"encoder_restarts": len(viewer.gens) - 1, "size": "%dx%d" % (viewer.hello["width"], viewer.hello["height"])}


async def probe_line(url):
    """What one round trip on a fresh connection to the broker takes, with a
    request that fits one packet and with one that does not."""
    u = urllib.parse.urlsplit(url)
    secure = u.scheme in ("https", "wss")

    async def ask(size):
        r, w = await asyncio.open_connection(u.hostname, u.port or (443 if secure else 80), ssl=ssl.create_default_context() if secure else None)
        try:
            head = "GET %s/healthz HTTP/1.1\r\nHost: %s\r\nX-Padding: " % (u.path.rstrip("/"), u.hostname)
            t = time.monotonic()
            w.write((head + "0" * (size - len(head) - 4) + "\r\n\r\n").encode())
            await r.readuntil(b"\r\n\r\n")
            return round((time.monotonic() - t) * 1000, 1)
        finally:
            w.close()
    got = await asyncio.gather(*(asyncio.wait_for(ask(n), 10) for n in (1000, 2000)), return_exceptions=True)
    return {k: v if isinstance(v, float) else None for k, v in zip(("small_ms", "large_ms"), got)}


def broker():
    with open(os.path.expanduser("~/.device-slot/lend/config.json")) as f:
        return json.load(f)["brokers"][0]


def evidence(rows, stopped):
    """What the rows of a session show."""
    median = start.median
    of = lambda version, *what: [r for r in rows if r["version"] == version and r["what"] in what]
    out = {"broker": "deployed", "stopped_because": stopped, "relay_start": {"command": "adb shell getprop ro.build.version.sdk"},
           "first_picture": {"asked": ASKED, "later": {"after_s": LATER_S}}, "smooth_relay": {"asked": ASKED}}
    for v in ("before", "after"):
        starts = of(v, "start")
        steps = [r["steps"] for r in starts if "steps" in r and "start_ms" in r]
        out["relay_start"][v] = start.summary(starts, "start_ms") | {"steps_ms_median": {k: median([s[k] for s in steps if s.get(k) is not None]) for k in (steps[0] if steps else {})}}
        out["first_picture"][v] = start.summary(of(v, "at_once"), "first_picture_ms")
        out["first_picture"]["later"][v] = start.summary(of(v, "later"), "first_picture_ms")
        smooth = [r.get("smooth", {"failed": r.get("failed", "no picture")}) for r in of(v, "at_once")]
        good = [s for s in smooth if "failed" not in s]
        out["smooth_relay"][v] = {"runs": len(smooth), "failed": len(smooth) - len(good), "swipe_fps": [s["swipe_fps"] for s in good]} | {k + "_median": median([s[k] for s in good]) for k in ("swipe_fps", "round_trip_ms")} \
            | {"encoder_restarts": sum(s.get("encoder_restarts", 0) for s in smooth), "size": sorted({s["size"] for s in smooth if "size" in s}), "errors": [s["failed"] for s in smooth if "failed" in s]}
    asked = [r["line"] for r in rows if "line" in r]
    out["line"] = {"what": "one round trip on a fresh connection just before each start, with a request of 1000 and one of 2000 bytes; null is none within 10 s"}
    out["line"] |= {k + "_median": median([l[k] for l in asked if l[k] is not None]) for k in ("small_ms", "large_ms")}
    out["line"]["large_1_s_later"] = sum(None not in l.values() and l["large_ms"] - l["small_ms"] > 1000 for l in asked)
    return out


async def session(a, builds, sides, serial):
    """The rows of one session, and why it stopped early. A signal ends it as an
    error does: the phone is given back."""
    task = asyncio.current_task()
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        asyncio.get_running_loop().add_signal_handler(sig, task.cancel)
    s = Session(builds, sides, broker(), serial, a.minutes)
    pictures = [(v, w) for v in builds for w, n in (("at_once", a.smooth), ("later", a.later)) for _ in range(n)]
    starts = [(v, "start") for v in builds] * a.starts
    for jobs in (pictures, starts):
        random.SystemRandom().shuffle(jobs)
    try:
        stopped = await s.run([("after", "ready")])
        ready = s.rows.pop()
        if stopped or ready.get("failed") or ready["locked"] or "Exception" in ready["wake"]:
            sys.exit("the phone cannot take part: %s" % {"stopped": stopped, **{k: ready.get(k) for k in ("failed", "locked", "wake")}})
        stopped = await s.run(pictures + starts)
        return s.rows, stopped
    finally:
        s.close()


def plugged_in():
    """The serial of the one phone."""
    listed = subprocess.run([sys.executable, "-I", ROOT + "/scripts/adb-socket.py", "devices", "-l"], check=True, stdout=PIPE, text=True).stdout
    phones = [l.split()[0] for l in listed.splitlines()[1:] if l.split()[1:2] == ["device"] and not l.startswith("emulator-")]
    if len(phones) != 1:
        sys.exit("%d phones are connected, want one" % len(phones))
    return phones[0]


def check(a):
    builds = {"after": os.path.realpath(a.bin)}
    said = subprocess.run([builds["after"], "--json", "version"], check=True, stdout=PIPE, text=True).stdout
    print("device-slot %s, commit %.12s" % (json.loads(said)["data"]["version"], json.loads(said)["data"]["commit"]), flush=True)
    if a.fake_phone:
        rows, stopped = asyncio.run(on_fake_phone(a, builds))
    else:
        rows, stopped = asyncio.run(session(a, builds, {"owner": dict(os.environ), "caller": dict(os.environ)}, plugged_in()))
        for r in rows:
            if r.get("smooth", {}).get("swipe_fps") == 0:  # the fake phone's picture never moves
                r["smooth"]["failed"] = "the picture did not move"
    failed = sum("failed" in r or "failed" in r.get("smooth", {}) for r in rows)
    want = a.starts + a.smooth + a.later
    print("%d of %d leases ran on %s, %d failed%s" % (len(rows), want, "a fake phone" if a.fake_phone else "the phone", failed, "; stopped: " + stopped if stopped else ""))
    sys.exit(1 if failed or stopped or len(rows) != want else 0)


def record(a):
    if start.git("status", "--porcelain"):
        sys.exit("commit first: the record names its commit")
    serial = plugged_in()
    work = os.path.realpath(tempfile.mkdtemp(prefix="ds-phone-builds-", dir="/tmp"))
    try:
        for name, rev in (("before", RELEASED), ("after", "HEAD")):
            os.mkdir(work + "/src-" + name)
            subprocess.run(["tar", "-x", "-C", work + "/src-" + name], input=start.git("archive", rev), check=True)
            subprocess.run(["go", "build", "-trimpath", "-o", work + "/" + name, "./cmd/device-slot"], cwd=work + "/src-" + name, check=True)
        if a.build_only:
            return
        rows, stopped = asyncio.run(session(a, {v: work + "/" + v for v in ("before", "after")}, {"owner": dict(os.environ), "caller": dict(os.environ)}, serial))
    finally:
        shutil.rmtree(work, ignore_errors=True)
    commits = {v: start.git("rev-parse", r + "^{commit}").decode().strip() for v, r in (("before", RELEASED), ("after", "HEAD"))}
    whole = {}
    if os.path.exists(FILE):
        with open(FILE) as f:
            whole = json.load(f)
    whole |= {"field": {"recorder": "python3 -I scripts/record-phone.py record", "baseline": RELEASED, "commits": commits, "recorded_at": start.now(),
                                   "definitions": " ".join(__doc__.split("\n\n", 1)[1].split("\n\n`record`")[0].split())} | evidence(rows, stopped) | {"leases": rows}}
    with open(FILE + ".new", "w") as f:
        f.write(json.dumps(whole, indent=1) + "\n")
    os.replace(FILE + ".new", FILE)


async def rehearse(a):
    rows, stopped = await on_fake_phone(a, dict(b.split("=", 1) for b in a.bin))
    print(json.dumps(evidence(rows, stopped), indent=1))


async def on_fake_phone(a, builds):
    first = script("record-first-picture")
    phone, bench = await first.Phone().start(), await start.setup.Bench().start({})
    try:
        env = bench.base_env | {"DEVICE_SLOT_ADB_PORT": str(phone.port)}
        return await session(a, builds, {"owner": env, "caller": env | {"PATH": os.path.dirname(shutil.which("adb")) + ":/usr/bin:/bin"}}, first.SERIAL)
    finally:
        print("left on the phone: %d jars, %d servers" % (len(phone.jars), len(phone.servers)))
        await bench.close()
        await phone.close()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(required=True)
    for name, do, (starts, smooth, later, minutes) in (("record", record, (22, 6, 5, 27)), ("rehearse", lambda a: asyncio.run(rehearse(a)), (22, 6, 5, 27)), ("check", check, (3, 2, 1, 8))):
        p = sub.add_parser(name)
        p.add_argument("--starts", type=int, default=starts, help="leases of each version for relay_start")
        p.add_argument("--smooth", type=int, default=smooth, help="for first_picture and smooth_relay")
        p.add_argument("--later", type=int, default=later, help="for first_picture.later")
        p.add_argument("--minutes", type=float, default=minutes, help="when no other lease begins")
        if name == "check":
            p.add_argument("--bin", required=True, help="the device-slot to check, such as the candidate's")
            p.add_argument("--fake-phone", action="store_true", help="see that the check itself works")
        elif name == "rehearse":
            p.add_argument("--bin", action="append", required=True, help="before=path and after=path")
        else:
            p.add_argument("--build-only", action="store_true", help="only see that both versions build and one phone is there")
        p.set_defaults(do=do)
    a = ap.parse_args()
    a.do(a)


if __name__ == "__main__":
    main()
