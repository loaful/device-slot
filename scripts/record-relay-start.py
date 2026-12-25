#!/usr/bin/env python3
"""Records how fast a lease starts over the relay, also on a bad line: `startup`
of docs/evidence/perf-five.json, and with a phone its `field.relay_start`.

Every start is the shipped commands from outside, as in record-relay-setup.py,
whose bench this uses: `lend offer`, then `borrow claim --hold --transport
relay`. setup_ms runs from the start of `borrow claim` to its hold envelope.
before is the code this one started from, and after is this one; both sides of a
lease are of one version. All leases share one `broker serve` of before. Between
a side and the broker
is a TCP path with a delay: a round trip between the two sides crosses it four
times, and a new connection takes two round trips to the broker more, for TCP
and TLS, before its request goes out.

A disturbed row disturbs the connections that either side makes from the start
of `borrow claim` on, whatever they are for, one in eight at random:
  no-answer  the request gets no answer; the broker gets every other one of them
  silent     the socket opens, and then carries nothing either way
  cut        the connection ends during its TLS handshake
A disturbed connection stays open until its client closes it, and then ends for
the broker too. disturbed_connections counts them by what they asked for. A
connection that is cut has not asked yet: there it counts whether the broker had
paired the claim with the offer, before which the claim is made and after which
the room; some of these are spare ones that nothing would have been asked on.
The row `cut` speaks real TLS to the path. For that its binaries
are built with one change, a certificate authority that they trust besides
(--tls), and calm_ms_median is of the same binaries. slow_broker answers every
request 11 s late, and gets every other one of them 11 s late as well.

After a start that failed, a second `borrow claim` of the same link from another
state root shows whether the link was burnt: it gave no lease and gives none any
more. leases_per_link counts the grants in the owner's audit log. requests are
those that reached the end of the path, of both sides, from `borrow claim` to
the lease, and their median and maximum are of all runs. Medians and maxima of
times are of the starts that did not fail; the time that 95 of 100 stay within is
of all of them, a failed one being over every time.

lazy_on_demand is what a lease over the relay does after it began with one
connection: TestLazyConnections in internal/cli, whole leases over a simulated
relay of 400 ms. direct_breakdown is a start with `--transport auto --no-stun`
whose two sides are both on this Mac and meet over its local addresses, with a
broker 400 ms away. The steps up to claim_open are those that the broker sees,
and the others those of the Caller's close report, each from the one before.

The part `field` goes through the deployed broker with the phone on this machine,
v2.4.0 against after in random order. There start_ms runs from the start of `borrow
claim` to the output of the one read-only adb command it is given, and the steps
are those of the close report. Just before each start two requests on connections
of their own, a small and a large one, say what the line does then.

`rehearse` runs starts like those of the field with a fake phone and prints them.
`record` builds the versions from git and records the parts it is told, each
beside the parts already recorded of the same code. `gate` runs `make gate` on
the commit that is checked out and records how it ended. `starts` runs starts of
any binaries and prints one JSON line each. Run with python3 -I.
"""
import argparse, asyncio, datetime, importlib.util, json, os, random, shutil, signal, ssl, statistics, subprocess, sys, tempfile, time, urllib.parse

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
        self.requests, self.faults, self.seen = {}, {}, {}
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

    def hit(self, what):
        """Whether this connection, which is for what, is a disturbed one."""
        if not self.bad or random.randrange(ONE_IN):
            return False
        self.faults[what] = self.faults.get(what, 0) + 1
        return True

    def step(self, name):
        if self.bad:
            self.seen.setdefault(name, []).append(round((time.monotonic() - self.t0) * 1000, 1))

    async def client_end(self, cr, cw):
        """The delay. With real TLS only the TCP connect has to be added."""
        ready = time.monotonic() + (2 if self.tls else 4) * self.oneway
        cut = self.fault == "cut" and self.hit("paired" if "claim_open" in self.seen else "unpaired")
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
        fault = self.fault if self.fault in ("no-answer", "silent") and self.hit(what) else ""
        slow = self.fault == "slow" and self.bad
        self.turn = turn = not self.turn
        if slow and turn:
            await asyncio.sleep(SLOW_S)
        if fault == "no-answer" and turn:
            await self.drain(cr)
            return
        br, bw = await asyncio.open_connection("127.0.0.1", self.port)
        try:
            bw.write(head)
            if fault == "no-answer":
                await self.until_one_ends(self.drain(cr), self.drain(br))
                return
            answer = await br.readuntil(b"\r\n\r\n")
            if slow and not turn:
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
    async def start(self, binaries, broker, tls, transport="relay"):
        await super().start({"broker": broker})
        self.binaries, self.transport = binaries, transport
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
            json.dump({"version": 1, "brokers": [url], "transport": self.transport} | ({"stun": False} if self.transport != "relay" else {}), f)
        return env

    async def claim(self, binary, env, link, limit):
        """Runs `borrow claim`; returns the process and its envelope, or None."""
        p = await asyncio.create_subprocess_exec(binary, "--json", "borrow", "claim", "--hold", "--transport", self.transport, env=env, stdin=PIPE, stdout=PIPE,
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

    @staticmethod
    async def report(own):
        """What the Caller said of its start, from the Host's history."""
        for _ in range(100):
            if os.path.exists(own + "/lend/history.jsonl"):
                with open(own + "/lend/history.jsonl") as f:
                    a = json.loads(f.read().splitlines()[-1])["caller_attribution"]
                return {"negotiate_ms": a["negotiate_ms"]} | a["phases"]
            await asyncio.sleep(0.05)
        raise ValueError("no history")

    async def lease(self, version, rtt_ms, fault):
        """One start, both sides of the same build."""
        binary = self.binaries[version]
        line = await Line(self.brokers["broker"][1], rtt_ms, fault, self.tls).start()
        envs = [await self.state(s, line.url) for s in ("owner", "caller")]
        own = envs[0]["DEVICE_SLOT_STATE_DIR"]
        out = {"version": version, "rtt_ms": rtt_ms, "fault": fault}
        worker = claim = again = None
        try:
            offer = await asyncio.create_subprocess_exec(binary, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--rights", "debug", env=envs[0],
                                                         stdout=PIPE, stderr=asyncio.subprocess.DEVNULL, start_new_session=True)
            offered = json.loads((await asyncio.wait_for(offer.communicate(), 30))[0])
            link = offered["data"]["claim_url"]
            with open(own + "/leases/" + SERIAL + ".json") as f:
                worker = json.load(f).get("pid")
            await asyncio.sleep(max(0.3, 6 * line.oneway))  # the offer waits at the broker
            line.bad, line.t0 = True, time.monotonic()
            claim, held = await self.claim(binary, envs[1], link, 90)
            took = time.monotonic() - line.t0
            out |= {"requests": sum(line.requests.values()), "faults": line.faults, "asked": line.requests, "steps": line.seen}
            line.bad = False
            if held and held["ok"] and (held["data"].get("path") == "relay") == (self.transport == "relay"):
                out["setup_ms"] = round(took * 1000, 1)
                rel = await asyncio.create_subprocess_exec(binary, "--json", "borrow", "release", "--lease", held["data"]["device_slot_lease"], env=envs[1],
                                                           stdout=asyncio.subprocess.DEVNULL, stderr=asyncio.subprocess.DEVNULL)
                await asyncio.wait_for(rel.wait(), 20)
                await asyncio.wait_for(claim.wait(), 20)
                if self.transport != "relay":
                    out["report"] = await self.report(own)
            else:
                out["failed"] = str((held or {}).get("error", "no envelope")).replace(line.url, "<broker>")[:300]
                out["failed_ms"] = round(took * 1000, 1)
                await self.end(claim)
                await asyncio.sleep(3)
                again, held = await self.claim(binary, await self.state("again", line.url), link, 40)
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
    bench = await Bench().start(dict(b.split("=", 1) for b in a.bin), a.broker, a.tls, a.transport)
    names = list(bench.binaries)
    try:
        for i in range(a.runs):
            for v in names[i % len(names):] + names[: i % len(names)]:
                print(json.dumps(await bench.lease(v, a.rtt, a.fault)), flush=True)
    finally:
        await bench.close()


FILE = ROOT + "/docs/evidence/perf-five.json"
REVS = {"before": "4b666399c9db3d6a60510664013140e80c94aea7", "released": "v2.4.0"}
STEPS = [  # of one start at a round trip of 400 ms, as the broker's end of the path sees it
    ("claim_asked", "the claim's request reaches the broker", lambda r: r["claim_asked"][0]),
    ("claim_open", "the broker has paired it with the offer", lambda r: r["claim_open"][0]),
    ("caller_room_asked", "the Caller's first room request reaches the broker", lambda r: r["room-caller_asked"][0]),
    ("host_room_asked", "the Host's first room request reaches the broker", lambda r: r["room-host_asked"][0]),
    ("room_open", "both sides have a room socket", lambda r: max(r["room-caller_open"][0], r["room-host_open"][0])),
]
COVERS = {"claim": ("claim", "unpaired"), "room": ("room-caller", "room-host", "paired")}
median = lambda v: round(statistics.median(v), 1) if v else None
now = lambda: datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def p95(v, runs):
    """The time that 95 of 100 runs stay within; v has those that did not fail.
    With too many failures there is none, and a text is over every bound in jq."""
    rank = -(-runs * 95 // 100)
    return sorted(v)[rank - 1] if rank <= len(v) else "failed"


def summary(rows, time_of="setup_ms"):
    ok = [r[time_of] for r in rows if time_of in r]
    out = {"runs": len(rows), "failed": len(rows) - len(ok), time_of + "_median": median(ok), time_of + "_p95": p95(ok, len(rows)), time_of + "_max": max(ok, default=None)}
    if "requests" in rows[0]:
        out |= {"requests_median": statistics.median(r["requests"] for r in rows), "requests_max": max(r["requests"] for r in rows)}
    if errors := [r["failed"] for r in rows if "failed" in r]:
        out["errors"] = errors
    return out


def git(*args):
    return subprocess.run(["git", "-C", ROOT, *args], check=True, stdout=subprocess.PIPE).stdout


def save(change, key="startup"):
    """Writes key of the record with change, without its parts of other code."""
    after = git("log", "-1", "--format=%H", "--", *setup.CODE).decode().strip()
    commits = {v: git("rev-parse", r + "^{commit}").decode().strip() for v, r in REVS.items()} | {"after": after}
    whole = {}
    if os.path.exists(FILE):
        with open(FILE) as f:
            whole = json.load(f)
    out = whole.get(key, {})
    if out.get("commits") != commits:
        out = {"recorder": "python3 -I scripts/record-relay-start.py record", "definitions": " ".join(__doc__.split("\n\n", 1)[1].split("\n\n`rehearse`")[0].split()),
               "commits": commits, "recorded_at": {}}
    change(out)
    write(whole | {key: out})


def write(whole):
    with open(FILE + ".new", "w") as f:
        f.write(json.dumps(whole, indent=1) + "\n")
    os.replace(FILE + ".new", FILE)


class Built:
    """The versions, built from git in a directory of their own."""

    def __init__(self):
        if git("status", "--porcelain", "--", *setup.CODE):
            sys.exit("commit the code first: the record names its commit")
        # The real path: an overlay that names a file through a link is ignored.
        self.dir, self.procs = os.path.realpath(tempfile.mkdtemp(prefix="ds-relay-start-")), []
        for v, rev in {**REVS, "after": "HEAD"}.items():
            src = self.dir + "/src-" + v
            os.mkdir(src)
            subprocess.run(["tar", "-x", "-C", src], input=git("archive", rev), check=True)
            for name, more in ((v, []), (v + "-tls", ["-overlay", self.trusting(src, v)])):
                subprocess.run(["go", "build", "-trimpath", *more, "-o", self.dir + "/" + name, "./cmd/device-slot"], cwd=src, check=True)

    def trusting(self, src, v):
        """An overlay whose build trusts the authority in $DS_BENCH_CA too."""
        file, new = src + "/internal/relayproto/transport.go", self.dir + "/transport-" + v + ".go"
        with open(file) as f:
            code = f.read()
        at = "\tcfg := &tls.Config{}\n"
        if code.count(at) != 1:
            sys.exit("the overlay no longer fits transport.go of " + v)
        code = code.replace("import (\n", 'import (\n\t"crypto/x509"\n\t"os"\n', 1).replace(at, at + """\tif pem, err := os.ReadFile(os.Getenv("DS_BENCH_CA")); err == nil {
\t\ttlsConfig = &tls.Config{RootCAs: x509.NewCertPool()}
\t\ttlsConfig.RootCAs.AppendCertsFromPEM(pem)
\t}
""")
        with open(new, "w") as f:
            f.write(code)
        with open(new + ".json", "w") as f:
            json.dump({"Replace": {file: new}}, f)
        return new + ".json"

    def begin(self, names, runs, benches, rtt, fault="", tls=False, transport="relay"):
        """Runs that many starts of each in turn; the result has them all."""
        cmd = [sys.executable, "-I", os.path.abspath(__file__), "starts", "--broker", self.dir + "/before", "--rtt", str(rtt), "--fault", fault, "--transport", transport]
        for v in names:
            cmd += ["--bin", "%s=%s/%s" % (v, self.dir, v + "-tls" if tls else v)]
        if tls:
            certificate(self.dir)
            cmd += ["--tls", self.dir]
        shares = [runs // benches + (i < runs % benches) for i in range(benches)]
        procs = [subprocess.Popen(cmd + ["--runs", str(k)], stdout=subprocess.PIPE, text=True) for k in shares if k]
        self.procs += procs

        def result():
            rows = [json.loads(l) for p in procs for l in p.communicate()[0].splitlines()]
            if any(p.returncode for p in procs) or any("broken" in r for r in rows):
                sys.exit("the bench failed: " + str([r["broken"] for r in rows if "broken" in r]))
            return {n: [r for r in rows if r["version"] == n] for n in names}
        return result

    def close(self):
        for p in self.procs:
            if p.poll() is None:
                p.terminate()
                p.wait()
        shutil.rmtree(self.dir, ignore_errors=True)


def links(rows):
    return {"runs": len(rows), "links_burnt": sum(r.get("burnt", False) for r in rows), "leases_per_link_max": max(r["leases"] for r in rows)}


def record_calm(built, a):
    """Every start of both versions in turn, and what it is made of."""
    waits = {rtt: built.begin(["before", "after"], 20, 2, rtt) for rtt in (20, 100, 400)}
    rows = {rtt: w() for rtt, w in waits.items()}
    steps = []
    for name, what, of in STEPS + [("ready", "`borrow claim` prints the lease", None)]:
        step = {"step": name, "what": what}
        for v, rs in rows[400].items():
            ok = [r for r in rs if "setup_ms" in r]
            step[v + "_ms_median"] = median([of(r["steps"]) if of else r["setup_ms"] for r in ok])
        steps.append(step)
    calm = {"calm_%dms" % rtt: {v: summary(rs) for v, rs in vs.items()} for rtt, vs in rows.items()}
    return lambda out: out.update(calm, steps=steps)


def record_bad(built, a):
    """The rows one after the other, or the benches would disturb each other."""
    calm = built.begin(["after"], 40, 8, 400, tls=True)()["after"]
    bad, all_rows = [], []
    for fault in ("no-answer", "silent", "cut"):
        after = built.begin(["after"], 200, 10, 400, fault, tls=True)()["after"]
        before = built.begin(["before"], 30, 10, 400, fault, tls=True)()["before"]
        all_rows += after
        hits = {}
        for what, n in (x for r in after for x in r["faults"].items()):
            hits[what] = hits.get(what, 0) + n
        covers = [part for part, whats in COVERS.items() if any(hits.get(w) for w in whats)]
        bad.append({"id": fault, "covers": covers, "one_in": ONE_IN, "rtt_ms": 400, "calm_ms_median": summary(calm)["setup_ms_median"],
                    "calm_requests_median": summary(calm)["requests_median"], "disturbed_connections": hits,
                    "after": summary(after), "before": summary(before) | links(before)})
        print(fault, bad[-1]["after"], file=sys.stderr)
    return lambda out: out.update(bad=bad, claim=links(all_rows))


def record_slow(built, a):
    waits = [built.begin([v], n, n, 100, "slow") for v, n in (("after", 12), ("before", 4))]
    after, before = waits[0]()["after"], waits[1]()["before"]
    return lambda out: out.update(slow_broker={"answer_ms": SLOW_S * 1000, "rtt_ms": 100} | summary(after) | {"before": summary(before)})


def record_lazy(built, a):
    """Whole leases that open the screen, or push a file, after they began."""
    with tempfile.TemporaryDirectory(prefix="ds-lazy-") as d:
        subprocess.run(["go", "test", "-count=1", "-run", "^TestLazyConnections$", "./internal/cli"], cwd=ROOT, env=os.environ | {"DEVICE_SLOT_EVIDENCE_DIR": d}, check=True)
        with open(d + "/lazy.json") as f:
            got = json.load(f)
    return lambda out: out.update(lazy_on_demand=got)


DIRECT_STEPS = [  # each from the one before, for the Caller
    ("claim_asked", "the claim's request reaches the broker", lambda r: r["steps"]["claim_asked"][0]),
    ("claim_open", "the broker has paired it with the offer", lambda r: r["steps"]["claim_open"][0] - r["steps"]["claim_asked"][0]),
    ("granted", "the claim's TLS session, the request and the Grant", lambda r: r["setup_ms"] - r["report"]["negotiate_ms"] - r["steps"]["claim_open"][0]),
    ("gathered", "the Caller has its local addresses", lambda r: r["report"].get("gather_ms", 0)),
    ("candidates", "the Host's addresses arrive through the claim's channel", lambda r: r["report"]["first_remote_wave_ms"] - r["report"].get("gather_ms", 0)),
    ("pair", "a pair of addresses answers", lambda r: r["report"]["ice_selected_ms"] - r["report"]["first_remote_wave_ms"]),
    ("quic", "the lease's first connection", lambda r: r["report"].get("quic_ms", 0)),
    ("commit", "Hello and its answer", lambda r: r["report"].get("commit_ms", 0)),
]


def record_direct(built, a):
    rows = built.begin(["before", "after"], 20, 2, 400, transport="auto")()
    steps = []
    for name, what, of in DIRECT_STEPS:
        steps.append({"step": name, "what": what} | {v + "_ms_median": median([of(r) for r in rs if "report" in r]) for v, rs in rows.items()})
    got = {v: summary(rs) for v, rs in rows.items()}
    return lambda out: out.update(direct_breakdown={"runs": len(rows["after"]), "broker_rtt_ms": 400} | got | {"steps": steps})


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


async def until(ends, what, limit):
    """Waits for what, limit seconds at most and not after ends."""
    return await asyncio.wait_for(what, max(0, min(limit, ends - asyncio.get_running_loop().time())))


async def field_start(binary, sides, base, url, serial, limit=200):
    """One start through the deployed broker, over within limit seconds. Nothing
    of the broker's or the phone's name gets into the result."""
    hide = [url, urllib.parse.urlsplit(url).hostname, serial]
    out, envs = {"load": round(os.getloadavg()[0], 1)}, []
    for side, env in sides.items():
        d = base + "/" + side
        shutil.rmtree(d, ignore_errors=True)
        os.makedirs(d + "/lend", 0o700)
        with open(os.open(d + "/lend/config.json", os.O_WRONLY | os.O_CREAT, 0o600), "w") as f:
            json.dump({"version": 1, "brokers": [url], "transport": "relay"}, f)
        envs.append(env | {"DEVICE_SLOT_STATE_DIR": d})
    own, worker, claim, offer, t0 = base + "/owner", None, None, None, None
    ends = asyncio.get_running_loop().time() + limit - 12  # the rest is for ending what still runs
    try:
        offer = await asyncio.create_subprocess_exec(binary, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--device", serial, "--rights", "debug",
                                                     env=envs[0], stdout=PIPE, stderr=asyncio.subprocess.DEVNULL, start_new_session=True)
        offered = json.loads((await until(ends, offer.communicate(), 60))[0])
        if not offered["ok"]:
            raise RuntimeError("offer: " + str(offered["error"]))
        out["line"], _ = await until(ends, asyncio.gather(probe_line(url), asyncio.sleep(1)), 12)
        t0 = time.monotonic()
        claim = await asyncio.create_subprocess_exec(binary, "borrow", "claim", "--transport", "relay", "--", "adb", "shell", "getprop", "ro.build.version.sdk",
                                                     env=envs[1], stdin=PIPE, stdout=PIPE, stderr=PIPE, start_new_session=True)
        claim.stdin.write((offered["data"]["claim_url"] + "\n").encode())
        claim.stdin.close()
        said = asyncio.ensure_future(claim.stderr.read())
        line = (await until(ends, claim.stdout.readline(), 90)).decode().strip()
        took = time.monotonic() - t0
        await until(ends, claim.wait(), 30)
        end = {}
        for _ in range(100):
            if os.path.exists(own + "/lend/history.jsonl"):
                with open(own + "/lend/history.jsonl") as f:
                    end = json.loads(f.read().splitlines()[-1])
                break
            await until(ends, asyncio.sleep(0.05), 1)
        if report := end.get("caller_attribution"):
            out["steps"] = {"negotiate_ms": report.get("negotiate_ms")} | (report.get("phases") or {})
        if claim.returncode or not line.isdigit():
            rest = await until(ends, asyncio.gather(claim.stdout.read(), said), 5)
            raise RuntimeError("exit %s: %s" % (claim.returncode, (line + b"".join(rest).decode())[-300:]))
        if end.get("path") != "relay":
            raise RuntimeError("the path was " + str(end.get("path")))
        out["start_ms"] = round(took * 1000, 1)
    except (RuntimeError, ValueError, KeyError, TypeError, IndexError, OSError, asyncio.TimeoutError) as err:
        out["failed"] = repr(err)[:400]
        if t0:
            out["failed_ms"] = round((time.monotonic() - t0) * 1000, 1)
        for h in hide:
            out["failed"] = out["failed"].replace(h, "<hidden>")
    finally:
        for p in (offer, claim):
            if p and p.returncode is None:
                p.kill()
                await p.wait()
        # The worker holds the phone, also when the offer was not made in time.
        try:
            with open(own + "/leases/" + serial + ".json") as f:
                worker = json.load(f).get("pid")
        except FileNotFoundError:
            pass  # no lease: nothing holds the phone
        except (OSError, ValueError) as err:
            raise Held("the lease cannot be read: " + type(err).__name__) from None
        if worker:
            await end_worker(worker)
    return out


class Held(Exception):
    """A lease may still hold the phone, so no other start may begin."""


async def end_worker(pid):
    """Ends the lease's worker: 5 s after it was asked to, it is killed."""
    for sig in (signal.SIGTERM, signal.SIGKILL):
        for i in range(100):
            try:
                os.kill(pid, 0 if i else sig)
            except ProcessLookupError:
                return
            except OSError as err:
                raise Held("the worker cannot be ended: " + type(err).__name__) from None
            await asyncio.sleep(0.05)
    raise Held("the worker outlives SIGKILL")


async def rehearse(a):
    """Field starts of any binaries with the fake phone: the deployed broker, and
    the real adb on the Caller's side."""
    bench = await setup.Bench().start({})
    try:
        with open(os.path.expanduser("~/.device-slot/lend/config.json")) as f:
            url = json.load(f)["brokers"][0]
        sides = {"owner": bench.base_env, "caller": bench.base_env | {"PATH": os.path.dirname(shutil.which("adb")) + ":/usr/bin:/bin"}}
        names = dict(b.split("=", 1) for b in a.bin)
        order = list(names) * a.runs
        random.SystemRandom().shuffle(order)
        for v in order:
            print(json.dumps({"version": v} | await field_start(names[v], sides, bench.dir + "/field", url, SERIAL)), flush=True)
    finally:
        await bench.close()


def record_field(built, a):
    """No start begins after a.minutes, and none lasts over a.minutes + 2; what is
    missing then is not recorded."""
    with open(os.path.expanduser("~/.device-slot/lend/config.json")) as f:
        url = json.load(f)["brokers"][0]
    devices = subprocess.run([sys.executable, "-I", ROOT + "/scripts/adb-socket.py", "devices", "-l"], check=True, stdout=subprocess.PIPE, text=True).stdout
    phones = [l.split()[0] for l in devices.splitlines()[1:] if l.split()[1:2] == ["device"] and not l.startswith("emulator-")]
    if len(phones) != 1:
        sys.exit("%d phones are connected, want one" % len(phones))
    builds = {"before": "released", "after": "after"}
    order = list(builds) * a.field_runs
    random.SystemRandom().shuffle(order)
    rows, end, held = [], time.monotonic() + a.minutes * 60, None
    base = tempfile.mkdtemp(prefix="ds-field-", dir="/tmp")
    try:
        for v in order:
            if time.monotonic() > end:
                break
            rows.append({"version": v, "at_s": round(time.monotonic() - end + a.minutes * 60, 1)} | asyncio.run(field_start(built.dir + "/" + builds[v], {"owner": dict(os.environ), "caller": dict(os.environ)}, base, url, phones[0], end + 120 - time.monotonic())))
            print(json.dumps(rows[-1]), file=sys.stderr, flush=True)
    except Held as err:  # its state stays: it says who holds the phone
        held = str(err)
        print("STOP: %s; the lease's state is in %s" % (held, base), file=sys.stderr)
    else:
        shutil.rmtree(base, ignore_errors=True)
    field = {"broker": "deployed", "command": "adb shell getprop ro.build.version.sdk"} | ({"stopped_because": held} if held else {})
    for v in ("before", "after"):
        mine = [r for r in rows if r["version"] == v]
        steps = [r["steps"] for r in mine if "steps" in r and "start_ms" in r]
        field[v] = summary(mine, "start_ms") | {"steps_ms_median": {k: median([s[k] for s in steps if s.get(k) is not None]) for k in (steps[0] if steps else {})}}
    asked = [r["line"] for r in rows if "line" in r]
    field["line"] = {"what": "one round trip on a fresh connection just before each start, with a request of 1000 and one of 2000 bytes; null is none within 10 s"}
    field["line"] |= {k + "_median": median([l[k] for l in asked if l[k] is not None]) for k in ("small_ms", "large_ms")}
    field["line"]["large_1_s_later"] = sum(None not in l.values() and l["large_ms"] - l["small_ms"] > 1000 for l in asked)
    return lambda out: out.update(field | {"starts": rows})


PARTS = {"calm": record_calm, "bad": record_bad, "slow": record_slow, "lazy": record_lazy, "direct": record_direct, "field": record_field}


def record(a):
    built = Built()
    try:
        for part in a.parts:
            change = PARTS[part](built, a)

            def both(out):
                change(out)
                out["recorded_at"][part] = now()
            if part == "field":
                save_field(both)
            else:
                save(both)
            print(part, "is recorded", file=sys.stderr)
    finally:
        built.close()


def save_field(change):
    """The phone's part lies beside those of the same session."""
    with open(FILE) as f:
        whole = json.load(f)
    row = {"commits": {"before": git("rev-parse", "v2.4.0^{commit}").decode().strip(), "after": git("rev-parse", "HEAD").decode().strip()}, "recorded_at": {}}
    change(row)
    write(whole | {"field": whole.get("field", {}) | {"baseline": "v2.4.0", "relay_start": row}})


def gate(a):
    if git("status", "--porcelain"):
        sys.exit("the gate runs on a commit: the tree is not clean")
    commit, start = git("rev-parse", "HEAD").decode().strip(), time.monotonic()
    code = subprocess.run(["make", "gate"], cwd=ROOT).returncode
    with open(FILE) as f:
        whole = json.load(f)
    write(whole | {"gate": {"command": "make gate", "commit": commit, "exit": code, "took_s": round(time.monotonic() - start), "at": now()}})
    sys.exit(code)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(required=True)
    r = sub.add_parser("record")
    r.add_argument("parts", nargs="+", choices=list(PARTS))
    r.add_argument("--field-runs", type=int, default=40, help="starts of each version")
    r.add_argument("--minutes", type=float, default=28, help="when no other field start begins")
    r.set_defaults(do=record)
    sub.add_parser("gate").set_defaults(do=gate)
    f = sub.add_parser("rehearse")
    f.add_argument("--bin", action="append", required=True, help="version=path")
    f.add_argument("--runs", type=int, default=3)
    f.set_defaults(do=lambda a: asyncio.run(rehearse(a)))
    s = sub.add_parser("starts")
    s.add_argument("--bin", action="append", required=True, help="version=path")
    s.add_argument("--broker", required=True, help="the binary that serves the broker")
    s.add_argument("--rtt", type=int, default=400)
    s.add_argument("--transport", default="relay", choices=["relay", "auto"])
    s.add_argument("--runs", type=int, default=5)
    s.add_argument("--fault", default="", choices=["", "no-answer", "silent", "cut", "slow"])
    s.add_argument("--tls", default="", help="a directory with tls.crt and tls.key, made if they are missing")
    s.set_defaults(do=lambda a: asyncio.run(starts(a)))
    a = ap.parse_args()
    a.do(a)


if __name__ == "__main__":
    main()
