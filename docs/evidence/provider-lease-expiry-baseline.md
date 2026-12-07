# Provider lease expiry: baseline at ea1eb8a and after Goal 03

This report records what `ea1eb8a` (main after Goal 01) did in the Goal 03 lease-expiry scenarios, before the
daemon-owned expiry scheduler, and what the Goal 03 branch does in the same scenarios. A failing baseline was not
required. The normal-clock scenario already passes at `ea1eb8a`, so Goal 03 delivers explicit expiry ownership plus
the G-a, G-b, and G-d fixes, not a fix for a reproduced idle leak (spec section 7).

All wake and sleep results are **simulated**: the fake wall clock jumps while the real (monotonic) timer clock keeps
running. Nobody suspended a real Mac; that measurement is reserved for the owner.

## Method

The baseline tree is `git archive ea1eb8a` with production code unchanged. Three test files from the Goal 03 branch are
copied in:

- `internal/provider/expiry_test.go`: every scenario below.
- `internal/provider/provider_test.go`: identical except for a long-lived `shell:cat` service on the fake adb upstream.
- `internal/provider/export_test.go`: test hooks. `ActiveLeaseForTest`, `FireLeaseEndedForTest`, and
  `MarkCleanupPendingForTest` call the same functions at `ea1eb8a`. `FireExpiryForTest` is a **baseline shim** that
  does nothing, because `ea1eb8a` has no daemon expiry scheduler. Its only expiry timer is the HostBridge's own
  `AfterFunc`, and that callback already returns when its `timerGen` is stale or the bridge is revoked
  (`internal/adbbridge/bridge.go:211-217` at `ea1eb8a`).

Every scenario runs on the mock broker (`internal/broker`), with real paired relay data WebSockets, a fake adb
upstream, and the provider daemon's expiry machinery on (`DisableExpiryTimer: false`). Lease A (slot `SER-A`, caller
alice) is the one that expires. Lease B (slot `SER-B`, caller bob) holds a `shell:cat` stream open across A's
teardown. After the grant and attach, no request is sent until A is observed. A broker `Observer` counts
caller-to-host routed control requests to prove that.

"Torn down" means three things at once:

- A's caller session reaches EOF.
- `leases/SER-A.json` is gone.
- The broker's own slot table, which the host updates only by unsolicited `host_announce`, shows `SER-A` `free`.

Each check then asserts these:

- A's fence is kept.
- `SER-A` has no `cleanup_pending` marker.
- B's lease file is byte-identical and its fence is unchanged.
- B's data socket is still open, its existing stream round-trips, and a new stream on B works.
- B is `leased` at the broker, and the broker control connection is up.

To reproduce, from a Goal 03 checkout with `go` 1.27:

```bash
OUT=$(mktemp -d); BASE=$OUT/ea1eb8a; mkdir -p "$BASE"
git archive ea1eb8a | tar -x -C "$BASE"
cp internal/provider/{expiry_test.go,provider_test.go} "$BASE/internal/provider/"
# export_test.go up to "// FireExpiryForTest", then the no-op shim described above:
sed '/^\/\/ FireExpiryForTest/,$d' internal/provider/export_test.go > "$BASE/internal/provider/export_test.go"
printf '%s\n' '// FireExpiryForTest is a baseline shim: ea1eb8a has no daemon expiry scheduler.' \
  'func FireExpiryForTest(d *Daemon, serial string, h LeaseHandle) {}' >> "$BASE/internal/provider/export_test.go"
(cd "$BASE" && go test -race -count=1 -run TestExpiry -v ./internal/provider/)   # ea1eb8a
go test -race -count=1 -run TestExpiry -v ./internal/provider/                    # Goal 03
```

## Results

| Scenario (test) | ea1eb8a | Goal 03 |
|---|---|---|
| Normal clock, two leases, A TTL 3s, no request after grant (`TestExpiryNormalClockTearsDownOnlyExpiredLease`) | PASS: A torn down within about 15 ms of its wall deadline by the bridge's own timer; B untouched | PASS: torn down within about 15 ms of its wall deadline by the daemon scheduler; B untouched |
| Simulated wake: wall +301s across A's 300s deadline (`TestExpirySimulatedWakeTearsDownOnlyExpiredLease`) | FAIL: 5s after the jump, A's socket was at EOF, but `leases/SER-A.json` was still present and the broker still showed `SER-A` `leased` | PASS: teardown observed about 1.0s after the jump: the scheduler notices within one 1s recheck, then the teardown takes its revoke and pool-write time |
| Renew after simulated 200s sleep, wall held between old and renewed deadline, then past the renewed one (`TestExpiryRenewRearmsAfterSimulatedSleep`) | FAIL: 5s after the renewed deadline, A's socket was open, its lease file present, `SER-A` `leased` | PASS: A survives between the deadlines, then is torn down soon after the renewed deadline (noticed within one recheck) |
| Early wake (G-d): renew to 2s, wall held 3s while timers fire, then wall +3s (`TestExpiryEarlyWakeBeforeWallDeadlineRearms`) | FAIL: 5s after the wall deadline, A's socket was open, its lease file present, `SER-A` `leased` | PASS: teardown observed about 1.0s after the wall passed the deadline |
| Stale expiry fire after renew, wall past the original deadline (`TestExpiryStaleFireAfterRenewLeavesLease`) | PASS (shim: no fire to replay) | PASS: the fire revalidates the latest deadline; file, socket, and active generation untouched |
| Stale callbacks of a dirty predecessor: gen1's reverse cleanup unproved, slot parked, cleared by device read-back; gen1's lease-ended callback and expiry fire replayed on the cleared slot; then gen2 granted and all of gen1's callbacks (lease-ended, OnCleanupPending, expiry) replayed again (`TestExpiryStaleCallbacksAfterDirtyReplacementLeaveSuccessor`) | FAIL: "gen1's late lease-ended callback re-parked the cleared slot SER1" (the test stops there) | PASS: the cleared slot stays unparked; gen2's file, marker state, socket, active generation, and renew untouched |
| Stale callbacks after a clean takeover (`TestExpiryStaleCallbacksAfterCleanTakeoverLeaveSuccessor`) | FAIL: "stale callback of a superseded generation parked the successor's slot as cleanup_pending"; gen1's replayed OnCleanupPending wrote `cleanup_pending/SER1.json` over gen2 | PASS |
| Unproved reverse cleanup over a pool record that proves no successor: serial only, a malformed lease id, another id with the same fence, another id with an older fence (`TestExpiryUnprovenPoolRecordStillParks`) | PASS: the marker was written unconditionally, so the slot parked and the next acquire got `cleanup_pending` | PASS: only a well-formed lease id with a strictly newer fence proves a successor, so each case still parks |
| Pool-lock contention: another process holds `pool.lock` past the 3s lock timeout while A expires (simulated wake), then releases it (`TestExpiryPoolLockContentionRetriesRelease`) | FAIL: A was never torn down (the simulated wake is not handled), so the lock path was not reached. On the stale-guard-only tree (before the release retry) A's delete timed out, `SER-A` was announced `free` while its expired record still blocked it, and the next acquire got `resource_locked` until the daemon exited | PASS: `SER-A` stays `leased` while the record is unsettled; the daemon retries the generation-checked delete once per recheck, outside any lock, and the slot is free and acquirable within about 0.5s of the lock's release |

