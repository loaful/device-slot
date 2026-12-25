#!/usr/bin/env python3
"""Records leases between two Macs with a real phone: `field` of docs/evidence/final-run.json.

    old-host             the released build lends, the new one borrows
    old-caller           the new build lends, the released one borrows
    picture-relay        the picture and commands over the deployed broker
    picture-direct       the same over the local network
    relay-start          from `borrow claim` to a lease that can be used, over the deployed broker

The other Mac lends and this one borrows.

    PHONE_HOST=<ssh target> PHONE_SERIAL=<its phone> PHONE_BROKER=<broker url> \\
        scripts/record-field.py --old <released device-slot> --new bin/device-slot [--rows ...] [--record]

The phone is held through the pool of the Mac it is plugged into and given back
at the end. Builds and state live in scratch folders that are removed. Nothing
here starts an adb program for a lease: a client that finds its server gone
starts one, which would take the phone from the server that is there. So the
borrower speaks to the lease's adb socket itself.

Each lease has the load of this Mac at its end. A row that a busy Mac spoiled may
be made again, and what it showed before stays beside it.

The result holds figures only: no serial, address, broker or lease. What a row
has to reach is fixed in GATES. Why a row missed it (`cause`, `follow_up`) is
written by hand by whoever reads the figures.
"""
import argparse
import hashlib
import importlib.util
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

HERE = Path(__file__).resolve()
EVIDENCE = HERE.parent.parent / "docs/evidence/final-run.json"
SLOW_START_MS = 1500  # so much after the fastest start of the row, a start is one of the slow ones
# Each row's (lending build, borrowing build, --transport, seconds to watch) in
# turn, and how often the turns go round.
ROWS = {
    "old-host": ([("old", "new", "auto", 12), ("old", "new", "relay", 12)], 2),
    "old-caller": ([("new", "old", "auto", 12), ("new", "old", "relay", 12)], 2),
    "picture-relay": ([("new", "new", "relay", 15), ("old", "old", "relay", 15)], 3),
    "picture-direct": ([("new", "new", "direct", 15), ("old", "old", "direct", 15)], 3),
    "relay-start": ([("new", "new", "relay", 0), ("old", "old", "relay", 0)], 20),
}
GATES = {
    "old-host": "every lease starts, shows the picture, answers and carries every command and upload",
    "old-caller": "every lease starts, shows the picture, answers and carries every command and upload",
    "picture-relay": "at least 95 % of the pictures a second of the released build in the same session, nothing broken",
    "picture-direct": "at least 95 % of the pictures a second of the released build in the same session, nothing broken",
    "relay-start": "the median start is at most 5 % later than that of the released build in the same session, every lease starts",
}
RELEASED = "v2.3.0"
LIMIT_MIN = 33  # then the session ends as after an error
HELLO, VIDEO, ACK, CONTROL, END = 1, 2, 4, 5, 6


def fail(message):
    raise SystemExit("record-field: " + message)


class Adb:
    """The lease's adb socket, spoken to without an adb program."""

    def __init__(self, path, serial):
        self.path, self.serial = path, serial

    def open(self, service, timeout):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(timeout)
        s.connect(self.path)
        for request in ("host:transport:" + self.serial, service):
            raw = request.encode()
            s.sendall(b"%04x" % len(raw) + raw)
            if self.exact(s, 4) != b"OKAY":
                raise OSError("refused")
        return s

    @staticmethod
    def exact(s, n):
        got = b""
        while len(got) < n:
            part = s.recv(n - len(got))
            if not part:
                raise OSError("ended")
            got += part
        return got

    def shell(self, command, timeout=30):
        with self.open("shell:" + command, timeout) as s:
            out = b""
            while part := s.recv(65536):
                out += part
        return out.decode(errors="replace").strip()

    def push(self, data, path, timeout=60):
        with self.open("sync:", timeout) as s:
            name = f"{path},{0o100600}".encode()
            s.sendall(b"SEND" + struct.pack("<I", len(name)) + name)
            for at in range(0, len(data), 65536):
                part = data[at : at + 65536]
                s.sendall(b"DATA" + struct.pack("<I", len(part)) + part)
            s.sendall(b"DONE" + struct.pack("<I", int(time.time())))
            if self.exact(s, 8)[:4] != b"OKAY":
                raise OSError("the upload was refused")
            s.sendall(b"QUIT" + struct.pack("<I", 0))


