#!/usr/bin/env python3
"""Runs every suite once, one after the other, on the commit that is checked out
(about 45 minutes on a quiet Mac), and writes `suites` of docs/evidence/final-run.json.

    scripts/record-suites.py [SUITE...]     all, or only these again

Nothing else should run meanwhile: the gate and the re-entry record judge times.
The logs stay in $LOGS (default: a new folder in /tmp) and not in the record. A
suite that fails is recorded as it is, and the others still run; one that says
it passed without the line that shows its end counts as failed. The load of the machine stands
beside each, and a suite that is run again keeps what it gave before. An entry of
another commit is dropped, so the record never mixes two.
"""
import datetime
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile
import time

CLI = r"^ok\s+github\.com/loaful/device-slot/internal/cli\s+[\d.]+s$"
# Where each runs, its command, and what its log has once it ran to the end, how often.
SUITES = {
    "quic-patch": (".", ["scripts/check-quic-patch.sh"], r"^tests: [1-9]\d* packages pass with the patch and without it$", 1),
    "gate": (".", ["make", "gate"], CLI, 2),
    "all-tests": (".", ["go", "test", "-count=1", "-timeout", "30m", "./..."], CLI, 1),
    "reentry-record": (".", ["scripts/record-reentry.sh"], r"^wrote docs/evidence/", 1),
    "browser": ("tests/screen-browser", ["npm", "test"], r"^\S? ?pass [1-9]", 2),
    "worker": ("deploy/cf-broker", ["npm", "test"], r"^\s*Tests\s+[1-9]\d* passed", 2),
}
# What would change what a command does.
DRIVEN_BY = ("MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS", "MAKEOVERRIDES", "GOFLAGS", "GOMAXPROCS", "NODE_OPTIONS")
root = pathlib.Path(__file__).resolve().parent.parent
out = root / "docs/evidence/final-run.json"


def source():
    """The commit that the tree is, which it has to be all the time."""
    git = lambda *a: subprocess.run(["git", *a], cwd=root, check=True, capture_output=True, text=True).stdout.strip()
    if changed := git("status", "--porcelain", "--", ".", ":!docs"):
        sys.exit("the tree is not that of a commit, and the record names one:\n" + changed)
    return git("rev-parse", "HEAD")


def main():
    names = sys.argv[1:] or list(SUITES)
    if unknown := set(names) - set(SUITES):
        sys.exit("no such suite: " + ", ".join(sorted(unknown)))
    logs = pathlib.Path(os.environ.get("LOGS") or tempfile.mkdtemp(prefix="ds-suites.", dir="/tmp"))
    commit, failed = source(), False
    env = {k: v for k, v in os.environ.items() if k not in DRIVEN_BY and not k.startswith(("npm_config_", "DEVICE_SLOT_"))}
    env |= {"GOENV": "off", "GOWORK": "off"}
    for name in names:
        folder, command, line, times = SUITES[name]
        began, load = time.monotonic(), round(os.getloadavg()[0], 1)
        with open(logs / f"{name}.log", "w") as log:
            code = subprocess.run(command, cwd=root / folder, stdin=subprocess.DEVNULL, stdout=log, stderr=log, env=env).returncode
        text = re.sub(r"\x1b\[[\d;]*m", "", (logs / f"{name}.log").read_text(errors="replace"))
        if code == 0 and len(re.findall(line, text, re.M)) < times:
            print(f"{name}: exit 0, but it did not run to its end")
            code = 1
        if source() != commit:
            sys.exit(f"{name}: not written: the tree became another commit meanwhile")
        record = json.loads(out.read_text()) if out.exists() else {}
        same = [s for s in record.get("suites", []) if s["commit"] == commit]
        kept = [s for s in same if s["id"] != name]
        earlier = [t for s in same if s["id"] == name for t in s.pop("earlier", []) + [s]]
        record["suites"] = kept + [{
            "id": name, "command": " ".join(command), "in": folder, "commit": commit, "exit": code, "load": [load, round(os.getloadavg()[0], 1)], "seconds": round(time.monotonic() - began),
            "recorded_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            **({"earlier": earlier} if earlier else {}),
        }]
        out.write_text(json.dumps(record, indent=2, ensure_ascii=False) + "\n")
        print(f"{name}: exit {code}, {record['suites'][-1]['seconds']} s, {logs}/{name}.log", flush=True)
        failed |= code != 0
    sys.exit(failed)


if __name__ == "__main__":
    main()
