---
name: device-slot
description: Lease local Android/iOS devices, lend a host device to a remote caller, or borrow a remote device over encrypted ADB/screen channels.
disable-model-invocation: true
---

# device-slot

Coordinates exclusive local Android and iOS device slots via `flock` and monotonic per-slot fences, and connects a **Remote Caller** (developer or coding agent) to a **Provider's** Android or iOS device over end-to-end encrypted P2P QUIC or WebSocket relay (`borrow --detach` / `borrow --ui` + `lend setup`, zero host daemon).

Not installed yet? Install the binary only (without installing the skill globally): `curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- --no-input --no-skill` (or `brew install loaful/tap/device-slot`; details in [`references/troubleshooting.md`](references/troubleshooting.md)).

## Which role are you?

Route first on where the device is, who needs the screen, and whether the run is pure automated CLI:

| User intent / situation | Role & command |
|---|---|
| **"Lend me your phone" / 「把你连着的手机借给我」** (device on this host, remote user wants it) | **Provider (`lend offer`)**: `device-slot --json lend offer --platform <p> --kind <k> --rights debug`, send `data.claim_url` 1:1, report `data.stop_argv`, end the turn ([`references/provider.md`](references/provider.md)). Never run `screen ui` here hoping the human can reach its `127.0.0.1`. |
| **"Borrow my phone" / 「借我的手机 / 连我的 K40」** (device on user's Mac, this headless agent debugs it) | **Headless Caller (`borrow --detach`)**: `device-slot --json borrow --detach --rights debug`, send `data.web_url` 1:1, then `borrow wait --request <id>` in separate bounded calls: **Headless Caller** below. |
| **"Claim my offered phone" / 「认领我出借的手机」** (user ran `lend offer` and sent `claim_url`) | **Headless Caller (`borrow claim --detach`)**: pipe `claim_url` on stdin (never argv) to `device-slot --json borrow claim --detach` (no `--ui`), then `borrow wait --request <id>`. On a Mac only when asked to view in a browser: click it or pipe to `borrow claim --ui`. |
| **"Debug your own phone" / 「用你自己的手机 / 租本地设备」** (device attached to this same host) | **Local agent (`lease` / `exec` / `screen serve`)**: default headless `device-slot lease` / `exec --scoped`, or `device-slot --json screen serve --serial <serial> --detach` (no `--ui`) for `screen shot`/`tap`/`swipe`/`key`/`text` (report `data.stop_argv`). Add `--ui` only when the user asks to mirror in a browser. |
| **Mac user explicitly asking for a remote browser preview** | **Interactive Caller (`borrow --ui`)**: `borrow --ui` (the Caller SOP below). |

- **Remote Caller** (you need to view, click, or `adb`-debug a remote physical Android phone owned by a human Provider): follow the **Caller SOP** below (headless `--detach`/`--hold` by default; add `--ui` when a browser preview is requested). Never run `lease` or `lend accept`, run `lend setup` only to save a missing broker URL (step 1), and never scan local host config files to guess one.
- **Provider helper** (you run on the phone owner's Mac that lends USB Android phones, or a headless executor that pre-authorizes with `lend offer`): read [`references/provider.md`](references/provider.md) (or `device-slot skill show provider`). Only the owner grants, approves, denies, or confirms on the device host; an agent never clicks Grant, approves, denies, or confirms on the owner's behalf.
- **Local agent** (the Android device/emulator or iOS simulator/device is attached to this machine): read [`references/local-slots.md`](references/local-slots.md) (or `device-slot skill show local-slots`) for `ls`, `lease` (including `--boot`), `exec`, `ios`, `devtools`, `screen` (including `screen serve --detach`), `release`, and `unpark`.

### Headless by default (when to add `--ui`)

Default is **headless (no browser WebUI)** for local physical devices (the phone is already in front of the user), local emulators, and remote/headless agents (`lease`, `exec`, `screen serve --detach`, `borrow --detach`, `borrow claim --detach`).

Add `--ui` **only** when the user explicitly asks to mirror/preview in a browser, or when a remote/off-screen device requires a human to view or tap in a browser (`borrow --ui`, `borrow claim --ui`, `screen serve --serial <serial> --ui --detach`; report `data.stop_argv`). `--ui` opens the browser itself: never print, log, or send its `http://127.0.0.1:<port>/#boot=...` URL.

## Caller SOP: remote physical Android phone (1 command)

The default Caller flow matches the 3-step human mental model in **one background command**: **(1)** open your local interactive phone preview UI (it waits for the owner), **(2)** send the single-use `web_url` link to the Provider, **(3)** once the Provider opens that link and clicks **Lend** (Grant), your preview UI goes **Live** automatically and stdout prints scoped `ADB_SERVER_SOCKET` + `ANDROID_SERIAL` + `DEVICE_SLOT_LEASE` with zero extra daemons.

1. **Rely on the saved broker URL.** `borrow` finds the one saved on this machine, so start with step 2 and do not ask for it first.
   - **None saved.** Only when a command fails with `next_action` `device-slot lend setup --broker <broker-url>`, ask the user once for the URL, save it, and run the failed command again:

     <!-- playbook-save-broker-example -->
     ```sh
     device-slot --json lend setup --broker <broker-url>
     ```

     On macOS this also installs the app that opens lend links. If it fails with `"changed":true`, the URL is saved and only that app is missing: go on.
   - **Several saved.** The error names them: ask the user which one, and add `--broker <broker-url>` to the command.
   - **The user names a URL for this borrow.** Add `--broker <broker-url>`; it is used once. Save it only if the user asks.
2. **Start one background session directly.** Skip `device-slot version`, `adb version`, and network checks on the happy path (run them only after an error). Put `--json` before `borrow` so the `lend_link` event stays one JSON line on stderr, and keep stdout/stderr unfiltered (piping stderr through `jq`/`grep` drops `borrow_connected`, `borrow_ended`, and error envelopes):
   - **Local interactive preview + ADB hold (1 command, local browser opens immediately in waiting state):**

     <!-- playbook-ui-example -->
     ```sh
     device-slot --json borrow --ui
     ```

     On a remote/SSH/cloud executor without a local browser, prefer headless `--hold` for ADB-only work, or add `--no-open` to `--ui` if you need the loopback preview (`lend_link.screen_ui_url`). Request minimum-privilege `--rights`: `--rights debug` (default: preview + touch/key input + ADB), `--rights interact` (preview + input, no ADB), `--rights view` (watch-only preview), or `--rights info` (read-only props, no screen UI):
     - Watch-only screen preview (`view`):

       <!-- playbook-view-example -->
       ```sh
       device-slot --json borrow --rights view --ui
       ```
     - Headless ADB hold (default on remote/SSH executors, no preview UI):
       ```sh
       device-slot --json borrow --hold
       ```
   - **One-shot command (no UI, runs automatically after Grant and releases on exit):**

     <!-- playbook-example -->
     ```sh
     device-slot --json borrow --ttl <ttl> \
       -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'
     ```

     Read-only device info (`info` command, no screen stream):

     <!-- playbook-info-example -->
     ```sh
     device-slot --json borrow --rights info --ttl <ttl> \
       -- adb shell getprop ro.product.model
     ```
3. **Send `lend_link` 1:1 to the Provider as a mid-turn update, then stay in this turn.** Read stderr until `"event":"lend_link"`. While your background `borrow` process waits for Grant, **send the link 1:1** to the phone owner (never in a shared channel) with ONLY three items:
   - Clickable `web_url` Markdown link: `[Lend an Android phone](<web_url>)`
   - `caller_fingerprint` (for the owner to match on their approval page before clicking Grant)
   - `offer_expires_at`

   Send `direct_url` (`device-slot://lend?v=2&...`) or `device-slot lend accept` (pasting the link on stdin) only if the owner says the web link did not open.

   **Sending the link is a mid-turn progress update, not completion.** Because `--hold` / `--ui` stays alive after Grant instead of exiting, background output cannot wake an idle turn; keep the turn open and continue straight into Step 4.

   **Two links, two people.** Never mix the Provider's lend link with the Caller's loopback preview link:

   | Link | Recipient | Rule |
   |---|---|---|
   | `lend_link.web_url` (`https://.../open#...`) | Phone owner (Provider), 1:1 private chat | Send only to the phone owner. The Caller must NOT click the owner launch button to start the native approver: only a native host connection occupies the single-use rendezvous route (viewing, previewing, or curling the passive page does not). |
   | `lend_link.direct_url` (`device-slot://lend?...`) | Phone owner (Provider) | Send only if the phone owner says the web page did not launch the native app. |
   | `screen ui` (`http://127.0.0.1:<port>/#boot=...`) | Caller ONLY, own browser on the same machine | Single-use loopback URL; never share or log it. On a remote executor, `127.0.0.1` is the executor host. |
4. **Keep waiting on the same process in the same turn until connected or exited.** Immediately after sending the link, keep reading that same background process's stdout and stderr until stdout emits the readiness JSON envelope (and stderr emits `borrow_connected`) or the process exits with an error, then report the connected device (or continue the user's task). The owner does not need to reply after clicking Grant:
   - With `--ui`, the open preview tab switches from waiting to the live screen automatically.
   - Under `debug` or `info` on Android, stdout prints one JSON envelope with `data.adb_server_socket`, `data.android_serial`, `data.device_slot_lease`, and `data.expires_at` (`debug` also prints `data.device_slot_screen_socket`). Run `adb` commands directly with `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` under the same `DEVICE_SLOT_STATE_DIR` and `HOME`.
   - Under `--platform ios` (`debug` or `info`), stdout prints `data.device_slot_platform`, `data.device_slot_device_kind`, `data.device_slot_ios_socket`, and `data.device_slot_lease` (never raw UDIDs); operate on the borrowed iOS simulator or device via `device-slot ios info|apps|install|uninstall|launch|terminate|logs|screenshot|pull|push` with `DEVICE_SLOT_IOS_SOCKET`.
   - Under `view` or `interact`, readiness uses `data.device_slot_screen_socket` (with `data.android_serial`, `data.device_slot_lease`, `data.expires_at`) and does NOT require `data.adb_server_socket`.
   - Only if you started `--hold` *without* `--ui` and later want the browser preview, attach `screen ui` to the running socket (omit `--no-open` locally to open your default browser):

     <!-- playbook-screen-ui-example -->
     ```sh
     device-slot --json screen ui --socket "$DEVICE_SLOT_SCREEN_SOCKET" --lease "$DEVICE_SLOT_LEASE" --no-open
     ```
5. **Release cleanly (recover only after explicit exit).** Click **Return** in the preview UI, or bind `DEVICE_SLOT_LEASE` to `data.device_slot_lease` in the release shell and run `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`. Lends are never renewed (default 15m; owner max 30m, hard cap 2h). Never start a second `borrow` while the first is still running (Owner Cancel or closing the lend tab keeps the same link waiting); on `device_code_expired`, wait for the user to ask to reopen before starting one fresh `borrow`.

### Guardrails

- **Two links, two people.** `lend_link.web_url` and fallback `lend_link.direct_url` go ONLY to the phone owner in 1:1 chat; `screen ui` (`http://127.0.0.1:<port>/#boot=...`) is for the Caller ONLY on the same machine (on a remote executor, `127.0.0.1` is the executor host).
- **Bounded logs.** Never run unbounded `adb logcat` or `adb shell logcat` over a remote session; take snapshots (`adb logcat -d -t 200`, or `adb logcat -c` before repro and `adb logcat -d -t 500` after) or bound follow time (`timeout 15s adb logcat --pid="$PID"`).
- **A lost path ends ADB streams; retry them.** A held lease survives a network change on either machine and reconnects for up to 2 minutes, but every ADB stream in flight when the path is lost ends with EOF (no replay): a running `adb install` fails and a streaming `adb logcat` stops. Re-run the command (a planned switch to a better path breaks nothing: running commands finish on the old one); while nothing is serving, a new `adb` open fails at once with a retryable error instead of waiting. The lease, `ADB_SERVER_SOCKET`, `DEVICE_SLOT_SCREEN_SOCKET`, and the preview tab stay valid.
- **Scoped ADB socket & remote boundary.** Env vars do not persist across shells: pass `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` (or `--socket` / `--lease`) on every follow-up command. Never run `adb kill-server`, `adb connect`, `adb root`, or `adb -H`/`-P`. Remote lends support `adb shell`, bounded `logcat`, `install`, `push`/`pull`, and `screen shot|tap|swipe|key|text`, and refuse `adb forward`, `adb reverse`, and DevTools (`service_not_allowed`, exit 6).
- **Screen coordinate space.** `screen shot` scales frames to `--max-size` (default `1920`); pair screenshot coordinates with `device-slot screen tap` (same space), or read `uiautomator` physical bounds before calling `adb shell input tap`.
- **Secrets, consent, and bearer links.** Keep `claim_url`, `web_url`, and any `#boot=` URL out of files, logs, `/tmp`, and shared channels (`#boot=` is never printed or sent); never write tickets or seeds to disk, pass `--yes` as consent, approve on the owner's behalf, or run `lend offer` on a human's Mac unless they asked.

### Headless Caller (`borrow --detach` / `borrow claim --detach`, no UI)

On a headless executor (or any run that needs no browser preview), borrow or claim without blocking and without `--ui`. Run each step as its own short call, with no `nohup`, no `&`, and no output redirected to a file:

1. Start a detached request or claim a Provider's `lend offer` link:
   - Request from owner: `device-slot --json borrow --detach --rights debug` (add `--platform`, `--kind` as needed). It exits 0 with `data.web_url`, `data.caller_fingerprint`, `data.offer_expires_at`, and `data.request_id`. Send the three items 1:1 to the phone owner (Step 3).
   - Claim pre-authorized link (zero browser on both sides): `printf '%s\n' "$CLAIM_URL" | device-slot --json borrow claim --detach`. It exits 0 with `data.request_id`.
2. Poll `device-slot --json borrow wait --request <request_id> --timeout 2m`, one call at a time (`lease_pending` exit 5 is retryable: call again; `borrow status --request <request_id>` checks phase without waiting). Once live it prints `data.adb_server_socket`, `data.android_serial`, `data.device_slot_screen_socket`, and `data.device_slot_lease`.
3. Operate headless with explicit env/flags on every call: run `ADB_SERVER_SOCKET=... ANDROID_SERIAL=... adb logcat -d -t 200` (or `adb install` / `adb shell`), and inspect/drive the screen via `device-slot screen shot --socket "$DEVICE_SLOT_SCREEN_SOCKET" --lease "$DEVICE_SLOT_LEASE" --out shot.png` and `screen tap|swipe|key|text`.
4. End with `device-slot --json borrow release --request <request_id>` in any phase. An ended request answers with its outcome: `lease_not_approved` (denied), `device_code_expired` (expired), `capability_unsupported`, or `lease_expired` (released, ended, or `worker_lost`).

## Disclosed references (`references/`)

Load only the file matching your branch (installed alongside `SKILL.md` by `device-slot skill install`, or readable directly via `device-slot skill show <topic>`):

- [`references/provider.md`](references/provider.md) (`device-slot skill show provider`) — **Provider setup & device lending**: one-time `lend setup --broker`, macOS `Approver.app`, P2P/TURN & Clash TUN `fake-ip-filter` / `DIRECT` tuning, `lend accept`, `lend status --open`, `lend stop`, and headless `lend offer`.
- [`references/local-slots.md`](references/local-slots.md) (`device-slot skill show local-slots`) — **Local Android & iOS slot leasing**: `ls`, `lease` (`--boot`) / `renew` / `release` / `--takeover`, `exec --scoped`, unified `ios` verbs, `devtools` (`--profile h5`), local `screen serve/tap/swipe/key/text/shot/watch/ui`, iOS `SIMULATOR_UDID` / `IOS_DEVICE_ID` exports, `doctor`, and `unpark`.
- [`references/troubleshooting.md`](references/troubleshooting.md) (`device-slot skill show troubleshooting`) — **Install, error recovery & upgrades**: one-line/Homebrew install, post-error preflights, `INSTALL_FAILED_USER_RESTRICTED`, `borrow_ended` `close_report` causes, closed `error.code` actions, and `version --check` / `upgrade`.
- [`references/commands.md`](references/commands.md) (`device-slot skill show commands`) — **Generated CLI contract**: full command & flag signatures, global flags, and exit/error code tables (`device-slot schema` offline equivalent).