class Work:
    """Commands and uploads beside the picture, and a long command that keeps the
    phone's list moving."""

    def __init__(self, adb):
        self.adb, self.stop = adb, threading.Event()
        self.commands, self.uploads, self.hash_errors, self.broken = 0, 0, 0, []
        self.ticks, self.long_ended = [], False
        size = adb.shell("wm size").split()[-1]
        self.w, self.h = (int(n) for n in size.split("x"))
        self.threads = [threading.Thread(target=t, daemon=True) for t in (self.long, self.short, self.upload)]

    def long(self):
        x, a, b = self.w // 2, self.h * 7 // 10, self.h * 3 // 10
        loop = f"i=0; while [ $i -lt 300 ]; do echo n$i; i=$((i+1)); input swipe {x} {a} {x} {b} 300; input swipe {x} {b} {x} {a} 300; done"
        try:
            with self.adb.open("shell:" + loop, 60) as s:
                rest = b""
                while not self.stop.is_set():
                    part = s.recv(4096)
                    if not part:
                        break
                    *lines, rest = (rest + part).split(b"\n")
                    self.ticks += [line.strip().decode() for line in lines]
        except OSError:
            pass
        self.long_ended = not self.stop.is_set()

    def short(self):
        while not self.stop.wait(1):
            n = self.commands
            try:
                if self.adb.shell(f"echo $(({n} + 1))") != str(n + 1):
                    self.broken.append("command")
            except OSError:
                self.broken.append("command")
            self.commands += 1

    def upload(self):
        while not self.stop.wait(2):
            self.one_upload()

    def one_upload(self):
        data, path = os.urandom(300_000), f"/data/local/tmp/ds-field-{os.getpid()}-{self.uploads}"
        try:
            self.adb.push(data, path)
            if self.adb.shell(f"sha256sum {path}; rm -f {path}").split()[0] != hashlib.sha256(data).hexdigest():
                self.hash_errors += 1
        except (OSError, IndexError):
            self.broken.append("upload")
        self.uploads += 1

    def end(self):
        self.stop.set()
        for t in self.threads[1:]:
            t.join(65)
            if t.is_alive():
                self.broken.append("hung")
        if self.long_ended or self.ticks != [f"n{i}" for i in range(len(self.ticks))]:
            self.broken.append("long command")


class Screen:
    """The lease's screen socket: when each picture and each answered echo came."""

    def __init__(self, path):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.connect(path)
        self.sock.settimeout(0.01)
        self.gen, self.captures, self.size, self.ended = "", 0, "", False
        self.pictures, self.answers, self.echoes = [], [], {}
        self.data, self.seen, self.credited, self.credited_at, self.echoed_at, self.nonce = b"", 0, 0, 0.0, 0.0, 1000

    def send(self, kind, message):
        body = json.dumps(message).encode()
        self.sock.settimeout(5)
        try:
            self.sock.sendall(struct.pack(">IB", 1 + len(body), kind) + body)
        except OSError:
            self.ended = True
        self.sock.settimeout(0.01)

    def record(self, kind, body, now):
        if kind == HELLO:
            hello = json.loads(body)
            if hello["stream_gen"] != self.gen:
                first, self.gen = not self.gen, hello["stream_gen"]
                self.captures += 1
                self.seen = self.credited = 0
                self.echoes.clear()  # what the old capture owed is not answered
                if first:
                    self.send(CONTROL, {"op": "stream", "fresh": True, "stream_gen": self.gen})
            self.size = f"{hello['width']}x{hello['height']}"
        elif kind == VIDEO:
            self.pictures.append(now)
            self.seen = struct.unpack(">IQ", body[:12])[1]
        elif kind == ACK:
            ack = json.loads(body)
            if ack.get("ok") and (sent := self.echoes.pop(ack.get("echo_nonce"), None)):
                self.answers.append((now, now - sent))
        elif kind == END:
            self.ended = True

    def watch(self, until, done=lambda: False):
        while not self.ended and not done() and (now := time.monotonic()) < until:
            try:
                got = self.sock.recv(1 << 18)
                self.ended = not got
                self.data += got
            except socket.timeout:
                pass
            except OSError:
                self.ended = True
            while len(self.data) >= 5 and len(self.data) >= 4 + (n := struct.unpack(">I", self.data[:4])[0]):
                self.record(self.data[4], self.data[5 : 4 + n], now)
                self.data = self.data[4 + n :]
            if not self.gen or self.ended:
                continue
            if self.seen > self.credited and now - self.credited_at > 0.03:
                self.credited, self.credited_at = self.seen, now
                self.send(ACK, {"seq": self.seen, "ok": True, "stream_gen": self.gen})
            if now - self.echoed_at > 0.1:
                self.echoed_at, self.nonce = now, self.nonce + 1
                self.echoes[self.nonce] = now
                self.send(CONTROL, {"op": "echo", "nonce": self.nonce, "stream_gen": self.gen})


