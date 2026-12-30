# Provider Guide (`lend`)

Use this reference when running on the **Provider** machine — the Mac (or a headless Linux/macOS executor) that owns Android physical phones/emulators or iOS simulators/physical devices and lends them to a Remote Caller.

> **Consent rule:** Only the human device owner clicks **Lend** (Grant), approves, denies, or confirms on the Provider host. An agent never clicks Grant, approves, denies, or confirms on the owner's behalf.

## How Provider lending works (click-to-lend, zero daemon)

`device-slot` avoids a 24/7 background daemon or open inbound ports on the owner's Mac:

1. **One-time setup (`lend setup`)** registers the trusted relay broker URL and installs `~/Applications/device-slot Approver.app`. Nothing runs in the background while idle.
2. **Per-session consent (`lend accept`)**: when a Caller starts `device-slot borrow --ui`, they send you a 1:1 `web_url` link (`https://.../open#...`). Clicking that link launches an ephemeral `device-slot lend accept --gui` worker for that single session.
3. **Device selection & Grant**: on the local loopback approval page (`127.0.0.1`, single-use `#boot=` fragment, no cookies), you verify `caller_fingerprint`, choose which attached phone or simulator to lend, confirm the rights tier (`view`, `interact`, `debug`, or `info`) and bounded TTL, and click **Lend**.
4. **Live control & instant revocation**: the Caller immediately sees and operates that device in their preview page (and via scoped `adb` / `ios` under `debug`/`info`). Revoke at any moment via **Stop** on the page or `device-slot lend stop`.

## macOS Provider SOP

1. **One-time setup** (put your relay broker URL in place of the example):
   ```sh
   brew install loaful/tap/device-slot && device-slot lend setup --broker https://relay.example.com/slot
   ```
   - Saves the exact trusted broker URL in `<stateDir>/lend/config.json` (unlisted brokers fail closed with zero DNS/network dial).
   - Installs or repairs `~/Applications/device-slot Approver.app`, verifies `adb` under the stripped macOS GUI `PATH`, and configures bounded keep-awake (`--keep-awake on|off`, `--dry-run` to preview).

2. **Optional P2P / TURN & proxy tuning** (for direct `60 fps / 8 Mbps` QUIC instead of `relay` fallback):
   - **Clash / Surge TUN (`198.18.0.0/15` Fake-IP):** add `+.cloudflare.com` (for `stun.cloudflare.com`) and your broker/TURN domain to `fake-ip-filter` and `DIRECT` rules so STUN DNS is not hijacked to `198.18.x.y`.
   - **Optional owner TURN/UDP server:**
     ```sh
     printf '%s' "$TURN_SHARED_SECRET" | device-slot lend setup --turn-uri turn:turn.example.com:3478 --turn-secret-stdin
     ```

3. **Accept a Caller's 1:1 link and Grant:**
   - Click `web_url` from 1:1 chat (or paste on stdin to `device-slot lend accept` in an interactive TTY). Compare `caller_fingerprint`, pick a matching device, verify rights + TTL, and click **Grant**. Closing or reloading the pending tab leaves the Caller's link waiting until `offer_expires_at`.

4. **Monitor, reopen, or revoke an active lend:**
   - `device-slot lend status` (shows active/recent lends, committed path, and actionable fallback warnings)
   - `device-slot lend status --open` (or double-click `device-slot Approver.app` on macOS to reopen the live Stop page)
   - `device-slot lend stop` (revokes immediately from terminal)

## Headless pre-authorization (`lend offer`)

On a host with no owner at the keyboard (a CI or remote executor holding the device), the owner's instruction to run `lend offer` is the authorization. Never run it on a human's Mac unless they asked.

1. Run one command; it exits within seconds while a detached worker holds the reservation and waits for the claim:
   ```sh
   device-slot --json lend offer --platform android --kind simulator
   ```
   Matches exactly one eligible device (`--device <id>`, `--platform android|ios`, `--kind any|physical|simulator`); multiple matches return `ambiguous_slot` with redacted candidates. `--rights` defaults to `interact` (`view`, `debug`, or `info --no-screen`), `--ttl` to 15m, and `--claim-ttl` to 5m (10s..10m).
2. Send `data.claim_url` and `data.claim_expires_at` 1:1 to the single intended recipient (never to a shared channel or file).
3. Report `data.stop_argv` (`device-slot lend stop --lease <id> --fence <n>`) and end the turn. `lend status` shows `phase: offered|active` and never reprints the link.

## Watch-along for an active local lease (`lend offer --lease`)

When an agent already holds a local slot lease on a remote executor (running `adb` / `ios` tests locally) and a human wants to watch or interact from a Mac browser, attach a screen-only watch-along to that local lease without colliding (`held_by_other`) with itself. Pass `data.lease_id` from `device-slot --json lease` explicitly (or bind `$DEVICE_SLOT_LEASE` via `eval "$(device-slot lease --export-env)"` in the same shell):

```sh
device-slot --json lend offer --lease <lease_id> --rights view
# or --rights interact so the human can tap/type in WebUI while the agent keeps local ADB/iOS control
```

- **Same-principal exclusivity:** only the owner of the local lease can attach (`--owner` defaults to the calling session owner); another principal fails with `held_by_other`.
- **Screen-only & bounded:** accepts only `--rights view` or `--rights interact` (refuses `debug`/`info`/`--no-screen`) and clamps claim window and TTL to the local lease's remaining TTL.
- **Independent stop, coupled parent teardown:** `lend status` shows the watch with `attached_lease_id`; running `data.stop_argv` (`lend stop`) ends only the watch while the local lease stays alive; releasing, taking over, or expiring the parent local lease synchronously revokes the watch.

On the Caller receiving any `claim_url`, pipe it on stdin (never argv):

```sh
# Headless / no-UI claim (default on remote executors; follow with `borrow wait --request <id>`):
printf '%s\n' "$CLAIM_URL" | device-slot --json borrow claim --detach

# Browser preview UI on a Mac (when a human wants to watch or tap in a browser; or click the link):
printf '%s\n' "$CLAIM_URL" | device-slot --json borrow claim --ui
```
