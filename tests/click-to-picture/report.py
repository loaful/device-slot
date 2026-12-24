#!/usr/bin/env python3
"""Turns the leases of run.py into docs/evidence/click-to-picture.json.

    report.py CANDIDATES.jsonl FINAL.jsonl NOTES.json OUT.json
    report.py CANDIDATES.jsonl          prints the verdicts only

CANDIDATES has the arms `base` and one per candidate; FINAL has `before` and
`after`. NOTES.json holds the few facts that `NOTES` below allows.
"""
import json
import math
import random
import re
import sys

RULES = [
    "The rules were fixed, in tests/click-to-picture, before the recording.",
    "A lease counts as a whole or not at all: it ran one capture of one size on the direct path, with no error in the page, a "
    "whole log, and clocks that agree within 3 ms. It is never left out for its times. leases_left_out has the others, and "
    "another lease takes the place of each.",
    "A candidate that is to stay, or the after, must not have lost more leases to an error in the page or a changed capture "
    "than what it is compared with, nor to a page that never came or a browser that failed, unless its process was seen to end. Otherwise nothing is written.",
    "Every press that the driver made in a lease that counts is counted. One whose picture did not come before the next press, "
    "or cannot be told from another, is in missed. In total_ms_p50 and total_ms_p99 it takes 10 s, which is longer than any press that did show.",
    "A median is the mean of the two middle values, and the 99th percentile is the value at rank ceil(0.99 n).",
    "A candidate's gain is taken over the stages that it can change: phone_encoder for an encoder option, decode + draw for the "
    "page. The other stages are the same code in both arms, so their noise is not its gain. whole_press_gain stands beside it.",
    "A gain is taken twice, with the missed presses at 10 s and without them, and the smaller one holds.",
    "A candidate stays for a gain of 10 ms at the median or at the 99th percentile.",
    "gain_..._95 is where the gain lies in 95 of 100 draws of as many presses from the same ones.",
    "decode ends when the first picture with the new colour leaves the decoder, and draw when the display shows that colour. If "
    "the page shows a later picture instead, the wait for it is in draw.",
    "before is the released code. Hooks at the page's edges and a recorder in front of the Host's adb server time it.",
]
STAGES = ("input", "phone_encoder", "network", "decode", "draw")
CHANGES = {"worker-canvas": ("decode", "draw"), "low-latency": ("phone_encoder",), "operating-rate": ("phone_encoder",)}
BLAME = ("page_error", "capture_changed", "browser_failed", "no_page")  # what a candidate itself can cause
OPTIONS = {"low-latency": "low-latency:int=1", "operating-rate": "operating-rate:int=120"}
LEAST = 100
MISSED_MS = 10_000
OPTION = r"[a-z-]+:int=\d{1,5}"
# Every string that the file may hold. Anything else stops the writing.
CLOSED = [re.compile(p) for p in (
    r"\d{3,4}x\d{3,4}", rf"{OPTION}(,{OPTION})*", "insertable-stream-video|bitmap-canvas|worker-canvas", "direct_lan",
    "phone_left|not_lent|no_page|browser_lost|browser_failed|page_error|capture_changed|log_incomplete|clock_moved|not_direct", "|".join(STAGES), "|".join(CHANGES),
)]
NOTES = {
    "device": lambda v: v == "Pixel 9", "android": lambda v: v in range(10, 30), "browser": lambda v: re.fullmatch(r"Chrome \d{3}", v),
    "display_hz_browser": lambda v: v in (60, 120), "commit": lambda v: re.fullmatch("[0-9a-f]{40}", v),
    "recordings_set_aside": lambda v: all(
        set(x) == {"reason", "leases"} and type(x["leases"]) is int
        and x["reason"] in ("recorder_ended_before_the_cleanup", "browser_lost_and_clock_jump", "fault_in_the_split", "usb_dropped") for x in v),
}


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
    with open(path) as f:
        for line in f:
            r = json.loads(line)
            arms.setdefault(r["arm"], []).append(r)
    return arms


def counted(leases):
    return [r for r in leases if not r["fault"]]


