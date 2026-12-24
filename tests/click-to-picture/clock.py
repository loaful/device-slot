#!/usr/bin/env python3
"""How far another Mac's clock is from this one, from UDP echoes.

    clock.py serve PORT SECONDS      on the other Mac
    clock.py ask HOST PORT           here: {"offset_ns":..,"rtt_ns":..}

offset is the other Mac's monotonic clock, which adb_tap.py uses because the
clock of the day can jump while a lease runs, minus this Mac's clock of the
day. It is taken from the quickest of 200
echoes; it is wrong by at most half of that echo's round trip.
"""
import json
import socket
import struct
import sys
import time

s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
if sys.argv[1] == "serve":
    s.bind(("0.0.0.0", int(sys.argv[2])))
    end = time.time() + float(sys.argv[3])
    while time.time() < end:
        s.settimeout(max(0.01, end - time.time()))
        try:
            data, peer = s.recvfrom(64)
        except socket.timeout:
            break
        s.sendto(data + struct.pack(">Q", time.monotonic_ns()), peer)
else:
    best = None
    s.settimeout(0.2)
    for i in range(200):
        t0 = time.time_ns()
        s.sendto(struct.pack(">I", i), (sys.argv[2], int(sys.argv[3])))
        try:
            data, _ = s.recvfrom(64)
        except socket.timeout:
            continue
        t1 = time.time_ns()
        n, there = struct.unpack(">IQ", data)
        if n == i and (best is None or t1 - t0 < best[0]):
            best = (t1 - t0, there - (t0 + t1) // 2)
        time.sleep(0.005)
    print(json.dumps({"offset_ns": best[1], "rtt_ns": best[0]} if best else {"error": "no answer"}))
