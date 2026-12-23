# Transport Multiplexer Benchmark (Tier A — 150 MB @ 40 ms RTT)

> Historical record. The multiplexers and the harness it measures were replaced in v2.3.0 by one QUIC session per lease (`internal/leaseconn`).

## Verdict

**Adopt `yamux` with an `8 MiB` stream window (`DefaultMuxMode = "yamux"`, `DefaultYamuxWindow = 8 MiB`) as the default relay tunnel multiplexer**, retaining `conn-per-stream` as an explicit `--mux conn-per-stream` option.

- Measured over **cleartext HTTP/WS through a shared-port Go `httputil.ReverseProxy` (`FlushInterval = -1`, co-hosting `/` and `/slot/`) over a shaped 40 ms loopback link with an isolated host daemon OS process per run**, carrying a byte-verified `150,000,000`-byte APK-entropy payload (`SHA-256: 883ab6ba60952fbb94d5d34595503d28782237521448900e9d123f4fc8106c82`) across 7 interleaved rounds per configuration (35 total runs, 0 errors):
  - **`yamux-8m`** delivers **93.95 MB/s** median throughput (range `93.62–95.19 MB/s`, `1.60 s` per 150 MB APK), **42.6 ms** p50 / **46.6 ms** p95 / **48.9 ms** max concurrent `shell:echo` latency across `n = 334` live probes (zero head-of-line blocking vs `45.7 ms` idle baseline), and **37.47 MiB** median isolated host daemon Max RSS (range `33.25–40.61 MiB`, peak `HeapInuse` `18.56 MiB`) over a **single** WebSocket per lease.
  - **`conn-per-stream`** delivers **369.42 MB/s** median throughput (range `328.87–404.21 MB/s`, `0.41 s`) and lower isolated host daemon Max RSS (**19.33 MiB** median, range `19.20–20.33 MiB`, `18.1 MiB` below `yamux-8m` because it holds no `8 MiB` `recvBuf`), **but** pays **2.8× higher median and 4.9× higher p95 concurrent small-command latency** (`119.2 ms` p50 / `227.3 ms` p95 / `228.0 ms` max across `n = 42` live probes) and opens a fresh proxied WebSocket + X25519/Ed25519 handshake for every ADB stream.
  - Smaller `yamux` windows are window-starved at 40 ms RTT (`256 KiB`: `2.90 MB/s` / `51.65 s`; `1 MiB`: `11.42 MB/s` / `13.13 s`; `4 MiB`: `46.98 MB/s` / `3.19 s`), bounded by `hashicorp/yamux`'s half-window update threshold `(MaxStreamWindowSize / 2) / RTT`.

## Test Harness, Measured Topology, and Scope Limits

- **Harness**: [`internal/tunnel/bench_transport_test.go`](../../internal/tunnel/bench_transport_test.go) (`TestTransportBenchmarkTierA`, with `TestTransportBenchHostHelper` as the isolated host daemon subprocess and `TestTransportBenchmarkSmoke` running on every `go test -race ./...`).
- **Command**:
  ```sh
  DEVICE_SLOT_RUN_BENCH=1 go test -v -count=1 -timeout 15m -run '^TestTransportBenchmarkTierA$' ./internal/tunnel
  ```
