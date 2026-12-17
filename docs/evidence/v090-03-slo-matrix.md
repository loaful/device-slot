# v0.9.0 Goal 03 SLO matrix

This file records every spec §13 row on the hermetic harness, the spec §14
wire meters per relay grant, and every miss. All figures are synthetic: the
harness runs the fake scrcpy device, a fake upstream ADB, the in-process
broker, and the test-only UDP and WS/TCP impairment. None of them stands in
for device latency. The consented physical-device run is
`docs/evidence/v090-field-runbook.md` (operator est9) and has not run yet.

## How it was measured

- Machine: Apple M5 Pro, 15 cores, macOS (Darwin 27.3), Go 1.27.5, `-race`.
- Times are milliseconds unless a cell says otherwise. A timeout counts as a
  failure; a tap still unseen less than 1 s before the window ended is
  censored and reported, not counted (`hxTapObserve`).
- Two runs supply the figures, each tagged in the tables below:
  - **long-A** at `bf31cc3` (the S3 branch before its review fixes; it
    contains S1 at `3e733ef` and S2 at `5ac7401`):
    `DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_REPORT=<file> go test -race -count=1 -v -run TestHarness ./internal/cli`.
    It ran the 30 cold starts per TTFF row, 10 runs of each failover and
    governor row, 3 pipeline runs per row in 30 s windows (the default;
    `DEVICE_SLOT_HARNESS_WINDOW` was not set): 300 taps sent one per 100 ms,
    298-300 of them seen, on B1/L0p/X1p, and 120 taps one per 250 ms on B2,
    R1 x1000, and 3 runs of each wire row.
  - The pipeline rows measure at `screen.sock` (the harness's reader is the
    local socket client; tap-to-presented is the marker's first frame read
    there), not at a browser's presentation. Browser presentation is gated
    separately by `npm --prefix tests/screen-browser test` (Chromium e2e)
    and, on a real device, by the field runbook.
  - **tip**: the rows that changed after long-A, at the commit named in
    each table: the U1b2open release fix `0b67c7f`, the glitch margin
    `554c5b5`, and the broker channel meter `0532a96` and later.
- est9 waived the multi-hour reruns after the post-long-A fixes (operator
  hub:140, 2026-12-17). So these spec §13 measurement rules did not run in
  Goal 03:
  - 3 seeded 600 s runs per profile. The pipeline rows ran 30 s windows.
  - The 600 s P1a/P1b harness soak. Goal 02's soak stands,
    `docs/evidence/v090-02-failover.md` "D1-D3, U1, P1a, P1b".
  - A rerun of long-A on the tip.
- Rows from Goal 01/02 that Goal 03 did not change are re-verified at the
  tip by their gating tests (X5, F4, S1, the models); their per-run figures
  stand in `docs/evidence/v090-01-wire-cut.md` and
  `docs/evidence/v090-02-failover.md`.

Reproduce:

```bash
cd internal/cli
DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_REPORT=/tmp/hx.md go test -race -count=1 -v -timeout 420m -run 'TestHarness' .
DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_WINDOW=600s DEVICE_SLOT_HARNESS_REPORT=/tmp/hx.md go test -race -count=1 -v -timeout 300m -run 'TestHarnessPipelineRows' .   # the 600 s windows (not run in Goal 03)
DEVICE_SLOT_HARNESS_SOAK=1 go test -race -count=1 -v -timeout 40m -run 'TestHarnessGovernorSoak' .   # P1a/P1b 600 s (Goal 02)
cd ../.. && bash docs/models/run.sh
```

## Summary: every spec §13 row

| row | target (spec §13) | result | verdict | source |
|---|---|---|---|---|
| L0 | TTFF ≤1.5 s; p95 tap ≤120 ms; p95 gap ≤100 ms; 0 freezes >1 s; 0 broker channels | 30/30 direct_lan; TTFF p50/p95/max 363/398/419; worst per-run tap p95 46.9; worst gap p95 36.7 (max 55.2); 0 freezes; 0 broker channels | PASS | long-A |
| X1 | direct commit; TTFF ≤3.5 s; p95 ≤250 ms | 30/30 direct_p2p; TTFF 848/980/1085; worst tap p95 128.0 | PASS | long-A |
| X2 | relay; TTFF ≤4.5 s; no 5 s wait | 30/30 relay; TTFF 1649/1838/1858 | PASS | long-A |
| X3 | relay epoch 1 ≤4.5 s; no misclassified pin failure | X3a 30/30 relay, TTFF max 1877; X3b 30/30, max 1880; `TestHarnessX3PinFailureNeverFallsBack` passes | PASS | long-A, tip |
| X4 | epoch 1 = first Host-confirmed carrier; ≤2 commits | X4a/b/c 10/10 each committed relay first (TTFF max 1845/1837/1861); 1 commit per run; the later direct upgrade refused `cross_tier` by the shipped closed gate in 17/30 | PASS | long-A |
| X5 | TTFF ≤3.5 s turn_udp first; 0 TURN under forced direct | `TestX5TurnUDPFirstUnderHappyEyeballs`, `TestTurnUDPZeroAllocationsAndZeroCredReadsUnderForcedModes` pass | PASS | tip (figures: Goal 02) |
| F1 | detection 3-5 s for 5/15 s; lease alive; Live ≤3 s direct / ≤4 s relay; next shell 100%; EOF without replay | 0.5/2 s: no declaration, nothing changed; 5/15 s: detect ≤3.86 s (relay) / ≤4.12 s (direct); MTTR max 478 (relay 5 s), 1093 (relay 15 s), 240 (direct 5 s); shells 100/100 per row; in-flight streams EOF | PASS; recovery broker channels over §14 (see Misses) | long-A, tip |
| F2 | 31 s heals; ≥36 s ends `liveness_lost` at declaration + 30 s | 31 s healed (MTTR 978, 10/10 shells); 36 s ended `liveness_lost` at +30000.5 | PASS | long-A |
| F3 | detection and recovery per §8/§9 | screen/ctl/data/one-way 10/10 each recovered on relay, detect ≤4.86 s, MTTR max 433; model-covered cases pass (TLC) | PASS | long-A, tip |
| F4 | §6.3 behaviour; never two deliverable epochs | `TestLinkRecoversAfterLostAckThenLostCommit`, `TestLinkRecoversAfterTwoLostAcks`, `TestLinkStopBetweenGuardAndPublish`, `TestLinkHostJoinsLostCarrierHandlersBeforeTheNextEpoch`, `TestSessionCommitIdentityIncludesBase` pass; `EpochRegistry` models as expected | PASS | tip |
| D1 | degrade ≤5 s; glitch ≤250 ms where the §12 budget allows; 0 browser errors | closed gate (shipped): D1loss25/D1rtt250 refused `cross_tier` 10/10 with the path serving, decision ≤3.96 s; D1loss20 (near threshold, recorded) decision up to 6.95 s; open gate: D1rtt250open 10/10 cut, gaps 204-233; D1loss25open at tip 20/20 deferred `glitch_budget` | PASS with misses (see Misses) | long-A, tip `554c5b5` |
| D2 | candidate ≤ onset + 1.8 s; commit ≤ onset + 4.5 s; fresh frame ≤ onset + 5.5 s | 10/10 `switched stall relay`; candidate max 1797; decision max 3923; fresh max 4043 | PASS | long-A |
| D3 | 0 switches | 10/10 no governor activity | PASS | long-A |
| U1 | upgrade after qualification; glitch ≤250 ms | closed gate: 10/10 refused `cross_tier`; U1open: 10/10 upgraded, measured gaps 53-92; U1b2open (B2 at the governor): deferred 30/30 at tip | PASS | long-A, tip `0b67c7f` |
| P1a | 0 switches over 600 s | not rerun in Goal 03 (waived); Goal 02 soak: 0 | PASS (Goal 02) | Goal 02 |
| P1b | ≤2 non-outage commits in any 600 s | not rerun in Goal 03 (waived); Goal 02 soak within the ledger | PASS (Goal 02) | Goal 02 |
| B1 | p95 tiers 120/250/450; last-minute p95 within one refresh of the first; 0 freezes; p95 gap ≤100/150 | at `screen.sock`, 30 s windows: LAN: tap p95 56.7-57.7 (first/last third 57.9/25.2), gap p95 18.1, 0 freezes, 32 MiB upload 5.5 s; relay: tap p95 148-167, gap p95 58.1, 0 freezes, upload 30.1-30.8 s | PASS on the harness assertions (tiers, freezes, gaps, first/last-third drift); the 10 min window and its last-minute drift are unverified (not run, waived); browser presentation under load unverified until the field run | long-A |
| B2 | no unbounded queue; credit issuer not floored at 250 ms; deferred cuts counted | the gated B2 rows pass (bounded host queue, proxy credit issuer); B2r1 (1 Mbps) and B2r4 (4 Mbps) report the picture they can carry; U1b2open defers and counts the cut 30/30 | PASS; B2r1 picture figures listed | long-A, tip |
| R1 | click→access ≤500 ms (max); 0 post-barrier deliveries, writes or admissions | 1000 runs (5 entries x 0%/100% loss, 100 each): max 57.8 (p95 19.3 / 19.8); 0 post-barrier events; every entry hit its boundary 100/100 | PASS; 1 positive-control miss (see Misses) | long-A |
| S1 | fail closed; never a reachability fallback | the Goal 01 S1 cases (wrong pins, tampered transcript, replay/reorder, cross-attempt splice, mixed versions) pass at the tip | PASS | tip |
| Model | each removed guard has a counterexample | `docs/models/run.sh`: 31/31 configs as expected | PASS | tip |

## Misses

Accepting any of these as a known exception is est9's call.

1. **The 600 s measurement rule did not run in Goal 03.** The rule asks for
   3 seeded 600 s runs per profile; the pipeline rows ran 30 s windows,
   and the B1 10 min window and the P1 soak were not rerun. est9 waived the
   reruns (hub:140).
2. **Recovery holds more paired channels than make-before-break allows.**
   During a 15 s blackhole recovery the broker held up to 7 paired
   splices at once (6-7 over 3 runs), against the 6 that spec §14 allows a
   make-before-break overlap. The count includes the dead carrier's stale
   `c1`/`d1`/`v1` splices, which no close reaches during a blackhole.
   Pending sockets peak at 3, within "≤3 normally". The failover rows
   report these peaks and do not gate them (`0532a96`). Figures from
   before `e42b4ce` (8 pending / 10 paired) overcounted pending
   ("Broker channels").
3. **D1loss25open never cuts at 25% loss.** With the gate forced open
   (not the shipped default), the governor now defers all 20 degrades as
   `glitch_budget`. Before `554c5b5` it crossed 6/20, and `make gate` once
   measured a cut predicted at 245.2 ms at 252.5 ms, over the 250 ms budget.
   The 80 ms lossy-incumbent margin trades the crossings for the budget.
   Under the shipped closed gate the cut is refused as `cross_tier` either
   way.
4. **D1loss20 decides in up to 6.95 s.** This is the near-threshold
   variant (20% on the wire reads 13-21% per 1 s bin). Goal 02 records its
   decision time and does not gate it. The above-threshold rows decide in
   ≤3.96 s in long-A. Under `make gate`'s parallel load, D1loss25 once took
   6.95 s and failed its ≤5 s gate. Alone it takes 3.92-4.95 s over 10 runs:
   each 1 s bin that reads under 15% restarts the 4-bin run.
5. **B2r1's picture at 1 Mbps.** With 200 KiB IDRs every 4 s on a 1 Mbps
   relay, a run sees 8 freezes over 1 s, gaps up to 6.15 s, TTFF ~5.1 s,
   and 11-12 of 120 taps timed out. B2 asserts bounded queues and an
   unfloored credit issuer, which hold; these picture figures are what the
   link can carry, recorded and not gated. B2r4 (4 Mbps): TTFF ~3.05 s,
   2 freezes per run.
6. **R1 positive control, 1 of 1000.** Run 578 (relay-active, 100% loss):
   the held witness captured no pre-Stop payload (`held_chunks=0`), so
   that run's zero after the barrier proves less than the others. The
   barrier itself held: 4.8 ms click→access and 0 post-barrier events.
7. **U1b2open, 1 of 30 after the release fix.** The Host crossed to epoch
   2 on direct_lan without the Caller. Both sides declared the loss and
   recovered on epoch 3, and the lease ended `caller_released`; the row's
   "deferred, never cut" assertion failed. It did not reproduce in 20 debug
   runs.
8. **The c channel under a continuous drag lasts 88 min of a 2 h grant;
   ScreenBudget lasts at most 68 min.** Spec §14 predicted ≈99 min for the channel.
   The difference is the Host's 4 Hz `screen_tx` notes (Goal 02 media-stall
   confirmation), which §14's arithmetic omits. §14 already names
   ScreenBudget as the binding limit under heavy input.

## Wire meters per relay grant (spec §14)

At the tip (`0ed33ba`), 30 s windows at 20 fps relay, projected onto a 2 h
grant. Each channel's frame cap is 200,000 and its byte cap 1 GiB, both
peers summed (cf-broker `DATA_MAX_FRAMES`). "Lasts" is whichever cap runs
out first.

The ScreenBudget column is a bound. It reads the Owner's `close_report`
screen counters over the whole lease, which count the Host screen lane's
frames and payload bytes. The budget also charges the relay handshake, the
record framing and AEAD overhead, and frames admitted before a failed
write, and it keeps a 2-frame / 4 KiB reserve. The projection adds the
fixed charges (5 frames, 5 KiB) and prints `>=` for use and `<=` for the
lifetime. A row without the Owner's counters fails the gate.

The gate (`hxWireProblems`, `hxChannelProblems`) also requires the full
window observed, the 20 fps stream, the row's offered load, one `c`, at
most one `d` and one `v` channel and nothing else, and `c` within spec
§14's structure (liveness 4 + credits 4 + `screen_tx` 4 + the row's input
and acks, +10%).

#### Wire meter rows, relay 20 fps (2026-12-17T11:42:17Z)

| row | path | window_s | taps / moves sent | c msgs/s (per direction) | v msgs/s | d msgs/s | other msgs/s | c per 2 h: frames (% of 200k) / MiB (% of 1 GiB) | d per 2 h | v per 2 h | c / v channel lasts | ScreenBudget per 2 h (lower bound: Host screen lane counters + handshake + reserve) | broker channels: peak pending (longest) / paired; 429/1013/1008 |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| W1view | relay | 30.0 | 0 / 0 | 11.93 (c2h 5.90, h2c 6.03) | 20.00 | 0.00 | - | 85919 (43%) / 11 MiB (1%) | 0 (0%) / 0 MiB (0%) | 143998 (72%) / 181 MiB (18%) | 2 h (grant) / 2 h (grant) | >= 170623 (85%) / >= 173 MiB (17%); lasts <= 2 h (grant) | pending 2 (max 57.6) / paired 3; 429/1013/1008 0/0/0 (pending at peak: c:1 d:1) |
| W1tap | relay | 30.0 | 30 / 0 | 15.83 (c2h 7.87, h2c 7.97) | 20.00 | 0.00 | - | 113996 (57%) / 16 MiB (2%) | 0 (0%) / 0 MiB (0%) | 143995 (72%) / 181 MiB (18%) | 2 h (grant) / 2 h (grant) | >= 198172 (99%) / >= 175 MiB (17%); lasts <= 2 h (grant) | pending 2 (max 60.7) / paired 3; 429/1013/1008 0/0/0 (pending at peak: c:1 d:1) |
| W1drag | relay | 30.0 | 0 / 810 | 37.73 (c2h 26.80, h2c 10.93) | 20.00 | 0.00 | - | 271679 (136%) / 56 MiB (6%) | 0 (0%) / 0 MiB (0%) | 144000 (72%) / 181 MiB (18%) | 88 min / 2 h (grant) | >= 352718 (176%) / >= 194 MiB (19%); lasts <= 68 min | pending 2 (max 56.5) / paired 3; 429/1013/1008 0/0/0 (pending at peak: c:1 d:1) |


- Watching only (W1view): `c` uses 43% of its cap per 2 h; ScreenBudget at
  least 85%.
- A tap every second (W1tap): ScreenBudget at least 99% per 2 h. The bound
  does not show that W1tap outlasts the grant: the uncounted framing and
  AEAD overhead is on bytes, and frames are within 1% of the cap.
- A continuous 30 Hz drag (W1drag): MOVEs paced to 20 Hz with cumulative
  acks give `c` 37.8 msgs/s. The `c` channel lasts 88 min and ScreenBudget
  at most 68 min (Misses 8).
- The 600 s variant (`DEVICE_SLOT_HARNESS_WINDOW=600s`) was not run (Misses 1).
  long-A's 30 s rows at `bf31cc3` read the same `c`/`v` rates (per-run tables below).

## Broker channels (spec §14 meter)

The broker's `ChannelObserver` (test-only, nil in production) reports each
`/v1/data` channel reserved, paired, closed, and refused. Since `e42b4ce`
it reports reservations, departures and pairings under the broker's
rendezvous lock at the mutation they describe, so the observed occupancy is
the broker's own (`TestChannelObserverPendingPeakIsTheBrokers`). Before,
a departure arrived after the next reservation and read as one extra
pending channel. The `make gate` run at `3adc7cf` once read 8 pending and
10 paired, and `b24adae` read 7 pending (all `rv`). Those figures came from
the old ordering and are superseded by the runs below.

The harness keeps these per run:
- the peaks of pending sockets (stale ones included) and of paired splices;
- the longest pending time;
- the 429/1013/1008 counts;
- the per-class mix of pending channels at the peak.

Steady relay (the wire rows above): 2 pending at setup (`c`, `d`),
3 paired, 0 refusals.

Recovery at the tip (`0ed33ba`), 3 runs each:

#### Failover rows (2026-12-17T11:43:52Z)

| row | outage | recovered path | detect caller | detect host | MTTR (frame/input) | crossings | gens | in-flight stream | shells after | caller exit | owner cause | broker channels: peak pending (longest) / paired; 429/1013/1008 |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| F1relay5 | 5000.0 | relay | 3807.3 | 3879.2 | 444.0 (360.8/444.0) | 1 | 2 | EOF +3807.2 | 10/10 | 0 | caller_released | pending 3 (max 72.1) / paired 3; 429/1013/1008 0/0/1 (pending at peak: c:0 d:0 rd-0-1:1 rv:2 v:0) (1008 by class: rv:1) |
| F1relay5 | 5000.0 | relay | 3860.3 | 3880.9 | 445.4 (359.7/445.4) | 1 | 2 | EOF +3860.2 | 10/10 | 0 | caller_released | pending 3 (max 22.5) / paired 3; 429/1013/1008 0/0/0 (pending at peak: c:0 d:0 rd-0-0:1 rd-0-1:0 rv:1 v:1) |
| F1relay5 | 5000.0 | relay | 3858.3 | 3879.0 | 440.1 (367.5/440.1) | 1 | 2 | EOF +3858.3 | 10/10 | 0 | caller_released | pending 2 (max 22.7) / paired 3; 429/1013/1008 0/0/1 (pending at peak: c:1 d:1) (1008 by class: rv:1) |
| F1relay15 | 15000.0 | relay | 3848.5 | 3869.8 | 931.4 (885.1/931.4) | 1 | 2 | EOF +3848.3 | 10/10 | 0 | caller_released | pending 3 (max 557.3) / paired 6; 429/1013/1008 0/0/17 (pending at peak: c:0 d:0 rv:3 v:0) (1008 by class: rv:17) |
| F1relay15 | 15000.0 | relay | 3842.3 | 3863.3 | 698.2 (639.4/698.2) | 1 | 2 | EOF +3842.2 | 10/10 | 0 | caller_released | pending 3 (max 30.0) / paired 6; 429/1013/1008 0/0/11 (pending at peak: c:0 d:0 rv:3 v:0) (1008 by class: rv:11) |
| F1relay15 | 15000.0 | relay | 3851.6 | 3823.9 | 642.3 (558.0/642.3) | 1 | 2 | EOF +3851.4 | 10/10 | 0 | caller_released | pending 3 (max 28.8) / paired 7; 429/1013/1008 0/0/11 (pending at peak: c:0 d:0 rv:3 v:0) (1008 by class: rv:11) |


- A 5 s blackhole: 2-3 pending, 3 paired, at most one 1008.
- A 15 s blackhole: 3 pending at the peak (the `rv` recovery ladder's
  {base, base+1, base+2}), within spec §14's "≤3 pending sockets
  normally". The paired peak is 6-7 (Misses 2). It includes the dead
  carrier's `c1`/`d1`/`v1` splices, which the broker holds until a close
  reaches it.

Make-before-break at the tip (`0ed33ba`), U1b2open, 3 runs. The governor
rows gate ≤6 pending and ≤6 paired:

#### Governor rows (2026-12-17T11:45:57Z)

| row | path | candidate after onset | decision after onset | decision | crossings | fresh frame after onset | predicted / measured cut gap | deferred | captures | owner cause | broker channels: peak pending (longest) / paired; 429/1013/1008 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| U1b2open | relay | -19049.0 | 4953.3 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released | pending 2 (max 20001.1) / paired 4; 429/1013/1008 0/0/82 (pending at peak: c:1 d:1) (1008 by class: g:82) |
| U1b2open | relay | -19046.0 | 4955.6 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released | pending 2 (max 20002.0) / paired 4; 429/1013/1008 0/0/82 (pending at peak: c:1 d:1) (1008 by class: g:82) |
| U1b2open | relay | -19055.3 | 4946.6 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released | pending 2 (max 20001.0) / paired 4; 429/1013/1008 0/0/82 (pending at peak: c:1 d:1) (1008 by class: g:82) |