def gaps(times, begin, end):
    """The waits between begin, the times and end, the longest first, in ms."""
    at = [begin] + [t for t in times if begin < t < end] + [end]
    return sorted((round((b - a) * 1000) for a, b in zip(at, at[1:])), reverse=True)


def borrow(job):
    """One lease, from the claim to its end, with what it was like."""
    out = {}
    env = dict(os.environ, DEVICE_SLOT_STATE_DIR=job["state"], DEVICE_SLOT_BROKER=job["broker"])
    began = time.monotonic()
    held = subprocess.Popen([job["binary"], "--json", "borrow", "claim", "--hold", "--no-stun", "--transport", job["transport"]], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env, start_new_session=True)
    events = []
    reader = threading.Thread(target=lambda: events.extend(held.stderr), daemon=True)
    reader.start()
    work = screen = None
    try:
        held.stdin.write(job["url"] + "\n")
        held.stdin.close()
        claim = json.loads(held.stdout.readline() or '{"ok": false, "error": {"code": "no_answer"}}')
        if not claim["ok"]:
            return {"failed": "claim: " + claim["error"]["code"]}
        out["start_ms"], data = round((time.monotonic() - began) * 1000), claim["data"]
        out["path_at_start"] = data["path"]
        adb = Adb(data["adb_server_socket"].partition(":")[2], data["android_serial"])
        out["model"] = adb.shell("getprop ro.product.model")
        if not out["model"]:
            return {"failed": "first command: no answer"}
        out["first_command_ms"] = round((time.monotonic() - began) * 1000)
        if not job["watch"]:
            out.update(broken=[], hash_errors=0)
            return out
        work = Work(adb)
        adb.shell("input keyevent KEYCODE_WAKEUP; wm dismiss-keyguard; am force-stop com.android.settings; am start -W -a android.settings.SETTINGS")
        work.threads[0].start()
        screen = Screen(data["device_slot_screen_socket"])
        asked = time.monotonic()
        screen.watch(asked + 20, lambda: len(screen.pictures) > 0)
        if not screen.pictures:
            work.stop.set()
            return {"failed": "screen: no picture"}
        out["first_picture_ms"] = round((screen.pictures[0] - asked) * 1000)
        screen.watch(time.monotonic() + 2)  # the first pictures are no measure
        for t in work.threads[1:]:
            t.start()
        begin = time.monotonic()
        screen.watch(begin + job["watch"])
        end = time.monotonic()
        alive = held.poll() is None and not screen.ended
        work.end()
        if alive:
            adb.shell("am force-stop com.android.settings; input keyevent KEYCODE_HOME")
        trips = [t for at, t in screen.answers if begin < at < end]
        pictures = gaps(screen.pictures, begin, end)
        out.update(
            size=screen.size, captures=screen.captures, watched_s=round(end - begin, 1),
            fps=round(sum(begin < t < end for t in screen.pictures) / (end - begin), 1),
            picture_gap_ms=pictures[0], second_picture_gap_ms=pictures[1] if len(pictures) > 1 else 0,
            input_gap_ms=gaps([at for at, _ in screen.answers], begin, end)[0],
            round_trip_ms=round(statistics.median(trips) * 1000) if trips else None,
            commands=work.commands, uploads=work.uploads, hash_errors=work.hash_errors, ticks=len(work.ticks),
            broken=work.broken + ([] if alive else ["screen"]),
        )
        return out
    except OSError as e:
        return {"failed": "lease: " + type(e).__name__}
    finally:
        if work:
            work.stop.set()
        if screen:
            screen.sock.close()
        held.send_signal(signal.SIGINT)
        try:
            out["exit"] = held.wait(30)
        except subprocess.TimeoutExpired:
            held.kill()
            out["exit"] = "hung"
        reader.join(5)
        for line in events:
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if event.get("event") == "borrow_ended":
                out["path_at_end"] = event.get("path")


def phone_script():
    """The other phone script, for its Host: a phone held through its Mac's pool."""
    spec = importlib.util.spec_from_file_location("relay_picture_phone", HERE.with_name("record-relay-picture-phone.py"))
    module = importlib.util.module_from_spec(spec)
    sys.dont_write_bytecode = True
    spec.loader.exec_module(module)
    module.OWNER, module.LIMIT_MIN = "record-field", LIMIT_MIN
    return module


