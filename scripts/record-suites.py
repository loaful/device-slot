#!/usr/bin/env python3
"""Runs every suite once, one after the other, on the commit that is checked out
(about 45 minutes on a quiet Mac), and writes `suites` of docs/evidence/final-run.json.

    scripts/record-suites.py [SUITE...]     all, or only these again

Nothing else should run meanwhile: the gate and the re-entry record judge times.
The logs stay in $LOGS (default: a new folder in /tmp) and not in the record. A
suite that fails is recorded as it is, and the others still run. An entry of
another commit is dropped, so the record never mixes two.
"""
import datetime
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import time

SUITES = {
    "quic-patch": (".", ["scripts/check-quic-patch.sh"]),
    "gate": (".", ["make", "gate"]),
    "all-tests": (".", ["go", "test", "-count=1", "-timeout", "30m", "./..."]),
    "reentry-record": (".", ["scripts/record-reentry.sh"]),
    "browser": ("tests/screen-browser", ["npm", "test"]),
    "worker": ("deploy/cf-broker", ["npm", "test"]),
}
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
    for name in names:
        folder, command = SUITES[name]
        began = time.monotonic()
        with open(logs / f"{name}.log", "w") as log:
            code = subprocess.run(command, cwd=root / folder, stdin=subprocess.DEVNULL, stdout=log, stderr=log).returncode
        if source() != commit:
            sys.exit(f"{name}: not written: the tree became another commit meanwhile")
        record = json.loads(out.read_text()) if out.exists() else {}
        kept = [s for s in record.get("suites", []) if s["commit"] == commit and s["id"] != name]
        record["suites"] = kept + [{
            "id": name, "command": " ".join(command), "in": folder, "commit": commit, "exit": code, "seconds": round(time.monotonic() - began),
            "recorded_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        }]
        out.write_text(json.dumps(record, indent=2, ensure_ascii=False) + "\n")
        print(f"{name}: exit {code}, {record['suites'][-1]['seconds']} s, {logs}/{name}.log", flush=True)
        failed |= code != 0
    sys.exit(failed)


if __name__ == "__main__":
    main()
