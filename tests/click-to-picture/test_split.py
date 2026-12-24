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
OFFSET = 900_000_000_000_000 - int(T0 * 1e6)  # the Host's monotonic clock against this Mac's, ns
PAGE = 40.0               # the page's clock runs this far behind
COLOUR = {"red": [208, 32, 32], "green": [32, 160, 32], "blue": [32, 64, 208], "yellow": [208, 192, 32]}


def lease(stages, arm="base", presses=8, skip=(), late_ms=0):
    """A lease whose presses each take `stages` ms; the pictures of `skip` never
    come, and every other one leaves the phone `late_ms` after its capture."""
    host_ns = lambda ms: int(ms * 1000) * 1000 + OFFSET
    b = {"down": [], "ws": [], "feed": [], "out": [], "colours": [], "shown": [], "clock": [PAGE, PAGE],
         "renderer": "r", "swipe_fps": 60.0}
    host = [{"k": "launch", "codec_options": "i-frame-interval:int=4"}, {"k": "size", "w": 854, "h": 1920}]
    phone, pictures = [], [(T0 - 900, T0 - 900, 4000, True)]  # at the Host, captured, bytes, changed
    for k in range(presses):
        at = T0 + 1450 * k
        b["down"].append(at - PAGE)
        touch = at + stages["input"]
        host.append({"k": "touch", "t": host_ns(touch), "action": 0})
        pictures.append((touch + 1, touch + 1, 60, False))  # the phone repeats the old picture
        captured = touch + stages["phone_encoder"]
        us = int(captured * 1000)
        phone += [f"press {k} event_us {us - 30000} seen_us {us - 29000}", f"draw {k} at_us {us - 20000}"]
        if k not in skip:
            pictures.append((captured + late_ms, captured, 600 + k, True))
    # The swipe at the end is one more touch, and one more press to the app.
    end = T0 + 1450 * presses
    host.append({"k": "touch", "t": host_ns(end), "action": 0})
    phone += [f"press {presses} event_us {int(end * 1000)} seen_us {int(end * 1000)}"]
    changes = -1
    for ts, (at_host, captured, n, changed) in enumerate(sorted(pictures), 1):
        changes += changed
        colour, key, pts = COLOUR[run.ORDER[changes % 4]], ts == 1, int(captured * 1000)
        came = at_host + stages["network"]
        out = came + stages["decode"]
        host.append({"k": "frame", "t": host_ns(at_host), "pts": pts})
        b["ws"].append({"t": came - PAGE, "pts": pts, "key": key, "n": n})
        b["feed"].append({"t": came - PAGE, "ts": ts, "key": key, "n": n})
        b["out"].append({"t": out - PAGE, "ts": ts})
        b["colours"].append({"ts": ts, "rgb": colour})
        if changed:
            b["shown"].append({"t": int((out + stages["draw"]) * 1e6), "rgb": colour})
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

    def test_a_picture_later_than_the_next_press_is_not_that_presss(self):
        r = lease(FAST, late_ms=1500)
        self.assertEqual((r["presses"], len(r["missed"])), ([], 8))

    def test_without_the_phones_log_a_press_after_a_missed_one_is_missed_too(self):
        r = lease(FAST, skip=(3,))
        r["phone"] = []
        presses, missed = run.split(r)
        self.assertEqual(sorted(m["n"] for m in missed), [3, 4])
        self.assertEqual(len(presses), 6)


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