PHONE = phone_script()


def shell_on(target, command):
    command = "PATH=$PATH:/opt/homebrew/bin:/usr/local/bin; " + command
    if target:
        return ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ControlPath=none", target, command]
    return ["bash", "-c", command]


def lend(host, build, broker, transport):
    """Offers the phone. The session stays open until the lease is over: macOS
    lets a detached worker use the local network only that long."""
    command = (
        f"export ADB_PATH={host.dir}/adb DEVICE_SLOT_STATE_DIR={host.dir}/state DEVICE_SLOT_BROKER={shlex.quote(broker)}; {host.dir}/{build} --json lend offer"
        f" --device {shlex.quote(host.serial)} --rights debug --ttl 5m --claim-ttl 40s --no-stun --transport {transport}; exec cat >/dev/null"
    )
    p = subprocess.Popen(shell_on(host.target, command), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, start_new_session=True)
    return p, json.loads(p.stdout.readline() or '{"ok": false, "error": {"code": "no_answer"}}')


def lent(host):
    """What the lender's history says of the last lease's route."""
    line = host.ask(f"tail -n 1 {host.dir}/state/lend/history.jsonl", time.monotonic() + 20)
    link = json.loads(line or "{}").get("link") or {}
    return {k: link[k] for k in ("path", "epoch", "reconnects", "switches") if k in link}


def lease(host, builds, state, broker, turn):
    lends, borrows, transport, watch = turn
    session, offer = lend(host, lends, broker, transport)
    try:
        if not offer["ok"]:
            return {"failed": "offer: " + offer["error"]["code"]}
        got = borrow({"url": offer["data"]["claim_url"], "broker": broker, "binary": builds[borrows], "state": state, "transport": transport, "watch": watch})
        host.idle()
        return dict(got, route=lent(host))
    finally:
        session.stdin.close()
        try:
            session.wait(10)
        except subprocess.TimeoutExpired:
            session.kill()


def middle(runs, key):
    got = [r[key] for r in runs if r.get(key) is not None]
    return statistics.median(got) if got else None


def whole(runs):
    """Whether every lease ended well, with nothing broken and, if it was watched,
    with pictures, answers, commands, uploads and the long command going on."""
    worked = lambda r: "fps" not in r or r["fps"] > 0 and all(r[k] for k in ("round_trip_ms", "commands", "uploads", "ticks"))
    return bool(runs) and all(not r["broken"] and not r["hash_errors"] and r["exit"] == 0 and worked(r) for r in runs)


def summary(row, runs, before, failures):
    load = [r["load"] for r in runs + before]
    out = {
        "id": row, "gate": GATES[row], "phone": runs[0]["model"] if runs else None, "runs": len(runs),
        "broken_streams": sum(len(r["broken"]) for r in runs), "hash_errors": sum(r["hash_errors"] for r in runs), "failed_starts": failures,
        "load_max": max(load, default=None), "spoiled": max(load, default=0) > PHONE.BUSY,
    }
    for key in ("start_ms", "first_command_ms", "first_picture_ms", "fps", "round_trip_ms"):
        if (value := middle(runs, key)) is not None:
            out[key + "_median"] = value
    if any("picture_gap_ms" in r for r in runs):
        for key in ("picture_gap_ms", "second_picture_gap_ms", "input_gap_ms"):
            out[key + "_max"] = max(r[key] for r in runs)
    met = not failures and whole(runs)
    if before:
        out["released_build"] = {"runs": len(before), "start_ms_median": middle(before, "start_ms"), "fps_median": middle(before, "fps"), "broken_streams": sum(len(r["broken"]) for r in before)}
    if row.startswith("picture"):
        met = met and whole(before) and out["fps_median"] >= 0.95 * middle(before, "fps")
    if row == "relay-start":
        met = met and whole(before) and out["start_ms_median"] <= 1.05 * middle(before, "start_ms")
        limit = min((r["start_ms"] for r in runs + before), default=0) + SLOW_START_MS
        out["slow_start_over_ms"] = limit
        for to, rs in ((out, runs), (out.get("released_build", {}), before)):
            to["slow_starts"] = sum(r["start_ms"] > limit for r in rs)
    clean = lambda rs: [{k: v for k, v in r.items() if k != "model"} for r in rs]
    out.update(met=met, each=clean(runs), **({"released_build_each": clean(before)} if before else {}))
    return out


