#!/usr/bin/env python3
"""Leases made up from known stage times: the split has to give those times back.

    python3 -I tests/click-to-picture/test_split.py
"""
import json
import os
import struct
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import adb_tap
import report
import run

T0 = 1_798_000_000_000.0  # a wall clock in ms
OFFSET = 900_000_000_000_000 - int(T0 * 1e6)  # the Host's monotonic clock against this Mac's, ns
PAGE = 40.0               # the page's clock runs this far behind
COLOUR = {"red": [208, 32, 32], "green": [32, 160, 32], "blue": [32, 64, 208], "yellow": [208, 192, 32]}


OPTION = {"low-latency": ",low-latency:int=1", "operating-rate": ",operating-rate:int=120"}


def lease(stages, arm="base", presses=8, skip=(), late_ms=0):
    """A lease whose presses each take `stages` ms; the pictures of `skip` never
    come, and every other one leaves the phone `late_ms` after its capture."""
    host_ns = lambda ms: int(ms * 1000) * 1000 + OFFSET
    b = {"down": [], "ws": [], "feed": [], "out": [], "colours": [], "shown": [], "clock": [PAGE, PAGE],
         "renderer": "worker-canvas" if arm == "worker-canvas" else "insertable-stream-video",
         "swipe_fps": 60.0, "press_ms": 1400, "asked": presses, "errors": []}
    host = [{"k": "launch", "codec_options": "i-frame-interval:int=4" + OPTION.get(arm, "")}, {"k": "size", "w": 854, "h": 1920}]
    phone, pictures, last = [], [(T0 - 900, T0 - 900, 4000, True, 0)], 0  # at the Host, captured, bytes, changed, the app's presses
    for k in range(presses):
        at = T0 + 1450 * k
        b["down"].append(at - PAGE)
        touch = at + stages["input"]
        host.append({"k": "touch", "t": host_ns(touch), "action": 0})
        pictures.append((touch + 1, touch + 1, 60, False, last))  # the phone repeats the old picture
        captured = touch + stages["phone_encoder"]
        us = int(captured * 1000)
        phone += [f"press {k + 1} event_us {us - 30000} seen_us {us - 29000}", f"draw {k + 1} at_us {us - 20000}"]
        if k not in skip:
            last = k + 1
            pictures.append((captured + late_ms, captured, 600 + k, True, last))
    # The swipe at the end is one more touch, and one more press to the app.
    end = T0 + 1450 * presses
    host.append({"k": "touch", "t": host_ns(end), "action": 0})
    phone += [f"press {presses + 1} event_us {int(end * 1000)} seen_us {int(end * 1000)}"]
    for ts, (at_host, captured, n, changed, state) in enumerate(sorted(pictures), 1):
        colour, pts = COLOUR[run.ORDER[state % 4]], int(captured * 1000)
        came = at_host + stages["network"]
        out = came + stages["decode"]
        host.append({"k": "frame", "t": host_ns(at_host), "pts": pts})
        b["ws"].append({"t": came - PAGE, "pts": pts, "n": n, "id": f"picture {ts}"})
        b["feed"].append({"t": came - PAGE, "ts": ts, "id": f"picture {ts}"})
        b["out"].append({"t": out - PAGE, "ts": ts})
        b["colours"].append({"ts": ts, "rgb": colour})
        if changed:
            b["shown"].append({"t": int((out + stages["draw"]) * 1e6), "rgb": colour})
    r = {"arm": arm, "browser": b, "host": host, "phone": phone, "path": "direct_lan", "lent": True, "browser_stays": True,
         "transport": ["transport_id:5"] * 2, "idle_percent": [50.0, 60.0],
         "clock": [{"at": int((T0 - 2000) * 1e6), "offset_ns": OFFSET, "rtt_ns": 2_000_000},
                   {"at": int((T0 + 1450 * presses) * 1e6), "offset_ns": OFFSET + 90_000, "rtt_ns": 3_000_000}]}
    r["presses"], r["missed"] = run.split(r)
    r["fault"], r["quiet"] = run.fault(r), True
    return r


