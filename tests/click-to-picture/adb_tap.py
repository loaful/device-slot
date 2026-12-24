#!/usr/bin/env python3
"""Stands between a device-slot Host and its adb server and writes down when things pass.

    adb_tap.py LISTEN_PORT ADB_PORT LOG [EXTRA_CODEC_OPTIONS]

Start the Host with DEVICE_SLOT_ADB_PORT=LISTEN_PORT; the Host itself is an
unchanged build. The log has one JSON object per line, times in nanoseconds of
this Mac's clock:

    {"k":"launch","t":..,"codec_options":".."}   a scrcpy-server is started
    {"k":"touch","t":..,"action":0}              a touch leaves the Host for the phone (0 down, 1 up, 2 move)
    {"k":"size","t":..,"w":..,"h":..}            the server says its picture's size
    {"k":"frame","t0":..,"t":..,"pts":..,"key":..,"n":..}  the first and last byte of a picture reach the Host

EXTRA_CODEC_OPTIONS, such as "low-latency:int=1", is added to the encoder
options of the direct tier, so an option can be measured before device-slot
knows it. The bytes are otherwise passed on as they are.
"""
import json
import socket
import struct
import sys
import threading
import time

OPTIONS = b"video_codec_options=i-frame-interval:int=4"  # the direct tier's
LISTEN = ADB = LOG = None
EXTRA = b""
lock = threading.Lock()


def note(**what):
    with lock:
        LOG.write(json.dumps(what, separators=(",", ":")) + "\n")


def rewrite(service):
    """The service as it goes to adb, with the extra options in a direct tier's launch."""
    at = service.find(OPTIONS)
    if at < 0:
        return service
    end = at + len(OPTIONS)
    if EXTRA:
        service = service[:end] + b"," + EXTRA + service[end:]
        end += 1 + len(EXTRA)
    if b"max_size=1920" in service:
        note(k="launch", t=time.monotonic_ns(), codec_options=service[at + len(b"video_codec_options="):end].decode())
    return service


class Frames:
    """Reads scrcpy's video socket: a zero byte, 64 bytes of name, 4 of codec, then packets."""

    def __init__(self):
        self.buf, self.skip, self.first = bytearray(), 69, 0

    def feed(self, data, now):
        if not self.buf:
            self.first = now
        self.buf += data
        if self.skip:
            n = min(self.skip, len(self.buf))
            del self.buf[:n]
            self.skip -= n
        while not self.skip and len(self.buf) >= 12:
            pts, size = struct.unpack(">QI", self.buf[:12])
            if pts >> 63:
                w, h = struct.unpack(">II", self.buf[4:12])
                note(k="size", t=now, w=w, h=h)
                size = 0
            elif len(self.buf) < 12 + size:
                return
            elif not pts >> 62 & 1:
                note(k="frame", t0=self.first, t=now, pts=pts & (1 << 61) - 1, key=pts >> 61 & 1, n=size)
            del self.buf[:12 + size]
            self.first = now


class Touches:
    """Reads what goes into scrcpy's control socket, message by message."""

    # The lengths of the messages that device-slot sends (internal/screen/scrcpy_proto.go).
    LENGTH = {0: 14, 2: 32, 3: 21, 4: 2, 17: 1}

    def __init__(self):
        self.buf, self.lost = bytearray(), False

    def feed(self, data, now):
        if self.lost:
            return
        self.buf += data
        while self.buf:
            kind = self.buf[0]
            if kind == 1:  # text
                if len(self.buf) < 5:
                    return
                n = 5 + struct.unpack(">I", self.buf[1:5])[0]
            else:
                n = self.LENGTH.get(kind)
            if n is None:
                self.lost = True
                note(k="lost", t=now, kind=kind)
                return
            if len(self.buf) < n:
                return
            if kind == 2:
                note(k="touch", t=now, action=self.buf[1])
            del self.buf[:n]


def down(up, client, state):
    frames = None
    try:
        while data := up.recv(1 << 18):
            now = time.monotonic_ns()
            client.sendall(data)
            if state["scrcpy"]:
                # What is left of adb's own answer is not the server's.
                if state["okay"]:
                    n = min(state["okay"], len(data))
                    state["okay"] -= n
                    data = data[n:]
                if data and frames is None and data[0] == 0:
                    frames = Frames()
                if frames and data:
                    frames.feed(data, now)
    except OSError:
        pass
    finally:
        for s in (up, client):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass


def serve(client):
    up = socket.create_connection(("127.0.0.1", ADB))
    for s in (client, up):
        s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    state = {"scrcpy": False, "okay": 0}
    threading.Thread(target=down, args=(up, client, state), daemon=True).start()
    buf, raw, touches = bytearray(), False, Touches()
    try:
        while data := client.recv(1 << 16):
            now = time.monotonic_ns()
            if raw:
                up.sendall(data)
                if state["scrcpy"]:
                    touches.feed(data, now)
                continue
            buf += data
            while not raw and len(buf) >= 4:
                n = int(buf[:4], 16)
                if len(buf) < 4 + n:
                    break
                service = bytes(buf[4:4 + n])
                del buf[:4 + n]
                if not service.startswith(b"host"):
                    raw = True
                    service = rewrite(service)
                    if service.startswith(b"localabstract:scrcpy_"):
                        state["okay"], state["scrcpy"] = 4, True
                up.sendall(b"%04x" % len(service) + service)
            if raw and buf:
                up.sendall(buf)
                if state["scrcpy"]:
                    touches.feed(buf, now)
    except OSError:
        pass
    finally:
        try:
            up.shutdown(socket.SHUT_WR)
        except OSError:
            pass


def main():
    global LISTEN, ADB, LOG, EXTRA
    LISTEN, ADB, LOG = int(sys.argv[1]), int(sys.argv[2]), open(sys.argv[3], "a", buffering=1)
    EXTRA = sys.argv[4].encode() if len(sys.argv) > 4 else b""
    sock = socket.socket()
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.bind(("127.0.0.1", LISTEN))
    sock.listen(64)
    print("listening", flush=True)
    while True:
        conn, _ = sock.accept()
        threading.Thread(target=serve, args=(conn,), daemon=True).start()


if __name__ == "__main__":
    main()
