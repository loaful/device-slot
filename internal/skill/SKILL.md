---
name: device-slot
description: Lease and release shared Android and local iOS device, emulator, and simulator slots with per-slot fencing, generation-named takeover, and one-shot exec.
---

# device-slot

Coordinates exclusive Android and local iOS device leases across concurrent agents and terminal sessions using non-blocking file locks (`flock`), persisted per-slot monotonic fences, TTL expiry, and dead-PID auto-reaping.

## Local iOS selectors and exports

`device-slot` discovers local iOS slots with strictly two read-only commands — `xcrun simctl --set <dir> list -j` and `xcrun devicectl list devices --json-output - --timeout 5` — and never boots, installs, launches, or erases devices on a caller's behalf.

- **Selectors** (shared by `lease` and `exec`; `ls` also accepts `--platform` and `--device-set`):
  - `--platform ios` (narrows `ls`, `lease`, `exec` to iOS; combines with `--simulator`, `--physical`, `--phone`, `--tablet`, or `--slot <id>`).
  - `--simulator` (iOS simulator), `--tablet` (e.g. iPad simulator), `--physical` (combine with `--platform ios` for physical iOS devices).
  - `--device-set <dir>` pins `ls`, `lease`, and `exec` strictly to iOS simulators in `<dir>` (`DEVICE_SLOT_SIMULATOR_SET` overrides the default `~/Library/Developer/CoreSimulator/Devices` set without filtering out other platforms/kinds).
  - `--slot <udid|devicectl-id>` / `--serial <id>` selects one explicit device or simulator.
- **Explicit exports** (emitted by `lease --export-env`, JSON `data.exports`, and `exec` child env; never relies on the nondeterministic `booted` selector):
  - **iOS simulator**: `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE` — invoke `xcrun simctl --set "$SIMULATOR_DEVICE_SET" <verb> "$SIMULATOR_UDID" ...`.
  - **Physical iOS device**: `IOS_DEVICE_ID` (CoreDevice identifier for `xcrun devicectl ... --device "$IOS_DEVICE_ID"`), `IOS_DEVICE_UDID` (when reported), `DEVICE_SLOT_LEASE`.
  - **Android**: `ANDROID_SERIAL`, `ADB_SLOT_LEASE`.
- **Remote iOS refusal**: every remote iOS lease request (`--transport remote|auto|p2p|relay` or a remote iOS config entry) fails closed with `capability_unsupported` (exit 5).

## Remote relay tunnel, device-code approval, and executor trust gate

- **Outbound-only architecture**: both the device host (`device-slot provider serve`) and remote callers dial outbound WebSockets to the routing-only broker (`device-slot broker serve` behind a shared-443 reverse proxy under `/slot/...`). The broker relays AEAD ciphertext only and holds zero lease-minting authority.
- **Executor trust gate (fail closed by default)**: remote leasing is refused (`executor_isolation_unverified`) for any executor not explicitly enrolled on the host via `device-slot provider enroll`:
  - `trust: isolated_network` / `distinct_uid`: requires a recorded second-tenant isolation probe report (`--isolation-report`).
  - `trust: shared_uid`: requires explicit `--slots <serial,...>`, `--acknowledge-shared-uid`, and `--confirm <executor>`; allows host-approved non-renewable `exec` only (no long-lived leases, renew, caller takeover, TCP forward, reverse, H5, or DevTools) and discloses `"every user of executor <X>"` in prompts, `doctor`, and `audit.jsonl`.
- **Diskless device-code approval (`exec --device-code`)**: off a TTY without an explicit positive `--wait <dur>`, exits 2 before any I/O. Prints the request ID and 80-bit out-of-band SAS code to stderr before polling starts, keeps the approved ticket strictly in caller RAM (never written to disk), and presents unverified callers as `[UNVERIFIED DISKLESS CALLER]`.
- **Transport**: diskless `--device-code` callers use the WSS relay: `--transport auto` resolves to the relay and `--transport p2p` with `--device-code` fails with `capability_unsupported` (exit 5). Enrolled principals (`auth login` on the caller plus `provider principal` on the host) may use `--transport p2p|auto` when the host runs `provider serve --direct`. Remote emulator slots (`emulator-*`), remote iOS slots, and WebSocket compression (`permessage-deflate`) fail closed.

## Host quickstart (device-host owner)

