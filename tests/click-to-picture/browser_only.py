#!/usr/bin/env python3
"""The page alone: presses against fake_screen.mjs, one binary after the other.

    browser_only.py OUT.jsonl ROUNDS STREAM.h264 NAME=BINARY [NAME=BINARY...]

Needs CDP_PORT, CHROME_PID and PROBE as run.py does. It splits the time from a
picture's arrival in the page to its colour on the display into decode and
draw; there is no phone, so it says nothing about the other stages.
"""
import json
import os
import re
import signal
import subprocess
import sys
import tempfile

import run

HERE = os.path.dirname(os.path.abspath(__file__))


def lease(binary, stream):
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="ds-c2p-") as d:
        sock = f"{d}/screen.sock"
        fake = subprocess.Popen(["node", f"{HERE}/fake_screen.mjs", sock, stream], stdout=subprocess.PIPE, text=True)
        fake.stdout.readline()
        os.chmod(sock, 0o600)
        ui = subprocess.Popen([binary, "--json", "screen", "ui", "--no-open", "--socket", sock],
                              env={**os.environ, "DEVICE_SLOT_STATE_DIR": d}, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        try:
            page = None
            while page is None:
                line = ui.stdout.readline()
                if not line:
                    raise RuntimeError("screen ui ended")
                found = re.search(r'"(http://127[^"]+#boot=[^"]+)"', line)
                page = found and found.group(1)
            r = subprocess.run(["node", os.path.join(HERE, "press.mjs")], env={**os.environ, "URL": page}, capture_output=True, text=True, timeout=600)
            return json.loads(r.stdout or json.dumps({"error": r.stderr[-400:]}))
        finally:
            ui.send_signal(signal.SIGINT)
            ui.wait(20)
            fake.terminate()


def main():
    path, rounds, stream = sys.argv[1], int(sys.argv[2]), sys.argv[3]
    arms = [a.split("=", 1) for a in sys.argv[4:]]
    for k in range(rounds):
        for i in range(len(arms)):
            name, binary = arms[(k + i) % len(arms)]
            b = lease(binary, stream)
            rows, missed = run.split_page(b) if "colours" in b else ([], [])
            with open(path, "a") as f:
                f.write(json.dumps({"arm": name, "round": k, "browser": b, "presses": rows, "missed": missed}) + "\n")
            mid = lambda s: rows and round(sorted(r[s] for r in rows)[len(rows) // 2], 1)
            print(k, name, b.get("renderer"), len(rows), "presses", len(missed), "missed; decode", mid("decode"), "draw", mid("draw"),
                  "press to display", mid("total"), "fps", b.get("swipe_fps"), b.get("error"), b.get("errors"), flush=True)


if __name__ == "__main__":
    main()
