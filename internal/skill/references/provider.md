# Provider Guide (`lend`)

Use this reference when running on the **Provider** machine — the Mac (or a headless Linux/macOS executor) that owns Android physical phones/emulators or iOS simulators/physical devices and lends them to a Remote Caller.

> **Consent rule:** Only the human device owner clicks **Lend** (Grant), approves, denies, or confirms on the Provider host. An agent never clicks Grant, approves, denies, or confirms on the owner's behalf.

## How Provider lending works (click-to-lend, zero daemon)

`device-slot` avoids a 24/7 background daemon or open inbound ports on the owner's Mac:

1. **One-time setup (`lend setup`)** registers the trusted relay broker URL and installs `~/Applications/device-slot Approver.app`. Nothing runs in the background while idle.
2. **Per-session consent (`lend accept`)**: when a Caller starts `device-slot borrow --ui`, they send you a 1:1 `web_url` link (`https://.../open#...`). Clicking that link launches an ephemeral `device-slot lend accept --gui` worker for that single session.
3. **Device selection & Grant**: on the local loopback approval page (`127.0.0.1`, single-use `#boot=` fragment, no cookies), you verify `caller_fingerprint`, choose which attached USB Android phone to lend, confirm the rights tier (`view`, `interact`, `debug`, or `info`) and bounded TTL, and click **Lend**.
4. **Live control & instant revocation**: the Caller immediately sees and operates that phone in their already-open preview page (and via scoped `adb` under `debug`/`info`). You can revoke at any moment via **Stop** on the page or `device-slot lend stop` in a terminal.

## macOS Provider SOP

1. **One-time setup** (put your relay broker URL in place of the example):
   ```sh
   brew install loaful/tap/device-slot && device-slot lend setup --broker https://relay.example.com/slot
   ```
   - Saves the exact trusted broker URL in `<stateDir>/lend/config.json` (links to any unlisted broker fail closed with zero DNS or network dial). `borrow`, `lend offer`, and `broker status` use it from then on; with several saved, pass one with `--broker`.
   - Installs or repairs `~/Applications/device-slot Approver.app` bound to the stable CLI path and state root.
   - Verifies `adb` under the stripped macOS GUI `PATH` (recording a non-standard `adb_path` automatically when needed).
   - Configures default bounded keep-awake (`--keep-awake on` runs `/usr/bin/caffeinate -i -t <sec> -w <pid>`; pass `--keep-awake off` to disable, or `--dry-run` to preview without writing).

2. **Optional P2P / TURN & proxy tuning (recommended for low-latency remote `screen ui`)**:
   - After you click **Lend**, `device-slot` negotiates a direct encrypted QUIC path (`direct_lan` or `direct_p2p` via STUN, `60 fps / 8 Mbps`) and falls back to `turn_udp` or WebSocket `relay` (`20 fps / 1 Mbps`; the Caller may ask for up to `60 fps / 2 Mbps` with `--relay-max-fps` and `--relay-bit-rate`) if NAT traversal times out (`ice_timeout`).
   - **If you run Clash / Surge TUN (`198.18.0.0/15` Fake-IP)**: add `+.cloudflare.com` (for `stun.cloudflare.com`) and your broker/TURN domain to `fake-ip-filter` and `DIRECT` rules. Otherwise Fake-IP hijacks STUN DNS (`198.18.x.y` is rejected by SSRF/Fake-IP filtering) and routes fallback WebSocket relay traffic through the proxy node, adding hundreds of milliseconds of RTT.
   - **Optional owner TURN/UDP server** (helps cross symmetric NATs without WebSocket relay):
     ```sh
     printf '%s' "$TURN_SHARED_SECRET" | device-slot lend setup --turn-uri turn:turn.example.com:3478 --turn-secret-stdin
     ```

3. **Accept a Caller's 1:1 link and Grant**:
   - Click the `web_url` from your 1:1 chat (or run `device-slot lend accept` in an interactive TTY and paste the link on stdin). Dismiss any link you did not expect.
   - Compare `caller_fingerprint` on the local `127.0.0.1` page against 1:1 chat, pick a matching device (physical phone or virtual device under the host-wide virtual-device mutex), verify rights + deadline, and click **Grant**.
   - Closing or reloading the pending tab never approves, denies, or revokes, and leaves the Caller's link waiting until `offer_expires_at`.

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

## Headless pre-authorization (`lend offer`)

On a host with no owner at the keyboard (a CI or remote executor that holds the device), the owner's instruction to run `lend offer` is the authorization. Never run it on a human's Mac unless they asked.

1. Run one command; it exits within seconds while a detached worker holds the reservation and waits for the claim:
   ```sh
   device-slot --json lend offer --platform android --kind simulator
   ```
   It must match exactly one eligible device (`--device <id>`, `--platform android|ios`, `--kind any|physical|simulator`); several matches end `ambiguous_slot` with redacted candidates. `--rights` defaults to `interact` (`view`, `debug`, or `info --no-screen`), `--ttl` to 15m, and `--claim-ttl` to 5m (10s..10m).
2. Send `data.claim_url` and `data.claim_expires_at` to the one person who should get the device, 1:1. It is single-use: the first matching claim seals it, and a wrong-key attempt never consumes it. Never post it to a shared channel or write it to a file.
3. Report `data.stop_argv` (`device-slot lend stop --lease <id> --fence <n>`) and end the turn. A later `fence_mismatch` from that stop means the offer already ended or a newer lend holds the device: it touched nothing, so report that and read `lend status` rather than stopping the newer lend. `lend status` shows `phase: offered|active` and never reprints the link. An unclaimed offer releases at claim expiry; a crashed worker is recorded (`lend_reaped`, `worker_lost`) at the next mutating slot operation.

On macOS over SSH, keep the SSH session that ran `lend offer` open until the lend ends. macOS blocks local-network traffic of the detached worker once that session closes, so a same-LAN lend falls back to `relay` and `--transport direct` fails (`udp_blocked`).

On the Caller receiving `claim_url`, pipe it on stdin (never argv):

```sh
# Headless / no-UI claim (default on remote executors; follow with `borrow wait --request <id>`):
printf '%s\n' "$CLAIM_URL" | device-slot --json borrow claim --detach

# Browser preview UI on a Mac (only when a human wants to view/tap in a browser; or click the link):
printf '%s\n' "$CLAIM_URL" | device-slot --json borrow claim --ui
```
