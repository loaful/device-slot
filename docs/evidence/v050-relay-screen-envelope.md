# v0.5.0 Relay Screen Channel Message Envelope & Saturation Evidence

Goal: verify spec §3.4 (2-hour relay message and byte envelope against the unchanged Cloudflare Worker per-channel caps of `200,000` frames and `1 GiB` across both directions, plus single-WebSocket saturation latency for input/ack behind continuous video + concurrent bulk ADB) from **actual encrypted WebSocket frames and wire bytes**, not from encoder settings alone.

## Measurement Harness

Both measurements run hermetically in `internal/screen/lane_e2e_test.go` over the real production stack:
- Host: `screen.Session` (fake `scrcpy-server` v5.0.1) -> `screen.ServeSessionOverLane` -> `tunnel.EncryptedConn` (X25519 + HKDF-SHA256 + AES-256-GCM, zero compression, NO smux) -> `/v1/data?channel=screen`
- Relay: `internal/broker` behind an exact binary-WebSocket frame/byte metering proxy (`countingWSRelay`)
- Caller: `tunnel.RemoteSession` -> `screen.RemoteProxy` (`CreditPacer` capped at `<= 4` standalone credits/s + piggybacked credits on `RecordInput`) -> `0600` AF_UNIX `screen.sock` -> `screen.Client`

Reproduce with:
```bash
go test -race -v -count=1 ./internal/screen -run 'TestScreenLaneRelaySaturationInputLatency|TestScreenLaneRelay2HourMessageEnvelope'
```

## 1. 2-Hour Relay Message & Byte Envelope (`TestScreenLaneRelay2HourMessageEnvelope`)

Configuration:
- Relay encoder defaults (spec §3.4): `max_size=1024`, `max_fps=20`, `video_bit_rate=1000000` (6,250 B/frame average H.264 payload at 20 fps continuous motion).
- Encrypted WebSocket wire overhead per `EncryptedConn` frame: `24 B` fixed header + `len(lease_id)` (`12 B` for `sl-scrlane01`) + `16 B` AES-GCM tag = `52 B` (plus `30 B` `device-slot-screen/1` `RecordVideo` prefix = `82 B` total framing overhead per video frame).
- Interactive workload during the 3-second continuous-motion capture: `60` video frames at 20 fps, `3` interactive `RecordInput` key events (piggybacking cumulative video credits), `1` authenticated `echo` RTT probe, `3`-frame E2EE handshake, initial `RecordHello`, and `RecordControl{op:"stream"}`.

### Measured Encrypted WebSocket Counts (3 s window, `2.904 s` wall clock)

| Metric | External WS Meter | Host `ScreenBudget` | Notes |
|---|---:|---:|---|
| Host -> Caller (`h2c`) encrypted WS frames | `66` | — | 1 handshake + hello + echo ack + 3 input acks + 60 video frames |
| Host -> Caller (`h2c`) encrypted WS bytes | `380,842 B` | — | `5,770.3 B/frame` avg (includes small control/ack frames) |
| Caller -> Host (`c2h`) encrypted WS frames | `19` | — | 2 handshake + echo + stream + rtt + 3 inputs + <= 4/s standalone credits |
| Caller -> Host (`c2h`) encrypted WS bytes | `1,807 B` | — | `95.1 B/frame` avg |
| **Total bidirectional encrypted WS frames** | **`85`** | **`85`** | Exact 1:1 parity between Worker-side meter and host `ScreenBudget` |
| **Total bidirectional encrypted WS bytes** | **`382,649 B`** | **`382,649 B`** | Exact byte-for-byte parity (`0 B` drift) |

### Full 2-Hour (`7,200 s`) Envelope vs Cloudflare Worker Channel Caps

Using the measured encrypted WebSocket per-frame wire cost and worst-case continuous motion (`20 fps` with zero static-screen pauses, and full `4/s` standalone credits with zero credit piggybacking):

