#!/usr/bin/env python3
"""Measures presses on a phone that another Mac lends, one arm after the other.

    run.py OUT.jsonl LEASES ARM [ARM...]

An ARM is NAME=BINARY[,CODEC_OPTIONS]: the borrower's device-slot, and encoder
options that adb_tap.py adds on the Host. Every round runs each arm once, on a
lease of its own, and starts one arm later than the round before, until every
arm has LEASES good ones (`fault` below) or three rounds more have passed. A run
that stopped goes on where OUT ends. One
JSON object per lease goes to OUT, with every press split into its stages.

  C2P_HOST     how ssh reaches the Host Mac; empty to lend a device of this Mac,
               the emulator on port 5554, which shows that the tools work
  C2P_DIR      a scratch folder there with device-slot, adb_tap.py, clock.py and
               an installed marker app on the phone (README.md)
  C2P_MODEL    the phone, as `adb devices -l` names it; default Pixel_9, on USB
  C2P_LOCAL    a scratch folder here
  CDP_PORT, CHROME_PID, PROBE   for press.mjs
  C2P_BROWSER  a command that starts the browser again and prints the new
               {"cdp_port":..,"chrome_pid":..}, for when it is gone before a lease
  PRESSES, SWIPE_S, PRESS_MS    for press.mjs; PRESS_MS is longer only for a slow emulator
"""
import json
import os
import re
import shlex
import signal
import socket
import subprocess
import sys
import threading
import time

HERE = os.path.dirname(os.path.abspath(__file__))
HOST, DIR = os.environ.get("C2P_HOST", ""), os.environ.get("C2P_DIR", "")
MODEL, LOCAL = os.environ.get("C2P_MODEL", "Pixel_9"), os.environ.get("C2P_LOCAL", "")
SSH = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", HOST] if HOST else ["sh", "-c"]
BROKER, TAP, CLOCK = 18940, 15037, 47124
URL = f"http://127.0.0.1:{BROKER}/slot"
STAGES = ("input", "phone_encoder", "network", "decode", "draw")
COLOURS = {"red": (208, 32, 32), "green": (32, 160, 32), "blue": (32, 64, 208), "yellow": (208, 192, 32)}
ORDER = list(COLOURS)
PHONE = "/%s/ && /model:%s / {print $1}" % ("usb:" if HOST else "^emulator-5554 ", MODEL)
GRACE_S, STOPS = 10, 130  # with 5 s for each stop, longer than the lease's own 10 minutes


def setting(directory, path="/opt/homebrew/bin", server=5037):
    """What every command for the phone starts with: the folder, a safe adb, and $S."""
    return f"""cd {directory} && export PATH={path}:$PATH || exit 1
# An adb server that starts over ssh loses the local network with the session, and
# every phone on Wi-Fi with it. adb starts none for a server that it is given by address.
adb() {{ command adb -L tcp:127.0.0.1:{server} "$@"; }}
# A phone can leave adb's list for a moment.
for i in $(seq 1 30); do all=$(adb devices -l) || exit 3; S=$(echo "$all" | awk '{PHONE}'); [ -n "$S" ] && break; sleep 1; done
"""


REMOTE = setting(DIR)


def colour(rgb):
    return min(ORDER, key=lambda c: sum((a - b) ** 2 for a, b in zip(rgb, COLOURS[c])))


def there(cmd):
    """The same shell on the Host Mac as here, whatever its login shell is."""
    return SSH + ["sh -c " + shlex.quote(REMOTE + cmd)]


def remote(cmd):
    r = subprocess.run(there(cmd), capture_output=True, text=True, timeout=60)
    if r.returncode == 3:
        raise SystemExit("no adb server runs there: start it from its own desktop, not over ssh")
    return r.stdout


def hostname():
    conf = subprocess.run(["ssh", "-G", HOST], capture_output=True, text=True).stdout
    return re.search(r"^hostname (.*)$", conf, re.M).group(1)