- **Machine & toolchain**: Apple Silicon (`darwin/arm64`, 15 logical CPUs), `go1.27.4`, non-`-race` build (so race-detector overhead does not distort throughput or RSS).
- **Measured topology (exact)**:
  1. **Shared-port reverse proxy**: One loopback `httptest.Server` running Go's `httputil.NewSingleHostReverseProxy` (`FlushInterval = -1`) serving `/slot/` → routing-only `broker.Server` alongside `/` → `"other-site-ok"` on the same TCP port. Every run verifies `GET /` returns `200 "other-site-ok"` alongside `/slot/` traffic.
  2. **Shaped 40 ms RTT**: Two independent pipelined propagation-delay TCP proxies (`10 ms` each way on caller↔proxy and `10 ms` each way on proxy↔host = `20 ms` one-way / `40 ms` end-to-end RTT). Each proxy uses a timestamped FIFO queue rather than blocking `Read`/`Write`, preserving authentic bandwidth-delay product (BDP) and TCP/yamux window dynamics. WebSocket compression (`permessage-deflate`) is disabled on all legs.
  3. **Isolated host daemon process**: Each of the 35 runs spawns a fresh OS subprocess (`TestTransportBenchHostHelper`) executing only `adbbridge.HostBridge` + `tunnel.DialHostTransport` + `tunnel.ServeHostSession`, reporting that process's own `syscall.Getrusage(RUSAGE_SELF)` `Maxrss` and `25 ms`-sampled `runtime.ReadMemStats` (`PeakHeapInuse`, `PeakHeapAlloc`, `TotalAllocDelta`, `NumGoroutine`).
- **Explicitly unverified in Tier A**:
  - **TLS 1.3 / port-443 termination (Caddy/Nginx)** and **real public WAN uplinks / bandwidth-capped VPS routing** were **not** executed here; this benchmark measures cleartext HTTP/WS over shaped loopback through Go's `httputil.ReverseProxy`. Any inference about TLS handshake RTTs or real WAN uplink ceilings in the decision section below is explicitly labeled as unverified.
- **Workload**:
  - **Bulk stream**: Deterministic `150,000,000`-byte (`150.00 MB` / `143.05 MiB`) APK-entropy payload (84% incompressible SHA-256 PRNG stream + 16% structured ZIP/manifest metadata) streamed through `abb_exec:package\0install\0-r\0-t\0-S\0150000000` across `RemoteSession → E2EE AES-256-GCM WebSocket → shaped proxy → shared-port httputil.ReverseProxy (/slot/) → routing-only broker → shaped proxy → isolated HostSession/HostBridge subprocess → fake upstream ADB sink`.
  - **Byte & digest verification**: On every run, the fake ADB sink counts every received byte, computes a streaming SHA-256 digest, and replies `Success bytes=150000000 sha256=883ab6ba60952fbb94d5d34595503d28782237521448900e9d123f4fc8106c82`; the caller asserts exact byte count and exact SHA-256 before stopping the timer.
  - **Concurrent small commands**: Uniformly across all 5 configurations, **2 concurrent worker goroutines** issue `shell:echo ping-<seq>` with a `25 ms` pause between completions while the bulk stream is active, verifying every reply string and recording latency and failure counts. This yields `n = 42` concurrent samples even on `0.41 s` `conn-per-stream` runs.
  - **Schedule**: 7 interleaved rounds across all 5 configurations with rotating start order (`(round + idx) % 5`).

## Summary Results (7 Interleaved Rounds per Config)

All **35/35** bulk transfers (`5.25 GB` total verified payload) and all **14,148** concurrent `shell:echo` probes completed with **0 errors**, exact `150,000,000`-byte count, exact SHA-256 `883ab6ba60952fbb94d5d34595503d28782237521448900e9d123f4fc8106c82`, and zero host goroutine leaks (`2 → 2` on every run).