FAST = {"input": 4.0, "phone_encoder": 45.0, "network": 6.0, "decode": 5.0, "draw": 13.0}


class Split(unittest.TestCase):
    def test_every_stage_comes_back(self):
        r = lease(FAST)
        self.assertEqual((len(r["presses"]), r["missed"]), (8, []))
        for p in r["presses"]:
            for s in run.STAGES:
                self.assertAlmostEqual(p[s], FAST[s], delta=0.1, msg=s)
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
        r = lease(FAST)
        r["phone"] = []
        b = r["browser"]
        # The display and the decoder never show the fourth change.
        gone = b["shown"].pop(4)
        b["colours"] = [c for c in b["colours"] if c["rgb"] != gone["rgb"] or c["ts"] > 12]
        for x in b["colours"] + b["shown"]:
            if x.get("ts", 0) > 10 or x.get("t", 0) > gone["t"]:
                x["rgb"] = COLOUR[run.ORDER[run.ORDER.index(run.colour(x["rgb"])) - 1]]
        self.assertIn(3, [m["n"] for m in run.split(r)[1]])
        self.assertIn(4, [m["n"] for m in run.split(r)[1]])

    def test_a_missed_picture_does_not_take_the_next_press_with_it(self):
        r = lease(FAST, skip=(3,))
        self.assertEqual([p["n"] for p in run.split_page(r["browser"], [run.ORDER[(k + 1) % 4] for k in range(8)])[0]], [0, 1, 2, 4, 5, 6, 7])

    def test_a_record_that_the_page_drops_lends_its_time_to_nobody(self):
        r = lease(FAST)
        ws = r["browser"]["ws"]
        changed = next(i for i, w in enumerate(ws) if w["n"] == 600)
        # One of the same length came 15 ms before. With another id it is told
        # apart; with the same it cannot be, and the press does not count.
        for same, want in ((False, (8, [])), (True, (7, [0]))):
            twin = {**ws[changed], "t": ws[changed]["t"] - 15, "pts": 1, "id": ws[changed]["id"] if same else "dropped"}
            r["browser"]["ws"] = ws[:changed] + [twin] + ws[changed:]
            rows, missed = run.split(r)
            self.assertEqual((len(rows), [m["n"] for m in missed]), want)
            self.assertTrue(all(abs(p["decode"] - 5) < 0.1 for p in rows))

    def test_a_press_that_the_page_never_saw_is_missed(self):
        r = lease(FAST)
        r["browser"]["asked"] = 10
        self.assertEqual([m["n"] for m in run.split(r)[1]], [8, 9])


    def test_a_late_touch_is_not_the_next_presss(self):
        r = lease(FAST)
        b, touches = r["browser"], [h for h in r["host"] if h["k"] == "touch"]
        # The first touch comes 2 ms before the second press, with its picture right after.
        late = int((b["down"][1] - b["down"][0] - 2 - FAST["input"]) * 1e6)
        touches[0]["t"] += late
        rows, missed = run.split(r)
        self.assertEqual(([m["n"] for m in missed], len(rows)), ([0, 1], 6))
        # It is none the more the second press's when that one's touch is lost.
        r["host"].remove(touches[1])
        r["phone"] = [l for l in r["phone"] if l.split()[1] != "2"]
        self.assertEqual(sorted(m["n"] for m in run.split(r)[1])[:2], [0, 1])


class Private(unittest.TestCase):
    def test_a_log_does_not_go_into_a_repository(self):
        import subprocess
        with tempfile.TemporaryDirectory() as d:
            os.mkdir(f"{d}/repo")
            subprocess.run(["git", "init", "-q", f"{d}/repo"], check=True)
            os.symlink(f"{d}/repo/raw", f"{d}/link")
            os.symlink(f"{d}/repo", f"{d}/dir")
            for path in "repo/raw", "repo/new/raw", "link", "dir/raw":
                self.assertRaises(SystemExit, run.private, f"{d}/{path}")
            run.private(f"{d}/raw")


