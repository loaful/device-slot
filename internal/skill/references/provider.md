# Provider Guide (`lend` & `share`)

Use this reference when running on the **Provider** machine — the Mac (or opt-in Linux/macOS host) that owns Android physical phones/emulators or iOS simulators/physical devices and lends them to a Remote Caller.

> **Consent rule:** Only the human device owner clicks **Grant**, approves, denies, or confirms on the Provider host. An agent never clicks Grant, approves, denies, or confirms on the owner's behalf.

## How Provider lending works (click-to-lend, zero daemon)

`device-slot` avoids a 24/7 background daemon or open inbound ports on the owner's Mac:

1. **One-time setup (`lend setup`)** registers the trusted relay broker URL and installs `~/Applications/device-slot Approver.app`. Nothing runs in the background while idle.
2. **Per-session consent (`lend accept`)**: when a Caller starts `device-slot borrow --ui`, they send you a 1:1 `web_url` link (`https://.../open#...`). Clicking that link launches an ephemeral `device-slot lend accept --gui` worker for that single session.
3. **Device selection & Grant**: on the local loopback approval page (`127.0.0.1`, single-use `#boot=` fragment, no cookies), you verify `caller_fingerprint`, choose which attached USB Android phone to lend, confirm the rights tier (`view`, `interact`, `debug`, or `info`) and bounded TTL, and click **Grant**.
4. **Live control & instant revocation**: the Caller immediately sees and operates that phone in their already-open preview page (and via scoped `adb` under `debug`/`info`). You can revoke at any moment via **Stop** on the page or `device-slot lend stop` in a terminal.

## macOS Provider SOP

1. **One-time setup** (bind `DEVICE_SLOT_BROKER` to your relay broker URL):
   ```sh
   export DEVICE_SLOT_BROKER="https://relay.example.com/slot"
   brew install loaful/tap/device-slot && device-slot lend setup --broker "$DEVICE_SLOT_BROKER"
   ```
   - Saves the exact trusted broker URL in `<stateDir>/lend/config.json` (links to any unlisted broker fail closed with zero DNS or network dial).
   - Installs or repairs `~/Applications/device-slot Approver.app` bound to the stable CLI path and state root.
   - Verifies `adb` under the stripped macOS GUI `PATH` (recording a non-standard `adb_path` automatically when needed).
   - Configures default bounded keep-awake (`--keep-awake on` runs `/usr/bin/caffeinate -i -t <sec> -w <pid>`; pass `--keep-awake off` to disable, or `--dry-run` to preview without writing).

2. **Optional P2P / TURN & proxy tuning (recommended for low-latency remote `screen ui`)**:
   - After you click **Grant**, `device-slot` negotiates a direct encrypted QUIC path (`direct_lan` or `direct_p2p` via STUN, `60 fps / 8 Mbps`) and falls back to `turn_udp` or WebSocket `relay` (`20 fps / 1 Mbps`) if NAT traversal times out (`ice_timeout`).
   - **If you run Clash / Surge TUN (`198.18.0.0/15` Fake-IP)**: add `+.cloudflare.com` (for `stun.cloudflare.com`) and your broker/TURN domain to `fake-ip-filter` and `DIRECT` rules. Otherwise Fake-IP hijacks STUN DNS (`198.18.x.y` is rejected by SSRF/Fake-IP filtering) and routes fallback WebSocket relay traffic through the proxy node, adding hundreds of milliseconds of RTT.
   - **Optional owner TURN/UDP server** (helps cross symmetric NATs without WebSocket relay):
     ```sh
     printf '%s' "$TURN_SHARED_SECRET" | device-slot lend setup --turn-uri turn:turn.example.com:3478 --turn-secret-stdin
     ```

3. **Accept a Caller's 1:1 link and Grant**:
   - Click the `web_url` from your 1:1 chat (or run `device-slot lend accept` in an interactive TTY and paste the link on stdin). Dismiss any link you did not expect.
   - Compare `caller_fingerprint` on the local `127.0.0.1` page against 1:1 chat, pick a matching device (physical phone or virtual device under the host-wide virtual-device mutex), verify rights + deadline, and click **Grant**.
   - Closing or reloading the pending tab never approves, denies, or revokes; Cancel leaves the Caller's link waiting until `offer_expires_at`.

4. **Monitor, reopen, or revoke an active lend**:
   - Inspect active and recent lends (including committed `path` and `fallback_reason`):
     ```sh
     device-slot lend status
     ```
   - Reopen the live countdown / Stop page on macOS if you closed the browser tab: double-click `device-slot Approver.app` in Finder or run `device-slot lend status --open`.
   - Revoke immediately from terminal:
     ```sh
     device-slot lend stop
     ```

## Opt-in headless share issuer (`device-slot share`)

On dedicated executor hosts without interactive `lend setup`, set `"share_enabled": true` in `<stateDir>/lend/config.json` to enable single-lease, outbound-only `device-slot share` (otherwise it fails closed with `share_disabled`):

1. Start `device-slot --json borrow --grant-stdin --ui --no-open` (or `--hold`) on the Caller side to emit `caller_ready` (`caller_pub_key`, `caller_data_pub_key`) on stderr.
2. Pipe one strict JSON request (`serial`, `transport_id`, `rights` in `view`/`interact`/`debug`, `ttl_sec`, `caller_pub_key`, `caller_data_pub_key`, `broker`) to `device-slot --json share` on stdin, and feed its emitted signed grant JSON line into `borrow --grant-stdin`.
3. Close `share` stdin (EOF) or send SIGINT/SIGTERM to revoke. When `lend setup` state exists on a host, `share` refuses physical phones and permits `emulator-*` serials only.