def record(rows, builds):
    evidence = json.loads(EVIDENCE.read_text()) if EVIDENCE.exists() else {}
    at = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    old = {r["id"]: r for r in evidence.get("field", [])}
    done = {r["id"]: PHONE.again(old.get(r["id"]), dict(r, recorded_at=at, **builds)) for r in rows}
    evidence["field"] = [r for r in evidence.get("field", []) if r["id"] not in done] + list(done.values())
    EVIDENCE.write_text(json.dumps(evidence, indent=2, ensure_ascii=False) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--old", required=True, help="the released device-slot")
    parser.add_argument("--new", required=True, help="device-slot of this commit")
    parser.add_argument("--rows", default=",".join(ROWS), help="which rows (default: %(default)s)")
    parser.add_argument("--rounds", type=int, help="fewer or more turns than each row has, for a rehearsal")
    parser.add_argument("--record", action="store_true", help="write the rows into the evidence")
    parser.add_argument("--out", help="also write the rows to this file, each as soon as it is done")
    args = parser.parse_args()

    rows = args.rows.split(",")
    target, serial, broker = (os.environ.get(k, "") for k in ("PHONE_HOST", "PHONE_SERIAL", "PHONE_BROKER"))
    if unknown := set(rows) - set(ROWS):
        parser.error("no such row: " + ", ".join(sorted(unknown)))
    if args.record and args.rounds:
        parser.error("a rehearsal is not recorded")
    if not broker or not serial:
        parser.error("PHONE_BROKER or PHONE_SERIAL is not set")
    builds = {"old": os.path.abspath(args.old), "new": os.path.abspath(args.new)}
    commit = {}
    for name, path in builds.items():
        commit[name] = json.loads(subprocess.run([path, "--json", "version"], capture_output=True, check=True).stdout)["data"]["commit"]
    released = subprocess.run(["git", "rev-parse", RELEASED + "^{commit}"], cwd=HERE.parent, capture_output=True, text=True, check=True).stdout.strip()
    if commit["old"] != released or commit["new"] == released:
        parser.error("--old is not the released build, or --new is")
    names = {"commit": commit["new"], "released": RELEASED, "released_commit": released}

    # A signal ends the session as an error does: the phone goes back.
    for s in (signal.SIGTERM, signal.SIGALRM):
        signal.signal(s, lambda s, _: sys.exit(128 + s))
    signal.alarm(LIMIT_MIN * 60)
    host = PHONE.Host(target, serial)
    scratch = Path(tempfile.mkdtemp(prefix="ds-field.", dir="/tmp"))
    out, left = [], False
    try:
        (scratch / "lend").mkdir(mode=0o700)
        config = scratch / "lend/config.json"
        config.touch(0o600)
        config.write_text(json.dumps({"version": 1, "brokers": [broker]}))
        host.take(builds)
        for row in rows:
            turns, rounds = ROWS[row]
            runs, before, failures = [], [], []
            try:
                for turn in turns * (args.rounds or rounds):
                    for _ in range(2):  # one more try for a lease that did not start; the first stays on the record
                        got = {"failed": "the session ended"}
                        released = turn[0] == turn[1] == "old"
                        try:
                            got = lease(host, builds, str(scratch), broker, turn)
                        finally:
                            print(f"{row} {turn[0]}>{turn[1]} {turn[2]}: {got}", file=sys.stderr, flush=True)
                            if "failed" in got:
                                failures.append(("released build: " if released else "") + got["failed"])
                            else:
                                (before if released else runs).append(dict(got, transport=turn[2], load=round(os.getloadavg()[0], 1)))
                        if "failed" not in got:
                            break
            finally:  # a row that was cut short is on the record too
                out.append(summary(row, runs, before, failures))
                if args.out:
                    Path(args.out).write_text(json.dumps(out, indent=2) + "\n")
                if args.record:
                    record(out[-1:], names)
    finally:
        for s in (signal.SIGINT, signal.SIGTERM, signal.SIGALRM):
            signal.signal(s, signal.SIG_IGN)  # nothing cuts the cleanup short
        try:
            host.give_back()
        except SystemExit as e:
            print(e, file=sys.stderr)
            left = True
        shutil.rmtree(scratch, ignore_errors=True)
        print(json.dumps(out, indent=2))
    if left:
        fail("the phone was not given back: see above")


if __name__ == "__main__":
    main()
