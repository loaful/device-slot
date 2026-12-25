#!/usr/bin/env python3
"""Stands in for adb where no adb program may run: it asks the server that is
there over its socket, so it can neither start one nor end one of another version.

    adb-socket.py [-P PORT] devices -l
    adb-socket.py [-P PORT] -s SERIAL shell COMMAND
"""
import socket
import sys


def exact(s, n):
    got = b""
    while len(got) < n:
        part = s.recv(n - len(got))
        if not part:
            sys.exit("adb-socket: the server hung up")
        got += part
    return got


def ask(s, request):
    s.sendall(b"%04x" % len(request) + request)
    if exact(s, 4) != b"OKAY":
        sys.exit("adb-socket: refused: " + exact(s, int(exact(s, 4), 16)).decode(errors="replace"))


args, port = sys.argv[1:], 5037
if args[:1] == ["-P"]:
    port, args = int(args[1]), args[2:]
try:
    s = socket.create_connection(("127.0.0.1", port), 5)
except OSError:
    sys.exit("adb-socket: no adb server runs")
s.settimeout(15)
if args == ["devices", "-l"]:
    ask(s, b"host:devices-l")
    print("List of devices attached\n" + exact(s, int(exact(s, 4), 16)).decode())
elif args[:1] == ["-s"] and args[2:3] == ["shell"]:
    ask(s, b"host:transport:" + args[1].encode())
    ask(s, b"shell:" + " ".join(args[3:]).encode())
    while part := s.recv(65536):
        sys.stdout.buffer.write(part)
else:
    sys.exit("adb-socket: not something this one does: " + " ".join(args))