1. `device-slot provider setup --broker wss://<broker-host>/slot` saves the broker (and optionally `--approval-ttl`, `--notify auto|off`, `--executor`, `--slot`) in `<stateDir>/provider/config.json`; no secrets are stored there.
2. `device-slot provider enroll <executor> ...` enrolls the cloud executor (see the trust gate above).
3. `device-slot provider serve` runs the host; a flag or environment variable always wins over the saved config, and later serves reuse the host id in `host_key.json`.
4. `device-slot provider share` prints the card to hand to the Caller: broker, host id, pinned host public key and fingerprint, executor, slot, approval TTL, and the exact exec line. `ready: true` means the slot is free right now.
5. When a request arrives, approve it at the host's terminal in one step: `device-slot provider approve` (the only pending request), `device-slot provider approve <request-id>`, or `device-slot provider approve --url '<approve_url>'`. It shows every prompt field, asks for the code if needed, and approves only when you type `y` (`full` for a shared full-rights grant). Deny with `device-slot provider deny <request-id>`. Dismiss any request you did not expect: anyone who reaches the broker can create one and send you a correct-looking link.
6. Optional, macOS: `device-slot provider url-handler install` makes the caller's `approve_url` open a native dialog that shows every prompt field from the host. Cancel is the default and Escape button: Cancel, Escape, Return, and the timeout send nothing; only a click on Deny denies and only a click on Approve (`Grant shared full access to every user of executor <X>` for a shared full-rights grant) approves. A link that is not clickable can be pasted into a browser's address bar. `provider serve` also raises a passive notification when a request arrives (it never approves; `--notify off` keeps only the log line). Run `device-slot provider url-handler status` after moving or upgrading device-slot (it names the repair), and `device-slot provider url-handler uninstall` to remove the handler.

## Remote Caller playbook (cloud executor agent)

Follow these steps when you run on a cloud executor and need the host owner's Android device.

1. **Inputs.** Ask the host owner for their `device-slot provider share` card over your authenticated job conversation. Take the host public key from the card as the pin; never take a pin from broker discovery. You need the broker, host id, host public key, executor, slot, and a TTL (`<ttl>` below) no larger than the card's `max_ttl_sec`; the card's `caller_exec` line already carries one.
2. **Preflight.** Check that `device-slot version` and `adb version` run. `device-slot ls --broker <broker>` may show availability; it grants nothing.
3. **One live process.** Start the whole task as one background or resumable job, with `--json` before the verb so the approval event stays one JSON line even under a PTY:

   <!-- playbook-example -->
   ```sh
   device-slot --json exec --device-code --transport relay \
     --broker "$DEVICE_SLOT_BROKER" --host <host-id> --host-pub "$DEVICE_SLOT_HOST_PUB" \
     --executor <executor> --slot <slot> --ttl <ttl> --wait 3m \
     -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'
   ```

   - Read its stderr until the first line with `"event":"approval_required"`. Starting the request can take up to about 15 seconds; do not treat a short silence as failure.
   - Immediately post to the human: `approve_url`, `request_id`, `code`, and `expires_at`, plus the fallback for the host's terminal: `device-slot provider approve <request_id>`. The `approve_url` (`device-slot://approve?v=1&host=...&req=...&code=...`) carries only identifiers and the code; the host shows every other field itself.
   - Then keep waiting on the same process. Never start a second request because approval is pending.
   - If stderr must go to a file, use owner-private scratch (mode 0600) and delete it afterwards.
4. **Batch.** Put build, install, launch, and screenshots into that one `exec` child so the human approves once per task. Size `--ttl` for the transfers.
5. **Bounded logs.** Never run an unbounded `adb logcat` or `adb shell logcat` over a remote session: an open stream keeps the metered relay data path busy and holds the lease until its TTL.
   - Take snapshots: `adb logcat -d -t 200`, or `adb logcat -c` before the repro and `adb logcat -d -t 500` after it.
   - Only where `timeout` exists, follow a stream for a fixed time: `timeout 15s adb logcat --pid="$PID"`.
   - Bound any retry loop too.
6. **Inside the child.** Rely on the injected `ANDROID_SERIAL` and `ADB_SERVER_SOCKET`. Remote exec always injects the scoped adapter socket in `ADB_SERVER_SOCKET`, with or without `--scoped`, so never unset or override it. Never run `adb kill-server`, `adb connect`, `adb root`, or `adb -H`/`-P`.
7. **Errors.** Branch on `error.code`:
   - `lease_not_approved` (exit 3): the owner denied the request. Stop and ask.
   - `approval_binding_failed` (exit 3): stop and verify the card with the owner.
   - `device_code_expired` (exit 3): ask first, then start one fresh request and say it replaces the old notice.
   - `executor_isolation_unverified` / `slot_not_enrolled`: give the owner the `device-slot provider enroll` line for your executor.
   - `capability_not_trusted`: do not raise to `--profile full` on your own.
   - `no_free_slot` / `held_by_other`: wait or ask; never take over a lease on your own.
   - `broker_unreachable`: retry later.