def clock():
    if not HOST:
        return {"at": time.time_ns(), "offset_ns": time.monotonic_ns() - time.time_ns(), "rtt_ns": 0}
    p = subprocess.Popen(SSH + [f"python3 -I {DIR}/clock.py serve {CLOCK} 4"], stdout=subprocess.DEVNULL)
    time.sleep(1.2)
    r = subprocess.run([sys.executable, "-I", f"{HERE}/clock.py", "ask", hostname(), str(CLOCK)], capture_output=True, text=True)
    p.wait()
    r = json.loads(r.stdout)
    return {"at": time.time_ns(), **r}


def browser_there():
    try:
        socket.create_connection(("127.0.0.1", int(os.environ["CDP_PORT"])), 5).close()
        return True
    except OSError:
        return False


def transport():
    """adb's number for this connection of the phone: another one after a lease means that it left."""
    return remote("adb devices -l | grep \"^$S \" | grep -o 'transport_id:[0-9]*'").strip()


def browser():
    """The browser is there before a lease begins, or is started again."""
    if browser_there():
        return False
    new = json.loads(subprocess.run(os.environ["C2P_BROWSER"], shell=True, capture_output=True, text=True, timeout=60).stdout)
    os.environ.update(CDP_PORT=str(new["cdp_port"]), CHROME_PID=str(new["chrome_pid"]))
    return True


def idle():
    here = subprocess.run("top -l 2 -n 0 | grep 'CPU usage' | tail -1", shell=True, capture_output=True, text=True).stdout
    there = remote("top -l 2 -n 0 | grep 'CPU usage' | tail -1")
    return [float(re.search(r"([\d.]+)% idle", s).group(1)) for s in (here, there)]


def lend(options):
    """What the Host runs for one lease: it offers $S until its input ends, prints the
    tap's log, and leaves nothing behind, whether or not the offer was ever claimed."""
    state = "DEVICE_SLOT_STATE_DIR=$PWD/state"
    return f"""
rm -f tap.log
python3 -I adb_tap.py {TAP} 5037 tap.log '{options}' >/dev/null 2>&1 & tap=$!
gone() {{ for i in $(seq 1 $1); do ls state/leases/*.json >/dev/null 2>&1 || return 0; sleep 0.2; done; return 1; }}
end() {{
  # Nothing interrupts this: it goes on when the session is lost.
  trap - EXIT; trap '' HUP INT TERM
  gone {GRACE_S * 5} || for i in $(seq 1 {STOPS}); do {state} ./device-slot --json lend stop >/dev/null 2>&1; gone 25 && break; done
  # The Host cleans the phone through the tap, which so stays as long as the lease.
  gone 1 || exit 5
  kill $tap; wait $tap 2>/dev/null
  cat tap.log; rm -f tap.log
}}
trap end EXIT; trap 'exit 1' HUP INT TERM
for i in $(seq 1 50); do nc -z 127.0.0.1 {TAP} 2>/dev/null && break; sleep 0.1; done
nc -z 127.0.0.1 {TAP} 2>/dev/null || exit 1
{state} DEVICE_SLOT_ADB_PORT={TAP} ./device-slot --json lend offer --broker {URL} --device $S --ttl 10m --transport direct --no-stun
cat >/dev/null
"""


def rest(p, seconds):
    """What `p` still says until it ends, which it does by then."""
    late = threading.Timer(seconds, p.kill)
    late.start()
    with p.stdout:
        said = p.stdout.read()
    p.wait()
    late.cancel()
    return said


