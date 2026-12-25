#!/usr/bin/env python3
"""Drags on a real Android phone over the relay, before and after the change.

One session of about eleven minutes, of four rows:

    before                without the change, 400 ms there and back
    relay-400ms-default   with it, the borrower asks for nothing
    relay-400ms           with it, --relay-max-fps 60 --relay-bit-rate 2000000
    deployed              the same two flags, through the deployed broker

All but `deployed` go through a broker on this machine behind a delay. Every run is a lease of its own. The
phone is held through the pool of the machine it is plugged into and given back
at the end; both builds and their state live in scratch folders that are removed.

    git worktree add --detach /tmp/before <commit> && go build -C /tmp/before -o /tmp/ds.before ./cmd/device-slot
    make build
    PHONE_SERIAL=... PHONE_HOST=<ssh target> PHONE_BROKER=<broker url> \\
        scripts/record-relay-picture-phone.py --before /tmp/ds.before --after bin/device-slot

PHONE_SERIAL  the phone, as adb names it
PHONE_HOST    the ssh target it is plugged into; unset: this machine
PHONE_BROKER  the deployed broker, for the row `deployed` only

The result goes to stdout. With --record it also goes into
docs/evidence/relay-picture.json, as `today` (the row `before`) and `field`.
Each run has the load of this machine at its end; a row that a busy machine
spoiled may be made again, and what it showed before stays beside it.
It holds figures only: no serial, address, broker or lease. Why a row missed 30
(`missed_because`) and what holds the row `before` (`today.limited_by`) are
findings: whoever reads the figures writes them down by hand. The two rows with
the flags are meant to reach 30; the default is 20 pictures a second.
"""
import argparse
import asyncio
import json
import os
import shlex
import shutil
import signal
import socket
import statistics
import struct
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

ROWS = ["before", "relay-400ms-default", "relay-400ms", "deployed"]
# What the borrower asks for; the rows not named here ask for nothing.
SMOOTH = {"relay_max_fps": 60, "relay_bit_rate": 2000000}
ASKED = {"relay-400ms": SMOOTH, "deployed": SMOOTH}
EVIDENCE = Path(__file__).resolve().parent.parent / "docs/evidence/relay-picture.json"
OWNER = "relay-picture-phone"
LIMIT_MIN = 20  # then the session ends as after an error, and the pool takes the phone back soon after
# device-slot runs adb to list the phones, and adb starts a server when it finds
# none and ends one of another version. This takes its place there.
ADB = Path(__file__).resolve().with_name("adb-socket.py")
BUSY = 10  # a row with a run that ended at a higher load of this machine is spoiled, whatever it shows
DELAY = 0.1  # each way, for each side: 400 ms from the Caller to the Host and back
WATCH = 16.0  # seconds of picture in a run
DRAG, REST, MOVES_PER_S = 0.5, 1.0, 125
RECORD_HELLO, RECORD_VIDEO, RECORD_INPUT, RECORD_ACK, RECORD_CONTROL, RECORD_END = 1, 2, 3, 4, 5, 6


def fail(message):
    raise SystemExit("record-relay-picture-phone: " + message)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def delay_proxy(port, to):
    """Serves port on the loopback and passes everything on, DELAY later."""

    async def pipe(reader, writer):
        queue = asyncio.Queue(64)

        async def read():
            data = b"-"
            while data:
                try:
                    data = await reader.read(16384)
                except OSError:
                    data = b""
                await queue.put((time.monotonic() + DELAY, data))

        task = asyncio.create_task(read())
        try:
            while True:
                at, data = await queue.get()
                await asyncio.sleep(max(0, at - time.monotonic()))
                if not data:
                    return
                writer.write(data)
                await writer.drain()
        except OSError:
            pass
        finally:
            task.cancel()
            writer.close()

    async def serve(reader, writer):
        await asyncio.sleep(2 * DELAY)  # the TCP handshake
        try:
            up_reader, up_writer = await asyncio.open_connection("127.0.0.1", to)
        except OSError:
            writer.close()
            return
        await asyncio.gather(pipe(reader, up_writer), pipe(up_reader, writer))

    async def main():
        async with await asyncio.start_server(serve, "127.0.0.1", port) as server:
            await server.serve_forever()

    threading.Thread(target=lambda: asyncio.run(main()), daemon=True).start()