| Configuration | Multiplexer / Window | Median Throughput (Range) | Median Wall (Range) | Idle RTT Med | Concurrent `shell:echo` p50 / p95 / max (n) | Host Daemon Max RSS Med (Range) | Host Peak `HeapInuse` Med (Max) | Host Alloc Delta Med | Errors |
|---|---|---|---:|---:|---|---:|---:|---:|---:|
| `yamux-256k` | `yamux` / `256 KiB` | **2.90 MB/s** (`2.86–2.92`, `2.77 MiB/s`) | 51.65 s (`51.37–52.45`) | 45.9 ms | 43.6 / 47.1 / 64.6 ms (`10,460`) | 19.81 MiB (`19.27–20.61`) | 4.70 MiB (`4.87`) | 542.6 MiB | 0 |
| `yamux-1m` | `yamux` / `1 MiB` | **11.42 MB/s** (`11.32–11.62`, `10.89 MiB/s`) | 13.13 s (`12.91–13.25`) | 45.7 ms | 43.7 / 47.3 / 52.4 ms (`2,654`) | 22.09 MiB (`20.83–23.39`) | 6.15 MiB (`6.98`) | 386.3 MiB | 0 |
| `yamux-4m` | `yamux` / `4 MiB` | **46.98 MB/s** (`46.35–47.13`, `44.81 MiB/s`) | 3.19 s (`3.18–3.24`) | 46.2 ms | 43.3 / 47.0 / 51.0 ms (`658`) | 26.58 MiB (`24.11–30.61`) | 11.71 MiB (`15.95`) | 351.8 MiB | 0 |
| **`yamux-8m`** | **`yamux` / `8 MiB`** | **93.95 MB/s** (`93.62–95.19`, `89.59 MiB/s`) | **1.60 s** (`1.58–1.60`) | **45.7 ms** | **42.6 / 46.6 / 48.9 ms** (`334`) | **37.47 MiB** (`33.25–40.61`) | **18.56 MiB** (`22.41`) | **354.4 MiB** | **0** |
| `conn-per-stream` | 1 WS / stream | **369.42 MB/s** (`328.87–404.21`, `352.31 MiB/s`) | 0.41 s (`0.37–0.46`) | 116.1 ms | 119.2 / 227.3 / 228.0 ms (`42`) | 19.33 MiB (`19.20–20.33`) | 4.38 MiB (`4.55`) | 326.1 MiB | 0 |

## Benchmark Checklist Verification

### 1. Limiter Analysis ("Why not double?")

- **`yamux` across all four windows (`256 KiB` → `8 MiB`)**: Throughput scales linearly with window size (`2.77 → 10.89 → 44.81 → 89.59 MiB/s`, ratios `3.93×`, `4.11×`, `2.00×`). The exact limiter is `github.com/hashicorp/yamux@v0.1.2/stream.go:284` (`if delta < (max/2) && flags == 0 { return nil }`): the receiver delays sending `WindowUpdate` until half the stream window has been consumed. At the measured `~45.7–46.2 ms` effective RTT, steady-state throughput settles at `(MaxStreamWindowSize / 2) / RTT`:
  - `256 KiB / 2 / 0.0459 s = 2.72 MiB/s` (measured: `2.77 MiB/s`)
  - `1 MiB / 2 / 0.0457 s = 10.95 MiB/s` (measured: `10.89 MiB/s`)
  - `4 MiB / 2 / 0.0462 s = 43.27 MiB/s` (measured: `44.81 MiB/s`)
  - `8 MiB / 2 / 0.0457 s = 87.53 MiB/s` (measured: `89.59 MiB/s`)
- **`conn-per-stream`**: Free of `yamux`'s flow-control window, so its bulk stream runs at loopback TCP speed limited by AES-256-GCM + WebSocket framing + reverse-proxy/shaper copies (`369.42 MB/s`). Its interactive small-command latency (`116.1 ms` idle, `119.2 ms` p50 / `227.3 ms` p95 concurrent) is limited by per-stream serial round trips: TCP/HTTP upgrade through the shared-port reverse proxy (`1 RTT`) + broker data-channel rendezvous and E2EE handshake (`1 RTT`) + ADB service request/reply (`1 RTT`) = `3 × ~39 ms ≈ 116 ms`, rising to `~227 ms` p95 when two small commands overlap on the broker/host accept path during an active bulk transfer.
- **Host Daemon RSS scaling**: Because the host daemon runs in its own isolated OS process, `conn-per-stream` holds only per-frame `64 KiB` copy buffers (`19.33 MiB` Max RSS, `4.38 MiB` peak `HeapInuse`). `yamux` scales cleanly with its receive window (`19.81 → 22.09 → 26.58 → 37.47 MiB` Max RSS; `18.1 MiB` delta for `yamux-8m`).