class Tap(unittest.TestCase):
    def test_touches_are_read_however_they_arrive(self):
        down, up = (b"\x02" + bytes([a]) + bytes(30) for a in (0, 1))
        stream = b"\x11" + down + b"\x01" + struct.pack(">I", 2) + b"\x02\x02" + b"\x03" + bytes(20) + up + b"\x04\x00" + b"\x00" + bytes(13) + down
        for size in (1, 7, 33, len(stream)):
            seen, t = [], adb_tap.Touches()
            adb_tap.note = lambda **what: seen.append((what["k"], what.get("action")))
            for i in range(0, len(stream), size):
                t.feed(stream[i:i + size], 0)
            self.assertEqual(seen, [("touch", 0), ("touch", 1), ("touch", 0)], size)

    def test_a_message_it_does_not_know_makes_the_lease_not_count(self):
        seen, t = [], adb_tap.Touches()
        adb_tap.note = lambda **what: seen.append(what)
        t.feed(b"\x63" + bytes(40), 0)
        r = lease(FAST)
        r["host"] += seen
        self.assertEqual(run.fault(r), "log_incomplete")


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

    def test_losing_the_slowest_presses_is_no_gain(self):
        base = [lease(FAST, presses=60), lease(FAST, presses=60)]
        slow = [lease(FAST, "low-latency", presses=60), lease(FAST, "low-latency", presses=60, skip=(10, 11))]
        for r, k in zip(base, (5, 6)):  # two slow presses that base does show
            r["presses"][k] = {**r["presses"][k], "phone_encoder": 900.0}
        v = report.candidates({"base": base, "low-latency": slow})["candidates"][0]
        self.assertFalse(v["kept"])
        self.assertLess(v["gain_p99_ms"], 0)
        # Nor is it one that base lost presses.
        v = report.candidates({"base": slow, "low-latency": [lease(FAST, "low-latency", presses=60)]})["candidates"][0]
        self.assertEqual((v["kept"], v["gain_p99_ms"]), (False, 0))

    def test_a_candidate_that_breaks_leases_is_not_decided_by_the_rest(self):
        fast = lease({**FAST, "phone_encoder": 20.0}, "low-latency")
        for change, stops in (dict(browser={"error": "no picture within 30 s"}), True), (dict(browser_stays=False), False):
            bad = lease(FAST, "low-latency")
            bad.update(change)
            bad["fault"] = run.fault(bad)
            arms = {"base": [lease(FAST)], "low-latency": [fast, bad]}
            if stops:
                self.assertRaises(SystemExit, report.candidates, arms)
            else:
                self.assertTrue(report.candidates(arms)["candidates"][0]["kept"])

    def test_just_under_ten_is_not_ten(self):
        self.assertFalse(self.verdict("low-latency", phone_encoder=35.02)["kept"])

    def test_a_swipe_that_drew_nothing_counts(self):
        a, b = lease(FAST), lease(FAST)
        a["browser"]["swipe_fps"], b["browser"]["swipe_fps"] = 0, 30
        s = report.summary([a, b])
        self.assertEqual((s["swipe_fps_median"], s["swipes"]), (15, 2))

    NOTE = {"device": "Pixel 9", "android": 17, "browser": "Chrome 159", "display_hz_browser": 60, "commit": "a" * 40,
            "recordings_set_aside": [{"reason": "usb_dropped", "leases": 2}]}

    def write(self, notes=(), presses=60, change=lambda arms: None):
        """What report.py writes, or None when it refuses."""
        c = {a: [lease(FAST, a, presses=presses) for _ in range(2)] for a in ("base", *report.CHANGES)}
        f = {a: [lease(FAST, a, presses=presses) for _ in range(2)] for a in ("before", "after")}
        change({**c, **f})
        with tempfile.TemporaryDirectory() as d:
            for name, arms in ("c", c), ("f", f):
                with open(f"{d}/{name}", "w") as out:
                    out.writelines(json.dumps(r) + "\n" for a in arms for r in arms[a])
            with open(f"{d}/n", "w") as out:
                json.dump({**self.NOTE, **dict(notes)}, out)
            sys.argv = ["report.py", f"{d}/c", f"{d}/f", f"{d}/n", f"{d}/out"]
            try:
                report.main()
            except SystemExit:
                self.assertFalse(os.path.exists(f"{d}/out"))
                return None
            with open(f"{d}/out") as out:
                return json.load(out)

    def test_the_file_holds_only_what_it_may(self):
        self.assertEqual(self.write()["device"], "Pixel 9")
        for note in {"device": "49271ABCDE00061"}, {"browser": "at fe80::1"}, {"commit": "broker.example"}, {"more": "x"}, \
                {"recordings_set_aside": [{"reason": "at 10.1.2.3", "leases": 1}]}:
            self.assertIsNone(self.write(note), note)
        self.assertIsNone(self.write(change=lambda a: a["after"][0]["browser"].update(renderer="abcdef0123")))

    def test_the_file_needs_every_arm_as_named_and_enough_presses(self):
        self.assertIsNone(self.write(presses=40))
        self.assertIsNone(self.write(change=lambda a: a["low-latency"][0]["host"][0].update(codec_options="i-frame-interval:int=4")))
        self.assertIsNone(self.write(change=lambda a: a["after"][1]["browser"].pop("swipe_fps")))
        for arm, options in ("low-latency", "low-latency:int=0"), ("after", "operating-rate:int=120"):
            self.assertIsNone(self.write(change=lambda a: [r["host"][0].update(codec_options="i-frame-interval:int=4," + options) for r in a[arm]]))

    def test_no_verdict_on_a_few_presses(self):
        with tempfile.TemporaryDirectory() as d:
            with open(f"{d}/c", "w") as out:
                out.writelines(json.dumps(lease(FAST, a)) + "\n" for a in ("base", *report.CHANGES))
            sys.argv = ["report.py", f"{d}/c"]
            self.assertRaises(SystemExit, report.main)

    def test_percentiles(self):
        self.assertEqual(report.median([4, 1, 3, 2]), 2.5)
        self.assertEqual(report.p99(list(range(1, 101))), 99)

    def test_missed_presses_and_leases_left_out_are_told(self):
        s = report.summary([lease(FAST, skip=(2,)), {"presses": [], "missed": [], "fault": "browser_failed", "quiet": True}])
        self.assertEqual((s["missed"], s["leases"], s["leases_left_out"]), (1, 1, ["browser_failed"]))

    def test_a_lease_is_judged_by_how_it_went(self):
        self.assertIsNone(lease({**FAST, "phone_encoder": 900.0})["fault"])
        for want, change in {
            "phone_left": lambda r: r.update(transport=["transport_id:5", "transport_id:13"]),
            "not_lent": lambda r: (r.pop("browser"), r.update(lent=False, error="refused by 10.0.0.1")),
            "browser_lost": lambda r: r.update(browser={"error": "x"}, browser_stays=False),
            "browser_failed": lambda r: r["browser"].update(error="after the swipe"),
            "page_error": lambda r: r["browser"].update(errors=["x"]),
            "capture_changed": lambda r: r["host"].append({"k": "size", "w": 456, "h": 1024}),
            "clock_moved": lambda r: r["clock"][1].update(offset_ns=OFFSET + 18_000_000),
        }.items():
            r = lease(FAST)
            change(r)
            self.assertEqual(run.fault(r), want)


if __name__ == "__main__":
    unittest.main()