class Host:
    """The machine that the phone is plugged into."""

    def __init__(self, target, serial):
        self.target, self.serial = target, serial
        self.dir = None

    def run(self, command, timeout=180, **kw):
        # A shell that ssh starts may not find adb and device-slot.
        command = "PATH=$PATH:/opt/homebrew/bin:/usr/local/bin; " + (f"export ADB_PATH={self.dir}/adb; " if self.dir else "") + command
        argv = ["bash", "-c", command]
        if self.target:
            argv = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", self.target, command]
        if "input" not in kw:
            kw["stdin"] = subprocess.DEVNULL
        return subprocess.run(argv, capture_output=True, timeout=timeout, **kw)

    def ask(self, command, until):
        """What command printed, or None when it failed or hung. One that hangs
        leaves time for another try before until."""
        try:
            r = self.run(command, timeout=min(10, max(1, until - time.monotonic())))
        except subprocess.TimeoutExpired:
            return None
        return None if r.returncode else r.stdout

    def answer(self, command):
        """The envelope that a device-slot command printed."""
        r = self.run(command)
        try:
            return json.loads(r.stdout)
        except ValueError:
            return {"ok": False, "error": {"code": "no_answer", "message": r.stderr.decode(errors="replace")[-300:]}}

    def take(self, builds):
        self.dir = self.run("mktemp -d /tmp/ds-phone.XXXXXX", check=True).stdout.decode().strip()
        for name, program in {**{n: Path(p).read_bytes() for n, p in builds.items()}, "adb": ADB.read_bytes()}.items():
            self.run(f"mkdir -p {self.dir}/state && cat > {self.dir}/{name} && chmod 700 {self.dir}/{name}", input=program, check=True)
        # What the pool says stays there too, for an answer that is lost on the
        # way, and give_back waits for it: a lost connection does not stop the asking.
        lease = f"device-slot --json lease --serial {shlex.quote(self.serial)} --owner {OWNER} --ttl {LIMIT_MIN + 5}m > pool.new 2>/dev/null; mv pool.new pool.json"
        got = self.answer(f"cd {self.dir} && touch asked && {{ nohup sh -c {shlex.quote(lease)} </dev/null >/dev/null 2>&1; cat pool.json; }}")
        if not got["ok"]:
            fail("the pool did not give the phone: " + got["error"]["code"])

    def give_back(self, limit=120):
        """Ends what still lends the phone, releases it, and removes the folder. The
        way to the host may be down for a while; then the command is named."""
        if not self.dir:
            return
        script = f"""export ADB_PATH={self.dir}/adb
pkill -TERM -f '^(/private)?{self.dir}/'
for i in 1 2 3 4 5 6; do pgrep -f '^(/private)?{self.dir}/' >/dev/null || break; sleep 1; done
pkill -KILL -f '^(/private)?{self.dir}/'
cd {self.dir} || exit 1
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do [ -f asked ] && [ ! -s pool.json ] || break; sleep 1; done
[ ! -f asked ] || [ -s pool.json ] || exit 1
lease=$(python3 -I -c 'import json, sys
d = json.load(open(sys.argv[1])).get("data")
print(d and "--lease %s --fence %s" % (d["lease_id"], d["fence"]) or "")' {self.dir}/pool.json 2>/dev/null)
if [ -n "$lease" ]; then device-slot --json release {shlex.quote(self.serial)} --owner {OWNER} $lease || exit 1; fi
cd / && rm -rf {self.dir}
"""
        command = f"[ ! -d {self.dir} ] || bash -c {shlex.quote(script)}"
        until = time.monotonic() + limit
        while (left := until - time.monotonic()) > 1:
            try:
                if self.run(command, timeout=min(60, left)).returncode == 0:
                    return
            except subprocess.TimeoutExpired:
                pass
            time.sleep(2)
        print("NOT GIVEN BACK. Run this on the machine the phone is plugged into:", command, sep="\n    ", file=sys.stderr)
        fail(f"the pool takes the phone back by itself {LIMIT_MIN + 5} minutes after the start")

    def offer(self, build, broker):
        return self.answer(
            f"DEVICE_SLOT_STATE_DIR={self.dir}/state DEVICE_SLOT_BROKER={shlex.quote(broker)} {self.dir}/{build} --json lend offer"
            f" --device {shlex.quote(self.serial)} --rights debug --ttl 5m --claim-ttl 40s --transport relay --no-stun"
        )

    def idle(self):
        """Waits until the lease is off the phone."""
        until = time.monotonic() + 20
        while time.monotonic() < until:
            leases = self.ask(f"ls {self.dir}/state/leases", until)
            if leases is not None and not leases.strip():
                return
            time.sleep(0.5)
        fail("a lease did not leave the phone within 20 s")