8. **Never.** Never write a ticket to disk, run `auth login` on a disposable shared worker, pass `--yes` as consent, or approve on the host's behalf.

## Version and upgrade

`device-slot version` never touches the network. `device-slot version --check` and `device-slot upgrade --check` look up the latest `loaful/device-slot` GitHub Release and say whether this binary is Homebrew-managed or standalone; neither changes anything, and `upgrade --dry-run` prints the full plan. `device-slot upgrade` runs `brew upgrade loaful/tap/device-slot` for a Homebrew install (exit 1 `package_manager_unavailable` with that command as `next_action` when `brew` is missing or fails) and otherwise replaces the standalone binary only after `SHA256SUMS`, archive, and smoke-version checks (`release_verification_failed` means nothing was replaced). Network failures are `release_unreachable` (exit 1, retryable); a concurrent upgrade of the same install is `resource_locked` (exit 5, retryable).

## Commands

Run `device-slot` with no command for root help: text at a terminal (or with `--pretty`), the full `schema` JSON off a terminal (or with `--json`), exit 0 either way. `device-slot <group> --help` lists a group's commands.

<!-- BEGIN GENERATED: commands -->
- `device-slot ls [--platform <platform>] [--device-set <path>] [--broker <url>] [--fields <fields>] [--limit <n>]` — list Android and iOS device slots, live states, active leases, and persisted fences (read-only)
  - `--platform`: filter slots by platform: android or ios
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--broker`: query remote hosts and announced slots from this broker URL
  - `--fields`: comma-separated item fields to include in JSON output
  - `--limit`: maximum number of slot items to return
- `device-slot lease [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--transport <transport>] [--broker <url>] [--host <id>] [--host-pub <base64>] [--executor <id>] [--mux <mux>] [--profile <profile>] [--owner <id>] [--bind-pid <n>] [--ttl <duration>] [--wait <duration>] [--export-env] [--takeover] [--replace-lease <id>] [--replace-fence <n>] [--dry-run]` — acquire an idle Android or iOS slot, idempotently re-enter your lease, or take over a named generation (mutating, --dry-run)
  - `--platform`: select a slot platform: android or ios
  - `--phone`: select a phone role slot
  - `--fold`: select a foldable/resizable role slot (Android)
  - `--tablet`: select a tablet role slot (e.g. iPad simulator)
  - `--emulator`: select an Android emulator slot
  - `--simulator`: select an iOS simulator slot
  - `--physical`: select a physical device slot (Android USB or iOS devicectl)
  - `--serial`: select an explicit slot serial, simulator UDID, or devicectl identifier
  - `--slot`: select an explicit slot id (alias for --serial)
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--transport`: lease transport mode: local, auto, p2p, or relay (remote iOS and remote emulators fail closed with capability_unsupported)
  - `--broker`: relay broker URL for remote Android leasing (enrolled principals only)
  - `--host`: target device-host identifier for remote leasing
  - `--host-pub`: pinned base64 32-byte Ed25519 host public key for remote leasing (or DEVICE_SLOT_HOST_PUB)
  - `--executor`: host-enrolled executor profile name for remote leasing
  - `--mux`: remote tunnel multiplexer override: yamux or conn-per-stream
  - `--profile`: lease capability profile: full or h5
  - `--owner`: explicit lease owner/principal identifier
  - `--bind-pid`: bind lease liveness to an active local PID
  - `--ttl`: lease time-to-live (1s..4h)
  - `--wait`: bounded wait for a free slot (0s..10m)
  - `--export-env`: print shell export lines for eval (fail-fast stderr on error)
  - `--takeover`: explicitly replace an incumbent lease owned by the same principal
  - `--replace-lease`: incumbent lease_id expected by --takeover
  - `--replace-fence`: incumbent fence generation expected by --takeover
  - `--dry-run`: resolve and preview without creating lock or lease files
- `device-slot renew [serial] [--owner <id>] [--broker <url>] [--host <id>] [--host-pub <base64>] [--lease <id>] [--fence <n>] [--ttl <duration>] [--dry-run]` — extend TTL on an active lease without advancing its fence generation (mutating, --dry-run)
  - `<serial>` (id): optional slot id/serial; defaults to the caller's active lease
  - `--owner`: explicit lease owner identifier
  - `--broker`: relay broker URL for renewing a remote Android lease
  - `--host`: target device-host identifier for remote renew
  - `--host-pub`: pinned base64 32-byte Ed25519 host public key for remote renew (or DEVICE_SLOT_HOST_PUB)
  - `--lease`: require active lease_id to match before renewing
  - `--fence`: require active fence generation to match before renewing
  - `--ttl`: new lease time-to-live (1s..4h)
  - `--dry-run`: preview renewal without mutating state