### 2. Tuning and Defects Caught Before Final Measurement

Two concrete defects surfaced during pre-report profiling and were fixed in production code before collecting the dataset above:

1. **AEAD frame alignment (`internal/tunnel/session.go`)**: Bumped `spliceStreams` copy buffer from `32 KiB` to `64 KiB` to match `maxFramePayload = 64 KiB`, halving AES-256-GCM frame overhead on both multiplexers.
2. **`yamux` post-close memory retention (`internal/tunnel/mux.go`)**: Initial multi-round profiling showed `hashicorp/yamux@v0.1.2/stream.go:368` keeping closed multi-MiB `recvBuf` slices alive for 5 minutes via `StreamCloseTimeout = 5m` timers that `stream.forceClose()` never stops. Setting `StreamCloseTimeout = 5s` in `newYamuxTransport` and calling `Stream.Shrink()` on EOF and `Close()` in `halfCloseStream` bounded host daemon RSS to `37.47 MiB` median (`40.61 MiB` max) with zero goroutine leaks (`2 → 2` across all 35 runs).

### 3. Physical Limits, Errors, Repeatability, and Work Verification

- **Physical limits**: All four `yamux` windows match `(W / 2) / RTT` within `< 4%`. `conn-per-stream` (`369.42 MB/s`) sits well within Apple Silicon hardware AES-GCM and loopback TCP capacity across the reverse proxy and two shapers.
- **Errors**: `0` bulk errors and `0` concurrent small-command errors across all 35 runs and 14,148 probes.
- **Repeatability**: Run-to-run spread across 7 interleaved rounds is `< 2.7%` on every `yamux` configuration (`yamux-8m`: `93.62–95.19 MB/s`, Host Max RSS `33.25–40.61 MiB`); `conn-per-stream` spans `328.87–404.21 MB/s` and Host Max RSS `19.20–20.33 MiB`.
- **Work verified**: Every run verified exact `150,000,000` bytes, exact SHA-256 `883ab6ba60952fbb94d5d34595503d28782237521448900e9d123f4fc8106c82`, co-hosted `/` reverse-proxy availability, and every `shell:echo ping-<n>` response.

## Why `yamux-8m` Supports the Default Choice

1. **Interactive ADB responsiveness (verified)**: Under active 150 MB bulk saturation at 40 ms RTT, `yamux-8m` keeps small commands at **42.6 ms p50 / 46.6 ms p95 / 48.9 ms max** (`1 RTT`), whereas `conn-per-stream` degrades to **119.2 ms p50 / 227.3 ms p95 / 228.0 ms max** (`2.8×` slower median, `4.9×` slower p95) on cleartext HTTP/WS alone.
2. **Modest host daemon memory cost (verified)**: Isolating the host daemon process shows `yamux-8m` uses **37.47 MiB** median Max RSS (`40.61 MiB` max) vs `19.33 MiB` for `conn-per-stream` — a `18.1 MiB` tradeoff that fits easily on a desktop/Mac device host while delivering **93.95 MB/s** (`1.60 s` per 150 MB APK).
3. **Single-WebSocket proxy footprint (verified architecture; TLS/WAN impact unverified)**: `yamux-8m` keeps one long-lived WebSocket through `/slot/` per lease instead of opening a fresh HTTP upgrade and E2EE handshake on every ADB command. *(Unverified in Tier A: behind a TLS-terminating port-443 reverse proxy on real WAN links, per-stream TLS handshakes would add additional RTTs to `conn-per-stream`, while real internet uplinks typically cap bulk throughput well below loopback.)*
4. **Escape hatch preserved**: `--mux conn-per-stream` remains supported end-to-end (including renewal across ticket expiry) for deployments prioritizing minimum host RSS or multi-Gbps bulk transfer over per-command latency.

