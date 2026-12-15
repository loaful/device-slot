# v0.9.0 Goal 01 baseline: v0.8.2 on the hermetic impairment harness

This file records the v0.8.2 transport (product code at `6af6f46`, release
v0.8.2) on the §13 hermetic harness, before the v0.9.0 layer split and wire cut.
Every figure here is recorded, not gated. The v0.9.0 figures are in
`v090-01-wire-cut.md`.

## How it was measured

- Harness commit `3445c8b` on `epic/device-slot-v090-g1/s1-harness`. The only
  product change since `6af6f46` is `lendUpstreamDialer` in `internal/cli/lend.go`,
  a test seam so `lend accept` can take the harness's fake upstream ADB dialer
  (the same override `share` already used). `de5c323` changes only harness
  teardown.
- Machine: Apple M5 Pro, 15 cores, macOS (Darwin 27.3), Go 1.27.5. The rows,
  the 300-run `-race` R1 set, and the 600 s runs ran at the same time, so the
  CPU was contended. The benchmark ran after the other baseline runs, while
  other test runs on the same machine may still have been active.
- Scripts: build `cli.test` and `cli-race.test` from the worktree, then run in
  `internal/cli`:

  ```bash
  DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_REPORT=rows.md cli.test \
    -test.run 'TestHarnessMatrixRows|TestHarnessX3PinFailureNeverFallsBack' -test.count=1
  DEVICE_SLOT_HARNESS_RUNS=300 DEVICE_SLOT_HARNESS_REPORT=r1.md cli-race.test \
    -test.run 'TestHarnessR1OwnerStop' -test.count=1
  DEVICE_SLOT_HARNESS_WINDOW=600s DEVICE_SLOT_HARNESS_RUNS=1 DEVICE_SLOT_HARNESS_REPORT=long.md cli.test \
    -test.run 'TestHarnessMatrixRows/(L0|X1|X2)$' -test.count=1
  DEVICE_SLOT_RUN_BENCH=1 DEVICE_SLOT_HARNESS_REPORT=bench.md cli.test \
    -test.run 'TestHarnessTransportBenchmark' -test.count=1
  ```

  All four exited 0.

## Network model

The harness runs a real Owner (`lend accept`) and a real Caller (`borrow`) in one
process against an in-process broker, a fake upstream ADB server, and a fake
scrcpy-style device. Direct UDP goes through an in-process router; relay goes
through a TCP model.

| profile | RTT | jitter | bandwidth | loss |
|---|---|---|---|---|
| `lan` (L0 UDP) | 8 ms | 1 ms | 50 Mbit/s | 0 |
| `direct_p2p` (X1, X2, X3 UDP) | 70 ms | 5 ms | 20 Mbit/s | 0.2 % |
| `relay` (broker, every row) | 110 ms | 8 ms | 20 Mbit/s | 0.2 % |

Rows: L0 = LAN direct; X1 = WAN direct; X2 = all UDP dropped (no IPv6, no
TURN); X3a = Caller->Host UDP dropped once the Host's QUIC flight reached the
Caller; X3b = all UDP dropped once either side sent its first QUIC datagram;
X3pin = the Caller presents a Csk that differs from the ticket's pin.

Limits: relay loss is modeled as seeded loss of whole TCP segments, delayed by
one retransmission timeout, not as a kernel TCP stack. Bandwidth is modeled
as serialization delay per direction (each packet waits until the link is
free). The fake device emits synthetic frames every 33 ms and echoes taps.
TTFF runs from the Owner's consent click to the first video wire record the
Caller reads from `screen.sock`; it includes no H.264 decode or rendering.

## Rows L0, X1, X2, X3 (30 cold starts each, 10 s window)