class Viewer:
    """Watches one lease through its screen socket and drags on it."""

    def __init__(self, path):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.connect(path)
        self.sock.settimeout(0.005)
        self.lock = threading.Lock()
        self.hello, self.gens = {}, set()
        self.pictures, self.trips, self.echoes, self.drags = [], [], {}, []
        self.down, self.first = None, []
        self.ended = False
        self.ids = 0
        # Of the stream, which goes on from one watch to the next.
        self.data, self.seen, self.credited, self.credited_at, self.echoed_at = b"", 0, 0, 0.0, 0.0

    def send(self, kind, message):
        body = json.dumps(message).encode()
        with self.lock:
            self.sock.sendall(struct.pack(">IB", 1 + len(body), kind) + body)

    def touch(self, action, y):
        self.ids += 1
        h = self.hello
        message = {"id": self.ids, "epoch": h["epoch"], "op": "touch", "action": action, "x": h["width"] // 2, "y": int(h["height"] * y), "width": h["width"], "height": h["height"], "stream_gen": h["stream_gen"]}
        if action != "up":
            message["pressure"] = 1
        self.send(RECORD_INPUT, message)

    def drag(self, until):
        """Drags the list up and down until then."""
        moves = int(DRAG * MOVES_PER_S)
        up = False
        while not self.ended and time.monotonic() < until - DRAG - REST:
            a, b = (0.37, 0.72) if up else (0.72, 0.37)
            began = time.monotonic()
            self.touch("down", a)
            for i in range(1, moves + 1):
                time.sleep(max(0, began + i / MOVES_PER_S - time.monotonic()))
                self.touch("move", a + (b - a) * i / moves)
            stopped = time.monotonic()
            time.sleep(0.12)  # held still, so that the list does not fly on
            self.touch("up", b)
            self.drags.append((began, stopped))
            up = not up
            time.sleep(REST)

    def record(self, kind, body, now):
        if kind == RECORD_HELLO:
            self.hello = json.loads(body)
            first = not self.gens
            self.gens.add(self.hello["stream_gen"])  # one of the same capture may come again
            if first:
                self.send(RECORD_CONTROL, {"op": "stream", "fresh": True, "stream_gen": self.hello["stream_gen"]})
            return 0
        if kind == RECORD_VIDEO:
            self.pictures.append(now)
            return struct.unpack(">IQ", body[:12])[1]
        if kind == RECORD_ACK:
            ack = json.loads(body)
            sent = self.echoes.pop(ack.get("echo_nonce"), None)
            if sent and ack.get("ok"):
                self.trips.append(now - sent)
        elif kind == RECORD_END:
            self.ended = True
        return None

    def watch(self, until):
        while not self.ended and (now := time.monotonic()) < until:
            try:
                got = self.sock.recv(1 << 18)
                self.ended = not got
                self.data += got
            except socket.timeout:  # TimeoutError only from Python 3.10 on
                pass
            while len(self.data) >= 5 and len(self.data) >= 4 + (n := struct.unpack(">I", self.data[:4])[0]):
                seq = self.record(self.data[4], self.data[5 : 4 + n], now)
                self.data = self.data[4 + n :]
                if seq == 0:
                    self.credited = 0
                self.seen = self.seen if seq is None else seq
            if not self.hello or self.ended:
                continue
            gen = self.hello["stream_gen"]
            if self.seen > self.credited and now - self.credited_at > 0.03:
                self.credited, self.credited_at = self.seen, now
                self.send(RECORD_ACK, {"seq": self.seen, "ok": True, "stream_gen": gen})
            if now - self.echoed_at > 1:
                self.echoed_at = now
                self.echoes[1000 + int(now * 1000) % 10**9] = now
                self.send(RECORD_CONTROL, {"op": "echo", "nonce": 1000 + int(now * 1000) % 10**9, "stream_gen": gen})

    def result(self):
        """Pictures a second between the first picture that a drag can show and
        the last, one round trip after the finger; and in the window that earlier
        records used, which does not follow the round trip."""
        if not self.drags or not self.trips:
            return None
        trip = statistics.median(self.trips)

        def rate(lead, tail):
            windows = [(a + 0.15 + lead, b + tail) for a, b in self.drags]
            return sum(a < p <= b for p in self.pictures for a, b in windows) / sum(b - a for a, b in windows)

        return {"swipe_fps": round(rate(trip, trip), 1), "not_shifted": round(rate(0, 0.1), 1), "round_trip_ms": round(trip * 1000)}


def lease(host, build, binary, broker, scratch, asked):
    """One run: a result, or why there is none."""
    offer = host.offer(build, broker)
    if not offer["ok"]:
        return None, "offer: " + offer["error"]["code"]
    env = dict(os.environ, DEVICE_SLOT_STATE_DIR=str(scratch / "state"), DEVICE_SLOT_BROKER=broker)
    flags = [f"--{name.replace('_', '-')}={value}" for name, value in asked.items()]
    held = subprocess.Popen([binary, "--json", "borrow", "claim", "--hold", "--transport", "relay", *flags], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, env=env)
    viewer = None
    try:
        held.stdin.write(offer["data"]["claim_url"] + "\n")
        held.stdin.close()
        claim = json.loads(held.stdout.readline() or '{"ok": false, "error": {"code": "no_answer"}}')
        if not claim["ok"]:
            return None, "claim: " + claim["error"]["code"]
        data = claim["data"]
        phone = dict(os.environ, ADB_SERVER_SOCKET=data["adb_server_socket"], ANDROID_SERIAL=data["android_serial"], DEVICE_SLOT_LEASE=data["device_slot_lease"])

        def shell(command):
            subprocess.run(["adb", "shell", command], env=phone, capture_output=True, timeout=60)

        shell("input keyevent KEYCODE_WAKEUP; wm dismiss-keyguard; am force-stop com.android.settings; am start -a android.settings.SETTINGS; sleep 1.5")
        viewer = Viewer(data["device_slot_screen_socket"])
        opened = time.monotonic()
        while not viewer.pictures and not viewer.ended and time.monotonic() < opened + 20:
            viewer.watch(time.monotonic() + 0.1)
        if not viewer.pictures:
            return None, "screen: no picture"
        until = time.monotonic() + WATCH
        finger = threading.Thread(target=viewer.drag, args=(until,), daemon=True)
        finger.start()
        viewer.watch(until)
        broken = viewer.ended or held.poll() is not None
        finger.join(5)
        if not broken:
            shell("am force-stop com.android.settings; input keyevent KEYCODE_HOME")
        got = viewer.result()
        if got is None:
            return None, "screen: no drag was answered"
        return dict(got, broken=broken, encoder_restarts=len(viewer.gens) - 1), None
    finally:
        if viewer:
            viewer.sock.close()
        held.send_signal(signal.SIGINT)
        try:
            held.wait(30)
        except subprocess.TimeoutExpired:
            held.kill()
        host.idle()


def summary(row, runs, failures):
    median = lambda key: statistics.median(r[key] for r in runs) if runs else None
    return {
        "id": row,
        "asked": ASKED.get(row, {}),
        "runs": len(runs),
        "swipe_fps": [r["swipe_fps"] for r in runs],
        "swipe_fps_median": median("swipe_fps"),
        "swipe_fps_median_not_shifted": median("not_shifted"),
        "round_trip_ms_median": median("round_trip_ms"),
        "broken_streams": sum(r["broken"] for r in runs),
        "encoder_restarts": max((r["encoder_restarts"] for r in runs), default=0),
        "failed_starts": failures,
        "load": [r["load"] for r in runs],
        "spoiled": any(r["load"] > BUSY for r in runs),
    }


def again(old, new):
    """new, with what the same row showed before it, when it is made again."""
    if not old or old.get("commit") != new["commit"]:
        return new
    return dict(new, earlier=old.get("earlier", []) + [{k: v for k, v in old.items() if k != "earlier"}])


def record(rows, wanted, commit):
    evidence = json.loads(EVIDENCE.read_text())
    at = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    for row in rows:
        row = dict(row, recorded_at=at, commit=commit)
        if row["id"] == "before":
            evidence["today"] = dict(evidence.get("today", {}), **row)
        else:
            evidence["field"] = [r for r in evidence.get("field", []) if r["id"] != row["id"]] + [again(next((r for r in evidence.get("field", []) if r["id"] == row["id"]), None), row)]
    done = {r["id"] for r in evidence.get("field", []) if r["runs"] >= wanted}
    if evidence.get("today", {}).get("runs", 0) >= wanted:
        done.add("before")
    evidence["phone_session"]["measured"] = set(ROWS) <= done
    EVIDENCE.write_text(json.dumps(evidence, indent=2, ensure_ascii=False) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--before", help="device-slot built without the change")
    parser.add_argument("--after", required=True, help="device-slot built with the change; it also serves the broker on this machine")
    parser.add_argument("--rows", default=",".join(ROWS), help="which rows (default: %(default)s)")
    parser.add_argument("--runs", type=int, default=5, help="leases per row (default: %(default)s)")
    parser.add_argument("--record", action="store_true", help="write the rows into the evidence; needs 5 runs")
    args = parser.parse_args()

    rows = args.rows.split(",")
    serial, target, deployed = (os.environ.get(k, "") for k in ("PHONE_SERIAL", "PHONE_HOST", "PHONE_BROKER"))
    if unknown := set(rows) - set(ROWS):
        parser.error("no such row: " + ", ".join(sorted(unknown)))
    if not serial:
        parser.error("PHONE_SERIAL is not set")
    if "before" in rows and not args.before:
        parser.error("the row before needs --before")
    if "deployed" in rows and not deployed:
        parser.error("the row deployed needs PHONE_BROKER")
    if args.runs < 1 or args.record and args.runs < 5:
        parser.error("--runs is too low")
    if not shutil.which("adb"):
        parser.error("adb is not on PATH")
    builds = {"after": os.path.abspath(args.after)}
    commit = json.loads(subprocess.run([builds["after"], "--json", "version"], capture_output=True, check=True).stdout)["data"]["commit"]
    if "before" in rows:
        builds["before"] = os.path.abspath(args.before)
    for path in builds.values():
        if not os.access(path, os.X_OK):
            parser.error(path + " is no program")

    # A signal ends the session as an error does: the phone goes back.
    for s in (signal.SIGTERM, signal.SIGALRM):
        signal.signal(s, lambda s, _: sys.exit(128 + s))
    signal.alarm(LIMIT_MIN * 60)
    host, children, out = Host(target, serial), [], []
    scratch = Path(tempfile.mkdtemp(prefix="ds-phone-", dir="/tmp"))
    try:
        broker_port, port = free_port(), free_port()
        near = f"http://127.0.0.1:{port}/slot"
        (scratch / "state/lend").mkdir(parents=True, mode=0o700)
        config = scratch / "state/lend/config.json"
        config.touch(mode=0o600)
        config.write_text(json.dumps({"version": 1, "brokers": [near] + ([deployed] if deployed else [])}))
        quiet = {"stdin": subprocess.DEVNULL, "stdout": subprocess.DEVNULL, "stderr": subprocess.DEVNULL}
        children.append(subprocess.Popen([builds["after"], "broker", "serve", "--listen", f"127.0.0.1:{broker_port}", "--path-prefix", "/slot"], **quiet))
        delay_proxy(port, broker_port)
        if target:
            children.append(subprocess.Popen(["ssh", "-N", "-o", "BatchMode=yes", "-o", "ControlPath=none", "-o", "ExitOnForwardFailure=yes", "-R", f"127.0.0.1:{port}:127.0.0.1:{port}", target], **quiet))
        host.take(builds)
        if any(c.poll() is not None for c in children):
            fail("the broker or its tunnel did not start")
        for row in rows:
            build, runs, failures = "before" if row == "before" else "after", [], []
            try:
                while len(runs) < args.runs:
                    got, why = None, "the session ended"
                    try:
                        got, why = lease(host, build, builds[build], deployed if row == "deployed" else near, scratch, ASKED.get(row, {}))
                    finally:
                        print(f"{row}: {got or why}", file=sys.stderr)
                        if got:
                            runs.append(dict(got, load=round(os.getloadavg()[0], 1)))
                        else:
                            failures.append(why)
                    if len(failures) > 2:
                        fail(f"{row}: three leases did not start: " + "; ".join(failures))
            finally:  # a row that was cut short is on the record too
                out.append(summary(row, runs, failures))
                if args.record:
                    record(out[-1:], 5, commit)
    finally:
        for s in (signal.SIGINT, signal.SIGTERM, signal.SIGALRM):
            signal.signal(s, signal.SIG_IGN)  # nothing cuts the cleanup short
        try:
            host.give_back()
        finally:
            for child in children:
                child.terminate()
            shutil.rmtree(scratch, ignore_errors=True)
            if out:
                print(json.dumps(out, indent=2))


if __name__ == "__main__":
    main()