## Raw Per-Run Evidence (All 35 Interleaved Runs)

| Run # | Round | Config | Wall | Throughput | Baseline RTT | Host Daemon Max RSS | Host Peak `HeapInuse` | Concurrent `shell:echo` n (p50 / p95 / max) | Verified Bytes / SHA-256 | Errors |
|---:|---:|---|---:|---:|---:|---:|---:|---|---|---:|
| 1 | 1 | `yamux-256k` | 52.262 s | 2.87 MB/s | 44.5 ms | 19.77 MiB | 4.69 MiB | 1504 (43.8 / 47.4 / 64.6 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 2 | 1 | `yamux-1m` | 13.166 s | 11.39 MB/s | 47.1 ms | 21.41 MiB | 5.23 MiB | 380 (43.9 / 47.0 / 49.1 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 3 | 1 | `yamux-4m` | 3.183 s | 47.13 MB/s | 48.9 ms | 29.19 MiB | 14.05 MiB | 94 (42.8 / 46.5 / 48.8 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 4 | 1 | `yamux-8m` | 1.601 s | 93.70 MB/s | 44.9 ms | 40.61 MiB | 21.19 MiB | 48 (42.6 / 45.6 / 46.6 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 5 | 1 | `conn-per-stream` | 0.411 s | 364.81 MB/s | 119.4 ms | 19.69 MiB | 4.27 MiB | 6 (117.1 / 216.7 / 217.8 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 6 | 2 | `yamux-1m` | 13.250 s | 11.32 MB/s | 45.2 ms | 21.23 MiB | 6.15 MiB | 381 (44.3 / 48.0 / 51.0 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 7 | 2 | `yamux-4m` | 3.193 s | 46.98 MB/s | 44.8 ms | 26.58 MiB | 8.30 MiB | 94 (43.4 / 46.7 / 49.4 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 8 | 2 | `yamux-8m` | 1.597 s | 93.95 MB/s | 47.6 ms | 38.41 MiB | 22.41 MiB | 48 (43.1 / 46.0 / 48.7 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 9 | 2 | `conn-per-stream` | 0.418 s | 358.60 MB/s | 111.6 ms | 19.62 MiB | 4.38 MiB | 6 (124.3 / 220.0 / 221.6 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 10 | 2 | `yamux-256k` | 52.447 s | 2.86 MB/s | 45.9 ms | 20.61 MiB | 4.71 MiB | 1504 (44.1 / 47.5 / 62.2 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 11 | 3 | `yamux-4m` | 3.236 s | 46.35 MB/s | 45.0 ms | 24.11 MiB | 10.04 MiB | 94 (44.0 / 47.4 / 48.5 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 12 | 3 | `yamux-8m` | 1.602 s | 93.62 MB/s | 45.7 ms | 35.25 MiB | 15.43 MiB | 48 (42.5 / 46.3 / 48.2 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 13 | 3 | `conn-per-stream` | 0.371 s | 404.21 MB/s | 115.6 ms | 19.20 MiB | 4.38 MiB | 6 (120.0 / 206.8 / 209.2 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 14 | 3 | `yamux-256k` | 51.527 s | 2.91 MB/s | 46.3 ms | 19.81 MiB | 4.78 MiB | 1489 (43.5 / 47.2 / 53.0 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 15 | 3 | `yamux-1m` | 12.905 s | 11.62 MB/s | 48.5 ms | 22.16 MiB | 6.98 MiB | 376 (43.0 / 46.3 / 52.2 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 16 | 4 | `yamux-8m` | 1.589 s | 94.39 MB/s | 45.7 ms | 33.25 MiB | 13.13 MiB | 48 (41.8 / 43.9 / 46.9 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 17 | 4 | `conn-per-stream` | 0.456 s | 328.87 MB/s | 116.1 ms | 20.33 MiB | 4.55 MiB | 6 (156.4 / 159.7 / 159.8 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 18 | 4 | `yamux-256k` | 51.792 s | 2.90 MB/s | 46.9 ms | 19.27 MiB | 4.70 MiB | 1492 (43.6 / 47.2 / 61.8 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 19 | 4 | `yamux-1m` | 13.131 s | 11.42 MB/s | 45.7 ms | 22.09 MiB | 5.63 MiB | 380 (43.7 / 47.5 / 50.2 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 20 | 4 | `yamux-4m` | 3.182 s | 47.13 MB/s | 46.2 ms | 26.44 MiB | 11.71 MiB | 94 (42.8 / 47.1 / 50.0 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 21 | 5 | `conn-per-stream` | 0.392 s | 382.40 MB/s | 119.5 ms | 19.33 MiB | 3.81 MiB | 6 (115.1 / 216.7 / 216.7 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 22 | 5 | `yamux-256k` | 51.465 s | 2.91 MB/s | 45.0 ms | 19.73 MiB | 4.69 MiB | 1490 (43.4 / 46.6 / 53.7 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 23 | 5 | `yamux-1m` | 13.176 s | 11.38 MB/s | 47.6 ms | 22.30 MiB | 6.78 MiB | 380 (43.9 / 47.3 / 52.4 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 24 | 5 | `yamux-4m` | 3.229 s | 46.45 MB/s | 47.6 ms | 30.61 MiB | 15.95 MiB | 94 (43.2 / 46.7 / 49.1 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 25 | 5 | `yamux-8m` | 1.589 s | 94.39 MB/s | 46.1 ms | 38.11 MiB | 22.04 MiB | 48 (42.3 / 45.9 / 48.1 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 26 | 6 | `yamux-256k` | 51.654 s | 2.90 MB/s | 44.8 ms | 20.44 MiB | 4.69 MiB | 1495 (43.4 / 46.8 / 52.8 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 27 | 6 | `yamux-1m` | 13.107 s | 11.44 MB/s | 45.4 ms | 23.39 MiB | 6.30 MiB | 379 (43.5 / 47.4 / 48.9 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 28 | 6 | `yamux-4m` | 3.230 s | 46.44 MB/s | 47.8 ms | 29.28 MiB | 11.85 MiB | 95 (43.3 / 46.3 / 51.0 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 29 | 6 | `yamux-8m` | 1.576 s | 95.19 MB/s | 44.8 ms | 34.03 MiB | 13.48 MiB | 46 (43.1 / 47.5 / 48.4 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 30 | 6 | `conn-per-stream` | 0.405 s | 370.47 MB/s | 115.3 ms | 19.30 MiB | 4.48 MiB | 6 (115.7 / 227.5 / 228.0 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 31 | 7 | `yamux-1m` | 13.081 s | 11.47 MB/s | 44.1 ms | 20.83 MiB | 5.52 MiB | 378 (43.8 / 47.3 / 51.3 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 32 | 7 | `yamux-4m` | 3.184 s | 47.11 MB/s | 44.2 ms | 25.84 MiB | 8.49 MiB | 93 (43.4 / 46.8 / 49.7 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 33 | 7 | `yamux-8m` | 1.600 s | 93.74 MB/s | 47.1 ms | 37.47 MiB | 18.56 MiB | 48 (43.2 / 48.0 / 48.9 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 34 | 7 | `conn-per-stream` | 0.406 s | 369.42 MB/s | 119.1 ms | 19.25 MiB | 4.38 MiB | 6 (119.2 / 227.6 / 227.7 ms) | `150000000` / `883ab6ba6095…` | 0 |
| 35 | 7 | `yamux-256k` | 51.367 s | 2.92 MB/s | 47.2 ms | 20.42 MiB | 4.87 MiB | 1486 (43.4 / 46.9 / 49.0 ms) | `150000000` / `883ab6ba6095…` | 0 |