- U1b2open: 2 pending, 4 paired. Each run has 82 1008s, all on the `gs-`
  signaling ladder: the ghost-retry rule (`internal/tunnel/rendezvous.go`,
  Rendezvous.tla) redials a slot this side may still hold until the 20 s
  pending TTL, which is also the longest pending time (20.0 s, under the
  gate's 21 s).

## Post-fix rows at the tip

| row | commit | runs | result |
|---|---|---|---|
| U1b2open | `0b67c7f` | 30 (10 + 20) | 29 deferred `glitch_budget` with the incumbent serving, 0 crossings, all 30 ended `caller_released`; 1 run (Misses 7) crossed on recovery after a relay carrier loss. Before the fix, 3/10 (long-A) and 6/10 ended `liveness_lost`: the Caller's teardown closed the viewer, the deferred cut became exempt, and the Host crossed to an epoch `caller_released` never reached |
| D1loss25open | `554c5b5` | 20 | 20 deferred `glitch_budget`, 0 crossings (Misses 3). At `3e733ef` with the 60 ms margin: 14/20 deferred, 6 crossed with gaps 218-244, and one `make gate` cut at 252.5 ms (predicted 245.2) |
| D1loss25 | `b24adae` | 10 alone | refused `cross_tier` 10/10, decision 3.92-3.96 s (one at 4.95 s). Under `make gate`'s parallel load it once decided at 6.95 s and failed its ≤5 s gate: each 1 s bin that reads under 15% restarts the 4-bin run (Goal 02 loss meter, Found). The next `make gate` passed |
| F1relay5, F1relay15 | `b24adae` | 3 each | see "Broker channels" |

## Readiness

All at `d65cbcb`, the S3 tip after the final review fixes. The commit
after it edits only this section.

| check | result |
|---|---|
| `make gate` | PASS (`verify-cli-contract: PASS (372 checks)`). One earlier run at `b24adae` failed on D1loss25 (see "Post-fix rows") and the next passed |
| `npm --prefix tests/screen-browser test` | PASS: 81 conformance/shell/decoder, 18 Chromium e2e |
| `npm --prefix deploy/cf-broker test` | PASS: 70 unit, 6 page |
| `go test -count=1 ./internal/cli -run TestSkillDoesNotDrift` | PASS |
| `docs/models/run.sh` | 31/31 configs as expected (at `b24adae`; no model input changed since) |
| `make dist` | PASS twice from the clean tree: four tarballs and `SHA256SUMS`. The binaries are reproducible (darwin/arm64 `5f01388d…` both times). The tarballs differ only in tar/gzip timestamps (`scripts/dist.sh`, pre-existing). Names carry the Makefile fallback `v0.8.2` until est9 tags v0.9.0. `docs/evidence` is not in the tarballs |
| field run (`v090-field-runbook.md`) | not run: needs est9 and a physical phone |

## Per-run tables (long-A, `bf31cc3`)

Every run of every row, as the harness printed it.

#### Grace rows (2026-12-17T04:43:15Z)

| row | outage | detect caller | detect host | end caller | end host | crossings | MTTR | shells after | caller exit | owner cause |
|---|---|---|---|---|---|---|---|---|---|---|
| F2relay31 | 31000.0 | 3803.8 | 3874.8 | 0.0  | 0.0  | 1 | 978.0 | 10/10 | 0 | caller_released |
| F2relay36 | 36000.0 | 3849.6 | 3822.8 | 30000.5 liveness_lost | 30000.5 liveness_lost | 0 | 0.0 | 0/10 | 0 | liveness_lost |

#### Failover rows (2026-12-17T04:44:45Z)

| row | outage | recovered path | detect caller | detect host | MTTR (frame/input) | crossings | gens | in-flight stream | shells after | caller exit | owner cause |
|---|---|---|---|---|---|---|---|---|---|---|---|
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 150.1 (94.3/150.1) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 150.5 (96.8/150.5) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 149.7 (94.7/149.7) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 153.6 (96.3/153.6) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 153.7 (95.0/153.7) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 150.7 (94.3/150.7) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 151.1 (98.3/151.1) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 152.3 (95.1/152.3) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 160.4 (96.2/160.4) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay0.5 | 500.0 |  | 0.0 | 0.0 | 152.4 (94.2/152.4) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 132.9 (54.5/132.9) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 133.2 (54.0/133.2) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 136.3 (52.7/136.3) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 132.3 (54.5/132.3) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 134.0 (53.7/134.0) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 104.2 (54.8/104.2) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 134.4 (53.0/134.4) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 102.7 (55.4/102.7) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 115.6 (55.0/115.6) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay2 | 2000.0 |  | 0.0 | 0.0 | 133.0 (54.9/133.0) | 0 | 1 | survived | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3799.4 | 3873.1 | 435.5 (356.9/435.5) | 1 | 2 | EOF +3799.1 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3792.3 | 3865.5 | 467.9 (395.7/467.9) | 1 | 2 | EOF +3792.0 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3797.0 | 3868.2 | 478.1 (401.1/478.1) | 1 | 2 | EOF +3796.9 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3826.9 | 3799.9 | 433.5 (386.8/433.5) | 1 | 2 | EOF +3826.5 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3788.7 | 3811.1 | 435.2 (371.7/435.2) | 1 | 2 | EOF +3788.6 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3837.1 | 3859.8 | 437.5 (376.7/437.5) | 1 | 2 | EOF +3836.7 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3822.5 | 3793.7 | 426.5 (364.7/426.5) | 1 | 2 | EOF +3822.3 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3843.5 | 3865.8 | 431.6 (369.4/431.6) | 1 | 2 | EOF +3843.5 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3851.5 | 3871.5 | 435.5 (387.5/435.5) | 1 | 2 | EOF +3851.2 | 10/10 | 0 | caller_released |
| F1relay5 | 5000.0 | relay | 3850.4 | 3871.8 | 436.0 (371.7/436.0) | 1 | 2 | EOF +3850.3 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3788.1 | 3860.0 | 627.3 (565.5/627.3) | 1 | 2 | EOF +3787.9 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3845.1 | 3866.4 | 1093.1 (1018.3/1093.1) | 1 | 2 | EOF +3844.9 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3850.8 | 3872.3 | 730.3 (662.4/730.3) | 1 | 2 | EOF +3850.6 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3843.0 | 3867.2 | 564.8 (505.4/564.8) | 1 | 2 | EOF +3842.9 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3854.3 | 3876.3 | 701.5 (632.5/701.5) | 1 | 2 | EOF +3854.0 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3805.0 | 3825.4 | 703.7 (636.1/703.7) | 1 | 2 | EOF +3804.6 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3857.6 | 3880.3 | 973.7 (900.2/973.7) | 1 | 2 | EOF +3857.4 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3853.9 | 3825.1 | 996.6 (917.0/996.6) | 1 | 2 | EOF +3853.8 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3853.8 | 3826.3 | 931.8 (867.5/931.8) | 1 | 2 | EOF +3853.5 | 10/10 | 0 | caller_released |
| F1relay15 | 15000.0 | relay | 3845.8 | 3869.1 | 1061.9 (1013.7/1061.9) | 1 | 2 | EOF +3845.8 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 3118.4 | 3163.6 | 206.3 (191.3/206.3) | 1 | 2 | EOF +3017.9 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 4108.6 | 3104.0 | 204.7 (186.1/204.7) | 1 | 2 | EOF +4008.0 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 3119.3 | 3115.1 | 206.8 (188.7/206.8) | 1 | 2 | EOF +3018.8 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 3116.0 | 3161.8 | 236.6 (189.5/236.6) | 1 | 2 | EOF +3015.4 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 3115.3 | 3160.7 | 206.1 (185.1/206.1) | 1 | 2 | EOF +3015.2 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 4069.8 | 3165.3 | 205.8 (189.8/205.8) | 1 | 2 | EOF +3969.3 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 3065.6 | 3110.1 | 239.1 (188.8/239.1) | 1 | 2 | EOF +2965.2 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 3117.1 | 3111.8 | 206.3 (189.5/206.3) | 1 | 2 | EOF +3016.8 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 4120.7 | 3116.8 | 207.2 (187.4/207.2) | 1 | 2 | EOF +4020.3 | 10/10 | 0 | caller_released |
| F1auto5 | 5000.0 | direct_lan | 4079.1 | 4074.1 | 237.7 (195.0/237.7) | 1 | 2 | EOF +3978.8 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 4069.0 | 3114.7 | 240.2 (197.8/240.2) | 1 | 2 | EOF +3968.0 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 3114.5 | 3110.8 | 239.4 (191.9/239.4) | 1 | 2 | EOF +3014.5 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 4078.8 | 4074.3 | 205.8 (185.2/205.8) | 1 | 2 | EOF +3978.0 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 4113.2 | 3159.6 | 239.6 (196.7/239.6) | 1 | 2 | EOF +4012.7 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 3081.7 | 4075.0 | 240.4 (203.5/240.4) | 1 | 2 | EOF +2980.8 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 3131.5 | 3078.0 | 239.6 (191.0/239.6) | 1 | 2 | EOF +3031.2 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 3117.1 | 3110.2 | 238.7 (212.7/238.7) | 1 | 2 | EOF +3016.5 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 3128.4 | 3122.4 | 208.1 (189.4/208.1) | 1 | 2 | EOF +3028.2 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 4121.6 | 3118.5 | 207.4 (191.6/207.4) | 1 | 2 | EOF +4021.1 | 10/10 | 0 | caller_released |
| F1direct5 | 5000.0 | direct_lan | 3069.9 | 3114.9 | 206.5 (190.2/206.5) | 1 | 2 | EOF +2969.2 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4394.0 | 4393.7 | 201.7 (144.2/201.7) | 1 | 2 | EOF +4394.0 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4392.2 | 4392.0 | 228.5 (144.3/228.5) | 1 | 2 | EOF +4392.2 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4394.0 | 4393.5 | 196.6 (145.2/196.6) | 1 | 2 | EOF +4393.7 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4394.5 | 4394.1 | 196.9 (141.4/196.9) | 1 | 2 | EOF +4394.3 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4111.0 | 4110.7 | 227.2 (146.9/227.2) | 1 | 2 | EOF +4110.9 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4142.6 | 4141.8 | 197.9 (144.1/197.9) | 1 | 2 | EOF +4142.2 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4395.1 | 4394.5 | 201.8 (143.6/201.8) | 1 | 2 | EOF +4394.9 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4392.1 | 4391.6 | 196.3 (143.3/196.3) | 1 | 2 | EOF +4391.9 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4390.8 | 4390.2 | 202.9 (142.0/202.9) | 1 | 2 | EOF +4390.5 | 10/10 | 0 | caller_released |
| F3screen | 6000.0 | relay | 4397.0 | 4396.4 | 207.4 (148.8/207.4) | 1 | 2 | EOF +4396.9 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 3807.1 | 4807.6 | 101.0 (33.9/101.0) | 1 | 2 | EOF +3806.8 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 4844.5 | 3833.1 | 110.4 (43.8/110.4) | 1 | 2 | EOF +3844.0 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 4842.8 | 3831.4 | 102.2 (35.6/102.2) | 1 | 2 | EOF +3842.0 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 3809.9 | 4810.8 | 100.5 (34.4/100.5) | 1 | 2 | EOF +3809.5 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 3803.9 | 4804.3 | 100.6 (34.0/100.6) | 1 | 2 | EOF +3803.7 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 4845.6 | 3828.4 | 101.1 (35.7/101.1) | 1 | 2 | EOF +3845.3 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 4838.6 | 3827.7 | 103.1 (35.5/103.1) | 1 | 2 | EOF +3838.1 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 3859.5 | 4860.1 | 101.6 (35.3/101.6) | 1 | 2 | EOF +3859.2 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 3853.2 | 4853.7 | 97.5 (31.2/97.5) | 1 | 2 | EOF +3853.0 | 10/10 | 0 | caller_released |
| F3ctl | 6000.0 | relay | 3852.8 | 4853.5 | 107.9 (41.4/107.9) | 1 | 2 | EOF +3852.5 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4380.4 | 4379.9 | 101.6 (34.2/101.6) | 1 | 2 | EOF +4380.2 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4382.9 | 4382.3 | 102.9 (36.5/102.9) | 1 | 2 | EOF +4382.7 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4378.8 | 4378.3 | 101.6 (35.8/101.6) | 1 | 2 | EOF +4378.7 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4378.3 | 4377.9 | 106.9 (41.0/106.9) | 1 | 2 | EOF +4378.2 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4375.8 | 4375.0 | 98.9 (32.1/98.9) | 1 | 2 | EOF +4375.7 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4376.9 | 4376.5 | 96.8 (31.6/96.8) | 1 | 2 | EOF +4376.7 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4376.9 | 4376.5 | 102.4 (35.4/102.4) | 1 | 2 | EOF +4376.7 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4381.5 | 4378.6 | 106.0 (38.0/106.0) | 1 | 2 | EOF +4381.7 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4425.7 | 4425.3 | 107.5 (41.0/107.5) | 1 | 2 | EOF +4425.6 | 10/10 | 0 | caller_released |
| F3data | 6000.0 | relay | 4379.0 | 4378.6 | 103.6 (34.8/103.6) | 1 | 2 | EOF +4378.8 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3843.1 | 3867.3 | 391.3 (331.1/391.3) | 1 | 2 | EOF +3842.8 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3828.8 | 3828.2 | 395.1 (328.2/395.1) | 1 | 2 | EOF +3828.5 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3832.2 | 3831.8 | 399.0 (349.1/399.0) | 1 | 2 | EOF +3832.0 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3855.9 | 3877.6 | 396.8 (336.6/396.8) | 1 | 2 | EOF +3855.5 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3826.3 | 3826.1 | 431.9 (361.3/431.9) | 1 | 2 | EOF +3826.0 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3796.3 | 3817.1 | 427.6 (365.7/427.6) | 1 | 2 | EOF +3796.0 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3797.2 | 3818.5 | 432.8 (357.5/432.8) | 1 | 2 | EOF +3796.6 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3806.6 | 3827.6 | 399.6 (339.6/399.6) | 1 | 2 | EOF +3806.0 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3802.9 | 3824.7 | 394.2 (334.4/394.2) | 1 | 2 | EOF +3802.4 | 10/10 | 0 | caller_released |
| F3oneway | 6000.0 | relay | 3825.2 | 3824.8 | 397.9 (348.3/397.9) | 1 | 2 | EOF +3824.2 | 10/10 | 0 | caller_released |

#### Governor rows (2026-12-17T05:11:49Z)

| row | path | candidate after onset | decision after onset | decision | crossings | fresh frame after onset | predicted / measured cut gap | deferred | captures | owner cause |
|---|---|---|---|---|---|---|---|---|---|---|
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss10 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss15 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 2946.7 | 4948.7 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 2951.2 | 4951.7 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 1941.1 | 3941.4 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 1952.0 | 3952.6 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 1956.4 | 3956.7 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 1957.4 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 1959.8 | 3959.3 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 2953.1 | 4953.3 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 4952.5 | 6952.6 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss20 | direct_lan | 2956.1 | 4956.0 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1951.8 | 3952.2 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1958.1 | 3958.6 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1956.4 | 3956.6 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1947.2 | 3948.0 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1949.3 | 3949.5 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1957.9 | 3958.4 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1958.5 | 3958.7 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1954.0 | 3954.0 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1947.0 | 3947.2 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25 | direct_lan | 1959.7 | 3960.3 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1951.2 | 3950.9 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1956.5 | 3957.0 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1956.7 | 3956.9 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1957.9 | 3958.2 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1953.8 | 3954.1 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1955.5 | 3955.2 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1957.0 | 3956.4 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1947.1 | 3947.0 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1956.7 | 3957.3 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1rtt250 | direct_lan | 1954.9 | 3955.3 | refused degrade relay (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D1loss25open | direct_lan | 1955.2 | 3955.3 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1953.8 | 7597.2 | switched degrade relay | 1 | 7702.0 | 243.4 / 248.6 | 1 | 2 | caller_released |
| D1loss25open | direct_lan | 1958.4 | 3958.0 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1951.0 | 3951.1 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1955.2 | 3955.2 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1955.0 | 3955.4 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1955.7 | 3955.7 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1957.2 | 3957.3 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1956.7 | 3956.7 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1loss25open | direct_lan | 1955.3 | 3955.4 | deferred degrade relay (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| D1rtt250open | direct_lan | 1931.9 | 4075.6 | switched degrade relay | 1 | 4169.6 | 213.5 / 224.0 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1930.3 | 4072.5 | switched degrade relay | 1 | 4169.3 | 212.8 / 225.1 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1943.6 | 4086.9 | switched degrade relay | 1 | 4190.7 | 222.9 / 212.9 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1949.8 | 4092.7 | switched degrade relay | 1 | 4185.5 | 194.4 / 205.6 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1959.6 | 4103.1 | switched degrade relay | 1 | 4212.2 | 207.9 / 233.3 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1942.7 | 4086.7 | switched degrade relay | 1 | 4182.6 | 221.8 / 203.7 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1950.9 | 4092.4 | switched degrade relay | 1 | 4198.4 | 195.9 / 217.3 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1955.4 | 4098.8 | switched degrade relay | 1 | 4191.0 | 199.9 / 209.7 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1951.7 | 4096.0 | switched degrade relay | 1 | 4195.7 | 197.9 / 214.7 | 0 | 2 | caller_released |
| D1rtt250open | direct_lan | 1958.0 | 4101.5 | switched degrade relay | 1 | 4201.1 | 203.5 / 221.8 | 0 | 2 | caller_released |
| D2 | direct_lan | 1794.3 | 3920.2 | switched stall relay | 1 | 4031.5 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1796.6 | 3922.2 | switched stall relay | 1 | 4030.5 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1794.3 | 3920.6 | switched stall relay | 1 | 4028.8 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1792.4 | 3918.8 | switched stall relay | 1 | 4028.7 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1793.1 | 3918.5 | switched stall relay | 1 | 4034.7 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1795.1 | 3922.1 | switched stall relay | 1 | 4036.2 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1793.5 | 3921.0 | switched stall relay | 1 | 4034.2 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1792.9 | 3919.4 | switched stall relay | 1 | 4031.6 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1795.5 | 3920.9 | switched stall relay | 1 | 4042.9 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D2 | direct_lan | 1794.5 | 3922.9 | switched stall relay | 1 | 4033.8 | 0.0 / 0.0 | 0 | 2 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| D3 | direct_lan | 0.0 | 0.0 | - | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19199.7 | 3801.2 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19193.5 | 3807.3 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19206.1 | 3794.5 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19204.6 | 3796.7 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19204.7 | 3795.8 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19199.5 | 3801.0 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19205.9 | 3794.6 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19204.5 | 3796.3 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19198.5 | 3803.0 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1 | relay | -19204.6 | 3796.4 | refused upgrade direct_lan (cross_tier) | 0 | 0.0 | 0.0 / 0.0 | 0 | 1 | caller_released |
| U1open | relay | -19204.8 | 3806.7 | switched upgrade direct_lan | 1 | 3858.1 | 187.5 / 89.6 | 0 | 2 | caller_released |
| U1open | relay | -19204.6 | 3807.8 | switched upgrade direct_lan | 1 | 3868.0 | 184.9 / 65.4 | 0 | 2 | caller_released |
| U1open | relay | -19197.8 | 3812.4 | switched upgrade direct_lan | 1 | 3852.4 | 181.8 / 72.1 | 0 | 2 | caller_released |
| U1open | relay | -19202.8 | 3809.6 | switched upgrade direct_lan | 1 | 3866.6 | 182.3 / 91.5 | 0 | 2 | caller_released |
| U1open | relay | -19201.2 | 3808.2 | switched upgrade direct_lan | 1 | 3860.1 | 174.7 / 75.2 | 0 | 2 | caller_released |
| U1open | relay | -19206.6 | 3808.0 | switched upgrade direct_lan | 1 | 3853.4 | 187.0 / 53.1 | 0 | 2 | caller_released |
| U1open | relay | -19204.0 | 3807.4 | switched upgrade direct_lan | 1 | 3854.4 | 183.2 / 79.7 | 0 | 2 | caller_released |
| U1open | relay | -19203.4 | 3810.6 | switched upgrade direct_lan | 1 | 3860.8 | 172.3 / 75.5 | 0 | 2 | caller_released |
| U1open | relay | -19208.8 | 3801.0 | switched upgrade direct_lan | 1 | 3848.2 | 184.9 / 80.0 | 0 | 2 | caller_released |
| U1open | relay | -19199.2 | 3809.9 | switched upgrade direct_lan | 1 | 3853.1 | 184.1 / 76.9 | 0 | 2 | caller_released |
| U1b2open | relay | -19042.9 | 4958.0 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| U1b2open | relay | -19020.6 | 4980.1 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| U1b2open | relay | -19058.5 | 4942.5 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| U1b2open | relay | -19049.3 | 4951.6 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| U1b2open | relay | -19039.3 | 4961.1 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | liveness_lost |
| U1b2open | relay | -19043.7 | 4957.1 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | liveness_lost |
| U1b2open | relay | -19048.2 | 4952.7 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| U1b2open | relay | -19041.2 | 4959.0 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |
| U1b2open | relay | -19032.5 | 4968.4 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | liveness_lost |
| U1b2open | relay | -19039.2 | 4961.4 | deferred upgrade direct_lan (glitch_budget) | 0 | 0.0 | 0.0 / 0.0 | 1 | 1 | caller_released |

#### Pipeline rows (2026-12-17T06:05:45Z)

| row | path | ttff_ms | tap p50 / p95 / max ms | taps seen/sent | p95 first/last third ms | gap p95 / max ms | freezes>1s | frame age p95 / max (after resume) ms | upload_ms | stall resume -> fresh ms | crossings |
|---|---|---|---|---|---|---|---|---|---|---|---|
| L0p | direct_lan | 382.5 | 22.3 / 23.1 / 24.1 | 299/300 (0 timed out, 1 censored) | 23.1 / 23.1 | 18.1 / 74.9 | 0 | 6.0 / 15.8 | 0.0 | 0.0 | 0 |
| L0p | direct_lan | 377.0 | 23.8 / 24.8 / 25.9 | 299/300 (0 timed out, 1 censored) | 24.9 / 24.7 | 18.1 / 46.5 | 0 | 6.0 / 15.1 | 0.0 | 0.0 | 0 |
| L0p | direct_lan | 350.3 | 22.6 / 23.5 / 33.1 | 299/300 (0 timed out, 1 censored) | 23.6 / 23.4 | 18.0 / 38.1 | 0 | 6.0 / 27.4 | 0.0 | 0.0 | 0 |
| X1p | direct_p2p | 873.1 | 82.2 / 85.2 / 163.8 | 299/300 (0 timed out, 1 censored) | 84.6 / 85.6 | 22.5 / 108.7 | 0 | 41.3 / 173.0 | 0.0 | 0.0 | 0 |
| X1p | direct_p2p | 895.5 | 88.3 / 93.7 / 168.0 | 299/300 (0 timed out, 1 censored) | 107.7 / 93.6 | 22.4 / 116.8 | 0 | 41.6 / 164.8 | 0.0 | 0.0 | 0 |
| X1p | direct_p2p | 858.3 | 83.1 / 86.2 / 166.4 | 299/300 (0 timed out, 1 censored) | 86.0 / 97.2 | 22.7 / 108.5 | 0 | 41.7 / 172.2 | 0.0 | 0.0 | 0 |
| B1lan | direct_lan | 337.4 | 24.5 / 57.7 / 74.5 | 299/300 (0 timed out, 1 censored) | 57.9 / 25.2 | 18.0 / 28.7 | 0 | 5.8 / 17.9 | 5519.0 | 0.0 | 0 |
| B1lan | direct_lan | 374.0 | 24.3 / 56.7 / 74.0 | 299/299 (0 timed out, 0 censored) | 57.0 / 25.1 | 18.0 / 19.2 | 0 | 6.1 / 14.9 | 5517.1 | 0.0 | 0 |
| B1lan | direct_lan | 370.5 | 24.4 / 57.2 / 73.7 | 299/300 (0 timed out, 1 censored) | 57.5 / 25.3 | 18.1 / 26.7 | 0 | 6.0 / 14.6 | 5517.3 | 0.0 | 0 |
| B1relay | relay | 958.2 | 141.6 / 148.2 / 336.7 | 298/300 (0 timed out, 2 censored) | 150.4 / 148.9 | 58.1 / 253.3 | 0 | 63.4 / 465.1 | 30781.8 | 0.0 | 0 |
| B1relay | relay | 938.5 | 158.4 / 165.0 / 360.0 | 298/300 (0 timed out, 2 censored) | 165.0 / 164.0 | 57.4 / 256.1 | 0 | 63.5 / 448.2 | 30086.3 | 0.0 | 0 |
| B1relay | relay | 936.6 | 159.4 / 166.6 / 355.5 | 298/300 (0 timed out, 2 censored) | 165.6 / 166.0 | 57.7 / 65.3 | 0 | 63.5 / 447.2 | 30083.8 | 0.0 | 0 |
| B2r1 | relay | 5135.0 | 4504.3 / 3600000.0 / 3600000.0 | 105/120 (11 timed out, 4 censored) | 8500.8 / 3600000.0 | 2896.8 / 6130.3 | 8 | 3801.9 / 3080.9 | 0.0 | 3254.4 | 0 |
| B2r1 | relay | 5090.8 | 4500.3 / 3600000.0 / 3600000.0 | 104/120 (12 timed out, 4 censored) | 8501.3 / 3600000.0 | 2895.8 / 6142.6 | 8 | 3798.9 / 3067.6 | 0.0 | 3203.5 | 0 |
| B2r1 | relay | 5117.1 | 4508.2 / 3600000.0 / 3600000.0 | 105/120 (11 timed out, 4 censored) | 8501.3 / 3600000.0 | 2892.1 / 6154.6 | 8 | 3794.6 / 3073.1 | 0.0 | 3258.3 | 0 |
| B2r4 | relay | 3062.3 | 557.5 / 6227.9 / 7227.8 | 116/120 (0 timed out, 4 censored) | 927.2 / 924.2 | 230.1 / 5992.0 | 2 | 996.5 / 870.7 | 0.0 | 1227.9 | 0 |
| B2r4 | relay | 3040.2 | 560.3 / 6180.6 / 7180.6 | 116/119 (0 timed out, 3 censored) | 937.5 / 887.9 | 245.6 / 5981.8 | 2 | 989.0 / 830.3 | 0.0 | 1180.6 | 0 |
| B2r4 | relay | 3067.8 | 563.3 / 6229.9 / 7229.9 | 116/120 (0 timed out, 4 censored) | 954.3 / 956.7 | 250.5 / 5962.0 | 2 | 973.8 / 868.6 | 0.0 | 1229.9 | 0 |
| B2idle | direct_lan | 397.5 | 0.0 / 0.0 / 0.0 | 0/0 (0 timed out, 0 censored) | 0.0 / 0.0 | 18.3 / 29.8 | 0 | 6.5 / 17.7 | 0.0 | 0.0 | 0 |
| B2idle | direct_lan | 372.0 | 0.0 / 0.0 / 0.0 | 0/0 (0 timed out, 0 censored) | 0.0 / 0.0 | 18.1 / 30.6 | 0 | 6.4 / 15.2 | 0.0 | 0.0 | 0 |
| B2idle | direct_lan | 368.2 | 0.0 / 0.0 / 0.0 | 0/0 (0 timed out, 0 censored) | 0.0 / 0.0 | 17.9 / 18.7 | 0 | 6.0 / 14.7 | 0.0 | 0.0 | 0 |

#### Rows L0/X1/X2/X3 (2026-12-17T06:16:06Z)

| row | committed | path | fallback | ttff_ms | tap_p50_ms | tap_p95_ms | taps_seen | taps_sent | gap_p95_ms | gap_max_ms | freezes>1s | data_ch | owner_quic_ms | owner_lane_auth_ms |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| L0 | true | direct_lan | - | 365.5 | 27.1 | 42.4 | 66 | 66 | 34.6 | 47.4 | 0 | 0 | 33 | 1 |
| L0 | true | direct_lan | - | 363.0 | 27.0 | 41.1 | 66 | 66 | 34.3 | 38.4 | 0 | 0 | 27 | 1 |
| L0 | true | direct_lan | - | 340.0 | 28.0 | 42.1 | 66 | 66 | 34.2 | 35.1 | 0 | 0 | 27 | 1 |
| L0 | true | direct_lan | - | 363.6 | 26.1 | 40.8 | 66 | 66 | 34.4 | 35.2 | 0 | 0 | 28 | 1 |
| L0 | true | direct_lan | - | 390.5 | 26.9 | 41.9 | 66 | 66 | 34.4 | 40.2 | 0 | 0 | 31 | 1 |
| L0 | true | direct_lan | - | 398.2 | 28.3 | 42.4 | 66 | 66 | 34.4 | 35.0 | 0 | 0 | 43 | 1 |
| L0 | true | direct_lan | - | 380.6 | 26.2 | 41.7 | 66 | 66 | 34.6 | 35.4 | 0 | 0 | 27 | 1 |
| L0 | true | direct_lan | - | 382.0 | 27.5 | 42.1 | 66 | 66 | 34.4 | 35.1 | 0 | 0 | 35 | 1 |
| L0 | true | direct_lan | - | 419.1 | 27.4 | 42.8 | 66 | 66 | 34.2 | 36.4 | 0 | 0 | 41 | 1 |
| L0 | true | direct_lan | - | 328.2 | 27.3 | 42.2 | 66 | 66 | 34.7 | 44.0 | 0 | 0 | 28 | 1 |
| L0 | true | direct_lan | - | 374.9 | 27.3 | 41.7 | 66 | 66 | 34.2 | 35.2 | 0 | 0 | 27 | 1 |
| L0 | true | direct_lan | - | 338.0 | 27.1 | 41.6 | 66 | 66 | 34.4 | 55.2 | 0 | 0 | 26 | 1 |
| L0 | true | direct_lan | - | 363.7 | 29.0 | 43.7 | 66 | 66 | 34.9 | 41.6 | 0 | 0 | 27 | 1 |
| L0 | true | direct_lan | - | 384.1 | 29.3 | 46.9 | 66 | 66 | 36.7 | 52.9 | 0 | 0 | 32 | 1 |
| L0 | true | direct_lan | - | 343.2 | 28.1 | 42.6 | 66 | 66 | 34.3 | 35.3 | 0 | 0 | 29 | 1 |
| L0 | true | direct_lan | - | 353.9 | 26.1 | 41.1 | 66 | 66 | 34.5 | 40.8 | 0 | 0 | 29 | 1 |
| L0 | true | direct_lan | - | 363.9 | 27.9 | 43.0 | 66 | 66 | 35.5 | 42.4 | 0 | 0 | 28 | 1 |
| L0 | true | direct_lan | - | 350.0 | 27.9 | 42.7 | 66 | 66 | 34.3 | 36.5 | 0 | 0 | 31 | 1 |
| L0 | true | direct_lan | - | 351.4 | 26.2 | 41.9 | 66 | 66 | 34.4 | 36.4 | 0 | 0 | 30 | 1 |
| L0 | true | direct_lan | - | 389.6 | 26.4 | 41.6 | 66 | 66 | 34.4 | 36.0 | 0 | 0 | 31 | 1 |
| L0 | true | direct_lan | - | 385.6 | 27.0 | 42.0 | 66 | 66 | 34.5 | 36.9 | 0 | 0 | 30 | 1 |
| L0 | true | direct_lan | - | 341.7 | 27.0 | 41.3 | 66 | 66 | 34.3 | 36.5 | 0 | 0 | 33 | 1 |
| L0 | true | direct_lan | - | 354.6 | 27.3 | 41.1 | 66 | 66 | 34.3 | 35.0 | 0 | 0 | 26 | 1 |
| L0 | true | direct_lan | - | 353.3 | 26.7 | 42.3 | 66 | 66 | 34.4 | 42.4 | 0 | 0 | 28 | 1 |
| L0 | true | direct_lan | - | 335.1 | 26.5 | 41.0 | 66 | 66 | 34.2 | 35.2 | 0 | 0 | 26 | 1 |
| L0 | true | direct_lan | - | 373.9 | 26.2 | 40.8 | 66 | 66 | 34.4 | 35.3 | 0 | 0 | 27 | 1 |
| L0 | true | direct_lan | - | 374.9 | 27.2 | 42.0 | 66 | 66 | 34.4 | 38.6 | 0 | 0 | 28 | 1 |
| L0 | true | direct_lan | - | 332.6 | 25.9 | 41.1 | 66 | 66 | 34.4 | 37.2 | 0 | 0 | 26 | 1 |
| L0 | true | direct_lan | - | 359.5 | 26.3 | 41.0 | 66 | 66 | 34.2 | 35.7 | 0 | 0 | 28 | 1 |
| L0 | true | direct_lan | - | 360.9 | 26.4 | 41.1 | 66 | 66 | 34.2 | 35.1 | 0 | 0 | 26 | 1 |
| L0 summary | 30/30 committed | | | ttff p50 363.0 / p95 398.2 / max 419.1 | | | | | | | | | | |
| X1 | true | direct_p2p | - | 854.5 | 91.5 | 108.8 | 66 | 66 | 38.8 | 137.0 | 0 | 0 | 157 | 7 |
| X1 | true | direct_p2p | - | 858.5 | 90.3 | 110.9 | 66 | 66 | 39.0 | 141.5 | 0 | 0 | 159 | 4 |
| X1 | true | direct_p2p | - | 846.7 | 91.3 | 108.7 | 65 | 66 | 38.0 | 108.1 | 0 | 0 | 144 | 2 |
| X1 | true | direct_p2p | - | 844.8 | 90.0 | 107.0 | 66 | 66 | 38.8 | 112.7 | 0 | 0 | 160 | 3 |
| X1 | true | direct_p2p | - | 848.2 | 90.3 | 109.3 | 66 | 66 | 38.9 | 141.0 | 0 | 0 | 157 | 6 |
| X1 | true | direct_p2p | - | 852.0 | 90.8 | 106.7 | 66 | 66 | 38.8 | 115.0 | 0 | 0 | 148 | 5 |
| X1 | true | direct_p2p | - | 850.8 | 91.3 | 108.9 | 66 | 66 | 39.3 | 41.0 | 0 | 0 | 150 | 1 |
| X1 | true | direct_p2p | - | 848.7 | 91.6 | 107.0 | 66 | 66 | 38.4 | 41.8 | 0 | 0 | 151 | 1 |
| X1 | true | direct_p2p | - | 853.4 | 88.2 | 106.5 | 66 | 66 | 38.8 | 42.5 | 0 | 0 | 157 | 1 |
| X1 | true | direct_p2p | - | 812.8 | 92.9 | 108.0 | 66 | 66 | 37.9 | 135.6 | 0 | 0 | 145 | 1 |
| X1 | true | direct_p2p | - | 855.5 | 89.4 | 108.9 | 66 | 66 | 38.9 | 117.2 | 0 | 0 | 153 | 1 |
| X1 | true | direct_p2p | - | 832.4 | 90.1 | 110.1 | 66 | 66 | 38.6 | 123.6 | 0 | 0 | 150 | 6 |
| X1 | true | direct_p2p | - | 832.3 | 91.3 | 105.8 | 66 | 66 | 38.5 | 40.9 | 0 | 0 | 156 | 1 |
| X1 | true | direct_p2p | - | 850.5 | 90.7 | 106.6 | 65 | 66 | 38.4 | 40.8 | 0 | 0 | 165 | 1 |
| X1 | true | direct_p2p | - | 843.8 | 90.0 | 107.6 | 66 | 66 | 38.6 | 160.7 | 0 | 0 | 152 | 6 |
| X1 | true | direct_p2p | - | 886.3 | 89.3 | 106.7 | 66 | 66 | 39.6 | 57.2 | 0 | 0 | 161 | 1 |
| X1 | true | direct_p2p | - | 871.0 | 90.9 | 108.5 | 66 | 66 | 38.9 | 111.9 | 0 | 0 | 166 | 1 |
| X1 | true | direct_p2p | - | 843.9 | 93.8 | 128.0 | 66 | 66 | 39.5 | 122.0 | 0 | 0 | 156 | 1 |
| X1 | true | direct_p2p | - | 828.5 | 89.9 | 104.8 | 66 | 66 | 38.4 | 40.8 | 0 | 0 | 155 | 1 |
| X1 | true | direct_p2p | - | 851.7 | 92.7 | 107.7 | 66 | 66 | 38.2 | 41.0 | 0 | 0 | 165 | 1 |
| X1 | true | direct_p2p | - | 980.0 | 89.2 | 107.4 | 66 | 66 | 38.7 | 41.4 | 0 | 0 | 158 | 141 |
| X1 | true | direct_p2p | - | 830.5 | 90.3 | 105.3 | 65 | 66 | 38.4 | 139.5 | 0 | 0 | 154 | 1 |
| X1 | true | direct_p2p | - | 830.7 | 92.7 | 111.4 | 65 | 66 | 39.2 | 116.8 | 0 | 0 | 166 | 1 |
| X1 | true | direct_p2p | - | 820.2 | 91.1 | 107.2 | 66 | 66 | 38.7 | 42.8 | 0 | 0 | 149 | 3 |
| X1 | true | direct_p2p | - | 823.1 | 89.5 | 109.0 | 65 | 66 | 38.4 | 117.3 | 0 | 0 | 159 | 1 |
| X1 | true | direct_p2p | - | 857.5 | 90.4 | 109.8 | 66 | 66 | 39.0 | 133.2 | 0 | 0 | 153 | 1 |
| X1 | true | direct_p2p | - | 1084.9 | 89.3 | 107.9 | 66 | 66 | 38.2 | 135.9 | 0 | 0 | 392 | 1 |
| X1 | true | direct_p2p | - | 825.8 | 89.9 | 108.1 | 65 | 66 | 38.7 | 131.9 | 0 | 0 | 143 | 5 |
| X1 | true | direct_p2p | - | 861.4 | 89.3 | 107.0 | 66 | 66 | 38.8 | 111.1 | 0 | 0 | 159 | 1 |
| X1 | true | direct_p2p | - | 815.2 | 90.2 | 106.4 | 65 | 66 | 39.0 | 41.3 | 0 | 0 | 155 | 1 |
| X1 summary | 30/30 committed | | | ttff p50 848.2 / p95 980.0 / max 1084.9 | | | | | | | | | | |
| X2 | true | relay | relay_dial | 1660.3 | 128.6 | 146.1 | 65 | 66 | 39.6 | 43.6 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1655.2 | 132.5 | 146.0 | 65 | 66 | 41.2 | 46.7 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1632.2 | 130.8 | 146.3 | 65 | 66 | 41.6 | 46.5 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1636.0 | 131.1 | 148.4 | 65 | 66 | 39.9 | 44.4 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1624.3 | 130.6 | 146.1 | 65 | 66 | 40.4 | 45.2 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1645.2 | 131.6 | 150.6 | 65 | 66 | 40.9 | 237.1 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1834.1 | 131.3 | 148.9 | 65 | 66 | 41.5 | 46.6 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1634.9 | 128.2 | 143.9 | 65 | 66 | 39.8 | 46.7 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1657.2 | 133.0 | 149.3 | 65 | 66 | 40.3 | 232.9 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1646.1 | 133.3 | 151.2 | 65 | 66 | 40.8 | 240.6 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1642.0 | 134.9 | 149.4 | 65 | 66 | 40.6 | 48.1 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1656.2 | 131.8 | 150.0 | 65 | 66 | 40.2 | 238.3 | 0 | 18 | - | - |
| X2 | true | relay | relay_dial | 1656.9 | 131.5 | 157.0 | 65 | 66 | 40.2 | 234.6 | 0 | 18 | - | - |
| X2 | true | relay | relay_dial | 1624.9 | 129.5 | 149.0 | 65 | 66 | 39.9 | 232.8 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1609.2 | 129.4 | 146.2 | 65 | 66 | 40.4 | 44.3 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1644.9 | 133.3 | 146.9 | 65 | 66 | 41.1 | 45.5 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1623.4 | 133.6 | 159.6 | 65 | 66 | 41.1 | 106.7 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1611.5 | 133.1 | 148.4 | 65 | 66 | 40.5 | 46.8 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1644.1 | 131.1 | 149.8 | 65 | 66 | 40.4 | 43.7 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1676.2 | 134.0 | 150.5 | 65 | 66 | 40.9 | 233.9 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1655.6 | 133.3 | 147.1 | 65 | 66 | 41.0 | 50.5 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1649.0 | 132.2 | 151.1 | 65 | 66 | 40.6 | 238.0 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1656.3 | 131.6 | 148.6 | 65 | 66 | 40.8 | 226.4 | 0 | 18 | - | - |
| X2 | true | relay | relay_dial | 1652.7 | 132.0 | 149.0 | 65 | 66 | 41.7 | 236.3 | 0 | 19 | - | - |
| X2 | true | relay | relay_dial | 1671.9 | 132.1 | 152.4 | 65 | 66 | 41.4 | 197.0 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1837.9 | 132.3 | 154.6 | 65 | 66 | 40.2 | 230.2 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1858.3 | 133.6 | 152.2 | 65 | 66 | 41.7 | 51.4 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1635.0 | 130.1 | 148.7 | 65 | 66 | 41.0 | 230.5 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1658.0 | 131.8 | 203.1 | 65 | 66 | 41.2 | 231.5 | 0 | 17 | - | - |
| X2 | true | relay | relay_dial | 1648.5 | 132.4 | 149.2 | 65 | 66 | 41.7 | 48.8 | 0 | 17 | - | - |
| X2 summary | 30/30 committed | | | ttff p50 1648.5 / p95 1837.9 / max 1858.3 | | | | | | | | | | |
| X3a | true | relay | relay_dial | 1628.5 | 130.8 | 146.0 | 65 | 66 | 39.6 | 43.8 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1639.8 | 130.8 | 145.6 | 65 | 66 | 41.4 | 64.6 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1631.5 | 131.0 | 149.3 | 65 | 66 | 41.0 | 233.4 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1628.1 | 130.3 | 150.3 | 65 | 66 | 40.5 | 61.7 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1622.3 | 129.5 | 148.3 | 65 | 66 | 40.7 | 239.1 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1621.5 | 131.9 | 149.5 | 65 | 66 | 40.5 | 46.4 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1822.6 | 129.2 | 146.9 | 65 | 66 | 40.9 | 45.0 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1654.5 | 131.2 | 146.8 | 65 | 66 | 40.1 | 45.9 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1671.0 | 131.3 | 146.9 | 65 | 66 | 41.6 | 228.2 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1623.5 | 131.3 | 150.6 | 65 | 66 | 40.6 | 235.3 | 0 | 18 | - | - |
| X3a | true | relay | relay_dial | 1639.9 | 131.7 | 156.0 | 65 | 66 | 40.5 | 232.8 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1629.6 | 132.5 | 156.7 | 65 | 66 | 41.1 | 241.7 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1660.3 | 132.9 | 149.5 | 65 | 66 | 41.0 | 227.4 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1651.0 | 130.6 | 147.4 | 65 | 66 | 40.9 | 44.7 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1627.7 | 132.4 | 148.2 | 65 | 66 | 41.1 | 43.5 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1659.8 | 132.9 | 146.6 | 65 | 66 | 40.7 | 46.1 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1618.7 | 130.2 | 149.3 | 65 | 66 | 40.7 | 44.5 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1601.3 | 130.4 | 146.6 | 65 | 66 | 40.9 | 46.6 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1618.0 | 129.3 | 150.4 | 65 | 66 | 42.0 | 71.3 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1643.0 | 131.9 | 147.2 | 65 | 66 | 41.0 | 46.1 | 0 | 18 | - | - |
| X3a | true | relay | relay_dial | 1647.9 | 132.9 | 148.8 | 65 | 66 | 41.7 | 235.5 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1663.8 | 131.6 | 153.4 | 65 | 66 | 40.8 | 238.3 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1644.4 | 131.2 | 148.1 | 65 | 66 | 40.3 | 232.5 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1654.0 | 132.0 | 148.1 | 65 | 66 | 41.3 | 239.2 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1686.0 | 129.5 | 156.3 | 65 | 66 | 41.3 | 231.6 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1877.4 | 131.6 | 148.1 | 65 | 66 | 39.4 | 227.7 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1845.6 | 131.2 | 147.6 | 65 | 66 | 40.9 | 45.9 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1648.8 | 133.5 | 157.7 | 65 | 66 | 41.3 | 238.5 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1646.3 | 132.4 | 156.9 | 65 | 66 | 41.1 | 234.7 | 0 | 17 | - | - |
| X3a | true | relay | relay_dial | 1632.5 | 132.2 | 151.8 | 65 | 66 | 41.2 | 227.5 | 0 | 17 | - | - |
| X3a summary | 30/30 committed | | | ttff p50 1643.0 / p95 1845.6 / max 1877.4 | | | | | | | | | | |
| X3b | true | relay | relay_dial | 1662.7 | 134.0 | 180.9 | 65 | 66 | 41.1 | 239.4 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1657.2 | 131.6 | 152.5 | 65 | 66 | 40.6 | 102.0 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1652.9 | 131.1 | 145.4 | 65 | 66 | 41.3 | 48.7 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1644.3 | 130.9 | 148.6 | 65 | 66 | 41.2 | 46.2 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1637.4 | 132.1 | 194.6 | 65 | 66 | 41.7 | 239.8 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1662.8 | 133.1 | 151.9 | 65 | 66 | 41.8 | 238.4 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1867.3 | 132.9 | 150.3 | 65 | 66 | 40.8 | 44.4 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1660.5 | 132.8 | 150.1 | 65 | 66 | 40.6 | 58.9 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1630.7 | 134.3 | 151.3 | 65 | 66 | 41.4 | 227.5 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1669.1 | 130.3 | 148.3 | 65 | 66 | 40.1 | 45.7 | 0 | 18 | - | - |
| X3b | true | relay | relay_dial | 1634.3 | 129.8 | 147.9 | 65 | 66 | 40.6 | 47.1 | 0 | 18 | - | - |
| X3b | true | relay | relay_dial | 1625.2 | 131.4 | 149.4 | 65 | 66 | 40.4 | 46.9 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1646.3 | 134.0 | 158.3 | 65 | 66 | 41.3 | 234.3 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1626.6 | 132.4 | 149.2 | 65 | 66 | 39.9 | 236.9 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1631.5 | 133.8 | 150.3 | 65 | 66 | 41.3 | 46.8 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1672.3 | 135.6 | 153.2 | 65 | 66 | 41.2 | 240.6 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1660.0 | 130.9 | 146.8 | 65 | 66 | 40.5 | 42.9 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1641.4 | 131.9 | 148.8 | 65 | 66 | 40.7 | 46.5 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1671.1 | 132.7 | 150.1 | 65 | 66 | 40.7 | 71.9 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1654.6 | 129.2 | 149.6 | 65 | 66 | 40.4 | 69.4 | 0 | 18 | - | - |
| X3b | true | relay | relay_dial | 1663.4 | 130.6 | 148.5 | 65 | 66 | 41.0 | 228.2 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1656.9 | 131.0 | 154.1 | 65 | 66 | 40.8 | 239.1 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1651.2 | 133.3 | 150.8 | 65 | 66 | 40.8 | 229.4 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1665.1 | 131.6 | 148.6 | 65 | 66 | 41.5 | 243.9 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1675.2 | 131.4 | 151.0 | 65 | 66 | 40.6 | 200.5 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1879.9 | 131.9 | 147.2 | 65 | 66 | 40.1 | 229.6 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1836.0 | 132.2 | 151.6 | 65 | 66 | 41.2 | 46.4 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1640.3 | 132.7 | 146.6 | 65 | 66 | 40.4 | 232.3 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1620.3 | 131.8 | 151.1 | 65 | 66 | 40.5 | 233.3 | 0 | 17 | - | - |
| X3b | true | relay | relay_dial | 1612.2 | 130.9 | 149.5 | 65 | 66 | 40.4 | 234.9 | 0 | 18 | - | - |
| X3b summary | 30/30 committed | | | ttff p50 1654.6 / p95 1867.3 / max 1879.9 | | | | | | | | | | |

#### Rows X4 (2026-12-17T06:45:29Z)

| row | committed | path | fallback | ttff_ms | tap_p50_ms | tap_p95_ms | taps_seen | taps_sent | gap_p95_ms | gap_max_ms | freezes>1s | data_ch | owner_quic_ms | owner_lane_auth_ms |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| X4a | true | relay | relay_dial | 1643.5 | 129.1 | 145.8 | 65 | 66 | 40.3 | 47.6 | 0 | 10 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1661.8 | 130.4 | 146.3 | 65 | 66 | 40.9 | 63.2 | 0 | 27 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1639.8 | 132.3 | 152.0 | 65 | 66 | 41.3 | 235.0 | 0 | 35 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1634.1 | 129.8 | 145.7 | 65 | 66 | 40.8 | 44.7 | 0 | 10 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1634.7 | 132.4 | 150.7 | 65 | 66 | 41.0 | 239.7 | 0 | 20 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1653.5 | 131.5 | 153.3 | 65 | 66 | 40.5 | 239.1 | 0 | 10 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1845.0 | 132.2 | 149.2 | 65 | 66 | 41.3 | 45.2 | 0 | 31 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1657.7 | 133.0 | 149.0 | 65 | 66 | 41.1 | 45.3 | 0 | 13 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1643.5 | 128.8 | 148.0 | 65 | 66 | 42.5 | 229.2 | 0 | 21 | - | - | commits 1 | upgrade refused 1 |
| X4a | true | relay | relay_dial | 1642.1 | 132.0 | 151.7 | 65 | 66 | 41.0 | 239.1 | 0 | 21 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1661.6 | 131.4 | 157.6 | 65 | 66 | 40.7 | 254.1 | 0 | 13 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1641.6 | 129.2 | 149.1 | 65 | 66 | 40.7 | 133.6 | 0 | 35 | - | - | commits 1 | upgrade refused 0 |
| X4b | true | relay | relay_dial | 1651.2 | 130.2 | 148.5 | 65 | 66 | 41.7 | 240.3 | 0 | 35 | - | - | commits 1 | upgrade refused 0 |
| X4b | true | relay | relay_dial | 1645.7 | 133.5 | 152.6 | 65 | 66 | 40.8 | 45.5 | 0 | 35 | - | - | commits 1 | upgrade refused 0 |
| X4b | true | relay | relay_dial | 1675.1 | 132.7 | 153.1 | 65 | 66 | 40.5 | 239.0 | 0 | 17 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1641.2 | 131.4 | 148.8 | 65 | 66 | 41.4 | 45.9 | 0 | 28 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1837.2 | 129.8 | 147.0 | 65 | 66 | 41.3 | 46.1 | 0 | 35 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1672.5 | 131.9 | 147.1 | 65 | 66 | 40.3 | 49.4 | 0 | 27 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1666.8 | 131.8 | 148.5 | 65 | 66 | 41.1 | 45.2 | 0 | 13 | - | - | commits 1 | upgrade refused 1 |
| X4b | true | relay | relay_dial | 1656.0 | 134.1 | 149.8 | 65 | 66 | 41.5 | 244.1 | 0 | 25 | - | - | commits 1 | upgrade refused 1 |
| X4c | true | relay | relay_dial | 1673.6 | 131.6 | 145.6 | 65 | 66 | 40.3 | 47.7 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1678.5 | 130.9 | 147.6 | 65 | 66 | 40.9 | 44.0 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1658.8 | 131.9 | 150.9 | 65 | 66 | 41.1 | 240.4 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1651.7 | 133.0 | 151.6 | 65 | 66 | 41.0 | 55.3 | 0 | 18 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1643.0 | 130.4 | 150.7 | 65 | 66 | 40.4 | 247.2 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1653.2 | 132.0 | 159.3 | 65 | 66 | 40.4 | 239.3 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1861.2 | 131.9 | 149.3 | 65 | 66 | 41.4 | 61.8 | 0 | 18 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1651.6 | 134.4 | 149.1 | 65 | 66 | 41.0 | 46.8 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1668.4 | 130.4 | 152.6 | 65 | 66 | 40.0 | 237.4 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |
| X4c | true | relay | relay_dial | 1639.0 | 133.9 | 235.4 | 65 | 66 | 41.4 | 238.7 | 0 | 17 | - | - | commits 1 | upgrade refused 0 |

X3pin: committed=false caller_err=approval_binding_failed owner_err=- owner_cause=path_negotiation_lost fallback=- data_ch=0

#### Row R1 (2026-12-17T06:51:35Z)

| run | entry | hit | loss | outcome | stop_after_click_ms | click_to_access_ms | pre | post | held_chunks | late_stale | err |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 0 | handshake | handshake | 0% | setup_cancelled | 263.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 1 | commit | commit | 0% | committed_then_revoked | 272.3 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 2 | active | active | 0% | active_revoked | 705.5 | 4.7 | adm=15(ping=12) wr=85 rd=111 frames=9 lines=58 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 3 | relay-active | active | 0% | active_revoked | 1328.0 | 3.9 | adm=8(ping=5) wr=148 rd=227 frames=23 lines=154 held=0 sends=44 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 4 | screen_startup | screen_startup | 0% | active_revoked | 360.9 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 5 | handshake | handshake | 100% | setup_cancelled | 287.1 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 6 | commit | commit | 100% | setup_cancelled | 288.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 7 | active | active | 100% | active_revoked | 653.0 | 6.6 | adm=14(ping=11) wr=77 rd=100 frames=9 lines=51 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 8 | relay-active | active | 100% | active_revoked | 1142.0 | 6.6 | adm=8(ping=5) wr=110 rd=177 frames=19 lines=120 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 9 | screen_startup | screen_startup | 100% | active_revoked | 345.4 | 7.7 | adm=2(ping=0) wr=2 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 10 | handshake | handshake | 0% | setup_cancelled | 292.7 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 11 | commit | commit | 0% | committed_then_revoked | 293.0 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 12 | active | active | 0% | active_revoked | 535.4 | 7.3 | adm=10(ping=7) wr=46 rd=66 frames=6 lines=31 held=0 sends=67 egress=37 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 13 | relay-active | active | 0% | active_revoked | 1250.6 | 13.5 | adm=7(ping=4) wr=147 rd=206 frames=21 lines=139 held=0 sends=47 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 14 | screen_startup | screen_startup | 0% | active_revoked | 330.1 | 7.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 15 | handshake | handshake | 100% | setup_cancelled | 283.4 | 0.9 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 16 | commit | commit | 100% | setup_cancelled | 304.9 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 17 | active | active | 100% | active_revoked | 586.6 | 22.3 | adm=11(ping=8) wr=51 rd=73 frames=6 lines=34 held=0 sends=69 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 18 | relay-active | active | 100% | active_revoked | 1182.7 | 5.0 | adm=9(ping=6) wr=127 rd=194 frames=21 lines=126 held=0 sends=48 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 19 | screen_startup | screen_startup | 100% | active_revoked | 369.3 | 8.5 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 20 | handshake | handshake | 0% | setup_cancelled | 274.6 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 21 | commit | commit | 0% | committed_then_revoked | 279.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 22 | active | active | 0% | active_revoked | 541.6 | 5.2 | adm=12(ping=9) wr=56 rd=77 frames=7 lines=36 held=0 sends=69 egress=36 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 23 | relay-active | active | 0% | active_revoked | 1302.7 | 2.3 | adm=10(ping=7) wr=169 rd=233 frames=24 lines=155 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 24 | screen_startup | screen_startup | 0% | active_revoked | 330.8 | 8.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 25 | handshake | handshake | 100% | setup_cancelled | 253.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 26 | commit | commit | 100% | setup_cancelled | 309.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 27 | active | active | 100% | active_revoked | 518.6 | 7.1 | adm=10(ping=7) wr=41 rd=60 frames=5 lines=28 held=0 sends=59 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 28 | relay-active | active | 100% | active_revoked | 1287.2 | 4.9 | adm=10(ping=7) wr=152 rd=218 frames=23 lines=149 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 7 | - |
| 29 | screen_startup | screen_startup | 100% | active_revoked | 362.0 | 7.9 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 30 | handshake | handshake | 0% | setup_cancelled | 278.0 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 31 | commit | commit | 0% | committed_then_revoked | 297.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 32 | active | active | 0% | active_revoked | 739.1 | 4.4 | adm=18(ping=15) wr=101 rd=130 frames=11 lines=69 held=0 sends=77 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 33 | relay-active | active | 0% | active_revoked | 1103.8 | 11.3 | adm=8(ping=5) wr=108 rd=176 frames=18 lines=117 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 34 | screen_startup | screen_startup | 0% | active_revoked | 376.8 | 8.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 35 | handshake | handshake | 100% | setup_cancelled | 252.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 36 | commit | commit | 100% | setup_cancelled | 270.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 37 | active | active | 100% | active_revoked | 593.0 | 3.5 | adm=12(ping=9) wr=59 rd=81 frames=7 lines=40 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 38 | relay-active | active | 100% | active_revoked | 1375.4 | 17.5 | adm=9(ping=6) wr=134 rd=198 frames=20 lines=133 held=0 sends=47 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 39 | screen_startup | screen_startup | 100% | active_revoked | 377.7 | 7.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 40 | handshake | handshake | 0% | setup_cancelled | 275.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 41 | commit | commit | 0% | committed_then_revoked | 315.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 42 | active | active | 0% | active_revoked | 770.7 | 15.8 | adm=19(ping=16) wr=117 rd=145 frames=13 lines=78 held=0 sends=75 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 43 | relay-active | active | 0% | active_revoked | 1306.2 | 14.2 | adm=9(ping=6) wr=169 rd=233 frames=24 lines=157 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 44 | screen_startup | screen_startup | 0% | active_revoked | 381.6 | 8.6 | adm=3(ping=1) wr=3 rd=8 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 45 | handshake | handshake | 100% | setup_cancelled | 285.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 46 | commit | commit | 100% | setup_cancelled | 269.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 47 | active | active | 100% | active_revoked | 620.2 | 10.5 | adm=14(ping=11) wr=77 rd=100 frames=9 lines=51 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 48 | relay-active | active | 100% | active_revoked | 1289.1 | 16.1 | adm=10(ping=7) wr=165 rd=228 frames=24 lines=155 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 49 | screen_startup | screen_startup | 100% | active_revoked | 333.7 | 7.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 50 | handshake | handshake | 0% | setup_cancelled | 288.0 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 51 | commit | commit | 0% | committed_then_revoked | 304.2 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 52 | active | active | 0% | active_revoked | 830.5 | 4.7 | adm=21(ping=18) wr=127 rd=159 frames=14 lines=86 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 53 | relay-active | active | 0% | active_revoked | 1376.2 | 19.6 | adm=10(ping=7) wr=180 rd=238 frames=24 lines=158 held=0 sends=41 egress=37 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 54 | screen_startup | screen_startup | 0% | active_revoked | 388.2 | 8.4 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 55 | handshake | handshake | 100% | setup_cancelled | 269.9 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 56 | commit | commit | 100% | setup_cancelled | 306.1 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 57 | active | active | 100% | active_revoked | 722.3 | 9.8 | adm=17(ping=14) wr=87 rd=114 frames=11 lines=57 held=0 sends=67 egress=35 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 58 | relay-active | active | 100% | active_revoked | 1372.5 | 18.8 | adm=10(ping=7) wr=184 rd=244 frames=26 lines=167 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 59 | screen_startup | screen_startup | 100% | active_revoked | 388.7 | 8.3 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 60 | handshake | handshake | 0% | setup_cancelled | 283.1 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 61 | commit | commit | 0% | committed_then_revoked | 308.9 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 62 | active | active | 0% | active_revoked | 565.0 | 20.5 | adm=11(ping=8) wr=56 rd=76 frames=7 lines=37 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 63 | relay-active | active | 0% | active_revoked | 1083.2 | 17.6 | adm=8(ping=5) wr=105 rd=173 frames=17 lines=113 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 64 | screen_startup | screen_startup | 0% | active_revoked | 397.5 | 8.8 | adm=3(ping=1) wr=2 rd=9 frames=0 lines=5 held=0 sends=9 egress=6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 65 | handshake | handshake | 100% | setup_cancelled | 263.5 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 66 | commit | commit | 100% | setup_cancelled | 311.5 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 67 | active | active | 100% | active_revoked | 544.7 | 19.8 | adm=10(ping=7) wr=46 rd=66 frames=5 lines=31 held=0 sends=65 egress=36 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 68 | relay-active | active | 100% | active_revoked | 1250.8 | 20.0 | adm=8(ping=5) wr=141 rd=206 frames=23 lines=108 held=0 sends=33 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 9 | - |
| 69 | screen_startup | screen_startup | 100% | active_revoked | 375.6 | 7.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 0 | 0 | - |
| 70 | handshake | handshake | 0% | setup_cancelled | 293.3 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 71 | commit | commit | 0% | committed_then_revoked | 302.7 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 72 | active | active | 0% | active_revoked | 590.3 | 8.7 | adm=12(ping=9) wr=64 rd=86 frames=8 lines=43 held=0 sends=76 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 73 | relay-active | active | 0% | active_revoked | 1356.3 | 14.2 | adm=10(ping=7) wr=180 rd=240 frames=25 lines=140 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 74 | screen_startup | screen_startup | 0% | active_revoked | 361.1 | 7.3 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 75 | handshake | handshake | 100% | setup_cancelled | 263.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 76 | commit | commit | 100% | setup_cancelled | 284.2 | 0.9 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 77 | active | active | 100% | active_revoked | 549.6 | 12.6 | adm=9(ping=6) wr=39 rd=57 frames=5 lines=26 held=0 sends=56 egress=31 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 78 | relay-active | active | 100% | active_revoked | 1339.6 | 11.8 | adm=9(ping=6) wr=173 rd=234 frames=25 lines=162 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 8 | - |
| 79 | screen_startup | screen_startup | 100% | active_revoked | 350.0 | 7.1 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 80 | handshake | handshake | 0% | setup_cancelled | 266.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 81 | commit | commit | 0% | committed_then_revoked | 293.1 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 82 | active | active | 0% | active_revoked | 734.5 | 15.9 | adm=19(ping=16) wr=117 rd=144 frames=13 lines=77 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 83 | relay-active | active | 0% | active_revoked | 1233.9 | 3.0 | adm=8(ping=5) wr=145 rd=210 frames=21 lines=141 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 84 | screen_startup | screen_startup | 0% | active_revoked | 336.8 | 8.0 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 85 | handshake | handshake | 100% | setup_cancelled | 256.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 86 | commit | commit | 100% | setup_cancelled | 283.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 87 | active | active | 100% | active_revoked | 553.8 | 12.0 | adm=12(ping=9) wr=63 rd=84 frames=7 lines=41 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 88 | relay-active | active | 100% | active_revoked | 1306.6 | 16.5 | adm=9(ping=6) wr=171 rd=230 frames=25 lines=155 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 7 | - |
| 89 | screen_startup | screen_startup | 100% | active_revoked | 319.7 | 7.9 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=4 | 0 | 0 | - |
| 90 | handshake | handshake | 0% | setup_cancelled | 259.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 91 | commit | commit | 0% | committed_then_revoked | 287.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 92 | active | active | 0% | active_revoked | 679.5 | 8.3 | adm=17(ping=14) wr=99 rd=126 frames=11 lines=67 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 93 | relay-active | active | 0% | active_revoked | 1122.2 | 10.9 | adm=9(ping=6) wr=114 rd=183 frames=18 lines=114 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 94 | screen_startup | screen_startup | 0% | active_revoked | 351.7 | 7.5 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 95 | handshake | handshake | 100% | setup_cancelled | 261.5 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 96 | commit | commit | 100% | setup_cancelled | 285.5 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 97 | active | active | 100% | active_revoked | 546.0 | 20.6 | adm=11(ping=8) wr=56 rd=76 frames=7 lines=37 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 98 | relay-active | active | 100% | active_revoked | 1166.0 | 10.6 | adm=9(ping=6) wr=117 rd=195 frames=21 lines=132 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 99 | screen_startup | screen_startup | 100% | active_revoked | 316.2 | 7.0 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 100 | handshake | handshake | 0% | setup_cancelled | 261.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 101 | commit | commit | 0% | committed_then_revoked | 268.1 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 102 | active | active | 0% | active_revoked | 660.5 | 20.5 | adm=15(ping=12) wr=86 rd=109 frames=10 lines=56 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 103 | relay-active | active | 0% | active_revoked | 1157.3 | 10.8 | adm=9(ping=6) wr=127 rd=193 frames=19 lines=126 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 104 | screen_startup | screen_startup | 0% | active_revoked | 320.4 | 7.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 105 | handshake | handshake | 100% | setup_cancelled | 261.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 106 | commit | commit | 100% | setup_cancelled | 275.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 107 | active | active | 100% | active_revoked | 722.4 | 16.2 | adm=17(ping=14) wr=95 rd=123 frames=10 lines=64 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 108 | relay-active | active | 100% | active_revoked | 1231.8 | 3.9 | adm=9(ping=6) wr=138 rd=204 frames=22 lines=139 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 109 | screen_startup | screen_startup | 100% | active_revoked | 384.2 | 8.2 | adm=3(ping=1) wr=2 rd=9 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 0 | 0 | - |
| 110 | handshake | handshake | 0% | setup_cancelled | 257.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 111 | commit | commit | 0% | committed_then_revoked | 268.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 112 | active | active | 0% | active_revoked | 626.4 | 15.4 | adm=14(ping=11) wr=75 rd=98 frames=9 lines=49 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 113 | relay-active | active | 0% | active_revoked | 1342.9 | 16.1 | adm=11(ping=8) wr=183 rd=246 frames=25 lines=163 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 114 | screen_startup | screen_startup | 0% | active_revoked | 359.3 | 7.4 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 115 | handshake | handshake | 100% | setup_cancelled | 260.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 116 | commit | commit | 100% | setup_cancelled | 288.9 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 117 | active | active | 100% | active_revoked | 789.3 | 13.8 | adm=19(ping=16) wr=117 rd=145 frames=13 lines=78 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 118 | relay-active | active | 100% | active_revoked | 1346.0 | 10.6 | adm=10(ping=7) wr=171 rd=241 frames=26 lines=166 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 119 | screen_startup | screen_startup | 100% | active_revoked | 373.6 | 9.3 | adm=3(ping=1) wr=3 rd=9 frames=0 lines=5 held=0 sends=9 egress=6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 0 | 0 | - |
| 120 | handshake | handshake | 0% | setup_cancelled | 262.3 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 121 | commit | commit | 0% | committed_then_revoked | 272.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 122 | active | active | 0% | active_revoked | 542.1 | 7.6 | adm=11(ping=8) wr=53 rd=75 frames=6 lines=36 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 123 | relay-active | active | 0% | active_revoked | 1336.1 | 11.1 | adm=8(ping=5) wr=152 rd=237 frames=25 lines=164 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 124 | screen_startup | screen_startup | 0% | active_revoked | 362.9 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 125 | handshake | handshake | 100% | setup_cancelled | 254.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 126 | commit | commit | 100% | setup_cancelled | 275.9 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 127 | active | active | 100% | active_revoked | 742.1 | 11.9 | adm=19(ping=16) wr=112 rd=142 frames=12 lines=75 held=0 sends=74 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 128 | relay-active | active | 100% | active_revoked | 1125.4 | 12.4 | adm=8(ping=5) wr=106 rd=173 frames=18 lines=116 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 129 | screen_startup | screen_startup | 100% | active_revoked | 356.4 | 10.5 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 130 | handshake | handshake | 0% | setup_cancelled | 261.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 131 | commit | commit | 0% | committed_then_revoked | 299.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 132 | active | active | 0% | active_revoked | 784.4 | 13.9 | adm=20(ping=17) wr=123 rd=152 frames=13 lines=81 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 133 | relay-active | active | 0% | active_revoked | 1307.6 | 17.0 | adm=6(ping=3) wr=162 rd=219 frames=24 lines=141 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 134 | screen_startup | screen_startup | 0% | active_revoked | 319.2 | 6.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 135 | handshake | handshake | 100% | setup_cancelled | 294.0 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 136 | commit | commit | 100% | setup_cancelled | 278.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 137 | active | active | 100% | active_revoked | 492.7 | 12.0 | adm=10(ping=7) wr=46 rd=65 frames=6 lines=30 held=0 sends=65 egress=36 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 138 | relay-active | active | 100% | active_revoked | 1290.8 | 9.5 | adm=9(ping=6) wr=168 rd=227 frames=25 lines=156 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 139 | screen_startup | screen_startup | 100% | active_revoked | 378.7 | 8.2 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 140 | handshake | handshake | 0% | setup_cancelled | 276.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 141 | commit | commit | 0% | committed_then_revoked | 265.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 142 | active | active | 0% | active_revoked | 738.0 | 12.3 | adm=19(ping=16) wr=113 rd=141 frames=13 lines=74 held=0 sends=75 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 143 | relay-active | active | 0% | active_revoked | 1300.1 | 12.6 | adm=10(ping=7) wr=171 rd=231 frames=24 lines=153 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 144 | screen_startup | screen_startup | 0% | active_revoked | 310.0 | 8.3 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 145 | handshake | handshake | 100% | setup_cancelled | 261.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 146 | commit | commit | 100% | setup_cancelled | 284.6 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 147 | active | active | 100% | active_revoked | 665.0 | 13.9 | adm=15(ping=12) wr=87 rd=111 frames=10 lines=58 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 148 | relay-active | active | 100% | active_revoked | 1148.9 | 13.3 | adm=9(ping=6) wr=124 rd=194 frames=21 lines=131 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 149 | screen_startup | screen_startup | 100% | active_revoked | 374.7 | 7.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 150 | handshake | handshake | 0% | setup_cancelled | 241.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 151 | commit | commit | 0% | committed_then_revoked | 294.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 152 | active | active | 0% | active_revoked | 589.4 | 7.8 | adm=12(ping=9) wr=59 rd=80 frames=7 lines=39 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 153 | relay-active | active | 0% | active_revoked | 1104.5 | 18.6 | adm=8(ping=5) wr=105 rd=172 frames=17 lines=112 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 154 | screen_startup | screen_startup | 0% | active_revoked | 335.6 | 7.8 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 155 | handshake | handshake | 100% | setup_cancelled | 255.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 156 | commit | commit | 100% | setup_cancelled | 279.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 157 | active | active | 100% | active_revoked | 500.2 | 11.9 | adm=10(ping=7) wr=45 rd=65 frames=6 lines=30 held=0 sends=65 egress=36 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 158 | relay-active | active | 100% | active_revoked | 1350.4 | 17.1 | adm=11(ping=8) wr=186 rd=249 frames=27 lines=170 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 159 | screen_startup | screen_startup | 100% | active_revoked | 353.8 | 8.2 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 160 | handshake | handshake | 0% | setup_cancelled | 249.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 161 | commit | commit | 0% | committed_then_revoked | 366.9 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 162 | active | active | 0% | active_revoked | 749.9 | 16.3 | adm=19(ping=16) wr=117 rd=145 frames=13 lines=78 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 163 | relay-active | active | 0% | active_revoked | 1340.4 | 5.4 | adm=8(ping=5) wr=120 rd=185 frames=19 lines=123 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 164 | screen_startup | screen_startup | 0% | active_revoked | 383.4 | 8.3 | adm=3(ping=1) wr=3 rd=9 frames=0 lines=5 held=0 sends=7 egress=6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 165 | handshake | handshake | 100% | setup_cancelled | 275.5 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 166 | commit | commit | 100% | setup_cancelled | 255.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 167 | active | active | 100% | active_revoked | 797.5 | 23.0 | adm=19(ping=16) wr=117 rd=145 frames=13 lines=78 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 168 | relay-active | active | 100% | active_revoked | 1164.2 | 12.6 | adm=9(ping=6) wr=129 rd=196 frames=21 lines=133 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 169 | screen_startup | screen_startup | 100% | active_revoked | 316.5 | 6.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 170 | handshake | handshake | 0% | setup_cancelled | 235.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 171 | commit | commit | 0% | committed_then_revoked | 256.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 172 | active | active | 0% | active_revoked | 760.0 | 6.6 | adm=20(ping=17) wr=118 rd=148 frames=13 lines=79 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 173 | relay-active | active | 0% | active_revoked | 1080.0 | 14.3 | adm=8(ping=5) wr=107 rd=173 frames=17 lines=113 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 174 | screen_startup | screen_startup | 0% | active_revoked | 341.4 | 7.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 175 | handshake | handshake | 100% | setup_cancelled | 254.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 176 | commit | commit | 100% | setup_cancelled | 271.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 177 | active | active | 100% | active_revoked | 703.5 | 19.7 | adm=18(ping=15) wr=104 rd=132 frames=11 lines=69 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 178 | relay-active | active | 100% | active_revoked | 1220.1 | 2.2 | adm=9(ping=6) wr=143 rd=211 frames=23 lines=144 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 179 | screen_startup | screen_startup | 100% | active_revoked | 354.6 | 7.6 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 180 | handshake | handshake | 0% | setup_cancelled | 249.4 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 181 | commit | commit | 0% | committed_then_revoked | 268.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 182 | active | active | 0% | active_revoked | 527.6 | 16.3 | adm=10(ping=7) wr=44 rd=65 frames=5 lines=30 held=0 sends=64 egress=35 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 183 | relay-active | active | 0% | active_revoked | 1287.1 | 14.2 | adm=10(ping=7) wr=160 rd=225 frames=23 lines=148 held=0 sends=44 egress=36 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 184 | screen_startup | screen_startup | 0% | active_revoked | 360.3 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 185 | handshake | handshake | 100% | setup_cancelled | 253.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 186 | commit | commit | 100% | setup_cancelled | 294.7 | 1.1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 187 | active | active | 100% | active_revoked | 494.8 | 9.8 | adm=10(ping=7) wr=46 rd=66 frames=6 lines=31 held=0 sends=67 egress=37 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 188 | relay-active | active | 100% | active_revoked | 1090.8 | 10.1 | adm=6(ping=3) wr=104 rd=168 frames=18 lines=115 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 189 | screen_startup | screen_startup | 100% | active_revoked | 365.6 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 190 | handshake | handshake | 0% | setup_cancelled | 272.9 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 191 | commit | commit | 0% | committed_then_revoked | 281.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 192 | active | active | 0% | active_revoked | 548.8 | 3.2 | adm=10(ping=7) wr=47 rd=67 frames=6 lines=32 held=0 sends=68 egress=38 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 193 | relay-active | active | 0% | active_revoked | 1304.8 | 14.8 | adm=9(ping=6) wr=166 rd=228 frames=23 lines=155 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 194 | screen_startup | screen_startup | 0% | active_revoked | 372.5 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 195 | handshake | handshake | 100% | setup_cancelled | 254.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 196 | commit | commit | 100% | setup_cancelled | 281.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 197 | active | active | 100% | active_revoked | 554.9 | 20.0 | adm=11(ping=8) wr=56 rd=76 frames=7 lines=37 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 198 | relay-active | active | 100% | active_revoked | 1266.0 | 3.1 | adm=10(ping=7) wr=156 rd=222 frames=24 lines=149 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 3 | - |
| 199 | screen_startup | screen_startup | 100% | active_revoked | 340.9 | 9.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 200 | handshake | handshake | 0% | setup_cancelled | 246.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 201 | commit | commit | 0% | committed_then_revoked | 269.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 202 | active | active | 0% | active_revoked | 537.5 | 20.3 | adm=11(ping=8) wr=56 rd=76 frames=7 lines=37 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 203 | relay-active | active | 0% | active_revoked | 1184.1 | 16.2 | adm=9(ping=6) wr=137 rd=201 frames=20 lines=133 held=0 sends=47 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 204 | screen_startup | screen_startup | 0% | active_revoked | 377.3 | 8.0 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 205 | handshake | handshake | 100% | setup_cancelled | 264.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 206 | commit | commit | 100% | setup_cancelled | 290.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 207 | active | active | 100% | active_revoked | 623.9 | 6.5 | adm=13(ping=10) wr=71 rd=92 frames=8 lines=47 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 208 | relay-active | active | 100% | active_revoked | 1088.4 | 10.8 | adm=7(ping=4) wr=80 rd=167 frames=18 lines=114 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 209 | screen_startup | screen_startup | 100% | active_revoked | 365.6 | 7.4 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 210 | handshake | handshake | 0% | setup_cancelled | 252.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 211 | commit | commit | 0% | committed_then_revoked | 300.8 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 212 | active | active | 0% | active_revoked | 744.2 | 16.1 | adm=17(ping=14) wr=100 rd=126 frames=11 lines=67 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 213 | relay-active | active | 0% | active_revoked | 1203.3 | 14.2 | adm=9(ping=6) wr=132 rd=197 frames=19 lines=130 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 214 | screen_startup | screen_startup | 0% | active_revoked | 327.7 | 7.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 215 | handshake | handshake | 100% | setup_cancelled | 283.4 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 216 | commit | commit | 100% | setup_cancelled | 312.2 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 217 | active | active | 100% | active_revoked | 489.0 | 15.0 | adm=9(ping=6) wr=39 rd=57 frames=5 lines=26 held=0 sends=56 egress=31 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 218 | relay-active | active | 100% | active_revoked | 1596.0 | 15.8 | adm=12(ping=9) wr=228 rd=305 frames=33 lines=212 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 219 | screen_startup | screen_startup | 100% | active_revoked | 342.0 | 7.9 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 220 | handshake | handshake | 0% | setup_cancelled | 277.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 221 | commit | commit | 0% | committed_then_revoked | 283.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 222 | active | active | 0% | active_revoked | 527.9 | 17.0 | adm=11(ping=8) wr=57 rd=76 frames=7 lines=37 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 223 | relay-active | active | 0% | active_revoked | 1315.7 | 5.1 | adm=10(ping=7) wr=168 rd=232 frames=24 lines=155 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 224 | screen_startup | screen_startup | 0% | active_revoked | 343.7 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 225 | handshake | handshake | 100% | setup_cancelled | 262.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 226 | commit | commit | 100% | setup_cancelled | 291.7 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 227 | active | active | 100% | active_revoked | 621.4 | 21.6 | adm=13(ping=10) wr=70 rd=92 frames=8 lines=47 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 228 | relay-active | active | 100% | active_revoked | 1371.0 | 16.0 | adm=11(ping=8) wr=179 rd=242 frames=26 lines=165 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 229 | screen_startup | screen_startup | 100% | active_revoked | 337.2 | 8.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 230 | handshake | handshake | 0% | setup_cancelled | 287.8 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 231 | commit | commit | 0% | committed_then_revoked | 297.5 | 1.0 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 232 | active | active | 0% | active_revoked | 587.3 | 20.6 | adm=12(ping=9) wr=57 rd=79 frames=7 lines=38 held=0 sends=74 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 233 | relay-active | active | 0% | active_revoked | 1358.0 | 13.0 | adm=9(ping=6) wr=174 rd=235 frames=24 lines=159 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 234 | screen_startup | screen_startup | 0% | active_revoked | 362.6 | 8.3 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 235 | handshake | handshake | 100% | setup_cancelled | 283.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 236 | commit | commit | 100% | setup_cancelled | 295.7 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 237 | active | active | 100% | active_revoked | 748.5 | 15.7 | adm=19(ping=16) wr=113 rd=142 frames=12 lines=75 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 238 | relay-active | active | 100% | active_revoked | 1221.8 | 19.1 | adm=9(ping=6) wr=140 rd=205 frames=22 lines=139 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 239 | screen_startup | screen_startup | 100% | active_revoked | 366.8 | 7.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 240 | handshake | handshake | 0% | setup_cancelled | 249.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 241 | commit | commit | 0% | committed_then_revoked | 295.6 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 242 | active | active | 0% | active_revoked | 745.9 | 18.5 | adm=18(ping=15) wr=105 rd=133 frames=12 lines=70 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 243 | relay-active | active | 0% | active_revoked | 1190.7 | 17.6 | adm=8(ping=5) wr=125 rd=191 frames=19 lines=126 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 244 | screen_startup | screen_startup | 0% | active_revoked | 382.3 | 8.2 | adm=3(ping=1) wr=3 rd=8 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 245 | handshake | handshake | 100% | setup_cancelled | 494.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 246 | commit | commit | 100% | setup_cancelled | 302.7 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 247 | active | active | 100% | active_revoked | 770.3 | 16.7 | adm=20(ping=17) wr=122 rd=152 frames=13 lines=81 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 248 | relay-active | active | 100% | active_revoked | 1167.2 | 13.6 | adm=9(ping=6) wr=123 rd=187 frames=20 lines=122 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 249 | screen_startup | screen_startup | 100% | active_revoked | 351.2 | 8.4 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 250 | handshake | handshake | 0% | setup_cancelled | 248.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 251 | commit | commit | 0% | committed_then_revoked | 277.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 252 | active | active | 0% | active_revoked | 656.4 | 17.4 | adm=15(ping=12) wr=87 rd=110 frames=10 lines=57 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 253 | relay-active | active | 0% | active_revoked | 1273.4 | 20.9 | adm=9(ping=6) wr=147 rd=210 frames=21 lines=140 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 254 | screen_startup | screen_startup | 0% | active_revoked | 408.7 | 8.0 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 255 | handshake | handshake | 100% | setup_cancelled | 271.7 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 256 | commit | commit | 100% | setup_cancelled | 306.7 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 257 | active | active | 100% | active_revoked | 619.3 | 5.4 | adm=13(ping=10) wr=66 rd=89 frames=8 lines=44 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 258 | relay-active | active | 100% | active_revoked | 1153.6 | 13.9 | adm=9(ping=6) wr=112 rd=179 frames=19 lines=120 held=0 sends=47 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 259 | screen_startup | screen_startup | 100% | active_revoked | 333.6 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 260 | handshake | handshake | 0% | setup_cancelled | 251.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 261 | commit | commit | 0% | committed_then_revoked | 272.8 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 262 | active | active | 0% | active_revoked | 790.2 | 13.6 | adm=20(ping=17) wr=123 rd=153 frames=13 lines=82 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 263 | relay-active | active | 0% | active_revoked | 1090.6 | 8.0 | adm=8(ping=5) wr=109 rd=175 frames=18 lines=116 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 264 | screen_startup | screen_startup | 0% | active_revoked | 352.4 | 7.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 265 | handshake | handshake | 100% | setup_cancelled | 247.0 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 266 | commit | commit | 100% | setup_cancelled | 266.8 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 267 | active | active | 100% | active_revoked | 522.2 | 8.9 | adm=11(ping=8) wr=52 rd=74 frames=6 lines=35 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 268 | relay-active | active | 100% | active_revoked | 1224.2 | 16.1 | adm=10(ping=7) wr=154 rd=218 frames=23 lines=146 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 269 | screen_startup | screen_startup | 100% | active_revoked | 326.2 | 7.8 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 270 | handshake | handshake | 0% | setup_cancelled | 254.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 271 | commit | commit | 0% | committed_then_revoked | 259.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 272 | active | active | 0% | active_revoked | 677.4 | 14.5 | adm=15(ping=12) wr=87 rd=110 frames=10 lines=57 held=0 sends=73 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 273 | relay-active | active | 0% | active_revoked | 1207.0 | 10.7 | adm=9(ping=6) wr=140 rd=207 frames=21 lines=138 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 274 | screen_startup | screen_startup | 0% | active_revoked | 321.0 | 6.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 275 | handshake | handshake | 100% | setup_cancelled | 252.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 276 | commit | commit | 100% | setup_cancelled | 266.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 277 | active | active | 100% | active_revoked | 584.9 | 12.9 | adm=12(ping=9) wr=63 rd=85 frames=7 lines=42 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 278 | relay-active | active | 100% | active_revoked | 1305.9 | 17.3 | adm=10(ping=7) wr=158 rd=237 frames=26 lines=162 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 279 | screen_startup | screen_startup | 100% | active_revoked | 339.6 | 7.8 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 280 | handshake | handshake | 0% | setup_cancelled | 253.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 281 | commit | commit | 0% | committed_then_revoked | 263.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 282 | active | active | 0% | active_revoked | 627.7 | 13.1 | adm=15(ping=12) wr=87 rd=111 frames=10 lines=58 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 283 | relay-active | active | 0% | active_revoked | 1200.7 | 12.3 | adm=8(ping=5) wr=141 rd=207 frames=21 lines=139 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 284 | screen_startup | screen_startup | 0% | active_revoked | 320.8 | 6.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 285 | handshake | handshake | 100% | setup_cancelled | 250.2 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 286 | commit | commit | 100% | setup_cancelled | 274.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 287 | active | active | 100% | active_revoked | 547.4 | 7.0 | adm=11(ping=8) wr=53 rd=74 frames=6 lines=35 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 288 | relay-active | active | 100% | active_revoked | 1323.3 | 20.3 | adm=10(ping=7) wr=182 rd=243 frames=26 lines=166 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 289 | screen_startup | screen_startup | 100% | active_revoked | 353.7 | 6.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 290 | handshake | handshake | 0% | setup_cancelled | 245.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 291 | commit | commit | 0% | committed_then_revoked | 273.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 292 | active | active | 0% | active_revoked | 719.3 | 18.9 | adm=18(ping=15) wr=104 rd=132 frames=11 lines=69 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 293 | relay-active | active | 0% | active_revoked | 1147.8 | 11.0 | adm=9(ping=6) wr=124 rd=191 frames=19 lines=124 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 294 | screen_startup | screen_startup | 0% | active_revoked | 353.3 | 7.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 295 | handshake | handshake | 100% | setup_cancelled | 255.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 296 | commit | commit | 100% | setup_cancelled | 274.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 297 | active | active | 100% | active_revoked | 516.7 | 11.9 | adm=11(ping=8) wr=51 rd=73 frames=6 lines=34 held=0 sends=71 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 298 | relay-active | active | 100% | active_revoked | 1087.6 | 9.1 | adm=8(ping=5) wr=107 rd=174 frames=19 lines=117 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 299 | screen_startup | screen_startup | 100% | active_revoked | 356.4 | 7.2 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 300 | handshake | handshake | 0% | setup_cancelled | 255.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 301 | commit | commit | 0% | committed_then_revoked | 263.7 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 302 | active | active | 0% | active_revoked | 655.8 | 16.1 | adm=13(ping=10) wr=63 rd=88 frames=8 lines=43 held=0 sends=57 egress=30 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 303 | relay-active | active | 0% | active_revoked | 1340.0 | 4.1 | adm=10(ping=7) wr=165 rd=231 frames=24 lines=159 held=0 sends=43 egress=38 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 304 | screen_startup | screen_startup | 0% | active_revoked | 370.3 | 8.5 | adm=2(ping=0) wr=2 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 305 | handshake | handshake | 100% | setup_cancelled | 252.4 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 306 | commit | commit | 100% | setup_cancelled | 299.3 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 307 | active | active | 100% | active_revoked | 611.1 | 5.3 | adm=14(ping=11) wr=76 rd=100 frames=9 lines=51 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 308 | relay-active | active | 100% | active_revoked | 1288.4 | 17.7 | adm=10(ping=7) wr=164 rd=228 frames=24 lines=155 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 309 | screen_startup | screen_startup | 100% | active_revoked | 361.9 | 7.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 310 | handshake | handshake | 0% | setup_cancelled | 234.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 311 | commit | commit | 0% | committed_then_revoked | 285.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 312 | active | active | 0% | active_revoked | 710.6 | 9.8 | adm=17(ping=14) wr=94 rd=122 frames=11 lines=63 held=0 sends=76 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 313 | relay-active | active | 0% | active_revoked | 1356.2 | 12.9 | adm=8(ping=5) wr=176 rd=234 frames=24 lines=103 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 314 | screen_startup | screen_startup | 0% | active_revoked | 335.2 | 7.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 315 | handshake | handshake | 100% | setup_cancelled | 258.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 316 | commit | commit | 100% | setup_cancelled | 293.6 | 0.9 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 317 | active | active | 100% | active_revoked | 656.4 | 19.2 | adm=13(ping=10) wr=69 rd=91 frames=8 lines=46 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 318 | relay-active | active | 100% | active_revoked | 1086.7 | 11.6 | adm=8(ping=5) wr=107 rd=174 frames=11 lines=114 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 3 | - |
| 319 | screen_startup | screen_startup | 100% | active_revoked | 331.1 | 7.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 320 | handshake | handshake | 0% | setup_cancelled | 244.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 321 | commit | commit | 0% | committed_then_revoked | 273.9 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 322 | active | active | 0% | active_revoked | 560.2 | 18.3 | adm=12(ping=9) wr=63 rd=85 frames=7 lines=42 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 323 | relay-active | active | 0% | active_revoked | 1186.0 | 8.7 | adm=9(ping=6) wr=137 rd=203 frames=21 lines=136 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 324 | screen_startup | screen_startup | 0% | active_revoked | 328.6 | 6.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 325 | handshake | handshake | 100% | setup_cancelled | 246.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 326 | commit | commit | 100% | setup_cancelled | 270.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 327 | active | active | 100% | active_revoked | 834.5 | 19.4 | adm=17(ping=14) wr=98 rd=124 frames=11 lines=65 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 328 | relay-active | active | 100% | active_revoked | 1277.9 | 17.6 | adm=8(ping=5) wr=161 rd=221 frames=24 lines=152 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 329 | screen_startup | screen_startup | 100% | active_revoked | 352.0 | 8.1 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 330 | handshake | handshake | 0% | setup_cancelled | 261.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 331 | commit | commit | 0% | committed_then_revoked | 268.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 332 | active | active | 0% | active_revoked | 751.8 | 20.5 | adm=18(ping=15) wr=110 rd=137 frames=12 lines=72 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 333 | relay-active | active | 0% | active_revoked | 1284.1 | 4.7 | adm=7(ping=4) wr=165 rd=224 frames=23 lines=153 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 334 | screen_startup | screen_startup | 0% | active_revoked | 337.1 | 10.1 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 335 | handshake | handshake | 100% | setup_cancelled | 264.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 336 | commit | commit | 100% | setup_cancelled | 278.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 337 | active | active | 100% | active_revoked | 722.2 | 20.8 | adm=18(ping=15) wr=105 rd=132 frames=11 lines=69 held=0 sends=76 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 338 | relay-active | active | 100% | active_revoked | 1313.2 | 16.0 | adm=9(ping=6) wr=176 rd=236 frames=26 lines=159 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 339 | screen_startup | screen_startup | 100% | active_revoked | 316.0 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 340 | handshake | handshake | 0% | setup_cancelled | 260.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 341 | commit | commit | 0% | committed_then_revoked | 292.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 342 | active | active | 0% | active_revoked | 749.2 | 4.1 | adm=19(ping=16) wr=114 rd=143 frames=12 lines=76 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 343 | relay-active | active | 0% | active_revoked | 1069.1 | 19.1 | adm=8(ping=5) wr=100 rd=166 frames=16 lines=108 held=0 sends=56 egress=52 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 344 | screen_startup | screen_startup | 0% | active_revoked | 365.6 | 7.6 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 345 | handshake | handshake | 100% | setup_cancelled | 254.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 346 | commit | commit | 100% | setup_cancelled | 269.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 347 | active | active | 100% | active_revoked | 755.6 | 21.3 | adm=18(ping=15) wr=105 rd=132 frames=11 lines=69 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 348 | relay-active | active | 100% | active_revoked | 1268.7 | 17.7 | adm=9(ping=6) wr=143 rd=208 frames=23 lines=141 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 349 | screen_startup | screen_startup | 100% | active_revoked | 385.6 | 8.6 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 350 | handshake | handshake | 0% | setup_cancelled | 258.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 351 | commit | commit | 0% | committed_then_revoked | 277.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 352 | active | active | 0% | active_revoked | 716.3 | 4.9 | adm=20(ping=17) wr=124 rd=154 frames=14 lines=83 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 353 | relay-active | active | 0% | active_revoked | 1177.8 | 6.4 | adm=8(ping=5) wr=121 rd=187 frames=19 lines=127 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 354 | screen_startup | screen_startup | 0% | active_revoked | 347.3 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 355 | handshake | handshake | 100% | setup_cancelled | 271.9 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 356 | commit | commit | 100% | setup_cancelled | 294.3 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 357 | active | active | 100% | active_revoked | 583.9 | 4.1 | adm=11(ping=8) wr=54 rd=76 frames=6 lines=37 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 358 | relay-active | active | 100% | active_revoked | 1111.2 | 12.9 | adm=7(ping=4) wr=69 rd=174 frames=19 lines=119 held=0 sends=47 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 359 | screen_startup | screen_startup | 100% | active_revoked | 374.8 | 8.0 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 360 | handshake | handshake | 0% | setup_cancelled | 248.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 361 | commit | commit | 0% | committed_then_revoked | 282.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 362 | active | active | 0% | active_revoked | 742.6 | 20.8 | adm=18(ping=15) wr=104 rd=130 frames=11 lines=68 held=0 sends=76 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 363 | relay-active | active | 0% | active_revoked | 1131.2 | 11.8 | adm=7(ping=4) wr=121 rd=183 frames=18 lines=122 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 364 | screen_startup | screen_startup | 0% | active_revoked | 347.7 | 10.3 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 365 | handshake | handshake | 100% | setup_cancelled | 268.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 366 | commit | commit | 100% | setup_cancelled | 287.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 367 | active | active | 100% | active_revoked | 633.5 | 10.7 | adm=14(ping=11) wr=76 rd=100 frames=9 lines=51 held=0 sends=74 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 368 | relay-active | active | 100% | active_revoked | 1072.8 | 11.2 | adm=7(ping=4) wr=102 rd=170 frames=18 lines=113 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 369 | screen_startup | screen_startup | 100% | active_revoked | 339.8 | 10.5 | adm=2(ping=0) wr=2 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 1 | 0 | - |
| 370 | handshake | handshake | 0% | setup_cancelled | 252.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 371 | commit | commit | 0% | committed_then_revoked | 273.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 372 | active | active | 0% | active_revoked | 586.2 | 15.5 | adm=12(ping=9) wr=63 rd=85 frames=7 lines=42 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 373 | relay-active | active | 0% | active_revoked | 1050.2 | 12.5 | adm=8(ping=5) wr=98 rd=165 frames=16 lines=108 held=0 sends=60 egress=52 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 374 | screen_startup | screen_startup | 0% | active_revoked | 371.5 | 7.5 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 375 | handshake | handshake | 100% | setup_cancelled | 256.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 376 | commit | commit | 100% | setup_cancelled | 271.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 377 | active | active | 100% | active_revoked | 543.7 | 18.2 | adm=11(ping=8) wr=57 rd=77 frames=7 lines=38 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 378 | relay-active | active | 100% | active_revoked | 1100.3 | 13.0 | adm=8(ping=5) wr=114 rd=181 frames=20 lines=122 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 379 | screen_startup | screen_startup | 100% | active_revoked | 323.2 | 7.9 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 1 | 0 | - |
| 380 | handshake | handshake | 0% | setup_cancelled | 253.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 381 | commit | commit | 0% | committed_then_revoked | 278.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 382 | active | active | 0% | active_revoked | 490.1 | 19.0 | adm=10(ping=7) wr=44 rd=64 frames=5 lines=29 held=0 sends=63 egress=34 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 383 | relay-active | active | 0% | active_revoked | 1044.7 | 9.6 | adm=8(ping=5) wr=96 rd=165 frames=16 lines=107 held=0 sends=60 egress=52 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 384 | screen_startup | screen_startup | 0% | active_revoked | 330.1 | 7.9 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 385 | handshake | handshake | 100% | setup_cancelled | 265.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 386 | commit | commit | 100% | setup_cancelled | 278.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 387 | active | active | 100% | active_revoked | 546.7 | 19.8 | adm=10(ping=7) wr=44 rd=64 frames=5 lines=29 held=0 sends=63 egress=34 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 388 | relay-active | active | 100% | active_revoked | 1116.1 | 12.2 | adm=7(ping=4) wr=113 rd=176 frames=19 lines=121 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 389 | screen_startup | screen_startup | 100% | active_revoked | 339.7 | 7.7 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=4 | 0 | 0 | - |
| 390 | handshake | handshake | 0% | setup_cancelled | 245.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 391 | commit | commit | 0% | committed_then_revoked | 272.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 392 | active | active | 0% | active_revoked | 668.2 | 10.7 | adm=15(ping=12) wr=88 rd=111 frames=10 lines=58 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 393 | relay-active | active | 0% | active_revoked | 1207.9 | 11.9 | adm=9(ping=6) wr=140 rd=204 frames=21 lines=134 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 394 | screen_startup | screen_startup | 0% | active_revoked | 336.1 | 8.2 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 395 | handshake | handshake | 100% | setup_cancelled | 260.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 396 | commit | commit | 100% | setup_cancelled | 271.9 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 397 | active | active | 100% | active_revoked | 552.6 | 2.8 | adm=10(ping=7) wr=48 rd=68 frames=6 lines=33 held=0 sends=69 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 398 | relay-active | active | 100% | active_revoked | 1323.9 | 12.6 | adm=7(ping=4) wr=115 rd=179 frames=19 lines=122 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 399 | screen_startup | screen_startup | 100% | active_revoked | 355.7 | 8.2 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=4 | 0 | 0 | - |
| 400 | handshake | handshake | 0% | setup_cancelled | 255.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 401 | commit | commit | 0% | committed_then_revoked | 280.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 402 | active | active | 0% | active_revoked | 570.2 | 5.1 | adm=12(ping=9) wr=60 rd=82 frames=7 lines=41 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 403 | relay-active | active | 0% | active_revoked | 1197.9 | 11.2 | adm=9(ping=6) wr=135 rd=201 frames=20 lines=115 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 404 | screen_startup | screen_startup | 0% | active_revoked | 365.0 | 7.8 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 405 | handshake | handshake | 100% | setup_cancelled | 267.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 406 | commit | commit | 100% | setup_cancelled | 297.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 407 | active | active | 100% | active_revoked | 496.5 | 3.0 | adm=9(ping=6) wr=41 rd=59 frames=5 lines=28 held=0 sends=59 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 408 | relay-active | active | 100% | active_revoked | 1245.8 | 6.5 | adm=9(ping=6) wr=142 rd=206 frames=22 lines=141 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 409 | screen_startup | screen_startup | 100% | active_revoked | 377.0 | 10.6 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 1 | 0 | - |
| 410 | handshake | handshake | 0% | setup_cancelled | 249.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 411 | commit | commit | 0% | committed_then_revoked | 272.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 412 | active | active | 0% | active_revoked | 796.3 | 15.8 | adm=20(ping=17) wr=122 rd=152 frames=13 lines=81 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 413 | relay-active | active | 0% | active_revoked | 1182.9 | 10.3 | adm=9(ping=6) wr=125 rd=194 frames=19 lines=126 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 414 | screen_startup | screen_startup | 0% | active_revoked | 355.2 | 7.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 415 | handshake | handshake | 100% | setup_cancelled | 285.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 416 | commit | commit | 100% | setup_cancelled | 287.9 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 417 | active | active | 100% | active_revoked | 591.2 | 14.9 | adm=12(ping=9) wr=65 rd=86 frames=7 lines=43 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 418 | relay-active | active | 100% | active_revoked | 1213.2 | 12.8 | adm=6(ping=3) wr=143 rd=202 frames=22 lines=141 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 419 | screen_startup | screen_startup | 100% | active_revoked | 357.2 | 8.0 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 420 | handshake | handshake | 0% | setup_cancelled | 283.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 421 | commit | commit | 0% | committed_then_revoked | 269.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 422 | active | active | 0% | active_revoked | 526.1 | 4.3 | adm=10(ping=7) wr=47 rd=67 frames=6 lines=32 held=0 sends=68 egress=38 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 423 | relay-active | active | 0% | active_revoked | 1049.2 | 16.0 | adm=8(ping=5) wr=100 rd=166 frames=17 lines=108 held=0 sends=60 egress=52 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 424 | screen_startup | screen_startup | 0% | active_revoked | 374.2 | 7.7 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 425 | handshake | handshake | 100% | setup_cancelled | 242.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 426 | commit | commit | 100% | setup_cancelled | 284.5 | 1.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 427 | active | active | 100% | active_revoked | 595.2 | 21.0 | adm=14(ping=11) wr=74 rd=98 frames=8 lines=49 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 428 | relay-active | active | 100% | active_revoked | 1298.9 | 13.8 | adm=9(ping=6) wr=165 rd=226 frames=25 lines=155 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 7 | - |
| 429 | screen_startup | screen_startup | 100% | active_revoked | 355.2 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 430 | handshake | handshake | 0% | setup_cancelled | 250.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 431 | commit | commit | 0% | committed_then_revoked | 285.4 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 432 | active | active | 0% | active_revoked | 741.0 | 6.6 | adm=17(ping=14) wr=101 rd=127 frames=11 lines=68 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 433 | relay-active | active | 0% | active_revoked | 1151.3 | 19.4 | adm=9(ping=6) wr=121 rd=191 frames=19 lines=124 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 434 | screen_startup | screen_startup | 0% | active_revoked | 335.4 | 7.0 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 435 | handshake | handshake | 100% | setup_cancelled | 261.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 436 | commit | commit | 100% | setup_cancelled | 257.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 437 | active | active | 100% | active_revoked | 685.1 | 5.2 | adm=16(ping=13) wr=90 rd=115 frames=10 lines=60 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 438 | relay-active | active | 100% | active_revoked | 1272.8 | 14.2 | adm=10(ping=7) wr=156 rd=221 frames=23 lines=150 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 439 | screen_startup | screen_startup | 100% | active_revoked | 349.0 | 7.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 440 | handshake | handshake | 0% | setup_cancelled | 267.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 441 | commit | commit | 0% | committed_then_revoked | 276.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 442 | active | active | 0% | active_revoked | 788.4 | 9.4 | adm=20(ping=17) wr=118 rd=148 frames=13 lines=79 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 443 | relay-active | active | 0% | active_revoked | 1200.1 | 3.8 | adm=8(ping=5) wr=124 rd=200 frames=20 lines=135 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 444 | screen_startup | screen_startup | 0% | active_revoked | 362.6 | 7.3 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 445 | handshake | handshake | 100% | setup_cancelled | 255.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 446 | commit | commit | 100% | setup_cancelled | 261.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 447 | active | active | 100% | active_revoked | 799.0 | 5.5 | adm=21(ping=18) wr=126 rd=157 frames=14 lines=84 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 448 | relay-active | active | 100% | active_revoked | 1358.6 | 18.5 | adm=10(ping=7) wr=180 rd=241 frames=26 lines=166 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 449 | screen_startup | screen_startup | 100% | active_revoked | 349.3 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 450 | handshake | handshake | 0% | setup_cancelled | 245.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 451 | commit | commit | 0% | committed_then_revoked | 307.6 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 452 | active | active | 0% | active_revoked | 543.1 | 19.8 | adm=10(ping=7) wr=44 rd=64 frames=5 lines=29 held=0 sends=63 egress=34 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 453 | relay-active | active | 0% | active_revoked | 1130.8 | 11.2 | adm=7(ping=4) wr=107 rd=177 frames=18 lines=118 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 454 | screen_startup | screen_startup | 0% | active_revoked | 367.9 | 8.6 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 455 | handshake | handshake | 100% | setup_cancelled | 250.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 456 | commit | commit | 100% | setup_cancelled | 289.0 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 457 | active | active | 100% | active_revoked | 604.0 | 15.3 | adm=12(ping=9) wr=63 rd=84 frames=7 lines=41 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 458 | relay-active | active | 100% | active_revoked | 1227.0 | 11.7 | adm=9(ping=6) wr=144 rd=210 frames=22 lines=143 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 459 | screen_startup | screen_startup | 100% | active_revoked | 369.6 | 6.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 460 | handshake | handshake | 0% | setup_cancelled | 280.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 461 | commit | commit | 0% | committed_then_revoked | 298.3 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 462 | active | active | 0% | active_revoked | 682.5 | 20.5 | adm=18(ping=15) wr=104 rd=130 frames=11 lines=68 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 463 | relay-active | active | 0% | active_revoked | 1145.0 | 7.2 | adm=8(ping=5) wr=108 rd=173 frames=17 lines=116 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 464 | screen_startup | screen_startup | 0% | active_revoked | 352.0 | 6.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 465 | handshake | handshake | 100% | setup_cancelled | 246.2 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 466 | commit | commit | 100% | setup_cancelled | 275.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 467 | active | active | 100% | active_revoked | 624.3 | 17.2 | adm=11(ping=8) wr=57 rd=77 frames=7 lines=38 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 468 | relay-active | active | 100% | active_revoked | 1187.3 | 3.2 | adm=9(ping=6) wr=116 rd=185 frames=19 lines=103 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 2 | - |
| 469 | screen_startup | screen_startup | 100% | active_revoked | 384.2 | 7.8 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 470 | handshake | handshake | 0% | setup_cancelled | 246.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 471 | commit | commit | 0% | committed_then_revoked | 268.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 472 | active | active | 0% | active_revoked | 602.4 | 7.0 | adm=14(ping=11) wr=71 rd=96 frames=8 lines=49 held=0 sends=78 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 473 | relay-active | active | 0% | active_revoked | 1134.5 | 7.2 | adm=7(ping=4) wr=121 rd=184 frames=19 lines=121 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 474 | screen_startup | screen_startup | 0% | active_revoked | 386.4 | 8.3 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 475 | handshake | handshake | 100% | setup_cancelled | 250.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 476 | commit | commit | 100% | setup_cancelled | 300.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 477 | active | active | 100% | active_revoked | 554.9 | 16.8 | adm=10(ping=7) wr=46 rd=65 frames=5 lines=30 held=0 sends=64 egress=35 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 478 | relay-active | active | 100% | active_revoked | 1286.7 | 13.8 | adm=8(ping=5) wr=151 rd=215 frames=23 lines=121 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 14 | - |
| 479 | screen_startup | screen_startup | 100% | active_revoked | 414.0 | 8.4 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 480 | handshake | handshake | 0% | setup_cancelled | 272.2 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 481 | commit | commit | 0% | committed_then_revoked | 265.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 482 | active | active | 0% | active_revoked | 773.1 | 18.2 | adm=20(ping=17) wr=117 rd=147 frames=13 lines=78 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 483 | relay-active | active | 0% | active_revoked | 1360.1 | 15.4 | adm=10(ping=7) wr=187 rd=246 frames=25 lines=167 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 484 | screen_startup | screen_startup | 0% | active_revoked | 366.4 | 10.3 | adm=3(ping=1) wr=3 rd=7 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 485 | handshake | handshake | 100% | setup_cancelled | 255.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 486 | commit | commit | 100% | setup_cancelled | 281.7 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 487 | active | active | 100% | active_revoked | 598.5 | 16.2 | adm=12(ping=9) wr=64 rd=85 frames=7 lines=42 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 488 | relay-active | active | 100% | active_revoked | 1330.7 | 11.9 | adm=10(ping=7) wr=178 rd=241 frames=26 lines=162 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 489 | screen_startup | screen_startup | 100% | active_revoked | 349.7 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 490 | handshake | handshake | 0% | setup_cancelled | 279.9 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 491 | commit | commit | 0% | committed_then_revoked | 279.2 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 492 | active | active | 0% | active_revoked | 715.4 | 7.3 | adm=18(ping=15) wr=96 rd=124 frames=11 lines=63 held=0 sends=83 egress=44 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 493 | relay-active | active | 0% | active_revoked | 1295.4 | 9.7 | adm=10(ping=7) wr=163 rd=229 frames=23 lines=152 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 494 | screen_startup | screen_startup | 0% | active_revoked | 359.4 | 7.5 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 495 | handshake | handshake | 100% | setup_cancelled | 266.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 496 | commit | commit | 100% | setup_cancelled | 262.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 497 | active | active | 100% | active_revoked | 543.8 | 4.1 | adm=10(ping=7) wr=42 rd=62 frames=5 lines=29 held=0 sends=62 egress=34 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 498 | relay-active | active | 100% | active_revoked | 1329.7 | 14.7 | adm=9(ping=6) wr=176 rd=237 frames=26 lines=164 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 499 | screen_startup | screen_startup | 100% | active_revoked | 379.1 | 7.6 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 500 | handshake | handshake | 0% | setup_cancelled | 269.8 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 501 | commit | commit | 0% | committed_then_revoked | 279.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 502 | active | active | 0% | active_revoked | 748.6 | 3.9 | adm=19(ping=16) wr=109 rd=139 frames=12 lines=74 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 503 | relay-active | active | 0% | active_revoked | 1286.3 | 18.3 | adm=9(ping=6) wr=166 rd=226 frames=23 lines=152 held=0 sends=49 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 504 | screen_startup | screen_startup | 0% | active_revoked | 319.0 | 8.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 505 | handshake | handshake | 100% | setup_cancelled | 244.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 506 | commit | commit | 100% | setup_cancelled | 277.5 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 507 | active | active | 100% | active_revoked | 570.1 | 9.8 | adm=12(ping=9) wr=59 rd=81 frames=7 lines=40 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 508 | relay-active | active | 100% | active_revoked | 1243.6 | 15.9 | adm=8(ping=5) wr=152 rd=212 frames=23 lines=143 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 509 | screen_startup | screen_startup | 100% | active_revoked | 328.4 | 6.5 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 510 | handshake | handshake | 0% | setup_cancelled | 246.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 511 | commit | commit | 0% | committed_then_revoked | 262.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 512 | active | active | 0% | active_revoked | 604.5 | 15.0 | adm=14(ping=11) wr=81 rd=104 frames=9 lines=53 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 513 | relay-active | active | 0% | active_revoked | 1290.5 | 16.1 | adm=10(ping=7) wr=168 rd=230 frames=24 lines=156 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 514 | screen_startup | screen_startup | 0% | active_revoked | 332.3 | 18.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 515 | handshake | handshake | 100% | setup_cancelled | 260.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 516 | commit | commit | 100% | setup_cancelled | 274.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 517 | active | active | 100% | active_revoked | 793.1 | 3.0 | adm=21(ping=18) wr=125 rd=157 frames=14 lines=84 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 518 | relay-active | active | 100% | active_revoked | 1252.8 | 12.5 | adm=10(ping=7) wr=156 rd=220 frames=24 lines=149 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 519 | screen_startup | screen_startup | 100% | active_revoked | 373.1 | 10.8 | adm=2(ping=0) wr=3 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 520 | handshake | handshake | 0% | setup_cancelled | 258.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 521 | commit | commit | 0% | committed_then_revoked | 289.9 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 522 | active | active | 0% | active_revoked | 729.3 | 13.0 | adm=17(ping=14) wr=100 rd=126 frames=11 lines=67 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 523 | relay-active | active | 0% | active_revoked | 1087.3 | 12.5 | adm=8(ping=5) wr=108 rd=175 frames=17 lines=115 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 524 | screen_startup | screen_startup | 0% | active_revoked | 341.9 | 8.2 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 525 | handshake | handshake | 100% | setup_cancelled | 253.9 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 526 | commit | commit | 100% | setup_cancelled | 276.6 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 527 | active | active | 100% | active_revoked | 554.4 | 22.5 | adm=11(ping=8) wr=57 rd=77 frames=7 lines=38 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 528 | relay-active | active | 100% | active_revoked | 1440.1 | 14.6 | adm=10(ping=7) wr=159 rd=223 frames=20 lines=148 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 529 | screen_startup | screen_startup | 100% | active_revoked | 370.1 | 7.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 530 | handshake | handshake | 0% | setup_cancelled | 280.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 531 | commit | commit | 0% | committed_then_revoked | 285.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 532 | active | active | 0% | active_revoked | 581.6 | 20.7 | adm=12(ping=9) wr=61 rd=83 frames=7 lines=40 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 533 | relay-active | active | 0% | active_revoked | 1082.7 | 4.1 | adm=8(ping=5) wr=103 rd=172 frames=17 lines=111 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 534 | screen_startup | screen_startup | 0% | active_revoked | 330.1 | 7.9 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 535 | handshake | handshake | 100% | setup_cancelled | 263.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 536 | commit | commit | 100% | setup_cancelled | 261.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 537 | active | active | 100% | active_revoked | 557.0 | 10.0 | adm=11(ping=8) wr=52 rd=74 frames=6 lines=35 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 538 | relay-active | active | 100% | active_revoked | 1342.4 | 5.7 | adm=10(ping=7) wr=155 rd=224 frames=24 lines=153 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 539 | screen_startup | screen_startup | 100% | active_revoked | 350.2 | 7.6 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 540 | handshake | handshake | 0% | setup_cancelled | 271.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 541 | commit | commit | 0% | committed_then_revoked | 276.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 542 | active | active | 0% | active_revoked | 532.8 | 19.3 | adm=11(ping=8) wr=55 rd=75 frames=7 lines=36 held=0 sends=74 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 543 | relay-active | active | 0% | active_revoked | 1099.9 | 12.5 | adm=9(ping=6) wr=111 rd=178 frames=18 lines=119 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 544 | screen_startup | screen_startup | 0% | active_revoked | 321.7 | 5.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 545 | handshake | handshake | 100% | setup_cancelled | 250.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 546 | commit | commit | 100% | setup_cancelled | 266.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 547 | active | active | 100% | active_revoked | 750.2 | 14.0 | adm=20(ping=17) wr=118 rd=148 frames=13 lines=79 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 548 | relay-active | active | 100% | active_revoked | 1286.2 | 18.5 | adm=8(ping=5) wr=162 rd=222 frames=24 lines=150 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 549 | screen_startup | screen_startup | 100% | active_revoked | 367.6 | 6.9 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 550 | handshake | handshake | 0% | setup_cancelled | 249.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 551 | commit | commit | 0% | committed_then_revoked | 269.5 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 552 | active | active | 0% | active_revoked | 1002.2 | 10.1 | adm=20(ping=17) wr=124 rd=154 frames=14 lines=83 held=0 sends=76 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 553 | relay-active | active | 0% | active_revoked | 1181.2 | 12.4 | adm=8(ping=5) wr=134 rd=199 frames=20 lines=133 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 554 | screen_startup | screen_startup | 0% | active_revoked | 361.4 | 6.0 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 555 | handshake | handshake | 100% | setup_cancelled | 249.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 556 | commit | commit | 100% | setup_cancelled | 268.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 557 | active | active | 100% | active_revoked | 667.2 | 12.0 | adm=15(ping=12) wr=87 rd=110 frames=10 lines=57 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 558 | relay-active | active | 100% | active_revoked | 1240.1 | 4.3 | adm=10(ping=7) wr=148 rd=215 frames=23 lines=146 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 559 | screen_startup | screen_startup | 100% | active_revoked | 357.5 | 6.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 560 | handshake | handshake | 0% | setup_cancelled | 260.7 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 561 | commit | commit | 0% | committed_then_revoked | 272.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 562 | active | active | 0% | active_revoked | 733.0 | 15.2 | adm=19(ping=16) wr=117 rd=144 frames=13 lines=77 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 563 | relay-active | active | 0% | active_revoked | 1202.9 | 12.1 | adm=9(ping=6) wr=141 rd=206 frames=21 lines=140 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 564 | screen_startup | screen_startup | 0% | active_revoked | 338.1 | 8.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 565 | handshake | handshake | 100% | setup_cancelled | 247.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 566 | commit | commit | 100% | setup_cancelled | 282.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 567 | active | active | 100% | active_revoked | 619.3 | 3.4 | adm=13(ping=10) wr=71 rd=93 frames=8 lines=48 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 568 | relay-active | active | 100% | active_revoked | 1361.6 | 12.1 | adm=11(ping=8) wr=167 rd=250 frames=27 lines=169 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 3 | - |
| 569 | screen_startup | screen_startup | 100% | active_revoked | 355.2 | 10.5 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 570 | handshake | handshake | 0% | setup_cancelled | 252.9 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 571 | commit | commit | 0% | committed_then_revoked | 272.1 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 572 | active | active | 0% | active_revoked | 730.6 | 11.2 | adm=18(ping=15) wr=105 rd=133 frames=12 lines=70 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 573 | relay-active | active | 0% | active_revoked | 1521.7 | 15.6 | adm=8(ping=5) wr=121 rd=184 frames=19 lines=124 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 574 | screen_startup | screen_startup | 0% | active_revoked | 349.4 | 7.4 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 575 | handshake | handshake | 100% | setup_cancelled | 250.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 576 | commit | commit | 100% | setup_cancelled | 273.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 577 | active | active | 100% | active_revoked | 708.7 | 5.0 | adm=17(ping=14) wr=96 rd=122 frames=11 lines=65 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 578 | relay-active | active | 100% | active_revoked | 1286.4 | 4.8 | adm=9(ping=6) wr=152 rd=218 frames=23 lines=150 held=0 sends=41 egress=35 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 7 | - |
| 579 | screen_startup | screen_startup | 100% | active_revoked | 379.8 | 7.3 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 580 | handshake | handshake | 0% | setup_cancelled | 288.5 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 581 | commit | commit | 0% | committed_then_revoked | 274.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 582 | active | active | 0% | active_revoked | 561.1 | 20.7 | adm=11(ping=8) wr=58 rd=77 frames=7 lines=38 held=0 sends=72 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 583 | relay-active | active | 0% | active_revoked | 1079.5 | 14.9 | adm=9(ping=6) wr=108 rd=176 frames=18 lines=117 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 584 | screen_startup | screen_startup | 0% | active_revoked | 354.7 | 9.4 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 585 | handshake | handshake | 100% | setup_cancelled | 265.5 | 2.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 586 | commit | commit | 100% | setup_cancelled | 283.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 587 | active | active | 100% | active_revoked | 542.8 | 1.4 | adm=11(ping=8) wr=53 rd=75 frames=7 lines=36 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 588 | relay-active | active | 100% | active_revoked | 1104.8 | 18.6 | adm=9(ping=6) wr=112 rd=182 frames=19 lines=121 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 15 | - |
| 589 | screen_startup | screen_startup | 100% | active_revoked | 331.6 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 590 | handshake | handshake | 0% | setup_cancelled | 246.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 591 | commit | commit | 0% | committed_then_revoked | 276.4 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 592 | active | active | 0% | active_revoked | 512.0 | 13.6 | adm=10(ping=7) wr=45 rd=65 frames=5 lines=30 held=0 sends=64 egress=35 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 593 | relay-active | active | 0% | active_revoked | 1231.6 | 13.1 | adm=8(ping=5) wr=139 rd=214 frames=16 lines=147 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 594 | screen_startup | screen_startup | 0% | active_revoked | 326.7 | 7.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 595 | handshake | handshake | 100% | setup_cancelled | 262.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 596 | commit | commit | 100% | setup_cancelled | 262.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 597 | active | active | 100% | active_revoked | 595.3 | 19.3 | adm=14(ping=11) wr=74 rd=98 frames=8 lines=49 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 598 | relay-active | active | 100% | active_revoked | 1333.4 | 10.6 | adm=10(ping=7) wr=175 rd=244 frames=26 lines=167 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 599 | screen_startup | screen_startup | 100% | active_revoked | 339.2 | 7.5 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 600 | handshake | handshake | 0% | setup_cancelled | 253.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 601 | commit | commit | 0% | committed_then_revoked | 321.1 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 602 | active | active | 0% | active_revoked | 735.6 | 15.4 | adm=15(ping=12) wr=87 rd=111 frames=10 lines=58 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 603 | relay-active | active | 0% | active_revoked | 1137.5 | 13.0 | adm=9(ping=6) wr=107 rd=177 frames=18 lines=116 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 604 | screen_startup | screen_startup | 0% | active_revoked | 341.1 | 15.3 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 605 | handshake | handshake | 100% | setup_cancelled | 239.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 606 | commit | commit | 100% | setup_cancelled | 285.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 607 | active | active | 100% | active_revoked | 819.3 | 4.4 | adm=21(ping=18) wr=126 rd=158 frames=14 lines=85 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 608 | relay-active | active | 100% | active_revoked | 1167.4 | 15.1 | adm=8(ping=5) wr=111 rd=182 frames=18 lines=120 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 609 | screen_startup | screen_startup | 100% | active_revoked | 322.7 | 7.6 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 610 | handshake | handshake | 0% | setup_cancelled | 266.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 611 | commit | commit | 0% | committed_then_revoked | 303.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 612 | active | active | 0% | active_revoked | 748.5 | 9.7 | adm=18(ping=15) wr=106 rd=134 frames=12 lines=71 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 613 | relay-active | active | 0% | active_revoked | 1141.0 | 13.8 | adm=7(ping=4) wr=117 rd=181 frames=19 lines=122 held=0 sends=43 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 614 | screen_startup | screen_startup | 0% | active_revoked | 347.4 | 6.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 615 | handshake | handshake | 100% | setup_cancelled | 245.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 616 | commit | commit | 100% | setup_cancelled | 277.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 617 | active | active | 100% | active_revoked | 686.7 | 20.8 | adm=16(ping=13) wr=92 rd=118 frames=10 lines=61 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 618 | relay-active | active | 100% | active_revoked | 1066.6 | 12.5 | adm=8(ping=5) wr=101 rd=167 frames=18 lines=108 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 3 | - |
| 619 | screen_startup | screen_startup | 100% | active_revoked | 354.0 | 14.1 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 620 | handshake | handshake | 0% | setup_cancelled | 266.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 621 | commit | commit | 0% | committed_then_revoked | 287.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 622 | active | active | 0% | active_revoked | 793.9 | 10.1 | adm=20(ping=17) wr=118 rd=148 frames=13 lines=79 held=0 sends=77 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 623 | relay-active | active | 0% | active_revoked | 1109.5 | 2.5 | adm=7(ping=4) wr=70 rd=172 frames=18 lines=80 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 624 | screen_startup | screen_startup | 0% | active_revoked | 332.0 | 10.6 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 625 | handshake | handshake | 100% | setup_cancelled | 266.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 626 | commit | commit | 100% | setup_cancelled | 275.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 627 | active | active | 100% | active_revoked | 685.2 | 13.8 | adm=16(ping=13) wr=94 rd=120 frames=10 lines=63 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 628 | relay-active | active | 100% | active_revoked | 1355.9 | 4.3 | adm=11(ping=8) wr=187 rd=250 frames=27 lines=171 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 629 | screen_startup | screen_startup | 100% | active_revoked | 372.9 | 8.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 630 | handshake | handshake | 0% | setup_cancelled | 276.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 631 | commit | commit | 0% | committed_then_revoked | 266.6 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 632 | active | active | 0% | active_revoked | 748.3 | 18.8 | adm=16(ping=13) wr=94 rd=119 frames=10 lines=62 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 633 | relay-active | active | 0% | active_revoked | 1240.7 | 11.6 | adm=10(ping=7) wr=151 rd=215 frames=22 lines=143 held=0 sends=47 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 634 | screen_startup | screen_startup | 0% | active_revoked | 382.6 | 10.4 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 635 | handshake | handshake | 100% | setup_cancelled | 264.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 636 | commit | commit | 100% | setup_cancelled | 276.7 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 637 | active | active | 100% | active_revoked | 902.6 | 8.6 | adm=21(ping=18) wr=106 rd=146 frames=14 lines=74 held=0 sends=80 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 638 | relay-active | active | 100% | active_revoked | 1125.7 | 19.8 | adm=9(ping=6) wr=118 rd=185 frames=20 lines=124 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 639 | screen_startup | screen_startup | 100% | active_revoked | 322.9 | 6.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 640 | handshake | handshake | 0% | setup_cancelled | 254.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 641 | commit | commit | 0% | committed_then_revoked | 303.0 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 642 | active | active | 0% | active_revoked | 837.7 | 21.7 | adm=21(ping=18) wr=123 rd=155 frames=13 lines=82 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 643 | relay-active | active | 0% | active_revoked | 1213.4 | 12.9 | adm=8(ping=5) wr=123 rd=201 frames=22 lines=130 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 644 | screen_startup | screen_startup | 0% | active_revoked | 319.7 | 7.7 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 645 | handshake | handshake | 100% | setup_cancelled | 282.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 646 | commit | commit | 100% | setup_cancelled | 269.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 647 | active | active | 100% | active_revoked | 720.6 | 17.0 | adm=18(ping=15) wr=104 rd=132 frames=11 lines=69 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 648 | relay-active | active | 100% | active_revoked | 1251.1 | 9.6 | adm=10(ping=7) wr=158 rd=222 frames=24 lines=149 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 2 | - |
| 649 | screen_startup | screen_startup | 100% | active_revoked | 368.9 | 7.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 650 | handshake | handshake | 0% | setup_cancelled | 255.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 651 | commit | commit | 0% | committed_then_revoked | 271.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 652 | active | active | 0% | active_revoked | 532.9 | 3.5 | adm=10(ping=7) wr=48 rd=68 frames=6 lines=33 held=0 sends=69 egress=39 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 653 | relay-active | active | 0% | active_revoked | 1329.6 | 3.5 | adm=10(ping=7) wr=173 rd=235 frames=24 lines=158 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 654 | screen_startup | screen_startup | 0% | active_revoked | 382.9 | 13.6 | adm=2(ping=0) wr=1 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 655 | handshake | handshake | 100% | setup_cancelled | 269.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 656 | commit | commit | 100% | setup_cancelled | 268.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 657 | active | active | 100% | active_revoked | 523.3 | 20.2 | adm=10(ping=7) wr=44 rd=64 frames=5 lines=29 held=0 sends=63 egress=34 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 658 | relay-active | active | 100% | active_revoked | 1240.5 | 15.6 | adm=8(ping=5) wr=143 rd=202 frames=22 lines=139 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 659 | screen_startup | screen_startup | 100% | active_revoked | 314.0 | 7.6 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 660 | handshake | handshake | 0% | setup_cancelled | 270.4 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 661 | commit | commit | 0% | committed_then_revoked | 268.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 662 | active | active | 0% | active_revoked | 577.7 | 5.5 | adm=12(ping=9) wr=60 rd=81 frames=7 lines=40 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 663 | relay-active | active | 0% | active_revoked | 1219.1 | 11.4 | adm=10(ping=7) wr=131 rd=214 frames=22 lines=145 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 664 | screen_startup | screen_startup | 0% | active_revoked | 360.6 | 8.1 | adm=3(ping=1) wr=3 rd=8 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 665 | handshake | handshake | 100% | setup_cancelled | 245.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 666 | commit | commit | 100% | setup_cancelled | 299.8 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 667 | active | active | 100% | active_revoked | 638.3 | 19.8 | adm=15(ping=12) wr=86 rd=110 frames=10 lines=57 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 668 | relay-active | active | 100% | active_revoked | 1326.8 | 11.8 | adm=9(ping=6) wr=168 rd=235 frames=26 lines=162 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 669 | screen_startup | screen_startup | 100% | active_revoked | 363.6 | 7.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 670 | handshake | handshake | 0% | setup_cancelled | 248.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 671 | commit | commit | 0% | committed_then_revoked | 291.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 672 | active | active | 0% | active_revoked | 559.5 | 2.5 | adm=11(ping=8) wr=53 rd=75 frames=6 lines=36 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 673 | relay-active | active | 0% | active_revoked | 1118.4 | 17.9 | adm=9(ping=6) wr=116 rd=183 frames=19 lines=122 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 674 | screen_startup | screen_startup | 0% | active_revoked | 349.2 | 7.3 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 675 | handshake | handshake | 100% | setup_cancelled | 259.1 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 676 | commit | commit | 100% | setup_cancelled | 262.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 677 | active | active | 100% | active_revoked | 610.8 | 20.0 | adm=14(ping=11) wr=80 rd=103 frames=9 lines=52 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 678 | relay-active | active | 100% | active_revoked | 1348.8 | 13.0 | adm=10(ping=7) wr=169 rd=233 frames=26 lines=158 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 679 | screen_startup | screen_startup | 100% | active_revoked | 416.9 | 12.0 | adm=3(ping=1) wr=3 rd=9 frames=0 lines=5 held=0 sends=9 egress=6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 680 | handshake | handshake | 0% | setup_cancelled | 274.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 681 | commit | commit | 0% | committed_then_revoked | 261.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 682 | active | active | 0% | active_revoked | 545.4 | 6.4 | adm=11(ping=8) wr=52 rd=74 frames=6 lines=35 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 683 | relay-active | active | 0% | active_revoked | 1332.1 | 20.7 | adm=10(ping=7) wr=181 rd=242 frames=25 lines=163 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 684 | screen_startup | screen_startup | 0% | active_revoked | 351.8 | 7.5 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 685 | handshake | handshake | 100% | setup_cancelled | 247.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 686 | commit | commit | 100% | setup_cancelled | 269.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 687 | active | active | 100% | active_revoked | 611.5 | 20.6 | adm=14(ping=11) wr=80 rd=104 frames=9 lines=53 held=0 sends=76 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 688 | relay-active | active | 100% | active_revoked | 1108.6 | 15.0 | adm=7(ping=4) wr=112 rd=178 frames=19 lines=121 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 689 | screen_startup | screen_startup | 100% | active_revoked | 337.6 | 7.5 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 690 | handshake | handshake | 0% | setup_cancelled | 253.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 691 | commit | commit | 0% | committed_then_revoked | 280.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 692 | active | active | 0% | active_revoked | 663.2 | 12.4 | adm=15(ping=12) wr=82 rd=108 frames=9 lines=55 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 693 | relay-active | active | 0% | active_revoked | 1183.5 | 18.2 | adm=8(ping=5) wr=134 rd=198 frames=20 lines=132 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 694 | screen_startup | screen_startup | 0% | active_revoked | 316.8 | 7.8 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 695 | handshake | handshake | 100% | setup_cancelled | 253.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 696 | commit | commit | 100% | setup_cancelled | 274.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 697 | active | active | 100% | active_revoked | 546.1 | 19.0 | adm=11(ping=8) wr=56 rd=75 frames=7 lines=36 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 698 | relay-active | active | 100% | active_revoked | 1266.1 | 4.1 | adm=10(ping=7) wr=148 rd=215 frames=23 lines=146 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 699 | screen_startup | screen_startup | 100% | active_revoked | 355.9 | 7.5 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 700 | handshake | handshake | 0% | setup_cancelled | 256.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 701 | commit | commit | 0% | committed_then_revoked | 268.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 702 | active | active | 0% | active_revoked | 515.1 | 10.5 | adm=9(ping=6) wr=40 rd=57 frames=5 lines=26 held=0 sends=56 egress=31 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 703 | relay-active | active | 0% | active_revoked | 1244.5 | 11.0 | adm=9(ping=6) wr=152 rd=217 frames=22 lines=146 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 704 | screen_startup | screen_startup | 0% | active_revoked | 556.3 | 8.1 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 705 | handshake | handshake | 100% | setup_cancelled | 245.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 706 | commit | commit | 100% | setup_cancelled | 278.2 | 0.9 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 707 | active | active | 100% | active_revoked | 549.7 | 18.1 | adm=11(ping=8) wr=52 rd=74 frames=6 lines=35 held=0 sends=71 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 708 | relay-active | active | 100% | active_revoked | 1268.3 | 11.9 | adm=10(ping=7) wr=157 rd=222 frames=24 lines=151 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 709 | screen_startup | screen_startup | 100% | active_revoked | 329.8 | 7.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 710 | handshake | handshake | 0% | setup_cancelled | 268.6 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 711 | commit | commit | 0% | committed_then_revoked | 278.9 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 712 | active | active | 0% | active_revoked | 756.1 | 20.9 | adm=20(ping=17) wr=118 rd=148 frames=13 lines=79 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 713 | relay-active | active | 0% | active_revoked | 1184.9 | 11.0 | adm=8(ping=5) wr=121 rd=198 frames=20 lines=134 held=0 sends=45 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 714 | screen_startup | screen_startup | 0% | active_revoked | 359.9 | 6.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 715 | handshake | handshake | 100% | setup_cancelled | 245.2 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 716 | commit | commit | 100% | setup_cancelled | 269.1 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 717 | active | active | 100% | active_revoked | 569.2 | 10.4 | adm=12(ping=9) wr=60 rd=81 frames=7 lines=40 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 718 | relay-active | active | 100% | active_revoked | 1166.9 | 20.2 | adm=9(ping=6) wr=133 rd=199 frames=21 lines=134 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 719 | screen_startup | screen_startup | 100% | active_revoked | 384.6 | 7.7 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 720 | handshake | handshake | 0% | setup_cancelled | 275.5 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 721 | commit | commit | 0% | committed_then_revoked | 306.1 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 722 | active | active | 0% | active_revoked | 772.9 | 6.2 | adm=18(ping=15) wr=107 rd=135 frames=12 lines=72 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 723 | relay-active | active | 0% | active_revoked | 1151.2 | 19.5 | adm=9(ping=6) wr=127 rd=193 frames=20 lines=117 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 724 | screen_startup | screen_startup | 0% | active_revoked | 327.8 | 10.1 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 725 | handshake | handshake | 100% | setup_cancelled | 253.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 726 | commit | commit | 100% | setup_cancelled | 270.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 727 | active | active | 100% | active_revoked | 784.9 | 17.8 | adm=18(ping=15) wr=105 rd=133 frames=12 lines=69 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 728 | relay-active | active | 100% | active_revoked | 1201.7 | 6.1 | adm=6(ping=3) wr=101 rd=194 frames=21 lines=135 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 729 | screen_startup | screen_startup | 100% | active_revoked | 347.6 | 7.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 730 | handshake | handshake | 0% | setup_cancelled | 256.7 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 731 | commit | commit | 0% | committed_then_revoked | 298.2 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 732 | active | active | 0% | active_revoked | 516.3 | 14.9 | adm=10(ping=7) wr=45 rd=64 frames=6 lines=29 held=0 sends=64 egress=35 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 733 | relay-active | active | 0% | active_revoked | 1177.1 | 20.8 | adm=9(ping=6) wr=132 rd=199 frames=20 lines=131 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 734 | screen_startup | screen_startup | 0% | active_revoked | 314.4 | 8.5 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 735 | handshake | handshake | 100% | setup_cancelled | 261.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 736 | commit | commit | 100% | setup_cancelled | 477.6 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 737 | active | active | 100% | active_revoked | 697.5 | 5.3 | adm=18(ping=15) wr=107 rd=134 frames=12 lines=71 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 738 | relay-active | active | 100% | active_revoked | 1202.0 | 15.1 | adm=8(ping=5) wr=136 rd=201 frames=22 lines=138 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 739 | screen_startup | screen_startup | 100% | active_revoked | 357.1 | 7.6 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 740 | handshake | handshake | 0% | setup_cancelled | 249.1 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 741 | commit | commit | 0% | committed_then_revoked | 265.1 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 742 | active | active | 0% | active_revoked | 800.6 | 16.9 | adm=21(ping=18) wr=128 rd=158 frames=14 lines=85 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 743 | relay-active | active | 0% | active_revoked | 1222.8 | 10.1 | adm=10(ping=7) wr=146 rd=213 frames=22 lines=144 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 744 | screen_startup | screen_startup | 0% | active_revoked | 369.2 | 7.1 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 745 | handshake | handshake | 100% | setup_cancelled | 248.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 746 | commit | commit | 100% | setup_cancelled | 270.2 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 747 | active | active | 100% | active_revoked | 628.3 | 8.3 | adm=15(ping=12) wr=82 rd=108 frames=9 lines=55 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 748 | relay-active | active | 100% | active_revoked | 1326.6 | 17.9 | adm=9(ping=6) wr=179 rd=238 frames=26 lines=161 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 3 | - |
| 749 | screen_startup | screen_startup | 100% | active_revoked | 356.1 | 10.6 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 1 | 0 | - |
| 750 | handshake | handshake | 0% | setup_cancelled | 251.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 751 | commit | commit | 0% | committed_then_revoked | 278.8 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 752 | active | active | 0% | active_revoked | 560.7 | 14.0 | adm=11(ping=8) wr=57 rd=77 frames=7 lines=38 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 753 | relay-active | active | 0% | active_revoked | 1053.2 | 17.2 | adm=8(ping=5) wr=98 rd=165 frames=16 lines=108 held=0 sends=60 egress=51 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 754 | screen_startup | screen_startup | 0% | active_revoked | 358.9 | 6.0 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 755 | handshake | handshake | 100% | setup_cancelled | 248.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 756 | commit | commit | 100% | setup_cancelled | 286.3 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 757 | active | active | 100% | active_revoked | 602.6 | 8.4 | adm=14(ping=11) wr=76 rd=100 frames=9 lines=51 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 758 | relay-active | active | 100% | active_revoked | 1368.4 | 3.4 | adm=9(ping=6) wr=184 rd=244 frames=27 lines=169 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 759 | screen_startup | screen_startup | 100% | active_revoked | 368.6 | 7.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 760 | handshake | handshake | 0% | setup_cancelled | 251.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 761 | commit | commit | 0% | committed_then_revoked | 283.4 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 762 | active | active | 0% | active_revoked | 739.1 | 10.5 | adm=19(ping=16) wr=113 rd=142 frames=12 lines=75 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 763 | relay-active | active | 0% | active_revoked | 1178.4 | 17.3 | adm=9(ping=6) wr=127 rd=194 frames=19 lines=128 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 764 | screen_startup | screen_startup | 0% | active_revoked | 365.6 | 15.1 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 765 | handshake | handshake | 100% | setup_cancelled | 248.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 766 | commit | commit | 100% | setup_cancelled | 283.5 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 767 | active | active | 100% | active_revoked | 597.7 | 2.5 | adm=11(ping=8) wr=53 rd=75 frames=7 lines=36 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 768 | relay-active | active | 100% | active_revoked | 1201.4 | 11.2 | adm=9(ping=6) wr=126 rd=192 frames=20 lines=129 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 769 | screen_startup | screen_startup | 100% | active_revoked | 369.4 | 13.1 | adm=2(ping=0) wr=2 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 770 | handshake | handshake | 0% | setup_cancelled | 230.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 771 | commit | commit | 0% | committed_then_revoked | 264.4 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 772 | active | active | 0% | active_revoked | 523.5 | 19.3 | adm=11(ping=8) wr=55 rd=75 frames=7 lines=36 held=0 sends=74 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 773 | relay-active | active | 0% | active_revoked | 1268.2 | 5.9 | adm=8(ping=5) wr=144 rd=207 frames=22 lines=103 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 774 | screen_startup | screen_startup | 0% | active_revoked | 314.5 | 8.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 775 | handshake | handshake | 100% | setup_cancelled | 248.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 776 | commit | commit | 100% | setup_cancelled | 266.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 777 | active | active | 100% | active_revoked | 566.2 | 9.3 | adm=13(ping=10) wr=65 rd=89 frames=8 lines=44 held=0 sends=76 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 778 | relay-active | active | 100% | active_revoked | 1133.2 | 13.2 | adm=9(ping=6) wr=119 rd=187 frames=20 lines=126 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 779 | screen_startup | screen_startup | 100% | active_revoked | 340.3 | 11.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 780 | handshake | handshake | 0% | setup_cancelled | 253.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 781 | commit | commit | 0% | committed_then_revoked | 254.8 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 782 | active | active | 0% | active_revoked | 694.4 | 8.7 | adm=17(ping=14) wr=95 rd=122 frames=11 lines=63 held=0 sends=76 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 783 | relay-active | active | 0% | active_revoked | 1352.5 | 4.3 | adm=10(ping=7) wr=186 rd=248 frames=26 lines=169 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 784 | screen_startup | screen_startup | 0% | active_revoked | 349.9 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 785 | handshake | handshake | 100% | setup_cancelled | 266.4 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 786 | commit | commit | 100% | setup_cancelled | 289.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 787 | active | active | 100% | active_revoked | 632.7 | 16.0 | adm=15(ping=12) wr=81 rd=107 frames=9 lines=54 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 788 | relay-active | active | 100% | active_revoked | 1237.6 | 2.4 | adm=9(ping=6) wr=145 rd=210 frames=23 lines=143 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 789 | screen_startup | screen_startup | 100% | active_revoked | 340.6 | 7.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 790 | handshake | handshake | 0% | setup_cancelled | 269.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 791 | commit | commit | 0% | committed_then_revoked | 277.3 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 792 | active | active | 0% | active_revoked | 523.0 | 6.2 | adm=10(ping=7) wr=46 rd=66 frames=6 lines=31 held=0 sends=67 egress=37 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 793 | relay-active | active | 0% | active_revoked | 1270.3 | 20.7 | adm=10(ping=7) wr=164 rd=227 frames=23 lines=153 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 794 | screen_startup | screen_startup | 0% | active_revoked | 346.7 | 7.8 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 795 | handshake | handshake | 100% | setup_cancelled | 243.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 796 | commit | commit | 100% | setup_cancelled | 275.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 797 | active | active | 100% | active_revoked | 507.5 | 20.4 | adm=10(ping=7) wr=44 rd=63 frames=5 lines=28 held=0 sends=60 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 798 | relay-active | active | 100% | active_revoked | 1242.4 | 14.4 | adm=8(ping=5) wr=153 rd=212 frames=23 lines=147 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 799 | screen_startup | screen_startup | 100% | active_revoked | 370.9 | 10.3 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 800 | handshake | handshake | 0% | setup_cancelled | 238.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 801 | commit | commit | 0% | committed_then_revoked | 293.5 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 802 | active | active | 0% | active_revoked | 795.5 | 20.9 | adm=21(ping=18) wr=129 rd=158 frames=14 lines=85 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 803 | relay-active | active | 0% | active_revoked | 1306.1 | 12.8 | adm=9(ping=6) wr=176 rd=235 frames=24 lines=160 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 804 | screen_startup | screen_startup | 0% | active_revoked | 342.2 | 7.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 805 | handshake | handshake | 100% | setup_cancelled | 266.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 806 | commit | commit | 100% | setup_cancelled | 284.2 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 807 | active | active | 100% | active_revoked | 786.7 | 17.1 | adm=20(ping=17) wr=119 rd=148 frames=13 lines=79 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 808 | relay-active | active | 100% | active_revoked | 1208.6 | 6.2 | adm=8(ping=5) wr=143 rd=208 frames=23 lines=143 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 809 | screen_startup | screen_startup | 100% | active_revoked | 347.5 | 5.6 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 0 | 0 | - |
| 810 | handshake | handshake | 0% | setup_cancelled | 244.0 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 811 | commit | commit | 0% | committed_then_revoked | 429.0 | 1.0 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 812 | active | active | 0% | active_revoked | 766.7 | 22.1 | adm=18(ping=15) wr=110 rd=139 frames=12 lines=74 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 813 | relay-active | active | 0% | active_revoked | 1376.9 | 13.9 | adm=11(ping=8) wr=188 rd=251 frames=26 lines=171 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 814 | screen_startup | screen_startup | 0% | active_revoked | 365.1 | 7.3 | adm=2(ping=0) wr=0 rd=3 frames=0 lines=1 held=0 sends=3 egress=2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 815 | handshake | handshake | 100% | setup_cancelled | 250.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 816 | commit | commit | 100% | setup_cancelled | 272.0 | 0.9 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 817 | active | active | 100% | active_revoked | 568.7 | 4.3 | adm=11(ping=8) wr=54 rd=76 frames=6 lines=37 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 818 | relay-active | active | 100% | active_revoked | 1374.6 | 10.9 | adm=10(ping=7) wr=160 rd=227 frames=25 lines=153 held=0 sends=26 egress=22 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 819 | screen_startup | screen_startup | 100% | active_revoked | 346.9 | 7.8 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 820 | handshake | handshake | 0% | setup_cancelled | 251.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 821 | commit | commit | 0% | committed_then_revoked | 270.4 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 822 | active | active | 0% | active_revoked | 696.0 | 4.4 | adm=17(ping=14) wr=95 rd=122 frames=11 lines=64 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 823 | relay-active | active | 0% | active_revoked | 1153.4 | 12.7 | adm=7(ping=4) wr=122 rd=187 frames=19 lines=125 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 824 | screen_startup | screen_startup | 0% | active_revoked | 331.4 | 6.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 825 | handshake | handshake | 100% | setup_cancelled | 274.4 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 826 | commit | commit | 100% | setup_cancelled | 273.9 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 827 | active | active | 100% | active_revoked | 650.4 | 6.8 | adm=16(ping=13) wr=88 rd=114 frames=10 lines=59 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 828 | relay-active | active | 100% | active_revoked | 1165.1 | 15.7 | adm=7(ping=4) wr=125 rd=187 frames=20 lines=128 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 829 | screen_startup | screen_startup | 100% | active_revoked | 356.4 | 8.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 830 | handshake | handshake | 0% | setup_cancelled | 260.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 831 | commit | commit | 0% | committed_then_revoked | 276.2 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 832 | active | active | 0% | active_revoked | 687.5 | 19.6 | adm=15(ping=12) wr=86 rd=110 frames=10 lines=57 held=0 sends=77 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 833 | relay-active | active | 0% | active_revoked | 1339.0 | 14.5 | adm=10(ping=7) wr=168 rd=231 frames=24 lines=156 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 834 | screen_startup | screen_startup | 0% | active_revoked | 328.2 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 835 | handshake | handshake | 100% | setup_cancelled | 304.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 836 | commit | commit | 100% | setup_cancelled | 274.0 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 837 | active | active | 100% | active_revoked | 507.0 | 3.1 | adm=9(ping=6) wr=41 rd=59 frames=5 lines=28 held=0 sends=59 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 838 | relay-active | active | 100% | active_revoked | 1243.4 | 20.7 | adm=10(ping=7) wr=158 rd=222 frames=24 lines=151 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 839 | screen_startup | screen_startup | 100% | active_revoked | 331.8 | 7.2 | adm=2(ping=0) wr=1 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 840 | handshake | handshake | 0% | setup_cancelled | 242.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 841 | commit | commit | 0% | committed_then_revoked | 268.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 842 | active | active | 0% | active_revoked | 700.0 | 11.7 | adm=18(ping=15) wr=106 rd=133 frames=12 lines=70 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 843 | relay-active | active | 0% | active_revoked | 1130.2 | 2.8 | adm=8(ping=5) wr=104 rd=176 frames=19 lines=119 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 28 | - |
| 844 | screen_startup | screen_startup | 0% | active_revoked | 350.5 | 6.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 845 | handshake | handshake | 100% | setup_cancelled | 242.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 846 | commit | commit | 100% | setup_cancelled | 278.2 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 847 | active | active | 100% | active_revoked | 599.8 | 5.8 | adm=13(ping=10) wr=65 rd=89 frames=8 lines=44 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 848 | relay-active | active | 100% | active_revoked | 1157.7 | 21.0 | adm=8(ping=5) wr=118 rd=189 frames=20 lines=128 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 849 | screen_startup | screen_startup | 100% | active_revoked | 460.5 | 14.2 | adm=2(ping=0) wr=2 rd=6 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 850 | handshake | handshake | 0% | setup_cancelled | 259.9 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 851 | commit | commit | 0% | committed_then_revoked | 301.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 852 | active | active | 0% | active_revoked | 609.3 | 6.3 | adm=14(ping=11) wr=76 rd=100 frames=9 lines=51 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 853 | relay-active | active | 0% | active_revoked | 1107.5 | 2.6 | adm=7(ping=4) wr=114 rd=179 frames=18 lines=118 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 854 | screen_startup | screen_startup | 0% | active_revoked | 318.0 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 855 | handshake | handshake | 100% | setup_cancelled | 253.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 856 | commit | commit | 100% | setup_cancelled | 272.2 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 857 | active | active | 100% | active_revoked | 575.6 | 8.9 | adm=12(ping=9) wr=58 rd=80 frames=7 lines=39 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 858 | relay-active | active | 100% | active_revoked | 1333.6 | 18.3 | adm=10(ping=7) wr=180 rd=242 frames=26 lines=165 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 859 | screen_startup | screen_startup | 100% | active_revoked | 333.4 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 0 | 0 | - |
| 860 | handshake | handshake | 0% | setup_cancelled | 247.5 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 861 | commit | commit | 0% | committed_then_revoked | 276.6 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 862 | active | active | 0% | active_revoked | 679.2 | 17.6 | adm=16(ping=13) wr=92 rd=118 frames=10 lines=61 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 863 | relay-active | active | 0% | active_revoked | 1095.0 | 16.8 | adm=8(ping=5) wr=102 rd=181 frames=19 lines=121 held=0 sends=45 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 864 | screen_startup | screen_startup | 0% | active_revoked | 347.3 | 7.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 865 | handshake | handshake | 100% | setup_cancelled | 247.4 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 866 | commit | commit | 100% | setup_cancelled | 264.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 867 | active | active | 100% | active_revoked | 586.5 | 57.8 | adm=12(ping=9) wr=64 rd=87 frames=8 lines=42 held=0 sends=76 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 868 | relay-active | active | 100% | active_revoked | 1267.9 | 8.3 | adm=9(ping=6) wr=164 rd=226 frames=25 lines=154 held=0 sends=49 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 869 | screen_startup | screen_startup | 100% | active_revoked | 375.2 | 6.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 870 | handshake | handshake | 0% | setup_cancelled | 252.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 871 | commit | commit | 0% | committed_then_revoked | 288.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 872 | active | active | 0% | active_revoked | 797.6 | 4.1 | adm=20(ping=17) wr=119 rd=149 frames=13 lines=80 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 873 | relay-active | active | 0% | active_revoked | 1231.5 | 4.0 | adm=10(ping=7) wr=146 rd=214 frames=21 lines=144 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 874 | screen_startup | screen_startup | 0% | active_revoked | 361.0 | 8.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 875 | handshake | handshake | 100% | setup_cancelled | 263.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 876 | commit | commit | 100% | setup_cancelled | 277.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 877 | active | active | 100% | active_revoked | 507.7 | 5.8 | adm=11(ping=8) wr=53 rd=74 frames=6 lines=35 held=0 sends=72 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 878 | relay-active | active | 100% | active_revoked | 1264.5 | 5.6 | adm=10(ping=7) wr=157 rd=222 frames=24 lines=151 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 879 | screen_startup | screen_startup | 100% | active_revoked | 354.6 | 7.2 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 880 | handshake | handshake | 0% | setup_cancelled | 256.4 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 881 | commit | commit | 0% | committed_then_revoked | 279.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 882 | active | active | 0% | active_revoked | 666.5 | 8.2 | adm=16(ping=13) wr=88 rd=113 frames=10 lines=58 held=0 sends=77 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 883 | relay-active | active | 0% | active_revoked | 1344.2 | 0.7 | adm=10(ping=7) wr=171 rd=241 frames=25 lines=162 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 884 | screen_startup | screen_startup | 0% | active_revoked | 372.9 | 7.8 | adm=2(ping=0) wr=2 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 885 | handshake | handshake | 100% | setup_cancelled | 251.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 886 | commit | commit | 100% | setup_cancelled | 268.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 887 | active | active | 100% | active_revoked | 659.8 | 18.8 | adm=15(ping=12) wr=86 rd=110 frames=10 lines=57 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 888 | relay-active | active | 100% | active_revoked | 1087.8 | 10.6 | adm=7(ping=4) wr=107 rd=172 frames=19 lines=117 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 889 | screen_startup | screen_startup | 100% | active_revoked | 326.0 | 6.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | 1 | 0 | - |
| 890 | handshake | handshake | 0% | setup_cancelled | 250.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 891 | commit | commit | 0% | committed_then_revoked | 291.2 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 892 | active | active | 0% | active_revoked | 745.6 | 17.2 | adm=19(ping=16) wr=110 rd=140 frames=12 lines=73 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 893 | relay-active | active | 0% | active_revoked | 1094.9 | 1.9 | adm=9(ping=6) wr=108 rd=177 frames=18 lines=118 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 894 | screen_startup | screen_startup | 0% | active_revoked | 353.8 | 6.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 895 | handshake | handshake | 100% | setup_cancelled | 246.9 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 896 | commit | commit | 100% | setup_cancelled | 271.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 897 | active | active | 100% | active_revoked | 658.8 | 19.7 | adm=15(ping=12) wr=82 rd=108 frames=9 lines=55 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 898 | relay-active | active | 100% | active_revoked | 1080.5 | 22.9 | adm=8(ping=5) wr=100 rd=165 frames=18 lines=108 held=0 sends=60 egress=52 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 3 | - |
| 899 | screen_startup | screen_startup | 100% | active_revoked | 355.6 | 10.3 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=4 | 1 | 0 | - |
| 900 | handshake | handshake | 0% | setup_cancelled | 253.8 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 901 | commit | commit | 0% | committed_then_revoked | 298.9 | 0.7 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 902 | active | active | 0% | active_revoked | 694.7 | 19.1 | adm=16(ping=13) wr=93 rd=119 frames=10 lines=62 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 903 | relay-active | active | 0% | active_revoked | 1113.9 | 19.2 | adm=7(ping=4) wr=113 rd=176 frames=18 lines=116 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 904 | screen_startup | screen_startup | 0% | active_revoked | 338.9 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 905 | handshake | handshake | 100% | setup_cancelled | 246.3 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 906 | commit | commit | 100% | setup_cancelled | 260.6 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 907 | active | active | 100% | active_revoked | 530.4 | 5.8 | adm=9(ping=6) wr=42 rd=59 frames=5 lines=28 held=0 sends=60 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 908 | relay-active | active | 100% | active_revoked | 1306.4 | 10.9 | adm=10(ping=7) wr=172 rd=236 frames=25 lines=161 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 5 | - |
| 909 | screen_startup | screen_startup | 100% | active_revoked | 354.5 | 7.4 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 910 | handshake | handshake | 0% | setup_cancelled | 268.5 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 911 | commit | commit | 0% | committed_then_revoked | 318.3 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 912 | active | active | 0% | active_revoked | 543.1 | 2.6 | adm=10(ping=7) wr=47 rd=67 frames=6 lines=32 held=0 sends=68 egress=38 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 913 | relay-active | active | 0% | active_revoked | 1259.1 | 18.9 | adm=9(ping=6) wr=141 rd=206 frames=21 lines=135 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 914 | screen_startup | screen_startup | 0% | active_revoked | 365.5 | 8.2 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 915 | handshake | handshake | 100% | setup_cancelled | 264.4 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 916 | commit | commit | 100% | setup_cancelled | 281.9 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 917 | active | active | 100% | active_revoked | 604.4 | 5.3 | adm=13(ping=10) wr=71 rd=92 frames=8 lines=47 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 918 | relay-active | active | 100% | active_revoked | 1157.3 | 20.9 | adm=8(ping=5) wr=134 rd=196 frames=21 lines=133 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 919 | screen_startup | screen_startup | 100% | active_revoked | 353.1 | 7.8 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=3 | 1 | 0 | - |
| 920 | handshake | handshake | 0% | setup_cancelled | 248.7 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 921 | commit | commit | 0% | committed_then_revoked | 261.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 922 | active | active | 0% | active_revoked | 479.9 | 21.0 | adm=9(ping=6) wr=43 rd=61 frames=5 lines=28 held=0 sends=59 egress=33 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 923 | relay-active | active | 0% | active_revoked | 1097.5 | 4.9 | adm=8(ping=5) wr=102 rd=172 frames=17 lines=112 held=0 sends=56 egress=52 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 924 | screen_startup | screen_startup | 0% | active_revoked | 365.0 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 925 | handshake | handshake | 100% | setup_cancelled | 248.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 926 | commit | commit | 100% | setup_cancelled | 261.8 | 1.0 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 927 | active | active | 100% | active_revoked | 648.8 | 17.8 | adm=14(ping=11) wr=80 rd=104 frames=9 lines=53 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 928 | relay-active | active | 100% | active_revoked | 1289.5 | 3.9 | adm=7(ping=4) wr=123 rd=220 frames=24 lines=129 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 10 | - |
| 929 | screen_startup | screen_startup | 100% | active_revoked | 355.8 | 7.5 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 930 | handshake | handshake | 0% | setup_cancelled | 270.5 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 931 | commit | commit | 0% | committed_then_revoked | 292.1 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 932 | active | active | 0% | active_revoked | 643.9 | 10.8 | adm=12(ping=9) wr=58 rd=80 frames=7 lines=39 held=0 sends=73 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 933 | relay-active | active | 0% | active_revoked | 1283.5 | 11.0 | adm=9(ping=6) wr=162 rd=227 frames=23 lines=154 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 934 | screen_startup | screen_startup | 0% | active_revoked | 349.5 | 7.7 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 935 | handshake | handshake | 100% | setup_cancelled | 251.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 936 | commit | commit | 100% | setup_cancelled | 276.9 | 0.8 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 937 | active | active | 100% | active_revoked | 796.5 | 12.8 | adm=19(ping=16) wr=113 rd=143 frames=12 lines=76 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 938 | relay-active | active | 100% | active_revoked | 1267.8 | 10.4 | adm=8(ping=5) wr=149 rd=211 frames=23 lines=146 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 939 | screen_startup | screen_startup | 100% | active_revoked | 334.0 | 7.9 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 940 | handshake | handshake | 0% | setup_cancelled | 252.9 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 941 | commit | commit | 0% | committed_then_revoked | 270.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 942 | active | active | 0% | active_revoked | 697.8 | 15.7 | adm=17(ping=14) wr=99 rd=124 frames=11 lines=65 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 943 | relay-active | active | 0% | active_revoked | 1271.0 | 8.2 | adm=10(ping=7) wr=159 rd=224 frames=23 lines=151 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 944 | screen_startup | screen_startup | 0% | active_revoked | 326.1 | 6.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 945 | handshake | handshake | 100% | setup_cancelled | 257.9 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 946 | commit | commit | 100% | setup_cancelled | 278.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 947 | active | active | 100% | active_revoked | 597.4 | 7.1 | adm=13(ping=10) wr=65 rd=89 frames=8 lines=44 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 948 | relay-active | active | 100% | active_revoked | 1227.7 | 12.8 | adm=10(ping=7) wr=153 rd=215 frames=23 lines=146 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 7 | - |
| 949 | screen_startup | screen_startup | 100% | active_revoked | 337.8 | 6.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 950 | handshake | handshake | 0% | setup_cancelled | 250.7 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 951 | commit | commit | 0% | committed_then_revoked | 264.3 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 952 | active | active | 0% | active_revoked | 746.9 | 21.4 | adm=19(ping=16) wr=112 rd=142 frames=12 lines=75 held=0 sends=74 egress=41 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 953 | relay-active | active | 0% | active_revoked | 1184.3 | 11.5 | adm=9(ping=6) wr=137 rd=202 frames=21 lines=135 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 954 | screen_startup | screen_startup | 0% | active_revoked | 339.9 | 6.3 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 955 | handshake | handshake | 100% | setup_cancelled | 251.4 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 956 | commit | commit | 100% | setup_cancelled | 272.0 | 0.6 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 957 | active | active | 100% | active_revoked | 547.2 | 16.9 | adm=10(ping=7) wr=44 rd=64 frames=5 lines=29 held=0 sends=63 egress=34 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 958 | relay-active | active | 100% | active_revoked | 1347.2 | 20.6 | adm=11(ping=8) wr=186 rd=249 frames=27 lines=170 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 6 | - |
| 959 | screen_startup | screen_startup | 100% | active_revoked | 382.7 | 11.1 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 960 | handshake | handshake | 0% | setup_cancelled | 255.0 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 961 | commit | commit | 0% | committed_then_revoked | 273.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 962 | active | active | 0% | active_revoked | 571.3 | 20.1 | adm=13(ping=10) wr=68 rd=89 frames=8 lines=44 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 963 | relay-active | active | 0% | active_revoked | 1327.1 | 15.9 | adm=9(ping=6) wr=151 rd=241 frames=25 lines=153 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 964 | screen_startup | screen_startup | 0% | active_revoked | 375.8 | 7.6 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 965 | handshake | handshake | 100% | setup_cancelled | 249.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 966 | commit | commit | 100% | setup_cancelled | 279.3 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 967 | active | active | 100% | active_revoked | 690.4 | 5.1 | adm=18(ping=15) wr=102 rd=128 frames=11 lines=68 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 968 | relay-active | active | 100% | active_revoked | 1148.4 | 14.5 | adm=8(ping=5) wr=132 rd=195 frames=21 lines=132 held=0 sends=47 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 969 | screen_startup | screen_startup | 100% | active_revoked | 320.5 | 10.4 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=4 | 1 | 0 | - |
| 970 | handshake | handshake | 0% | setup_cancelled | 257.0 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 971 | commit | commit | 0% | committed_then_revoked | 277.6 | 0.2 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 972 | active | active | 0% | active_revoked | 640.0 | 7.3 | adm=14(ping=11) wr=71 rd=99 frames=8 lines=50 held=0 sends=75 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 973 | relay-active | active | 0% | active_revoked | 1215.4 | 12.4 | adm=8(ping=5) wr=150 rd=210 frames=21 lines=141 held=0 sends=40 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 974 | screen_startup | screen_startup | 0% | active_revoked | 368.3 | 8.1 | adm=2(ping=0) wr=0 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 975 | handshake | handshake | 100% | setup_cancelled | 243.7 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 976 | commit | commit | 100% | setup_cancelled | 276.6 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 977 | active | active | 100% | active_revoked | 469.5 | 15.4 | adm=9(ping=6) wr=40 rd=57 frames=5 lines=26 held=0 sends=56 egress=31 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 978 | relay-active | active | 100% | active_revoked | 1089.4 | 18.1 | adm=9(ping=6) wr=106 rd=175 frames=19 lines=116 held=0 sends=45 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 7 | - |
| 979 | screen_startup | screen_startup | 100% | active_revoked | 356.9 | 8.1 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |
| 980 | handshake | handshake | 0% | setup_cancelled | 251.5 | 0.4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 981 | commit | commit | 0% | committed_then_revoked | 271.8 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 982 | active | active | 0% | active_revoked | 786.0 | 11.6 | adm=20(ping=17) wr=118 rd=147 frames=13 lines=78 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 983 | relay-active | active | 0% | active_revoked | 1130.0 | 15.2 | adm=9(ping=6) wr=119 rd=185 frames=18 lines=120 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 984 | screen_startup | screen_startup | 0% | active_revoked | 329.4 | 7.6 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 985 | handshake | handshake | 100% | setup_cancelled | 245.8 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 986 | commit | commit | 100% | setup_cancelled | 277.1 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 987 | active | active | 100% | active_revoked | 809.6 | 17.0 | adm=20(ping=17) wr=123 rd=153 frames=13 lines=82 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 988 | relay-active | active | 100% | active_revoked | 1160.4 | 20.8 | adm=9(ping=6) wr=127 rd=193 frames=21 lines=125 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 1 | - |
| 989 | screen_startup | screen_startup | 100% | active_revoked | 354.9 | 7.5 | adm=2(ping=0) wr=0 rd=4 frames=0 lines=2 held=0 sends=4 egress=3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 0 | 0 | - |
| 990 | handshake | handshake | 0% | setup_cancelled | 244.3 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 991 | commit | commit | 0% | committed_then_revoked | 283.0 | 0.5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 992 | active | active | 0% | active_revoked | 700.4 | 16.0 | adm=17(ping=14) wr=99 rd=124 frames=11 lines=65 held=0 sends=74 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 993 | relay-active | active | 0% | active_revoked | 1158.5 | 5.7 | adm=9(ping=6) wr=126 rd=193 frames=19 lines=102 held=0 sends=48 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 994 | screen_startup | screen_startup | 0% | active_revoked | 362.2 | 8.0 | adm=2(ping=0) wr=1 rd=5 frames=0 lines=3 held=0 sends=5 egress=4 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | - |
| 995 | handshake | handshake | 100% | setup_cancelled | 249.2 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 996 | commit | commit | 100% | setup_cancelled | 252.1 | 0.3 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=1 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 0 | 0 | broker_unreachable |
| 997 | active | active | 100% | active_revoked | 583.5 | 3.6 | adm=12(ping=9) wr=59 rd=81 frames=7 lines=40 held=0 sends=73 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 0 | - |
| 998 | relay-active | active | 100% | active_revoked | 1194.7 | 12.1 | adm=9(ping=6) wr=140 rd=204 frames=22 lines=139 held=0 sends=44 egress=40 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=0 | 1 | 4 | - |
| 999 | screen_startup | screen_startup | 100% | active_revoked | 380.2 | 8.6 | adm=3(ping=1) wr=2 rd=7 frames=0 lines=4 held=0 sends=6 egress=5 | adm=0(ping=0) wr=0 rd=0 frames=0 lines=0 held=0 sends=0 egress=2 | 1 | 0 | - |

R1 summary 0% loss: runs=500 click->access p50=6.4 p95=19.3 max=22.1 ms

R1 summary 100% loss: runs=500 click->access p50=6.6 p95=19.8 max=57.8 ms
R1 post-barrier events=0; boundary hits map[{active 0%}:100 {active 100%}:100 {commit 0%}:100 {commit 100%}:100 {handshake 0%}:100 {handshake 100%}:100 {relay-active 0%}:100 {relay-active 100%}:100 {screen_startup 0%}:100 {screen_startup 100%}:100] of runs map[{active 0%}:100 {active 100%}:100 {commit 0%}:100 {commit 100%}:100 {handshake 0%}:100 {handshake 100%}:100 {relay-active 0%}:100 {relay-active 100%}:100 {screen_startup 0%}:100 {screen_startup 100%}:100]

#### Wire meter rows, relay 20 fps (2026-12-17T08:54:43Z)

These long-A rows predate `3adc7cf`: their ScreenBudget columns estimate
the budget from relay ciphertext and are superseded by the bound in "Wire
meters per relay grant" above.

| row | path | window_s | moves | c msgs/s (per direction) | v msgs/s | d msgs/s | other msgs/s | c per 2 h (% cap) | v per 2 h (% cap) | v MiB per 2 h | ScreenBudget per 2 h (% of 200k) | c lasts | ScreenBudget lasts |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| W1view | relay | 30.0 | 0 | 11.97 (c2h 5.93, h2c 6.03) | 20.00 | 0.00 | - | 86157 (43%) | 143996 (72%) | 181.2 | 172553 (86%) | 2 h (grant) | 2 h (grant) |
| W1view | relay | 30.0 | 0 | 11.97 (c2h 5.93, h2c 6.03) | 20.00 | 0.00 | - | 86159 (43%) | 143999 (72%) | 181.2 | 172558 (86%) | 2 h (grant) | 2 h (grant) |
| W1view | relay | 30.0 | 0 | 11.97 (c2h 5.93, h2c 6.03) | 20.00 | 0.00 | - | 86158 (43%) | 143996 (72%) | 181.2 | 172553 (86%) | 2 h (grant) | 2 h (grant) |
| W1tap | relay | 30.0 | 0 | 15.80 (c2h 7.83, h2c 7.97) | 20.00 | 0.00 | - | 113759 (57%) | 143999 (72%) | 181.3 | 200159 (100%) | 2 h (grant) | 120 min |
| W1tap | relay | 30.0 | 0 | 15.80 (c2h 7.83, h2c 7.97) | 20.00 | 0.00 | - | 113759 (57%) | 143999 (72%) | 181.3 | 200158 (100%) | 2 h (grant) | 120 min |
| W1tap | relay | 30.0 | 0 | 15.83 (c2h 7.87, h2c 7.97) | 20.00 | 0.00 | - | 114000 (57%) | 144000 (72%) | 181.3 | 200399 (100%) | 2 h (grant) | 120 min |
| W1drag | relay | 30.0 | 810 | 37.83 (c2h 26.87, h2c 10.97) | 20.00 | 0.00 | - | 272396 (136%) | 143998 (72%) | 181.2 | 358794 (179%) | 88 min | 67 min |
| W1drag | relay | 30.0 | 807 | 37.77 (c2h 26.77, h2c 11.00) | 19.93 | 0.00 | - | 271918 (136%) | 143519 (72%) | 180.6 | 357838 (179%) | 88 min | 67 min |
| W1drag | relay | 30.0 | 810 | 37.77 (c2h 26.80, h2c 10.97) | 20.00 | 0.00 | - | 271918 (136%) | 143999 (72%) | 181.3 | 358317 (179%) | 88 min | 67 min |