def took(leases, stages, missed=True):
    """What `stages` took together at every press, a missed one longer than any."""
    out = []
    for r in counted(leases):
        out += [sum(p[s] for s in stages) for p in r["presses"]]
        if any(p["total"] >= MISSED_MS for p in r["presses"]):
            raise SystemExit("undecided: a press took as long as a missed one")
        out += [MISSED_MS] * len(r["missed"]) if missed else []
    return out


def summary(leases):
    good = counted(leases)
    ps = [p for r in good for p in r["presses"]]
    total = took(leases, ("total",))
    out = {
        "presses": len(ps), "missed": sum(len(r["missed"]) for r in good), "leases": len(good),
        "leases_left_out": [r["fault"] for r in leases if r["fault"]],
        "total_ms_p50": r1(median(total)), "total_ms_p99": r1(p99(total)),
        "stages_ms_median": {s: r1(median([p[s] for p in ps])) for s in STAGES},
        "stages_ms_p99": {s: r1(p99([p[s] for p in ps])) for s in STAGES},
        "picture": sorted({f"{h['w']}x{h['h']}" for r in good for h in r["host"] if h["k"] == "size"}),
        "codec_options": sorted({h["codec_options"] for r in good for h in r["host"] if h["k"] == "launch"}),
        "renderer": sorted({r["browser"]["renderer"] for r in good}), "paths": sorted({r["path"] for r in good}),
        "picture_bytes_median": round(median([p["bytes"] for p in ps])),
        "clock_error_ms_max": r1(max(c["rtt_ns"] for r in good for c in r["clock"]) / 2e6),
        "leases_on_a_busy_mac": sum(not r["quiet"] for r in good),
        "idle_percent_browser_mac": [r1(r["idle_percent"][0]) for r in good],
        "idle_percent_host_mac": [r1(r["idle_percent"][1]) for r in good],
    }
    parts = [p for p in ps if "app" in p]
    if parts:
        # app: from the event to the app's drawing. compose: to the picture the
        # encoder is given. The rest of phone_encoder is the cable, twice, the
        # injection of the event, and the encoder.
        out["phone_ms_median"] = {"app": r1(median([p["app"] for p in parts])), "compose": r1(median([p["compose"] for p in parts])),
                                  "cable_inject_encode": r1(median([p["phone_encoder"] - p["app"] - p["compose"] for p in parts]))}
    fps = [r["browser"]["swipe_fps"] for r in good if r["browser"].get("swipe_fps") is not None]
    if fps:
        out.update(swipe_fps_median=r1(median(fps)), swipes=len(fps))
    return out


def gain(base, arm, stages, of):
    """The smaller of the gains with and without the missed presses, in the precision that the file and the verdict use."""
    return round(min(of(took(base, stages, m)) - of(took(arm, stages, m)) for m in (True, False)), 3)


def spread(base, arm, stages, of):
    a, b, rnd = took(base, stages), took(arm, stages), random.Random(1)
    v = sorted(of(rnd.choices(a, k=len(a))) - of(rnd.choices(b, k=len(b))) for _ in range(2000))
    return [r1(v[50]), r1(v[1949])]


def blamed(leases):
    return sum(r["fault"] in BLAME for r in leases)


def candidates(arms):
    base, out = arms["base"], []
    for name, leases in arms.items():
        if name == "base":
            continue
        of, s = CHANGES[name], summary(leases)
        p50, p99_ = gain(base, leases, of, median), gain(base, leases, of, p99)
        kept = p50 >= 10 or p99_ >= 10
        if kept and blamed(leases) > blamed(base):
            raise SystemExit(f"undecided: {name} gains, but lost more leases than base to what it may cause itself")
        out.append({"id": name, "presses": s["presses"], "kept": kept, "gain_p50_ms": p50, "gain_p99_ms": p99_,
                    "gain_p50_ms_95": spread(base, leases, of, median), "gain_p99_ms_95": spread(base, leases, of, p99),
                    "gain_over": list(of), "whole_press_gain_p50_ms": gain(base, leases, ("total",), median),
                    "whole_press_gain_p99_ms": gain(base, leases, ("total",), p99), **s})
    # The same code against itself says how much of a gain is chance.
    good = counted(base)
    alone = {n: {"p50": gain(good[::2], good[1::2], CHANGES[n], median), "p99": gain(good[::2], good[1::2], CHANGES[n], p99)}
             for n in arms if n != "base" and len(good) > 1}
    return {"base": summary(base), "candidates": out, "base_against_itself_ms": alone}