In every failing baseline run, B's checks still held: same lease file, same fence, live socket, working existing and
new streams. The only damage was to A's cleanup or to the successor's marker.

## What the baseline shows

- **G-a, sleep/wake (simulated, reproduced).** At `ea1eb8a` the HostBridge arms `time.AfterFunc` for the remaining TTL
  (`bridge.go:158-162,192-198`). Go timers run on the monotonic clock, which a jump of the wall clock does not move.
  After the jump, A's data socket did reach EOF: a probe in `EncryptedConn.Read` showed the host's live fence check
  (`checkActiveFence` returned `lease_expired`) closing it when a frame next arrived. Nothing tore the generation down
  without a request, so the lease file and the `leased` announcement lingered until the next request to that slot
  reached `reconcileExpiredSlotLocked`. This matches spec section 7.
- **G-d, early wake (reproduced with a held wall clock).** After a renew, `ExtendDeadline` re-arms the bridge timer
  for the wall remainder (`bridge.go:225-246`). When it fires and the wall clock still reads before the deadline, the
  callback returns at `bridge.go:215-216` without re-arming, so no timer remains. The early-wake scenario shows exactly
  that. The renew-after-sleep scenario fails for the same reason combined with G-a.
- **G-b, stale generation (reproduced).** `markCleanupPendingForLease` wrote the unversioned per-slot marker for any
  generation (`internal/provider/daemon.go:745-757` at `ea1eb8a`). `cleanupEndedLease` revoked, then wrote the marker or released,
  checking generation only for the map delete. A late callback of gen1 therefore parked gen2's slot.
- **Normal clock (no defect).** On an awake clock, the bridge timer plus the daemon's `bridge.Done()` watcher already
  tore down only the expired generation promptly and announced the slot free. This confirms the council's corrected
  baseline: an ordinary idle leak does not reproduce.

## What Goal 03 changes

- **One owner per generation.** `runLeaseExpiry` in `internal/provider/daemon.go` starts at activation for each
  `(serial, lease_id, fence)`. It sleeps until the wall deadline, but never longer than `leaseExpiryRecheck` (1s). Each
  wake re-reads the latest deadline, so a renew re-arms it and an early wake just waits again. It exits when the
  bridge is revoked by any path or the daemon closes, holds no lock while it waits, and is joined by `Daemon.Close`.
  The provider's HostBridges no longer arm their own timer; they keep their per-frame wall and elapsed checks.
- **Revalidate before any effect.** `expireLeaseIfDue` takes `slotLock(serial)` and checks four things before it does
  anything: the active pointer, the lease id, the fence, and the latest deadline. It then calls the one teardown shared
  with `reconcileExpiredSlotLocked`. `cleanupEndedLease` checks the active pointer before any effect.
  `markCleanupPendingForLease` skips the marker only when the pool record proves a successor: a lease id that passes
  `sanitize.ID` and a fence above the expiring generation's (fences strictly increase). An absent, unreadable,
  incomplete, malformed, or not-newer record still parks the slot.
- **Teardown scope.** The teardown revokes only that lease's HostBridge, tunnel session, and data WebSocket. It deletes
  the lease file, or parks the slot `cleanup_pending` with its detail when reverse cleanup is unproved. It keeps the
  fence and re-announces the slot. It never touches the host adb server, another lease, the broker control connection,
  or the direct host node.
- **No stranded slot.** If the generation-checked delete fails for a transient reason such as a `pool.lock` timeout,
  the daemon retries it once per recheck, outside any lock, until it succeeds or the record turns out to carry
  unretired reverse targets (which keep the slot parked). Until the record is settled, the announcement shows the slot
  `leased`, not `free`, because the expired scoped record still blocks a new grant.
- **Recheck, not completion.** `leaseExpiryRecheck` (1s) bounds how long the scheduler sleeps before it re-reads the
  wall clock. The observed teardown adds the revoke, reverse read-back, and pool write on top of that.
