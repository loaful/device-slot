#!/usr/bin/env python3
"""Turns the leases of run.py into docs/evidence/click-to-picture.json.

    report.py CANDIDATES.jsonl FINAL.jsonl NOTES.json OUT.json
    report.py CANDIDATES.jsonl          prints the verdicts only

CANDIDATES has the arms `base` and one per candidate; FINAL has `before` and
`after`. NOTES.json is copied in front (device, commit, setup).

The rules, fixed before the recording:
- A lease counts as a whole or not at all. `fault` in run.py says when not: it
  goes by how the lease went (one capture of one size on the direct path, no
  error in the page, clocks that agree within 3 ms), never by its times. Such a
  lease is in `leases_left_out` with its reason, and another takes its place.
- Every press of a lease that counts is counted. One whose picture did not come
  before the next press is in `missed`.
- A median is the mean of the two middle values; the 99th percentile is the
  value at rank ceil(0.99 n).
- A candidate's gain is taken over the stages it can change: phone_encoder for
  an encoder option, decode + draw for the page. The other stages are the same
  code in both arms, so their noise is not its gain. The gain of the whole
  press stands beside it.
- A candidate stays for a gain of 10 ms at the median or the 99th percentile.
"""
import json
import math
import random
import re
import sys

STAGES = ("input", "phone_encoder", "network", "decode", "draw")
CHANGES = {"worker-canvas": ("decode", "draw"), "low-latency": ("phone_encoder",), "operating-rate": ("phone_encoder",)}


def median(v):
    v = sorted(v)
    n = len(v)
    return (v[(n - 1) // 2] + v[n // 2]) / 2


def p99(v):
    return sorted(v)[math.ceil(0.99 * len(v)) - 1]


def r1(x):
    return round(x, 1)


def load(path):
    arms = {}
    for line in open(path):
        r = json.loads(line)
        arms.setdefault(r["arm"], []).append(r)
    return arms


def left_out(leases):
    return [r["fault"] for r in leases if r["fault"]]


def presses(leases):
    return [p for r in leases for p in r["presses"]]


def summary(leases):
    ps = presses(leases)
    good = [r for r in leases if not r["fault"]]
    size = sorted({f"{h['w']}x{h['h']}" for r in good for h in r["host"] if h["k"] == "size"})
    out = {
        "presses": len(ps), "missed": sum(len(r["missed"]) for r in leases), "leases": len(good), "leases_left_out": left_out(leases),
        "total_ms_p50": r1(median([p["total"] for p in ps])), "total_ms_p99": r1(p99([p["total"] for p in ps])),
        "stages_ms_median": {s: r1(median([p[s] for p in ps])) for s in STAGES},
        "stages_ms_p99": {s: r1(p99([p[s] for p in ps])) for s in STAGES},
        "picture": size, "codec_options": sorted({h["codec_options"] for r in good for h in r["host"] if h["k"] == "launch"}),
        "renderer": sorted({r["browser"]["renderer"] for r in good}), "paths": sorted({r["path"] for r in good}),
        "picture_bytes_median": round(median([p["bytes"] for p in ps])),
        "clock_error_ms_max": r1(max(c["rtt_ns"] for r in good for c in r["clock"]) / 2e6),
        "leases_on_a_busy_mac": sum(not r["quiet"] for r in good),
        "idle_percent_here_and_there": [r1(median([r["idle_percent"][i] for r in good])) for i in (0, 1)],
    }
    parts = [p for p in ps if "app" in p]
    if parts:
        # app: from the event to the app's drawing. compose: to the picture the
        # encoder is given. The rest of phone_encoder is the cable, twice, the
        # injection of the event, and the encoder.
        out["phone_ms_median"] = {"app": r1(median([p["app"] for p in parts])), "compose": r1(median([p["compose"] for p in parts])),
                                  "cable_inject_encode": r1(median([p["phone_encoder"] - p["app"] - p["compose"] for p in parts]))}
    fps = [r["browser"]["swipe_fps"] for r in good if r["browser"].get("swipe_fps")]
    if fps:
        out.update(swipe_fps_median=r1(median(fps)), swipes=len(fps))
    return out


def gains(base, arm, stages):
    took = lambda leases: [sum(p[s] for s in stages) for p in presses(leases)]
    a, b = took(base), took(arm)
    return r1(median(a) - median(b)), r1(p99(a) - p99(b))


def spread(base, arm, stages, of):
    """Where the gain lies in 95 of 100 draws of as many presses from the same ones."""
    took = lambda leases: [sum(p[s] for s in stages) for p in presses(leases)]
    a, b, rnd = took(base), took(arm), random.Random(1)
    v = sorted(of(rnd.choices(a, k=len(a))) - of(rnd.choices(b, k=len(b))) for _ in range(2000))
    return [r1(v[50]), r1(v[1949])]


def candidates(arms):
    base, out = [r for r in arms["base"] if not r["fault"]], []
    for name, leases in arms.items():
        if name == "base":
            continue
        p50, p99_ = gains(base, leases, CHANGES[name])
        t50, t99 = gains(base, leases, STAGES)
        s = summary(leases)
        out.append({"id": name, "presses": s["presses"], "kept": p50 >= 10 or p99_ >= 10, "gain_p50_ms": p50, "gain_p99_ms": p99_,
                    "gain_p50_ms_95": spread(base, leases, CHANGES[name], median), "gain_p99_ms_95": spread(base, leases, CHANGES[name], p99),
                    "gain_over": list(CHANGES[name]), "whole_press_gain_p50_ms": t50, "whole_press_gain_p99_ms": t99, **s})
    # The same code against itself says how much of a gain is chance.
    halves = {s: gains(base[::2], base[1::2], CHANGES[s]) for s in arms if s != "base"}
    return {"base": summary(base), "candidates": out, "base_against_itself_ms": {k: {"p50": a, "p99": b} for k, (a, b) in halves.items()}}


def main():
    c = candidates(load(sys.argv[1]))
    if len(sys.argv) == 2:
        for x in c["candidates"]:
            print(x["id"], "kept" if x["kept"] else "not kept", x["gain_p50_ms"], x["gain_p99_ms"], x["presses"], "presses", x["picture"], x["codec_options"])
        print("base against itself", c["base_against_itself_ms"])
        return
    final = load(sys.argv[2])
    out = {**json.load(open(sys.argv[3])), "before": summary(final["before"]), "after": summary(final["after"]),
           "candidates": c["candidates"], "candidates_base": c["base"], "base_against_itself_ms": c["base_against_itself_ms"],
           "rules": [" ".join(x.split()) for x in __doc__.split("recording:\n- ")[1].split("\n- ")]}
    text = json.dumps(out, indent=1) + "\n"
    # No address, URL, path of a home, or serial number of a phone leaves with it.
    found = re.search(r"\d+\.\d+\.\d+\.\d+|[a-z]+://|/Users/|/tmp/|\b(?=[0-9A-Z]*\d)(?=[0-9A-Z]*[A-Z])[0-9A-Z]{10,}\b|sl-[0-9a-f]{8}", text)
    if found:
        raise SystemExit(f"not written: it holds {found.group(0)!r}")
    open(sys.argv[4], "w").write(text)


if __name__ == "__main__":
    main()
