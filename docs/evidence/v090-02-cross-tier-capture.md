# v0.9.0 Goal 02: cross-tier sibling capture (spec §11, S7)

A cross-tier switch (direct <-> relay/TURN) changes the encoder tier
(direct 1920/60/8 Mbps, relay and TURN 1024/20/1 Mbps; `internal/adbcap`
`clampScreenEncoder`). Spec §11 allows a voluntary cross-tier cut only with
at most one sibling capture (`scid_2`) prepared before Commit. The sibling
keeps its own journal and isolated control, admits no input, and sends no
media before Commit. That needs two concurrent scrcpy encoders on one phone,
which only real hardware can show. Until the spike below passes, the
feasibility gate stays closed.

## v2.2.0: the gate holds degrades only

An upgrade no longer needs the sibling capture: it restarts the capture and
pays one short gap for a path many times faster. The glitch budget (250 ms),
the ledger, and the cooldown still apply, and the commands running on the
replaced relay finish there. Over 12 harness runs (`TestHarnessGovernorRows`,
rows U1 and U1busy, 2026-12-22) every upgrade committed 3.8 s after UDP
opened, with a measured picture gap of 33 to 130 ms.

The budget delays an upgrade by at most 3 s. On a Pixel 9 behind a 400 ms
relay (2026-12-22) the v0.9.0 rule never upgraded: the relay counted as bad,
which blocked every trial, and the phone sent one keyframe in the whole
capture, so the predicted gap stayed unknown. Row U1slow repeats that case.
Row U1b2 (a shared 1 Mbps bottleneck, 200 KiB keyframes) used to stay on the
relay; it now upgrades once and pays a 1.8 s gap.

What follows is the v0.9.0 record; its U1 and U1open rows are now one row, U1.

## State on this branch

- The gate is `governorSiblingCapture` (`internal/cli/borrow_link.go`). It
  is `false` in the shipped binary and is passed to `session.RunGovernor` as
  `GovernorRun.SiblingCapture`.
- With the gate closed, `session.Governor` refuses every voluntary
  cross-tier degrade or upgrade (direct <-> TURN or relay; TURN is its own
  tier, so direct -> TURN is cross-tier too) with suppression `cross_tier`.
  It counts the refusal once per episode in `Stats().Suppressed[cross_tier]`,
  keeps the candidate warm, and keeps the current path serving. After a
  refused upgrade it backs off 120 s.
- The refusal is visible to the user: `borrow` prints
  `{"event":"borrow_path","action":"refused","switch":"degrade","path":"relay","reason":"cross_tier","refused":{"cross_tier":1}}`
  on stderr, `borrow_ended` carries the totals under `governor`, and a
  refused degrade skips the screen to a fresh keyframe
  (`RemoteProxy.ShedBacklog`) instead of playing a backlog (codex S3-8).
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
auto mode on direct_lan with a relay candidate, run on S3 tip `07a2a1f` (2026-12-16). Times are ms
after the impairment onset (U1: after the direct path became reachable).
"Fresh frame" is the first frame emitted after the commit under a new
stream generation. Every refusal is also a `borrow_path` refused event and
is counted in `borrow_ended.governor`.

| row | gate | candidate | decision at | decision | crossings | fresh frame | scrcpy captures |
|---|---|---|---|---|---|---|---|
| D1loss20 (20% loss, recorded) | closed | 2952.5 | 7950.8 | refused `cross_tier`, direct keeps serving | 0 | - | 1 |
| D1loss25 (25% loss) | closed | 1958.0 | 3957.7 | refused `cross_tier` | 0 | - | 1 |
| D1rtt250 (+250 ms RTT) | closed | 1943.8 | 3943.2 | refused `cross_tier` | 0 | - | 1 |
| D2 (media stall) | closed | 1794.7 | 3922.0 | commit `stall` to relay (exempt: hard path) | 1 | 4046.2 | 2 |
| U1 (direct back) | closed | (warm) | 3794.4 | refused `cross_tier` upgrade | 0 | - | 1 |
| D1loss25open | forced open | 1947.0 | 4075.7 | commit degrade to relay | 1 | 4276.2 | 2 |
| D1rtt250open | forced open | 1953.3 | 4097.5 | commit degrade to relay | 1 | 4208.7 | 2 |
| U1open | forced open | (warm) | 3816.5 | commit upgrade to direct_lan | 1 | 3954.3 | 2 |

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