| row | committed | path (fallback) | TTFF p50 / p95 / max ms | tap RTT p50 / p95 ms (median of runs) | taps seen | frame gap p95 / max ms | freezes > 1 s | relay data channels |
|---|---|---|---|---|---|---|---|---|
| L0 | 30/30 | direct_lan | 355.9 / 384.3 / 405.0 | 28.0 / 42.3 | 1980/1980 | 35.1 / 57.8 | 0 | 0 |
| X1 | 30/30 | direct_p2p | 850.2 / 998.0 / 1081.5 | 91.2 / 108.2 | 1974/1980 | 39.0 / 145.3 | 0 | 0 |
| X2 | 30/30 | relay (`ice_timeout`) | 5921.3 / 6123.7 / 6146.8 | 132.6 / 149.3 | 1945/1980 | 41.2 / 242.2 | 0 | 6 |
| X3a | 30/30 | relay (`quic_handshake_timeout`) | 4188.5 / 4382.0 / 4423.1 | 132.6 / 149.4 | 1947/1980 | 41.3 / 245.0 | 0 | 6 |
| X3b | 30/30 | relay (`quic_handshake_timeout`) | 4183.6 / 4374.2 / 4414.5 | 133.1 / 149.5 | 1948/1980 | 41.4 / 246.7 | 0 | 6 |

X3pin (wrong Caller pin): not committed; Caller error `approval_binding_failed`;
no fallback recorded; 0 relay data channels. The Owner's recorded cause is
`path_negotiation_lost` rather than a pin cause, so on v0.8.2 the Owner's
history does not say why the direct path failed.

## 600 s runs (one seeded run each)

| row | path (fallback) | TTFF ms | tap RTT p50 / p95 ms | taps seen | frame gap p95 / max ms | freezes > 1 s |
|---|---|---|---|---|---|---|
| L0 | direct_lan | 366.8 | 29.1 / 42.9 | 599/600 | 35.2 / 57.5 | 0 |
| X1 | direct_p2p | 858.7 | 92.5 / 109.6 | 599/600 | 39.2 / 151.4 | 0 |
| X2 | relay (`ice_timeout`) | 5942.8 | 131.9 / 149.3 | 580/600 | 41.4 / 1046.3 | 19 |

Over 600 s the relay path froze for more than 1 s 19 times and left 20 of 600
taps without a matched echo (unmatched at the Caller, not shown to be lost at
the device); the direct paths did not freeze.

## R1 Owner Stop (300 runs, `-race`)

Entries cycle Stop during the handshake, at Commit, and while active, on the
L0 (direct LAN) scenario; each runs at 0 % loss and with both the direct UDP
and the broker traffic frozen (100 %) from the click until the Stop returns.
Every (entry, loss) pair was hit 50 times.

| loss | runs | Stop request -> acknowledgement p50 / p95 / max ms |
|---|---|---|
| 0 % | 150 | 125.8 / 147.2 / 151.8 |
| 100 % | 150 | 1115.5 / 1136.8 / 1139.9 |

Post-acknowledgement events at the observed sinks: 0 in all 300 runs.

What this measures on v0.8.2, and what it does not:
- The click is the harness calling the control-socket helper
  (`adbadapter.RequestControlRevoke`), timed to its reply; it is not the full
  `lend stop` CLI. The GUI Stop calls the same handler but was not driven
  here.
- v0.8.2 answers the Stop only after its teardown sent `owner_revoked` on the
  ctl lane and waited for the peer's `terminal_ack`, bounded by
  `defaultTerminalNoticeTimeout` = 1 s (`internal/lend/worker.go:33`, teardown
  steps 3 and 5 at `worker.go:1118`). With a blackholed broker the reply
  therefore takes about 1.1 s. At 0 % loss the committed path is direct, and
  the reply takes about 125 ms; this file does not break that figure down
  further.
- The sinks are the Host's upstream ADB admissions, device writes and reads,
  and frames and lines delivered to the Caller. The Host's application-level
  payload sends (the witness added in Slice 2) did not exist yet, so a
  post-acknowledgement Host send that never reached a sink is not counted here.

## Transport benchmark (provisional)

`TestHarnessTransportBenchmark`: one 32 MiB bulk transfer each way through the Caller's scoped ADB socket over a
2 ms RTT path, 3 repetitions, median reported.

| path | upload MiB/s | download MiB/s |
|---|---|---|
| direct_lan | 289.4 | 292.9 |
| relay | 76.2 | 86.5 |

These numbers are machine-dependent. The before/after comparison in
`v090-01-wire-cut.md` reruns this benchmark on the v0.8.2 harness and on the
v0.9.0 tip back to back on the same machine, and that pair is the one to
compare.