| Component | 2 h Frames | 2 h Wire Bytes | Cap | Utilization |
|---|---:|---:|---:|---:|
| Video (`h2c`, 20 fps x 7,200 s) | `144,000` | `~830.9 MB` (at `5,770.3 B` avg) / `~911.8 MB` (at full `6,332 B`/video frame) | — | — |
| Standalone credits (`c2h`, <= 4/s x 7,200 s) | `28,800` | `~2.74 MB` (`95.1 B`/frame) | — | — |
| Handshake + setup (`h2c` + `c2h`) | `10` | `~1.5 KB` | — | — |
| **2 h Continuous-Motion Total** | **`172,810`** | **`833.7 MB` (measured mix) / `914.5 MB` (full 6,250 B every frame)** | **`200,000` frames / `1,073,741,824 B` (1 GiB)** | **`86.4%` frames / `77.6%–85.2%` bytes** |
| Remaining headroom for input, acks, fragments, resets | **`27,190` frames** | **`159–240 MB`** | — | Comfortable margin; static screens emit 0 frames after 1 repeat |

Per-lease enforcement (`TestScreenLaneRelayPerLeaseBudgetAndReopen`):
- Host `ScreenBudget` tracks exact bidirectional wire frames and wire bytes across all screen generations on a lease, reserving `2` frames / `4 KiB` for clean terminal delivery and pre-reserving the `3`-frame / `1 KiB` handshake floor before replying `{ok:true}` to `open_screen` (so failed handshakes stay charged and reopens with insufficient remainder fail cleanly with `screen_budget_exhausted` without dialing a new WebSocket). Every `RecordEnd` frame (including startup failure and normal close) is charged against `[maxFrames, maxBytes]`.
- Hitting the ceiling terminates only the screen session (with clean device `scrcpy-server` + jar teardown) while the lease and ADB tunnel remain active; explicit Caller reopen (`screen-2`) is refused immediately with `screen_budget_exhausted` and never raises the per-lease cap.

## 2. Single-WebSocket Relay Saturation Test (`TestScreenLaneRelaySaturationInputLatency`)

To verify spec §3.4's rule (*"One full-duplex relay `screen` WS carries video h2c and input c2h. If the saturation test shows input or ack latency suffering behind video, split input onto a second `screen-input` channel"*):

- Relay link simulation: shared `150 KB/s` (`1.2 Mbps`) per-direction serialization bandwidth bucket across BOTH `/v1/data?channel=screen` AND `/v1/data?channel=data`, plus `15 ms` pipelined one-way propagation delay (`~35.1 ms` idle echo RTT).
- Concurrent load:
  - Continuous `20 fps` / `1 Mbps` (`6,250 B` payload/frame) video stream on `/v1/data?channel=screen` (`45` delivered frames, `80` `h2c` encrypted WS frames, `42` `c2h` encrypted WS frames).
  - Concurrent continuous bulk ADB upload on `/v1/data?channel=data` (`shell:bulk_sink`, `257,595 B` encrypted WS bytes total, `212,992 B` of app-layer `Write` completions overlapping strictly inside the 25-sample input timing window).
- Host relay writer (`internal/screen/tunnel_bridge.go`): single priority writer where `hiCh` (`RecordAck`, `RecordHello`, `RecordEnd`) drains all already-queued acks ahead of every `vidCh` (`RecordVideo`) write (at most one in-flight video write ahead of a newly arriving ack), bounded by `screen.Session`'s RTT-sized `CreditWindow` and `ProducerQueueCapacity=4`.

### Measured Input -> Ack Latency (`25` samples under shared-link saturation)

| Metric | Measured |
|---|---:|
| Idle baseline echo RTT | `35.1 ms` |
| Saturated `input -> ack` p50 | `69.1 ms` (`+34.0 ms` over RTT; < 1 single 42 ms video frame serialization slot) |
| Saturated `input -> ack` p95 | `90.3 ms` (`+55.2 ms` over RTT; vs `1,645 ms` p95 / `4,546 ms` max over v0.4.0 relay smux) |
| Saturated `input -> ack` max | `115.8 ms` |

**Decision:** Input/ack latency stays well inside `RTT + 150 ms` under simultaneous 1 Mbps video saturation and overlapping shared-link bulk ADB traffic. Splitting input onto a second `screen-input` WebSocket channel is **not needed** for v0.5.0.