- `device-slot release [serial] [--owner <id>] [--device-set <path>] [--broker <url>] [--host <id>] [--host-pub <base64>] [--lease <id>] [--fence <n>] [--force] [--confirm <id>] [--dry-run]` — release an active lease while keeping the persisted per-slot fence intact (mutating, --dry-run, needs --confirm)
  - `<serial>` (id): optional slot id/serial; required with --force
  - `--owner`: explicit lease owner identifier
  - `--device-set`: CoreSimulator device set directory for verifying an unleased simulator serial
  - `--broker`: relay broker URL for releasing a remote Android lease
  - `--host`: target device-host identifier for remote release
  - `--host-pub`: pinned base64 32-byte Ed25519 host public key for remote release (or DEVICE_SLOT_HOST_PUB)
  - `--lease`: scope release to this lease_id (stale generations are ignored)
  - `--fence`: scope release to this fence generation (stale generations are ignored)
  - `--force`: release another owner's lease (requires --confirm <serial>; refused when unattended)
  - `--confirm`: must repeat <serial> to authorize --force (-y/--yes never counts)
  - `--dry-run`: preview release without mutating state
- `device-slot doctor [--device-set <path>]` — inspect local adb and xcrun discovery, config validity, active leases, fences, and stale socket directories (read-only)
  - `--device-set`: CoreSimulator device set directory to inspect