def check(name, s, changes=()):
    """Stops when an arm is not what its name says, or has too little. `changes`: the candidates in it."""
    if s["presses"] < LEAST:
        raise SystemExit(f"undecided: {name} has {s['presses']} presses")
    options = ",".join(["i-frame-interval:int=4"] + [OPTIONS[c] for c in OPTIONS if c in changes])
    renderer = "worker-canvas" if "worker-canvas" in changes else "insertable-stream-video"
    if (s["codec_options"], s["renderer"], s["picture"], s["paths"]) != ([options], [renderer], ["854x1920"], ["direct_lan"]):
        raise SystemExit(f"undecided: {name} ran as {s['codec_options']} {s['renderer']} {s['picture']} {s['paths']}")


KEYS = set("""
before after candidates candidates_base base_against_itself_ms p50 p99 id kept gain_p50_ms gain_p99_ms gain_p50_ms_95 gain_p99_ms_95 gain_over
whole_press_gain_p50_ms whole_press_gain_p99_ms presses missed leases leases_left_out total_ms_p50 total_ms_p99 stages_ms_median stages_ms_p99
picture codec_options renderer paths picture_bytes_median clock_error_ms_max leases_on_a_busy_mac idle_percent_browser_mac idle_percent_host_mac
phone_ms_median app compose cable_inject_encode swipe_fps_median swipes
""".split()) | set(STAGES) | set(CHANGES)


def closed(value):
    """Stops at a key or a text that the file may not hold. It does not repeat it."""
    if isinstance(value, dict):
        if not KEYS.issuperset(value):
            raise SystemExit("not written: a key that the file may not hold")
        value = list(value.values())
    if isinstance(value, list):
        for v in value:
            closed(v)
    elif not isinstance(value, (bool, int, float)) and not (isinstance(value, str) and any(p.fullmatch(value) for p in CLOSED)):
        raise SystemExit("not written: a text that the file may not hold")


def main():
    arms = load(sys.argv[1])
    if set(arms) != {"base", *CHANGES}:
        raise SystemExit(f"undecided: the arms are {sorted(arms)}")
    for name, leases in arms.items():
        check(name, summary(leases), [name])
    c = candidates(arms)
    if len(sys.argv) == 2:
        for x in c["candidates"]:
            print(x["id"], "kept" if x["kept"] else "not kept", x["gain_p50_ms"], x["gain_p50_ms_95"], x["gain_p99_ms"], x["gain_p99_ms_95"],
                  x["presses"], "presses", x["missed"], "missed", x["leases_left_out"])
        print("base", c["base"]["presses"], "presses", c["base"]["missed"], "missed", c["base"]["leases_left_out"], "against itself", c["base_against_itself_ms"])
        return
    final = load(sys.argv[2])
    if blamed(final["after"]) > blamed(final["before"]):
        raise SystemExit("undecided: after lost more leases than before to what it may cause itself")
    before, after = summary(final["before"]), summary(final["after"])
    check("before", before)
    check("after", after, [x["id"] for x in c["candidates"] if x["kept"]])
    for name, s in ("before", before), ("after", after):
        if s.get("swipes") != s["leases"]:
            raise SystemExit(f"not written: {name} has {s.get('swipes')} swipes in {s['leases']} leases")
    out = {"before": before, "after": after, "candidates": c["candidates"], "candidates_base": c["base"],
           "base_against_itself_ms": c["base_against_itself_ms"]}
    closed(out)
    with open(sys.argv[3]) as f:
        notes = json.load(f)
    if set(notes) != set(NOTES) or not all(NOTES[k](v) for k, v in notes.items()):
        raise SystemExit("not written: the notes hold what they may not")
    text = json.dumps({**notes, **out, "rules": RULES}, indent=1) + "\n"
    with open(sys.argv[4], "w") as f:
        f.write(text)


if __name__ == "__main__":
    main()
