#!/usr/bin/env python3
"""Leases made up from known stage times: the split has to give those times back.

    python3 -I tests/click-to-picture/test_split.py
"""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import report
import run

T0 = 1_798_000_000_000.0  # a wall clock in ms
OFFSET = -173_000_000     # the Host's clock against this Mac's, ns
PAGE = 40.0               # the page's clock runs this far behind
COLOUR = {"red": [208, 32, 32], "green": [32, 160, 32], "blue": [32, 64, 208], "yellow": [208, 192, 32]}


def lease(stages, arm="base", presses=8, skip=()):
    """A lease whose presses each take `stages` ms; the pictures of `skip` never come."""
    host_ns = lambda ms: int(ms * 1e6) + OFFSET
    b = {"down": [], "ws": [], "feed": [], "out": [], "colours": [], "shown": [], "clock": [PAGE, PAGE],
         "renderer": "r", "swipe_fps": 60.0}
    host = [{"k": "launch", "codec_options": "i-frame-interval:int=4"}, {"k": "size", "w": 854, "h": 1920}]
    phone, ts, showing = [], 0, 0

    def picture(at_host, n, key):
        nonlocal ts
        ts += 1
        came = at_host + stages["network"]
        out = came + stages["decode"]
        pts = int(at_host * 1000)
        host.append({"k": "frame", "t": host_ns(at_host), "pts": pts})
        b["ws"].append({"t": came - PAGE, "pts": pts, "key": key, "n": n})
        b["feed"].append({"t": came - PAGE, "ts": ts, "key": key, "n": n})
        b["out"].append({"t": out - PAGE, "ts": ts})
        b["colours"].append({"ts": ts, "rgb": COLOUR[run.ORDER[showing % 4]]})
        return out + stages["draw"], pts

    seen, _ = picture(T0 - 900, 4000, True)
    b["shown"].append({"t": int(seen * 1e6), "rgb": COLOUR["red"]})
    for k in range(presses):
        at = T0 + 1450 * k
        b["down"].append(at - PAGE)
        touch = at + stages["input"]
        host.append({"k": "touch", "t": host_ns(touch), "action": 0})
        # A repeat of the old picture arrives before the changed one.
        picture(touch + 1, 60, False)
        if k in skip:
            continue
        showing += 1
        seen, pts = picture(touch + stages["phone_encoder"], 600 + k, False)
        b["shown"].append({"t": int(seen * 1e6), "rgb": COLOUR[run.ORDER[showing % 4]]})
        phone += [f"press {k} event_us {pts - 30000} seen_us {pts - 29000}", f"draw {k} at_us {pts - 20000}"]
    r = {"arm": arm, "browser": b, "host": host, "phone": phone, "path": "direct_lan", "idle_percent": [50.0, 60.0],
         "clock": [{"at": int((T0 - 2000) * 1e6), "offset_ns": OFFSET, "rtt_ns": 2_000_000},
                   {"at": int((T0 + 1450 * presses) * 1e6), "offset_ns": OFFSET, "rtt_ns": 3_000_000}]}
    r["presses"], r["missed"] = run.split(r)
    return r


FAST = {"input": 4.0, "phone_encoder": 45.0, "network": 6.0, "decode": 5.0, "draw": 13.0}


class Split(unittest.TestCase):
    def test_every_stage_comes_back(self):
        r = lease(FAST)
        self.assertEqual((len(r["presses"]), r["missed"]), (8, []))
        for p in r["presses"]:
            for s in run.STAGES:
                self.assertAlmostEqual(p[s], FAST[s], delta=0.01, msg=s)
            self.assertAlmostEqual(p["total"], sum(FAST.values()), delta=0.01)
            self.assertAlmostEqual(p["app"], 10, delta=0.01)
            self.assertAlmostEqual(p["compose"], 20, delta=0.01)

    def test_a_press_without_a_picture_is_missed_not_given_the_next_ones(self):
        r = lease(FAST, skip=(3,))
        self.assertEqual([m["n"] for m in r["missed"]], [3])
        self.assertEqual(len(r["presses"]), 7)
        self.assertLess(max(p["total"] for p in r["presses"]), 80)


class Report(unittest.TestCase):
    def verdict(self, name, **stages):
        arms = {"base": [lease(FAST), lease(FAST)], name: [lease({**FAST, **stages}, name)]}
        return report.candidates(arms)["candidates"][0]

    def test_a_gain_of_ten_stays_and_less_does_not(self):
        self.assertTrue(self.verdict("low-latency", phone_encoder=35.0)["kept"])
        self.assertFalse(self.verdict("low-latency", phone_encoder=35.2)["kept"])
        self.assertTrue(self.verdict("worker-canvas", decode=2.0, draw=6.0)["kept"])

    def test_noise_in_a_stage_the_candidate_cannot_change_is_no_gain(self):
        v = self.verdict("operating-rate", network=1.0, draw=2.0)
        self.assertFalse(v["kept"])
        self.assertEqual((v["gain_p50_ms"], v["whole_press_gain_p50_ms"]), (0.0, 16.0))

    def test_percentiles(self):
        self.assertEqual(report.median([4, 1, 3, 2]), 2.5)
        self.assertEqual(report.p99(list(range(1, 101))), 99)

    def test_missed_and_broken_are_told(self):
        s = report.summary([lease(FAST, skip=(2,)), {"presses": [], "missed": [], "error": "no picture"}])
        self.assertEqual((s["missed"], s["leases"], s["leases_broken"]), (1, 1, ["no picture"]))


if __name__ == "__main__":
    unittest.main()