- `device-slot exec [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--transport <transport>] [--broker <url>] [--host <id>] [--host-pub <base64>] [--executor <id>] [--mux <mux>] [--direct-discovery-timeout <duration>] [--tsnet-control-url <url>] [--tsnet-state-dir <path>] [--tsnet-ephemeral] [--transport-report <path_or_dash>] [--device-code] [--replace-lease <id>] [--replace-fence <n>] [--profile <profile>] [--scoped] [--enrolled-pkg <packages>] [--chrome-devtools] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--dry-run] -- <cmd...>` — acquire a dedicated one-shot lease, run a command with lease env injected into that child only, and release on exit (mutating, --dry-run)
  - `--platform`: select a slot platform: android or ios
  - `--phone`: select a phone role slot
  - `--fold`: select a foldable/resizable role slot (Android)
  - `--tablet`: select a tablet role slot (e.g. iPad simulator)
  - `--emulator`: select an Android emulator slot
  - `--simulator`: select an iOS simulator slot
  - `--physical`: select a physical device slot (Android USB or iOS devicectl)
  - `--serial`: select an explicit slot serial, simulator UDID, or devicectl identifier
  - `--slot`: select an explicit slot id (alias for --serial)
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--transport`: lease transport mode: local, auto, p2p, or relay (remote iOS and remote emulators fail closed with capability_unsupported)
  - `--broker`: relay broker URL for remote Android exec (or set DEVICE_SLOT_BROKER)
  - `--host`: target device-host identifier for remote exec
  - `--host-pub`: pinned base64 32-byte Ed25519 host public key (or DEVICE_SLOT_HOST_PUB; required for remote exec and --device-code)
  - `--executor`: host-enrolled executor profile name for remote exec
  - `--mux`: remote tunnel multiplexer override: yamux or conn-per-stream
  - `--direct-discovery-timeout`: bounded wait for a direct UDP underlay path before failing (p2p) or falling back to wss relay (auto)
  - `--tsnet-control-url`: optional Tailscale control plane URL for caller direct transport (or DEVICE_SLOT_TSNET_CONTROL_URL)
  - `--tsnet-state-dir`: persistent caller tsnet node state directory (omitted for diskless/ephemeral callers)
  - `--tsnet-ephemeral`: join tailnet with in-memory ephemeral node state only (enrolled callers; leaves zero node state on disk after exit)
  - `--transport-report`: optional file path (or '-' for stderr) to emit final JSON transport evidence (meta.transport) after child exit without altering child stdout or exit code
  - `--device-code`: request host owner device-code approval (memory-only ticket; off TTY requires explicit --wait)
  - `--replace-lease`: incumbent lease_id for host-owner-approved replacement (--device-code only)
  - `--replace-fence`: incumbent fence generation paired with --replace-lease (--device-code only)
  - `--profile`: lease capability profile: full or h5 (h5 requires --scoped)
  - `--scoped`: run Android child against a per-lease scoped ADB adapter socket (sets ADB_SERVER_SOCKET, enforces allowlist and lease deadline)
  - `--enrolled-pkg`: comma-separated Android package names authorized for --profile h5 WebView DevTools (requires --scoped)
  - `--chrome-devtools`: allow Chrome DevTools socket under --profile h5 (requires --scoped)
  - `--owner`: explicit lease owner/principal identifier
  - `--ttl`: lease deadline time-to-live (1s..4h)
  - `--wait`: bounded wait for a free slot (0s..10m)
  - `--dry-run`: resolve command and preview slot selection without acquiring a lease or running the command
- `device-slot devtools [--phone] [--fold] [--tablet] [--emulator] [--physical] [--serial <id>] [--slot <id>] [--app <id>] [--pid <n>] [--chrome] [--profile <profile>] [--enrolled-pkg <packages>] [--chrome-devtools] [--listen-port <n>] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--dry-run]` — expose Android WebView or Chrome DevTools (CDP) on a caller-side loopback endpoint under an exclusive lease; closes with the lease (mutating, --dry-run)
  - `--phone`: select an Android phone role slot
  - `--fold`: select an Android foldable/resizable role slot
  - `--tablet`: select an Android tablet role slot
  - `--emulator`: select an Android emulator slot
  - `--physical`: select a physical Android USB device slot
  - `--serial`: select an explicit Android slot serial
  - `--slot`: select an explicit slot id (alias for --serial)
  - `--app`: Android package name whose debuggable WebView DevTools socket to expose
  - `--pid`: explicit debuggable WebView PID whose DevTools socket to expose
  - `--chrome`: expose Chrome DevTools (localabstract:chrome_devtools_remote)
  - `--profile`: lease capability profile: full or h5
  - `--enrolled-pkg`: comma-separated enrolled Android package names authorized under --profile h5
  - `--chrome-devtools`: allow Chrome DevTools socket under --profile h5
  - `--listen-port`: caller-side 127.0.0.1 TCP port for CDP proxy (0 picks an ephemeral port)
  - `--owner`: explicit lease owner/principal identifier
  - `--ttl`: lease deadline time-to-live (1s..4h)
  - `--wait`: bounded wait for a free slot (0s..10m)
  - `--dry-run`: preview slot and DevTools policy resolution without acquiring a lease or opening a socket
- `device-slot broker serve [--listen <addr>] [--path-prefix <path>] [--broker-id <id>] [--state-dir <path>] [--allow-unauthenticated] [--dry-run]` — run the routing-only WebSocket relay broker on a single HTTP path prefix (zero lease authority) (read-only, --dry-run)
  - `--listen`: TCP listen address (e.g. 127.0.0.1:8080)
  - `--path-prefix`: URL path prefix served behind a reverse proxy (e.g. /slot)
  - `--broker-id`: optional broker instance identifier
  - `--state-dir`: state directory for persisted broker auth sessions (defaults to <stateDir>)
  - `--allow-unauthenticated`: dev/test override: allow named callers without an 'auth login' session token (default enforces caller auth)
  - `--dry-run`: preview listen address, auth mode, and state directory without binding a socket
- `device-slot broker status [--broker <url>]` — inspect connected hosts, announced slots, and active relays on a broker (read-only)
  - `--broker`: broker base URL (or set DEVICE_SLOT_BROKER)
- `device-slot provider status` — inspect host provider daemon status, enrolled executors (including shared_uid audiences), principals, and active remote leases (read-only)
- `device-slot provider setup [--broker <url>] [--mux <mux>] [--direct] [--no-direct] [--approval-ttl <duration>] [--notify <name>] [--executor <id>] [--slot <id>] [--unset <fields>] [--dry-run]` — show or save this host's provider defaults (broker, mux, direct, approval TTL, share executor and slot) in <stateDir>/provider/config.json (mutating, --dry-run)
  - `--broker`: default broker URL for provider serve and provider share (https/wss; http/ws only for loopback; no userinfo, query, or fragment)
  - `--mux`: default data-plane multiplexer: yamux or conn-per-stream
  - `--direct`: make provider serve enable the direct UDP transport by default
  - `--no-direct`: make provider serve stay relay-only by default
  - `--approval-ttl`: default approval window for device-code requests (10s..10m; built-in 2m)
  - `--notify`: arrival notifications for provider serve: auto (a passive desktop notification on macOS, plus the log line) or off (log line only); built-in auto
  - `--executor`: default executor shown by provider share
  - `--slot`: default slot shown by provider share
  - `--unset`: comma-separated keys to remove: broker,mux,direct,approval_ttl,notify,executor,slot
  - `--dry-run`: show the config that would be written without writing it
- `device-slot provider share [--executor <id>] [--slot <id>]` — print the card a Caller needs (broker, host id, pinned host key, executor, slot, approval TTL, exec line) and whether the slot is ready now (read-only)
  - `--executor`: executor to share (else config, else the only enrolled one)
  - `--slot`: slot to share (else config, else the executor's only permitted slot)
- `device-slot provider serve [--broker <url>] [--host <id>] [--mux <mux>] [--direct] [--no-direct] [--approval-ttl <duration>] [--notify <name>] [--tsnet-control-url <url>] [--tsnet-hostname <id>] [--tsnet-state-dir <path>] [--tsnet-ephemeral] [--dry-run]` — run the outbound-only device-host lease authority connected to a relay broker (mutating, --dry-run)
  - `--broker`: broker WebSocket/HTTP base URL (or DEVICE_SLOT_BROKER, else `provider setup --broker`)
  - `--host`: host identifier for the first serve; later serves reuse the id in host_key.json (a fresh host without --host gets host-<hex>)
  - `--mux`: default data-plane multiplexer: yamux or conn-per-stream (else `provider setup --mux`, else yamux)
  - `--direct`: enable direct UDP underlay transport via hardened tsnet (userspace netstack port 7631; zero host TCP listeners; requires dedicated tailnet ACL restricting callers to host:7631); also on when `provider setup --direct` saved it
  - `--no-direct`: stay relay-only for this run even when `provider setup --direct` saved direct
  - `--approval-ttl`: how long a device-code request waits for approval (10s..10m; else `provider setup --approval-ttl`, else 2m)
  - `--notify`: arrival notifications: auto (passive macOS desktop notification plus the log line) or off (log line only); else `provider setup --notify`, else auto
  - `--tsnet-control-url`: optional Tailscale control plane URL for --direct (or DEVICE_SLOT_TSNET_CONTROL_URL)
  - `--tsnet-hostname`: tailnet node hostname for --direct (defaults to device-slot-<host>)
  - `--tsnet-state-dir`: state directory for host tsnet node (defaults to <stateDir>/provider/tsnet)
  - `--tsnet-ephemeral`: run host tsnet node ephemerally in memory (leaves no persistent node state)
  - `--dry-run`: preview host identity, control socket, and physical Android slots without dialing or writing
- `device-slot provider enroll <executor> [--trust <trust>] [--slots <id_list>] [--max-ttl <duration>] [--isolation-report <path>] [--acknowledge-shared-uid] [--confirm <id>] [--approver <id>] [--dry-run]` — enroll an executor profile on this host with either a second-tenant isolation report or explicit trust: shared_uid risk acknowledgement (mutating, --dry-run, needs --confirm)
  - `<executor>` (id): executor profile name (e.g. shared-ci or isolated-ci)
  - `--trust`: executor trust mode: shared_uid, distinct_uid, or isolated_network (required)
  - `--slots`: comma-separated physical slot serials allowed for this executor (required for shared_uid)
  - `--max-ttl`: maximum lease TTL for this executor (default 30m for shared_uid)
  - `--isolation-report`: path to JSON second-tenant ProbeReport (required for distinct_uid and isolated_network)
  - `--acknowledge-shared-uid`: acknowledge that every same-UID user on this executor shares the leased device socket (required for shared_uid)
  - `--confirm`: must repeat <executor> when enrolling trust: shared_uid
  - `--approver`: local operator identity recorded in audit.jsonl
  - `--dry-run`: validate enrollment inputs without writing executors.json or audit.jsonl
- `device-slot provider unenroll <executor> [--confirm <id>] [--dry-run]` — remove an enrolled executor profile on this host and record the removal in audit.jsonl (mutating, --dry-run, needs --confirm)
  - `<executor>` (id): executor profile name to remove
  - `--confirm`: must repeat <executor> to authorize unenrollment
  - `--dry-run`: preview unenrollment without modifying disk
- `device-slot provider principal <principal> [--pubkey <base64>] [--approver <id>] [--dry-run]` — enroll or rotate a verified caller Ed25519 public key on this host (mutating, --dry-run)
  - `<principal>` (id): caller principal name
  - `--pubkey`: base64-encoded 32-byte Ed25519 public key (required)
  - `--approver`: local operator identity
  - `--dry-run`: validate key without writing principals.json
- `device-slot provider approve [request-id] [--code <code>] [--url <single_line>] [--prompt-token <id>] [--show-prompt] [--confirm-full-rights] [--gui] [--approver <id>]` — inspect or approve a pending device-code request on this host using its out-of-band 80-bit verification code (mutating)
  - `<request-id>` (id): pending approval request id (apr-...); required off a terminal unless --url is given; at a terminal it defaults to the only pending request
  - `--code`: out-of-band 80-bit SAS verification code from caller (required off a terminal unless --show-prompt or --url carries it; asked for at a terminal)
  - `--url`: device-slot://approve link from the caller's approval notice; supplies the request id and code and must name this host
  - `--prompt-token`: confirmation token returned by --show-prompt proving mandatory prompt fields were inspected before committing
  - `--show-prompt`: display all mandatory approval prompt fields and issue --prompt-token without approving
  - `--confirm-full-rights`: explicit consent for full ADB rights on a trust: shared_uid executor
  - `--gui`: macOS only: show the prompt in a native dialog (Deny / Cancel / Approve) and decide there; the URL handler opens links this way
  - `--approver`: local approver identity recorded in audit.jsonl
- `device-slot provider deny <request-id> [--approver <id>]` — deny and lock a pending device-code approval request on this host (mutating)
  - `<request-id>` (id): pending approval request id
  - `--approver`: local approver identity recorded in audit.jsonl
- `device-slot provider preempt <slot> [--reason <single_line>] [--approver <id>]` — immediately revoke an active remote lease on this host even if the broker is partitioned (mutating)
  - `<slot>` (id): slot serial to preempt
  - `--reason`: audit reason recorded in audit.jsonl
  - `--approver`: local operator identity
- `device-slot provider drain [--grace <duration>] [--approver <id>]` — stop accepting new remote grants and optionally preempt remaining active leases after grace period (mutating)
  - `--grace`: grace period before preempting remaining active leases
  - `--approver`: local operator identity
- `device-slot provider undrain [--approver <id>]` — resume accepting remote grants on a drained host provider (mutating)
  - `--approver`: local operator identity
- `device-slot provider unpark <slot>` — verify zero lingering adb reverse mappings on a slot and clear cleanup_pending (mutating)
  - `<slot>` (id): parked slot serial to verify and unpark
- `device-slot auth status` — inspect caller Ed25519 identity fingerprint, public key, and broker session state (never prints secrets) (read-only)
- `device-slot auth login [--principal <id>] [--broker <url>] [--ttl <duration>] [--dry-run]` — initialize caller Ed25519 keypair and optionally authenticate a broker session (mutating, --dry-run)
  - `--principal`: caller principal name (defaults to existing identity or resolved owner)
  - `--broker`: optional broker URL for signed challenge-response login (or set DEVICE_SLOT_BROKER)
  - `--ttl`: broker session TTL (1m..24h)
  - `--dry-run`: preview identity and session target paths without writing files or dialing
- `device-slot auth logout [--broker <url>] [--dry-run]` — revoke active broker session token and remove <stateDir>/auth/session.json (mutating, --dry-run)
  - `--broker`: optional broker URL override
  - `--dry-run`: preview logout without revoking or deleting session.json
- `device-slot provider url-handler <action> [--dry-run]` — macOS: install, report, or remove the device-slot:// approval link handler (an applet under ~/Applications) (mutating, --dry-run)
  - `<action>` (name): install, status, or uninstall
  - `--dry-run`: install/uninstall: report the plan and change nothing
- `device-slot version [--check]` — print the build version; --check also looks up the latest release (read-only)
  - `--check`: also look up the latest published release and how this install upgrades (network)
- `device-slot upgrade [--check] [--dry-run]` — upgrade to the latest release: via brew for a Homebrew install, else a checksum-verified atomic replace (mutating, --dry-run)
  - `--check`: only report the latest release and the upgrade plan; change nothing
  - `--dry-run`: print the upgrade plan (brew command or download, checksum, and target path); change nothing
- `device-slot schema [target]` — describe every command, flag, input kind, and exit code as JSON (read-only)
  - `<target>` (name): a command id such as skill.install, a group name, or errors
- `device-slot skill show` — print the embedded SKILL.md (read-only)
- `device-slot skill install [--dir <path>] [--dry-run]` — write SKILL.md to <dir>/device-slot, skills-switch's catalog, or ~/.agents/skills/device-slot (mutating, --dry-run)
  - `--dir`: skills directory: write only <dir>/device-slot/SKILL.md
  - `--dry-run`: list the targets and whether each would change; write nothing
<!-- END GENERATED: commands -->

## Global flags

<!-- BEGIN GENERATED: global-flags -->
- `--json`: print one JSON envelope on stdout even at a terminal
- `--pretty`: print human text: data on stdout, diagnostics on stderr, even off a terminal
- `--no-input`: never prompt; fail with exit 2 instead
- `-h`, `--help`: show help for the command
- `-v`, `--version`: print build version
- `-y`, `--yes`: accepted and ignored; it never confirms a destructive action (use --confirm)
<!-- END GENERATED: global-flags -->

## Exit codes and errors

<!-- BEGIN GENERATED: exit-codes -->
| exit | class | meaning |
|---|---|---|
| 0 | ok | success, dry-run preview, or idempotent no-op (changed: false) |
| 1 | runtime | runtime or upstream (adb, broker) failure |
| 2 | usage | usage error, invalid input/config/duration, or missing --confirm |
| 3 | auth | authentication or approval failure |
| 4 | not_found | slot serial, lease, or target does not exist |
| 5 | conflict | pool locked, no free slot, slot offline, already leased, held by other, or superseded |
| 6 | guard | unattended guard or security policy refusal |
| 130 | interrupted | interrupted by SIGINT after cleanup |
| 143 | terminated | terminated by SIGTERM after cleanup |

| code | exit | retryable | meaning |
|---|---|---|---|
| `adb_unavailable` | 1 | true | adb binary is missing, not executable, timed out, or exited non-zero |
| `broker_unreachable` | 1 | true | remote broker could not be reached |
| `internal` | 1 | false | unexpected failure inside device-slot; details or a crash dump say where |
| `package_manager_unavailable` | 1 | false | the package manager that owns this install (brew) is missing or exited non-zero; next_action is the command to run yourself |
| `release_unreachable` | 1 | true | the release feed or a release asset could not be fetched, or returned an unusable response |
| `release_verification_failed` | 1 | false | a downloaded release failed its SHA256SUMS, archive, or smoke check; nothing was replaced |
| `upgrade_failed` | 1 | false | replacing the standalone binary failed; the previous binary was kept or restored unless the message says otherwise |
| `ambiguous_slot` | 2 | false | selector matches multiple candidate slots where one explicit slot is required |
| `confirmation_required` | 2 | false | a destructive verb ran without a matching --confirm <target>; -y/--yes never counts |
| `deadline_too_short` | 2 | false | requested lease deadline is too short for the operation |
| `device_verb_unsafe` | 2 | false | requested device verb is outside the allowed typed verb set |
| `invalid_input` | 2 | false | a value failed its input kind or config validation; details say which field and why |
| `usage_error` | 2 | false | unknown command or flag, missing argument, or conflicting flags; next_action names the help page |
| `approval_binding_failed` | 3 | false | approval key or grant-tuple binding check failed |
| `device_code_expired` | 3 | true | device-code approval window expired before approval completed |
| `lease_not_approved` | 3 | false | host owner denied or did not approve the lease request |
| `ticket_invalid` | 3 | false | lease ticket is malformed, expired, or fails cryptographic verification |
| `not_found` | 4 | false | the named slot serial, lease, schema topic, or directory does not exist |
| `slot_not_enrolled` | 4 | false | the named slot is not enrolled for remote or shared-UID access |
| `already_leased` | 5 | false | this owner already holds a different or offline slot; release it first |
| `capability_unsupported` | 5 | false | the requested capability or platform mode is not supported |
| `cleanup_pending` | 5 | false | reverse-mapping cleanup could not be confirmed; slot is parked until verified clean |
| `fence_mismatch` | 5 | false | the presented lease id or fence does not match the active generation |
| `held_by_other` | 5 | false | the slot is leased by another owner or principal; nothing was changed |
| `lease_expired` | 5 | false | the lease expired before the operation completed |
| `no_free_slot` | 5 | true | all online matching slots are currently leased; retry or pass --wait |
| `preempted` | 5 | false | the lease was preempted by the host owner |
| `resource_locked` | 5 | true | another device-slot process holds the pool lock; retry after details.retry_after_ms |
| `reverse_unsupported` | 5 | false | reverse port forwarding is not supported on this platform or trust mode |
| `slot_offline` | 5 | false | no matching slot is online; hint lists how to bring one online |
| `superseded` | 5 | false | a concurrent or prior transition already replaced the expected lease generation |
| `capability_not_trusted` | 6 | false | requested capability is disallowed under the executor's trust mode |
| `executor_isolation_unverified` | 6 | false | executor tenant isolation is unverified and the profile is not enrolled |
| `guard_refused` | 6 | false | an unattended-run marker refused --force release |
| `service_not_allowed` | 6 | false | the ADB service string is refused under the active lease profile |
<!-- END GENERATED: exit-codes -->
