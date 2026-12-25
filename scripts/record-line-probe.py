#!/usr/bin/env python3
"""Records where the first large write to the deployed broker stalls: the key
`line_probe` of docs/evidence/perf-five.json.

Every run is a connection of its own to the deployed broker, which it asks for
/healthz with a padding header, so that the whole request is one write of the
size that is asked for. small is 1000 bytes and large 4096. tls_ms is the TLS
handshake and first_byte_ms runs from the write to the first byte of the answer.
A run is stalled when first_byte_ms is 1000 ms or more above the median of the
small ones on the same way. p95 is the time that 95 of 100 runs stay within, a
failed one being over every time. Without any answer on the direct way there is only its
error, and no verdict. The ClientHello has 0.3 KB, so that the request
is the first large write; only shipped_hello has one that is as large as that of
the shipped binary (about 1.6 KB), before a large request.

via_proxy goes where the shipped binary goes: through the proxy of the
environment if there is one, or else to the address that the system resolves,
which is one of the local proxy's own when it runs as a network device
(route: tun, the address is reached through one). direct_no_proxy bypasses it within this process: the socket is
bound to the physical interface, and so is the DNS query to the resolver of that
interface. by_size are requests of other sizes, and padded_then_large sends 1500
bytes (relayproto.LargePacket) and, after the answer, 8000 on the same connection.

retransmitted_bytes are of the probe's own socket, from the write to the first
byte. On the way through the proxy that socket ends in the proxy on this machine,
so it says nothing about the line. upstream is about the sockets that the proxy
itself has on the physical interface, as nettop shows them: it is the one that
was new after a run, had sent as much as the run, and was gone once the probe
had closed its own. Runs with none or several of those are unattributed.

controls ask two well-known sites that are not at Cloudflare, which whoever runs
this names: one through the proxy, and one directly, which takes larger segments
than the broker does.
large_in_small_writes is the large request in writes of 1024 bytes, 3 ms apart:
directly no packet of it is full, but the proxy may join them again. segment_shrunk_runs counts those in which the kernel
made the segments of the connection smaller before the first byte came. gateway
sends full packets to the router of this network.

verdict names the ways to the broker that stall, not who is to blame for it:
proxy_stall is only the way through the proxy, path_or_cf_stall only the direct
one, both_stall both, calm_not_reproduced none. A way stalls when at least one in
four large runs does and three times as many as small ones. cause is size_sensitive_loss when the large
writes to the broker stall, the proxy's sockets send more again in those runs, and
the direct control stalls with full packets and not with small ones. Where on the
way the packets get lost, this does not show.

Nothing that names the broker, the proxy, an address or a place gets into the
record. `record` records the parts it is told beside those already recorded: broker
makes about 190 requests to the broker and takes some seven minutes, controls makes
none to it and takes one.
Run with python3 -I.
"""
import argparse, collections, concurrent.futures, datetime, json, os, random, re, socket, ssl, statistics, struct, subprocess, sys, threading, time, urllib.parse, urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FILE = ROOT + "/docs/evidence/perf-five.json"
SMALL, LARGE, PADDING, STALL_MS = 1000, 4096, 1500, 1000
WRITE, APART_S = 1024, 0.003
BUDGET = 260  # requests to the broker, whatever the arguments say
IP_BOUND_IF, TCP_CONNECTION_INFO = 25, 0x106  # netinet/in.h, netinet/tcp.h
now = lambda: datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
since = lambda t: round((time.monotonic() - t) * 1000, 1)


def out(*cmd):
    return subprocess.run(cmd, check=True, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True).stdout


def tcp_info(s):
    """(segment size, bytes sent again) of struct tcp_connection_info."""
    b = s.getsockopt(socket.IPPROTO_TCP, TCP_CONNECTION_INFO, 256)
    return struct.unpack_from("=I", b, 16)[0], struct.unpack_from("=Q", b, 72)[0]