def lease(binary, options):
    """One lease: the browser's log, the Host's log and the phone's."""
    out = {"browser_started_again": browser(), "idle_percent": idle(), "clock": [clock()], "transport": [transport()], "lent": False}
    remote("adb -s $S logcat -c; adb -s $S shell am start -W -n dev.deviceslot.marker/.Marker >/dev/null")
    # macOS lets the detached worker use the local network only while this ssh session is open.
    # A session of its own, so that Ctrl-C ends the lease here and not the Host's part of it.
    offer = subprocess.Popen(there(lend(options)), start_new_session=True,
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    claim, said = None, []
    try:
        o = json.loads(offer.stdout.readline())
        if not o["ok"]:
            raise RuntimeError(o["error"])
        out["lent"] = True
        claim = subprocess.Popen(
            [binary, "--json", "borrow", "claim", "--ui", "--no-open", "--transport", "direct", "--no-stun"],
            env={**os.environ, "DEVICE_SLOT_STATE_DIR": f"{LOCAL}/state"}, start_new_session=True,
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        claim.stdin.write(o["data"]["claim_url"] + "\n")
        claim.stdin.close()
        page = None
        while page is None:
            line = claim.stdout.readline()
            if not line:
                raise RuntimeError("the claim ended")
            said.append(line)
            found = re.search(r'"screen_ui_url":"([^"]+)"', line)
            page = found and found.group(1)
        out["browser"] = {"error": "no answer"}
        r = subprocess.run(["node", f"{HERE}/press.mjs"], env={**os.environ, "URL": page}, capture_output=True, text=True, timeout=600)
        out["browser"] = json.loads(r.stdout or json.dumps({"error": r.stderr[-400:]}))
    except Exception as e:  # a lease that failed is part of the record
        out["error"] = str(e)
    finally:
        try:
            if claim:
                claim.send_signal(signal.SIGINT)
                said.append(rest(claim, 30))
                path = re.search(r'"path":"([a-z_0-9]+)"', "".join(said))
                out["path"] = path and path.group(1)
        finally:
            offer.stdin.close()
            log = rest(offer, 60)
            if offer.returncode:
                raise SystemExit("the Host has not given the phone back, and may still be at it: see `lend status` there")
            out["host"] = [json.loads(l) for l in log.splitlines()]
    out["browser_stays"] = browser_there()
    out["clock"].append(clock())
    out["transport"].append(transport())
    out["phone"] = remote("adb -s $S logcat -d -v raw -s C2P:I").splitlines()
    return out


def between(points, at):
    """The line through two (at, value) points, read at `at`."""
    (a, x), (b, y) = points
    return x + (y - x) * (at - a) / (b - a) if b != a else x


def pictures(b):
    """Which WebSocket record each decoded chunk came in: {chunk's ts: record}.

    The page may drop a record before its decoder. A chunk that could have come
    in more than one record is left out, and its press is missed.
    """
    came, i = {}, 0
    for f in b["feed"]:
        same = [j for j in range(i, len(b["ws"])) if b["ws"][j]["id"] == f["id"] and b["ws"][j]["t"] <= f["t"] + 1]
        if len(same) == 1:
            came[f["ts"]] = b["ws"][same[0]]
        if same:
            i = same[-1] + 1
    return came


def split_page(b, wanted=None):
    """What the browser's log says of each press, in milliseconds of this Mac's clock.

    `wanted` has the colour that the phone took on at each press. Without it, it
    is the one after the colour on the display. A press's picture is the first
    one decoded after it with that colour. Returns the presses, and those of
    which some part did not show.
    """
    downs = b["down"]
    ends = [(downs[0], b["clock"][0]), (downs[-1], b["clock"][1])]
    page = lambda t: t + between(ends, t)
    shown = [(s["t"] / 1e6, colour(s["rgb"])) for s in b["shown"]]
    colours = {c["ts"]: colour(c["rgb"]) for c in b["colours"] if "rgb" in c}
    outs = {o["ts"]: page(o["t"]) for o in b["out"]}
    came = pictures(b)
    rows, missed = [], []
    for n, d in enumerate(downs):
        at = page(d)
        until = page(downs[n + 1]) if n + 1 < len(downs) else at + b["press_ms"]
        before = [c for t, c in shown if t < at]
        want = wanted[n] if wanted else ORDER[(ORDER.index(before[-1]) + 1) % 4] if before else None
        ts = next((t for t in sorted(outs) if want and at < outs[t] < until and colours.get(t) == want), None)
        seen = next((t for t, c in shown if want and at < t < until and c == want), None)
        if ts is None or seen is None or ts not in came:
            missed.append({"n": n, "colour": want, "decoded": ts, "shown": seen})
            continue
        w = came[ts]
        rows.append({"n": n, "at": at, "until": until, "came": page(w["t"]), "pts": w["pts"], "bytes": w["n"],
                     "decode": round(outs[ts] - page(w["t"]), 3), "draw": round(seen - outs[ts], 3), "total": round(seen - at, 3)})
    # A press that the driver made and the page never saw is missed as well.
    missed += [{"n": n, "colour": None, "decoded": None, "shown": None} for n in range(len(downs), b["asked"])]
    return rows, missed


def owners(downs, touches, last_ms):
    """The one touch of each press, or None where it cannot be told.

    The clocks agree within a few milliseconds, so a touch is of the last press
    that began up to 5 ms after it, or of one before. It is that press's own
    only when every press before has had its touch, no more and no less.
    """
    its = [[] for _ in downs]
    for t in touches:
        k = sum(d - 5 < t for d in downs) - 1
        if k >= 0 and (k + 1 < len(downs) or t < downs[k] + last_ms):
            its[k].append(t)
    return [i[0] if len(i) == 1 and sum(map(len, its[:k])) == k else None for k, i in enumerate(its)]


def split(r):
    """The presses of a lease, each with its five stages in milliseconds, and those that did not show."""
    # Read at a time of the Host's clock, which is far from this Mac's.
    away = [(c["at"] + c["offset_ns"], c["offset_ns"]) for c in r["clock"]]
    here = lambda t: (t - between(away, t)) / 1e6  # Host nanoseconds to milliseconds of this Mac
    frames = {f["pts"]: here(f["t"]) for f in r["host"] if f["k"] == "frame"}
    touches = [here(t["t"]) for t in r["host"] if t["k"] == "touch" and t["action"] == 0]
    phone = {}
    for line in r["phone"]:
        w = line.split()
        if w and w[0] in ("press", "draw"):
            phone.setdefault(int(w[1]), {"press": int(w[1])}).update({w[k]: int(w[k + 1]) for k in range(2, len(w) - 1, 2)})
    # Every touch of the lease is a press in the phone's log, a swipe's too, so
    # the two go together in their order when the phone has them all. The app
    # changes its colour with every press, whether or not a picture shows it.
    logged = [phone[k] for k in sorted(phone)]
    b = r["browser"]
    owner = owners([d + b["clock"][0] for d in b["down"]], touches, b["press_ms"])
    marks, wanted = {}, None
    if len(logged) == len(touches) and all("event_us" in m for m in logged):
        marks = dict(zip(touches, logged))
        wanted = [ORDER[marks[t]["press"] % 4] if t else None for t in owner]
    seen, missed = split_page(b, wanted)
    gone = {m["n"] for m in missed}
    rows = []
    for p in seen:
        touch = owner[p["n"]]
        m = marks.get(touch, {})
        # A picture can come after the next press, which then looks as if it
        # were its own: it was captured before that press reached the phone.
        if touch is None or p["pts"] not in frames or (p["pts"] < m["event_us"] if m else p["n"] - 1 in gone):
            missed.append({"n": p["n"], "touch": touch, "pts": p["pts"]})
            continue
        host = frames[p["pts"]]
        row = {"input": touch - p["at"], "phone_encoder": host - touch, "network": p["came"] - host,
               "decode": p["decode"], "draw": p["draw"], "total": p["total"], "bytes": p["bytes"]}
        # The phone's own clock times the phone's own parts: from the event to the
        # app's drawing, and from there to the capture that the encoder is given.
        if "at_us" in m:
            row["app"], row["compose"] = (m["at_us"] - m["event_us"]) / 1000, (p["pts"] - m["at_us"]) / 1000
        rows.append({k: round(v, 3) for k, v in row.items()})
    return rows, missed


def fault(r):
    """Why a lease does not count at all, as one fixed word, or None.

    Decided by how the lease went and never by its times.
    """
    b, host = r.get("browser", {}), r.get("host", [])
    clocks = [c["offset_ns"] for c in r["clock"]]
    # What was seen to go away by itself: the phone from adb, and the browser's process.
    if len(set(r["transport"])) != 1 or not r["transport"][0]:
        return "phone_left"
    if not r["lent"]:
        return "not_lent"
    if not b:
        return "no_page"
    if not r["browser_stays"]:
        return "browser_lost"
    if b.get("error") or any(not b.get(k) for k in ("down", "ws", "feed", "out", "colours", "shown", "clock")):
        return "browser_failed"
    if b.get("errors"):
        return "page_error"
    if sum(h["k"] == "launch" for h in host) != 1 or len({(h["w"], h["h"]) for h in host if h["k"] == "size"}) != 1:
        return "capture_changed"
    if any(h["k"] == "lost" for h in host):
        return "log_incomplete"
    if len(clocks) != 2 or abs(clocks[1] - clocks[0]) > 3e6:
        return "clock_moved"
    if r.get("path") != "direct_lan" and HOST:
        return "not_direct"
    return None


def quiet():
    """Waits up to two minutes for a fifth of this Mac to be idle, before any arm alike."""
    for _ in range(8):
        if idle()[0] >= 20:
            return True
        time.sleep(10)
    return False


def private(path):
    """Stops when what is written at `path` would be in a repository, or go where a link points."""
    if os.path.islink(path):
        raise SystemExit(f"{path} is a link")
    d = os.path.realpath(path)
    while not os.path.isdir(d):
        d = os.path.dirname(d)
    if subprocess.run(["git", "-C", d, "rev-parse"], capture_output=True).returncode == 0:
        raise SystemExit("this names the devices and their addresses: it does not go into a repository")


def main():
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))  # so that the lease still ends below
    path, wanted = sys.argv[1], int(sys.argv[2])
    private(path)
    private(LOCAL)
    arms = []
    for a in sys.argv[3:]:
        name, rest = a.split("=", 1)
        binary, _, options = rest.partition(",")
        arms.append((name, binary, options))
    good, first = dict.fromkeys((a[0] for a in arms), 0), 0
    if os.path.exists(path):  # a run that stopped goes on with the next round
        for r in map(json.loads, open(path)):
            good[r["arm"]] += r["fault"] is None
            first = r["round"] + 1
    os.makedirs(f"{LOCAL}/state/lend", mode=0o700, exist_ok=True)
    with open(f"{LOCAL}/state/lend/config.json", "w", opener=lambda p, f: os.open(p, f, 0o600)) as f:
        json.dump({"version": 1, "brokers": [URL]}, f)
    log = open(f"{LOCAL}/broker.log", "w")
    broker = subprocess.Popen([arms[0][1], "broker", "serve", "--listen", f"127.0.0.1:{BROKER}", "--path-prefix", "/slot"], stdout=log, stderr=log)
    tunnel = HOST and subprocess.Popen(SSH[:-1] + ["-N", "-o", "ExitOnForwardFailure=yes", "-R", f"127.0.0.1:{BROKER}:127.0.0.1:{BROKER}", HOST], stderr=log)
    time.sleep(3)
    try:
        for k in range(first, wanted + 3):
            for i in range(len(arms)):
                name, binary, options = arms[(k + i) % len(arms)]
                if good[name] == wanted:
                    continue
                r = {"arm": name, "options": options, "round": k, "at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "quiet": quiet()}
                r.update(lease(binary, options))
                r["presses"], r["missed"] = [], []
                r["fault"] = fault(r)
                if r["fault"] is None:
                    r["presses"], r["missed"] = split(r)
                    good[name] += 1
                with open(path, "a", opener=lambda p, f: os.open(p, f | os.O_NOFOLLOW, 0o600)) as f:
                    f.write(json.dumps(r) + "\n")
                tot = sorted(p["total"] for p in r["presses"])
                mid = {s: round(sorted(p[s] for p in r["presses"])[len(tot) // 2], 1) for s in STAGES} if tot else None
                print(k, name, r.get("path"), len(tot), "presses", len(r["missed"]), "missed", tot and tot[len(tot) // 2], mid,
                      r.get("browser", {}).get("swipe_fps"), r["fault"], flush=True)
                # A device that was not left clean refuses every later lease.
                if remote("ls state/cleanup_pending").strip():
                    raise SystemExit(f"stopped after {name} of round {k}: the device was not left clean")
    finally:
        if tunnel:
            tunnel.terminate()
        broker.terminate()


if __name__ == "__main__":
    main()
