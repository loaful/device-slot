# v0.9.0 Goal 02: cross-tier sibling capture (spec §11, S7)

A cross-tier switch (direct <-> relay/TURN) changes the encoder tier
(direct 1920/60/8 Mbps, relay and TURN 1024/20/1 Mbps; `internal/adbcap`
`clampScreenEncoder`). Spec §11 allows a voluntary cross-tier cut only with
at most one sibling capture (`scid_2`) prepared before Commit. The sibling
keeps its own journal and isolated control, admits no input, and sends no
media before Commit. That needs two concurrent scrcpy encoders on one phone,
which only real hardware can show. Until the spike below passes, the
feasibility gate stays closed.

## State on this branch

- The gate is `governorSiblingCapture` (`internal/cli/borrow_link.go`). It
  is `false` in the shipped binary and is passed to `session.RunGovernor` as
  `GovernorRun.SiblingCapture`.
- With the gate closed, `session.Governor` refuses every voluntary
  cross-tier degrade or upgrade with suppression `cross_tier`. It counts
  the refusal once per episode in `Stats().Suppressed[cross_tier]`, emits an
  `ActSuppressed` action, keeps the candidate warm, and keeps the current
  path serving. After a refused upgrade it backs off 120 s.
- Hard recovery is not gated: an outage recovery or a media-stall commit
  (`SwitchStall`, not voluntary) still crosses tiers. On the Host,
  `screen.HostParking.acquire` reattaches the parked capture only when the
  encoder tier matches. Otherwise it closes the parked capture, waits for
  its device cleanup, and starts a new capture under the target tier's cap
  (`internal/screen/park.go`, `TestParkTierKeysOnEncoderTierNotCarrier`).
- No sibling capture exists in the code. Opening the gate (`true`) without
  one makes a voluntary cross-tier switch behave like the hard path: the
  capture restarts under the target cap. That is a forced cut with a
  restart glitch, not the spec §11 sibling switch. The harness rows named
  `*open` run in that mode (see below).

## Hermetic result

From `TestHarnessGovernorRows` (`internal/cli/harness_governor_test.go`),
auto mode on direct_lan with a relay candidate:

Run 2026-12-16 (`/tmp/agent-scratch/g2/s3-rows.log`; D2 and D1loss25open
rerun with the capture count). Times are ms after the impairment onset
(U1: after the direct path became reachable). "Fresh frame" is the first
frame emitted after the commit under a new stream generation.

| row | gate | candidate | decision at | decision | crossings | fresh frame | scrcpy captures |
|---|---|---|---|---|---|---|---|
| D1loss20 (20% loss) | closed | 1954.7 | 3954.5 | refused `cross_tier`, direct keeps serving | 0 | - | 1 |
| D1loss25 (25% loss) | closed | 1952.4 | 3952.1 | refused `cross_tier` | 0 | - | 1 |
| D1rtt250 (+250 ms RTT) | closed | 1959.2 | 3958.6 | refused `cross_tier` | 0 | - | 1 |
| D2 (media stall) | closed | 1950.6 | 3950.4 | commit `stall` to relay (exempt: hard path) | 1 | 4199.9 | 2 |
| U1 (direct back) | closed | (warm) | 3811.8 | refused `cross_tier` upgrade | 0 | - | 1 |
| D1loss25open | forced open | 1916.2 | 3915.4 | commit degrade to relay | 1 | 4243.9 | 2 |
| D1rtt250open | forced open | 1958.4 | 3958.4 | commit degrade to relay | 1 | 4195.5 | 2 |
| U1open | forced open | (warm) | 3793.8 | commit upgrade to direct_lan | 1 | 3942.6 | 2 |

The fallback is exercised by D2: with the gate closed, a media stall is
a hard cut, so it crosses to relay, and the Host restarts the capture
under the relay cap (2 captures). With the tier check in
`HostParking.acquire` removed (`hp.tier == tier` dropped, overlay mutant),
D2 fails with `scrcpy captures = 1, want 2`. The `*open` rows show what
opening the gate without a sibling would do. Each one is a forced cut
with a capture restart, which is why the gate stays closed until the
sibling exists.

Unit coverage in `internal/session/governor_test.go`:

- `TestGovernorCrossTierGateRefusesOnceAndStallStillCrosses`: with the gate closed, a degrade episode is
  refused once and counted; a media stall still crosses.
- `TestGovernorP1bFlappingStaysInTheLedger` (gate closed): 40 s clean /
  8 s 20% loss gives 0 commits, 12 `cross_tier` refusals and 12 no-ops
  over 600 s.

## Real-hardware spike (operator step for est9)

The goal contract makes this spike est9's step. The gate opens only after
it passes and after the sibling capture is built (see "What opens the
gate").

Needs: one physical Android phone per OEM to cover (at least one Pixel and
one Samsung or Xiaomi), USB debugging on, and the stock `adb` on `PATH`.
Run it on a lab phone, not on a phone in use.

1. Lease the phone locally: `device-slot lease --serial <serial>` and
   keep the shell that exports `DEVICE_SLOT_LEASE`.
2. Start capture A at the direct tier: `device-slot screen ui --serial <serial>`.
   Confirm video in the page. Find the jar capture A pushed with
   `adb -s <serial> shell ls /data/local/tmp/ds-screen-*.jar`
   (`/data/local/tmp/ds-screen-<fence>-<scidA>.jar`).
3. Start capture B from the same jar with a new 8-hex scid at the relay cap
   and no control socket. Use the fixed argument list of
   `screen.FixedServerArgs` (`internal/screen/rights.go`) with
   `control=false max_size=1024 max_fps=20 video_bit_rate=1000000`:
   `adb -s <serial> shell CLASSPATH=<jar> app_process / com.genymobile.scrcpy.Server 5.0.1 scid=<scidB> video_source=display audio=false control=false tunnel_forward=true cleanup=true send_device_meta=true send_frame_meta=true send_dummy_byte=true send_stream_meta=true video_codec=h264 video_codec_options=i-frame-interval:int=4 max_size=1024 max_fps=20 video_bit_rate=1000000`.
   Read it through `adb -s <serial> forward tcp:0 localabstract:scrcpy_<scidB>`
   (for example `ffplay -f h264` after skipping the stream header, or
   scrcpy's own client in `--no-control` mode).
4. Record for 60 s: both streams decode (no `MediaCodec` error in
   `adb logcat -s scrcpy`), A's frame rate stays at or above 50 fps under
   motion, and B delivers keyframes.
5. Rotate the phone twice while both run. Both streams must recover with a
   fresh config and keyframe.
6. Kill capture B's process (`adb shell pkill -f scid=<scidB>`). A keeps
   streaming, and `adb shell ls /data/local/tmp` lists no B leftovers.
7. Kill the device-slot process holding A (simulated crash). Confirm that
   `adb shell ps -A | grep scrcpy` lists nothing once the next lease or
   `device-slot unpark <serial>` (when the slot is parked as
   `cleanup_pending`) has run its journal cleanup.
8. Pass when steps 4-7 hold on every OEM tried. A failure on one OEM means
   the gate must stay closed for that OEM: record the model and Android
   version.

## What opens the gate

Passing the spike is necessary but not enough. The code also needs:

- the sibling capture itself: `HostParking` holding a second Stop-owned
  capture prepared before Commit, with its own journal, no input, and no
  media before Commit;
- the narrowed journal exclusion (`internal/screen/session.go`);
- then `governorSiblingCapture = true`.

None of these are on this branch. Without the spike the gate stays
closed, as the contract's BOUNDARIES require. A permanent cross-tier glitch
exception above 250 ms is est9's call if the spike fails (Reserved).