class Way:
    """How a connection gets to a host."""

    def __init__(self, interface=None):
        self.interface = interface

    def socket(self, kind):
        s = socket.socket(socket.AF_INET, kind)
        s.settimeout(10)
        if self.interface:
            s.setsockopt(socket.IPPROTO_IP, IP_BOUND_IF, socket.if_nametoindex(self.interface))
        return s

    def address(self, host):
        if not self.interface:
            return socket.getaddrinfo(host, 443, socket.AF_INET, socket.SOCK_STREAM)[0][4][0]
        mine = [r for r in out("/usr/sbin/scutil", "--dns").split("resolver #") if "(%s)" % self.interface in r]
        server = re.search(r"nameserver\[\d+\] : (\d+\.[\d.]+)", "".join(mine))
        if not server:
            raise OSError("no resolver")
        ask = struct.pack(">6H", random.randrange(1 << 16), 0x100, 1, 0, 0, 0) + b"".join(bytes([len(p)]) + p.encode() for p in host.split(".")) + b"\0\0\1\0\1"
        with self.socket(socket.SOCK_DGRAM) as s:
            s.sendto(ask, (server[1], 53))
            r = s.recv(4096)
        at = len(ask)
        for _ in range(struct.unpack_from(">H", r, 6)[0]):
            while 0 < r[at] < 192:
                at += r[at] + 1
            at += 2 if r[at] else 1
            kind, _, _, size = struct.unpack_from(">HHIH", r, at)
            at += 10 + size
            if kind == 1:
                return socket.inet_ntoa(r[at - 4:at])
        raise OSError("no address")

    def connect(self, host, address, port=443):
        s = self.socket(socket.SOCK_STREAM)
        try:
            s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)  # as Go does
            proxy = None if self.interface or urllib.request.proxy_bypass_environment(host) else urllib.request.getproxies_environment().get("https")
            if not proxy:
                s.connect((address, port))
                return s
            p = urllib.parse.urlsplit(proxy)
            s.connect((p.hostname, p.port))
            s.sendall(("CONNECT %s:%d HTTP/1.1\r\nHost: %s:%d\r\n\r\n" % (host, port, host, port)).encode())
            if b" 200 " not in read_head(s).split(b"\r\n")[0]:
                raise OSError("the proxy refused")
            return s
        except BaseException:
            s.close()
            raise


def interface_to(address):
    return re.search(r"interface: (\S+)", out("/sbin/route", "-n", "get", address))[1]


def read_head(s):
    got = b""
    while b"\r\n\r\n" not in got:
        if not (more := s.recv(4096)):
            raise EOFError
        got += more
    return got


def ask(way, address, host, path, sizes, big_hello=False, write=0, before_close=None):
    """One connection with a request of each size. Errors keep only their class."""
    r, s = {"requests": []}, None
    try:
        t = time.monotonic()
        s = way.connect(host, address)
        r["connect_ms"] = since(t)
        tls = ssl.create_default_context()
        if not big_hello:
            tls.set_groups("X25519")  # without the 1.2 KB of a post-quantum key
        t = time.monotonic()
        s = tls.wrap_socket(s, server_hostname=host)
        r["tls_ms"] = since(t)
        for size in sizes:
            head = "GET %s HTTP/1.1\r\nHost: %s\r\nX-Padding: " % (path, host)
            request = (head + "0" * (size - len(head) - 4) + "\r\n\r\n").encode()
            segment_before, again = tcp_info(s)
            t = time.monotonic()
            for at in range(0, size, write or size):
                if at:
                    time.sleep(APART_S)
                s.sendall(request[at:at + (write or size)])
            first = s.recv(1)
            took = since(t)
            if not first:
                raise EOFError
            segment_after, again_now = tcp_info(s)
            r["requests"].append({"first_byte_ms": took, "retransmitted": again_now - again, "segment": segment_before, "segment_after": segment_after})
            answer = first + read_head(s)
            length = re.search(rb"(?i)\r\ncontent-length: *(\d+)", answer)
            if len(sizes) > 1:  # the next answer begins after this one
                body = len(answer.split(b"\r\n\r\n", 1)[1])
                while body < int(length[1]):
                    if not (more := s.recv(4096)):
                        raise EOFError
                    body += len(more)
            if place := re.search(rb"(?i)\r\ncf-ray: *\w+-(\w+)", answer):
                r["place"] = place[1]
        if before_close:
            before_close()
    except (OSError, EOFError) as err:
        r["error"] = type(err).__name__
    finally:
        if s:
            s.close()
    return r


class Upstream:
    """The TCP sockets of the local proxy on the physical interface."""

    def __init__(self, process, interface):
        self.process, self.interface = process, interface

    def sockets(self):
        """What each has sent, and what it has sent again."""
        rows = [l.split(",") for l in out("/usr/bin/nettop", "-m", "tcp", "-x", "-n", "-L", "1", "-p", self.process).splitlines()]
        col = {name: i for i, name in enumerate(rows[0])}
        # The unnamed second column is the connection.
        return {r[1]: (int(r[col["bytes_out"]] or 0), int(r[col["re-tx"]] or 0)) for r in rows[1:] if r[col["interface"]] == self.interface and r[col["state"]] == "Established"}

    def around(self, size, run):
        """Does the run; adds what its upstream socket had to send again."""
        before, during = self.sockets(), {}
        r = run(lambda: during.update(self.sockets()))
        time.sleep(0.2)
        after = self.sockets()
        mine = [again for k, (sent, again) in during.items() if k not in before and k not in after and sent - again >= size]
        r["upstream"] = mine[0] if len(mine) == 1 else None
        return r


median = lambda v: round(statistics.median(v), 1) if v else None


def summary(rows, calm_ms, at=0):
    """Of the request number at of every row; calm_ms is what a small one takes."""
    asked = [r["requests"][at] for r in rows if len(r["requests"]) > at]
    took = [a["first_byte_ms"] for a in asked]
    rank = -(-len(rows) * 95 // 100)
    s = {"runs": len(rows), "failed": len(rows) - len(took), "first_byte_ms_median": median(took), "p95": sorted(took)[rank - 1] if rank <= len(took) else "failed", "max": max(took, default=None),
         "stalled": sum(t - calm_ms >= STALL_MS for t in took), "retransmitted_runs": sum(a["retransmitted"] > 0 for a in asked), "retransmitted_bytes_max": max((a["retransmitted"] for a in asked), default=None),
         "segment_bytes": sorted({a["segment"] for a in asked}), "tls_ms_median": median([r["tls_ms"] for r in rows if "tls_ms" in r]), "connect_ms_median": median([r["connect_ms"] for r in rows if "connect_ms" in r])}
    if errors := collections.Counter(r["error"] for r in rows if "error" in r):
        s["errors"] = errors
    return s


def stalls(way, name="large"):
    return way[name]["stalled"] * 4 >= way[name]["runs"] and way[name]["stalled"] >= 3 * way["small"]["stalled"]


def shuffled(jobs):
    random.SystemRandom().shuffle(jobs)
    return jobs


def side_by_side(jobs):
    """Does the jobs (key, function), four at a time in random order; the rows of each key."""
    rows = collections.defaultdict(list)
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        for (key, _), r in zip(shuffled(jobs), pool.map(lambda j: j[1](), jobs)):
            rows[key].append(r)
    return rows


def calm(rows):
    return statistics.median([q["first_byte_ms"] for r in rows for q in r["requests"][:1]])


def record_broker(a, interface):
    with open(os.path.expanduser("~/.device-slot/lend/config.json")) as f:
        url = urllib.parse.urlsplit(json.load(f)["brokers"][0])
    host, path = url.hostname, url.path.rstrip("/") + "/healthz"
    proxied, direct = Way(), Way(interface)
    upstream = Upstream(a.proxy_process, interface)
    to, no_way = {proxied: proxied.address(host)}, ""
    try:
        to[direct] = direct.address(host)
    except OSError as err:
        no_way = type(err).__name__
    env = urllib.request.getproxies_environment().get("https") and not urllib.request.proxy_bypass_environment(host)
    route = "environment" if env else "tun" if interface_to(to[proxied]).startswith("utun") else "none"
    if route == "none":
        sys.exit("no proxy is in the way of the broker: there is nothing to compare")
    rows, lock, spent = collections.defaultdict(list), threading.Lock(), 0

    def broker(way, *sizes, **more):
        nonlocal spent
        with lock:
            spent += len(sizes)
            if spent > BUDGET:
                raise RuntimeError("over the budget of requests")
        return ask(way, to[way], host, path, sizes, **more)

    # First what is compared, one run at a time on each way, because the proxy's
    # sockets are told apart by when they come and go.
    def through_proxy():
        for name, size, hello in shuffled([("small", SMALL, False), ("large", LARGE, False), ("shipped_hello", LARGE, True)] * a.runs):
            rows["proxy", name].append(upstream.around(size, lambda look: broker(proxied, size, big_hello=hello, before_close=look)))

    def directly():
        for name, size in shuffled([("small", SMALL), ("large", LARGE)] * (0 if no_way else a.runs)):
            rows["direct", name].append(broker(direct, size))
            time.sleep(1)  # spread over the time that the other way takes

    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        for f in [pool.submit(through_proxy), pool.submit(directly)]:
            f.result()
    sizes = side_by_side([(n, lambda n=n: broker(proxied, n)) for n in (1200, 1300, 1400, 1500, 2000) for _ in range(a.sweep)] + [("padded", lambda: broker(proxied, PADDING, 8000))] * a.sweep)

    compared = lambda way: {name: summary(rows[way, name], calm(rows[way, "small"])) for name in ("small", "large")}
    via = compared("proxy")
    for name in ("small", "large"):  # of no use without any answer to one of them
        if not no_way and not any(r["requests"] for r in rows["direct", name]):
            no_way = collections.Counter(r["error"] for r in rows["direct", name]).most_common(1)[0][0]
    straight = {"error": no_way} if no_way else compared("direct")
    calm_ms, calm_tls = calm(rows["proxy", "small"]), via["small"]["tls_ms_median"]
    via["shipped_hello"] = summary(rows["proxy", "shipped_hello"], calm_ms) | {"tls_stalled": sum(r.get("tls_ms", 0) - calm_tls >= STALL_MS for r in rows["proxy", "shipped_hello"])}
    seen = [(r["requests"][0]["first_byte_ms"] - calm_ms >= STALL_MS, r["upstream"]) for n in ("small", "large", "shipped_hello") for r in rows["proxy", n] if r["requests"]]
    via["upstream"] = {}
    for name, which in (("stalled", True), ("not_stalled", False)):
        again = [u for s, u in seen if s is which and u is not None]
        via["upstream"][name] = {"runs": len(again), "retransmitted_bytes_median": median(again), "retransmitted_bytes_min": min(again, default=None), "retransmitted_bytes_max": max(again, default=None),
                                 "unattributed": sum(s is which and u is None for s, u in seen)}
    via["by_size"] = [{"request_bytes": n} | summary(rs, calm_ms) for n, rs in sorted((n, rs) for n, rs in sizes.items() if n != "padded")]
    via["padded_then_large"] = {"padding": summary(sizes["padded"], calm_ms), "then": summary(sizes["padded"], calm_ms, 1)}
    places = [{r["place"] for r in rows[w, "small"] if "place" in r} for w in ("proxy", "direct")]
    return {"route": route, "requests_to_broker": spent, "same_cloudflare_site_on_both_ways": bool(places[0] & places[1]), "via_proxy": via, "direct_no_proxy": straight}


def record_controls(a, interface):
    jobs = []
    for name, way, (host, path) in (("proxied_not_cloudflare", Way(), a.proxied_site), ("direct_not_cloudflare", Way(interface), a.direct_site)):
        to = way.address(host)
        for kind, size, write in (("small", SMALL, 0), ("large", LARGE, 0), ("large_in_small_writes", LARGE, WRITE)):
            jobs += [((name, kind), lambda c=(way, to, host, path, [size]), write=write: ask(*c, write=write))] * a.control
    rows = side_by_side(jobs)
    controls = {}
    for (name, kind), rs in sorted(rows.items(), reverse=True):
        controls.setdefault(name, {})[kind] = summary(rs, calm(rows[name, "small"])) | {"segment_shrunk_runs": sum(q["segment_after"] < q["segment"] for r in rs for q in r["requests"])}
    router = re.search(r"gateway: (\S+)", out("/sbin/route", "-n", "get", "-ifscope", interface, "default"))[1]
    ping = out("/sbin/ping", "-D", "-n", "-q", "-b", interface, "-c", "10", "-i", "0.2", "-s", "1472", router)
    return {"controls": controls, "gateway": {"packet_bytes": 1500, "sent": 10, "answered": int(re.search(r"(\d+) packets received", ping)[1])}}


def judge(r):
    """The verdict on what both parts have recorded, and what it rests on."""
    via, direct, line, other, router = r["via_proxy"], r["direct_no_proxy"], r["controls"]["direct_not_cloudflare"], r["controls"]["proxied_not_cloudflare"], r["gateway"]
    up, of = via["upstream"], lambda s: "%d of %d" % (s["stalled"], s["runs"])
    again = [up[k]["retransmitted_bytes_median"] or 0 for k in ("stalled", "not_stalled")]
    lost = stalls(via) and again[0] > again[1] and stalls(line) and line["large"]["segment_shrunk_runs"] >= line["large"]["stalled"] and not stalls(line, "large_in_small_writes")
    if "error" in direct:
        return {"verdict": None, "cause": "not_shown", "reasoning": "No request reached the broker without the proxy (%s): there is nothing to compare." % direct["error"]}
    segments = lambda s: " or ".join(map(str, s["large"]["segment_bytes"]))
    return {"verdict": {(True, False): "proxy_stall", (False, True): "path_or_cf_stall", (True, True): "both_stall", (False, False): "calm_not_reproduced"}[stalls(via), stalls(direct)],
            "cause": "size_sensitive_loss" if lost else "not_shown",
            "reasoning": " ".join([
                "Through the proxy %s large first writes to the broker stalled and %s small ones; directly %s and %s." % (of(via["large"]), of(via["small"]), of(direct["large"]), of(direct["small"])),
                "Through the same proxy %s large ones stalled to a site that is not at Cloudflare, and %s in small writes." % (of(other["large"]), of(other["large_in_small_writes"])),
                "The proxy's own sockets on the physical interface had sent %s bytes again (median) in the stalled runs and %s in the others." % (up["stalled"]["retransmitted_bytes_median"], up["not_stalled"]["retransmitted_bytes_median"]),
                "Without any proxy %s large writes stalled to a site that is not at Cloudflare and takes segments of %s bytes, and %s in small writes; the kernel made the segments smaller in %d runs of the large ones."
                % (of(line["large"]), segments(line), of(line["large_in_small_writes"]), line["large"]["segment_shrunk_runs"]),
                "Directly the broker takes segments of %s bytes at most." % segments(direct),
                "The router of this network answered %d of %d packets of %d bytes." % (router["answered"], router["sent"], router["packet_bytes"]),
                "Where the packets are lost is not shown."])}


PARTS = {"broker": record_broker, "controls": record_controls}


def record(a):
    if len(set(a.parts)) < len(a.parts):
        sys.exit("each part once: the budget of requests is for one run")
    interface = interface_to("default")
    for part in a.parts:
        got = PARTS[part](a, interface)
        whole = {}
        if os.path.exists(FILE):
            with open(FILE) as f:
                whole = json.load(f)
        old = whole.get("line_probe", {})
        new = old | got | {"recorder": "python3 -I scripts/record-line-probe.py record broker controls --proxy-process <name> --proxied-site <host/path> --direct-site <host/path>", "recorded_at": old.get("recorded_at", {}) | {part: now()},
                           "definitions": " ".join(__doc__.split("\n\n", 1)[1].split("\n\nNothing that")[0].split())}
        if set(new["recorded_at"]) == set(PARTS):
            new |= judge(new)
            print(new["verdict"], new["cause"], new["reasoning"], sep="\n")
        with open(FILE + ".new", "w") as f:
            f.write(json.dumps(whole | {"line_probe": new}, indent=1) + "\n")
        os.replace(FILE + ".new", FILE)
        print(part, "is recorded", file=sys.stderr)


def site(text):
    host, _, path = text.partition("/")
    return host, "/" + path


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(required=True)
    r = sub.add_parser("record")
    r.add_argument("parts", nargs="+", choices=list(PARTS))
    r.add_argument("--proxy-process", required=True, help="the name of the local proxy's process, for nettop")
    r.add_argument("--proxied-site", type=site, required=True, metavar="HOST/PATH", help="not at Cloudflare, and reached through the proxy")
    r.add_argument("--direct-site", type=site, required=True, metavar="HOST/PATH", help="not at Cloudflare, and reached without it")
    r.add_argument("--runs", type=int, default=24, help="of each request that is compared")
    r.add_argument("--sweep", type=int, default=10, help="of each other size")
    r.add_argument("--control", type=int, default=10, help="of each request to a control site")
    r.set_defaults(do=record)
    a = ap.parse_args()
    a.do(a)


if __name__ == "__main__":
    main()
