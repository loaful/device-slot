---
name: device-slot
description: Lease local Android/iOS devices, lend a host device to a remote caller, or borrow a remote device over encrypted ADB/screen channels.
disable-model-invocation: true
---

# device-slot

Coordinates exclusive local Android and iOS device slots via `flock` and monotonic per-slot fences, and connects a **Remote Caller** (developer or coding agent) to a **Provider's** Android or iOS device over end-to-end encrypted P2P QUIC or WebSocket relay (`borrow --detach` / `borrow --ui` + `lend setup`, zero host daemon).

Not installed yet? Install the binary only (non-interactive runs skip global skill writes by default): `curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- --no-input` (or `brew install loaful/tap/device-slot`; details in [`references/troubleshooting.md`](references/troubleshooting.md)).

## Which role are you?

Route first on where the device is, whether a human sits at that host to click **Grant**, and whether the run is headless:

| User intent / situation | Role & command |
|---|---|
| **"Lend me your phone" / 「把你连着的手机借给我调试 / 开一台手机给我看」** (device on this headless/remote host; remote user takes over) | **Provider (`lend offer`)**: skip `ls` and `references/` on the happy path—run one direct CLI command (no wrapper script): `device-slot --json lend offer --platform android\|ios --kind physical\|simulator --rights view\|interact\|debug` (Android emulators use `--kind simulator`; use `--rights view` for watch-only, `interact` for view/tap, `debug` for ADB+screen; on `ambiguous_slot`, retry with the first entry of `error.details.candidates`, ordered most-stable first: USB > `:5555` > temporary wireless). Remote host is pre-authorized (zero remote confirmation): send `data.claim_url` 1:1 for the viewer's own Mac, report `data.stop_argv`, and end the turn. Never run `screen ui` hoping the human can reach `127.0.0.1`. |
| **"Borrow my phone" / 「借我的手机 / 让 codefly 调试我的 K40 / 连我的 iPhone」** (device on human's Mac; this headless agent debugs it) | **Headless Caller (`borrow --detach`)**: `device-slot --json borrow --detach --rights debug` (iOS: add `--platform ios --kind physical\|simulator`), send `web_url`, `caller_fingerprint`, and `offer_expires_at` 1:1 for the owner to click **Grant** on their Mac, then poll `borrow wait --request <id>` (**Headless Caller** below). |
| **"Claim my offered phone" / 「认领我出借的手机 / 用这个 claim 链接」** (owner already ran `lend offer` and sent `claim_url`) | **Headless Caller (`borrow claim --detach`)**: zero extra confirmation—pipe `claim_url` on stdin (never argv) to `device-slot --json borrow claim --detach` (no `--ui`), then `borrow wait --request <id>` and `borrow exec --request <id> -- <cmd>`. On a Mac only when asked to view in a browser: click the link or pipe to `borrow claim --ui`. |
| **"Debug your own phone" / 「用你自己的手机 / 租本地设备」** (device attached to this same host, no browser preview) | **Local agent (`lease` / `exec` / `screen serve`)**: one-shot `device-slot exec --scoped --phone -- <cmd>` (iOS sim: `--platform ios --simulator --boot`), multi-step `eval "$(device-slot lease --export-env)"`, or local headless screen `device-slot --json screen serve --phone --detach` (no `--ui`, auto-picks a free phone; report `data.stop_argv`). Add `--ui` only when the user explicitly asks to mirror in a browser. |
| **"Rent a phone + send preview link" / 「租个机子，提供 preview 链接 / 你用自己手机跑，我在 WebUI 看并操作」** (cloud/remote host holds the device; agent keeps local ADB/iOS while human views/taps from their own Mac) | **Local agent + watch-along (`lease` + `lend offer --lease`)**: skip `ls` unless a device was named; run `eval "$(device-slot lease --export-env)" && device-slot --json lend offer --lease "$DEVICE_SLOT_LEASE" --rights interact` (if already holding a local lease, run only `lend offer --lease <lease_id> --rights interact` instead of re-leasing; add `--serial <id>` to `lease` if named; use `--rights view` only for read-only). Remote host is pre-authorized (zero remote confirmation): send `data.claim_url` 1:1 for the user to click directly on their own Mac, and report `data.stop_argv`. `lend stop` stops only the watch; `release` ends both. |
| **"Preview someone's phone in my Mac browser" / 「在我 Mac 浏览器里看/操作别人的手机」** (device on another human's Mac who can click Grant) | **Interactive Caller (`borrow --ui`)**: `borrow --ui` (add `--rights view` for read-only; **Caller SOP** below). Never use `borrow` against a headless/cloud host—use `lend offer` (row 1 or 5) on that host instead. |

- **Remote Caller** (you need to view, click, or `adb`-debug a remote physical Android phone owned by a human Provider): follow the **Caller SOP** below (headless `--detach`/`--hold` by default; add `--ui` when a browser preview is requested). Never run `lease` or `lend accept`, run `lend setup` only to save a missing broker URL (step 1), and never scan local host config files to guess one.
- **Provider helper** (you run on the phone owner's Mac that lends USB Android phones, or a headless executor that pre-authorizes with `lend offer`): load [`references/provider.md`](references/provider.md) (or `device-slot skill show provider`) only when setup fails or you need non-default tuning (skip on the happy path above). Only the owner grants, approves, denies, or confirms on the device host; an agent never clicks Grant, approves, denies, or confirms on the owner's behalf.
- **Local agent** (the Android device/emulator or iOS simulator/device is attached to this machine): load [`references/local-slots.md`](references/local-slots.md) (or `device-slot skill show local-slots`) only for details beyond the table above (`ls`, `lease --boot`, `exec`, `ios`, `devtools`, `screen serve --detach`, `release`, `unpark`).

### Headless by default (when to add `--ui`)

Default is **headless (no browser WebUI)** for local physical devices, local emulators, and remote/headless agents (`lease`, `exec`, `screen serve --detach`, `borrow --detach`, `borrow claim --detach`). Add `--ui` **only** when the user explicitly asks to mirror/preview in a browser, or when a remote/off-screen device requires a human to view or tap (`borrow --ui`, `borrow claim --ui`, `screen serve --serial <serial> --ui --detach`; report `data.stop_argv`). `--ui` opens the browser itself: never print, log, or send its `http://127.0.0.1:<port>/#boot=...` URL.

## Caller SOP: remote physical Android phone (1 command)

One background command opens your local preview UI in waiting state, prints a single-use `web_url` for the Provider, and switches **Live** automatically on Grant with scoped `ADB_SERVER_SOCKET` + `ANDROID_SERIAL` + `DEVICE_SLOT_LEASE` (zero extra daemons).

1. **Rely on the saved broker URL.** `borrow` finds the one saved on this machine, so start with step 2 and do not ask for it first.
   - **None saved.** Only when a command fails with `next_action` `device-slot lend setup --broker <broker-url>`, ask the user once for the URL, save it, and run the failed command again:

     <!-- playbook-save-broker-example -->
     ```sh
     device-slot --json lend setup --broker <broker-url>
     ```

     On macOS this also installs the app that opens lend links. If it fails with `"changed":true`, the URL is saved and only that app is missing: go on.
   - **Several saved.** The error names them: ask the user which one, and add `--broker <broker-url>` to the command.
   - **The user names a URL for this borrow.** Add `--broker <broker-url>`; it is used once. Save it only if the user asks.
2. **Start one background session directly.** Skip `device-slot version`, `adb version`, and network checks on the happy path (run them only after an error). Pass `--json` (accepted anywhere before `--`) so the `lend_link` event stays one JSON line on stderr, and keep stdout/stderr unfiltered (piping stderr through `jq`/`grep` drops `borrow_connected`, `borrow_ended`, and error envelopes):
   - **Local interactive preview + ADB hold (local browser opens immediately in waiting state):**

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
4. **Keep waiting on the same process in the same turn until connected or exited.** Keep reading that same background process's stdout and stderr until stdout emits the readiness JSON envelope (and stderr emits `borrow_connected`) or the process exits with an error, then report the connected device (or continue the user's task). The owner does not need to reply after clicking Grant:
   - With `--ui`, the open preview tab switches from waiting to the live screen automatically.
   - Under `debug` or `info` on Android, stdout prints `data.adb_server_socket`, `data.android_serial`, `data.device_slot_lease`, and `data.expires_at` (`debug` also prints `data.device_slot_screen_socket`). Run follow-up commands via `device-slot borrow exec --lease "$DEVICE_SLOT_LEASE" -- adb ...` (or `--request <id>`) to auto-inject scoped env vars, or pass `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` explicitly.
   - Under `--platform ios` (`debug` or `info`), stdout prints `data.device_slot_platform`, `data.device_slot_device_kind`, `data.device_slot_ios_socket`, and `data.device_slot_lease` (never raw UDIDs); operate via `device-slot borrow exec --lease "$DEVICE_SLOT_LEASE" -- device-slot ios ...` or `DEVICE_SLOT_IOS_SOCKET`.
   - Under `view` or `interact`, readiness uses `data.device_slot_screen_socket` (with `data.android_serial`, `data.device_slot_lease`, `data.expires_at`) and does NOT require `data.adb_server_socket`.
   - Only if you started `--hold` *without* `--ui` and later want the browser preview, attach `screen ui` to the running socket (omit `--no-open` locally to open your default browser):

     <!-- playbook-screen-ui-example -->
     ```sh
     device-slot --json screen ui --socket "$DEVICE_SLOT_SCREEN_SOCKET" --lease "$DEVICE_SLOT_LEASE" --no-open
     ```
5. **Release cleanly (recover only after explicit exit).** Click **Return** in the preview UI, or bind `DEVICE_SLOT_LEASE` to `data.device_slot_lease` in the release shell and run `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`. Lends are never renewed (default 15m; owner max 30m, hard cap 2h). Never start a second `borrow` while the first is still running (Owner Cancel or closing the lend tab keeps the same link waiting); on `device_code_expired`, wait for the user to ask to reopen before starting one fresh `borrow`.

### Guardrails

- **Two links, two people.** `lend_link.web_url` and fallback `lend_link.direct_url` go ONLY to the phone owner in 1:1 chat; `screen ui` (`http://127.0.0.1:<port>/#boot=...`) is for the Caller ONLY on the same machine (on a remote executor, `127.0.0.1` is the executor host).
- **Bounded logs & remote ADB boundary.** The remote ADB bridge refuses unbounded `adb logcat` (use `adb logcat -d -t 200` or `timeout 15s adb logcat --pid="$PID"`), as well as `adb forward`, `adb reverse`, and DevTools (`service_not_allowed`, exit 6). Prefer `device-slot borrow exec --request <id> -- <cmd...>` (or `--lease <id>`) so `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` are never dropped across shells; never run `adb kill-server`, `adb connect`, `adb root`, or `adb -H`/`-P`.
- **A lost path ends in-flight ADB streams; retry them.** A held lease reconnects for up to 2 minutes across network changes (planned upgrades break nothing), but ADB streams in flight when a path drops end with EOF: re-run the command while the lease, sockets, and preview tab stay valid.
- **Screen coordinates.** `screen shot --json` returns both scaled frame pixels (`width`/`height`, matching `device-slot screen tap`) and effective physical device pixels (`device_width`/`device_height`, matching `adb shell input tap` / `uiautomator`).
- **Secrets, consent, and bearer links.** Keep `claim_url`, `web_url`, and any `#boot=` URL out of files, logs, `/tmp`, and shared channels; never write tickets or seeds to disk, pass `--yes` as consent, approve on the owner's behalf, or run `lend offer` on a human's Mac unless they asked.

### Headless Caller (`borrow --detach` / `borrow claim --detach`, no UI)

On a headless executor (or any run that needs no browser preview), run each step as its own short call (no `nohup`, no `&`, no output redirection):

1. Start a detached request (`device-slot --json borrow --detach --rights debug`, or add `--platform ios --kind physical|simulator` for iOS; then send `web_url`, `caller_fingerprint`, and `offer_expires_at` 1:1 so the phone owner clicks **Grant** on their Mac) or claim a Provider's `claim_url` on stdin (`printf '%s\n' "$CLAIM_URL" | device-slot --json borrow claim --detach`).
2. Poll `device-slot --json borrow wait --request <request_id> --timeout 2m` (`lease_pending` exit 5 is retryable; `borrow status --request <request_id>` checks without waiting).
3. Run commands without juggling env vars via `device-slot borrow exec --request <request_id> -- adb logcat -d -t 200` (or `adb install` / `adb shell` / `device-slot ios ...`), and drive the screen via `device-slot screen shot --socket "$DEVICE_SLOT_SCREEN_SOCKET" --lease "$DEVICE_SLOT_LEASE" --out shot.png` and `screen tap|swipe|key|text`.
4. End with `device-slot --json borrow release --request <request_id>` in any phase.

## Disclosed references (`references/`)

Load only the file matching your branch (via `device-slot skill show <topic>`):

- [`references/provider.md`](references/provider.md) (`device-slot skill show provider`) — **Provider setup & device lending**: `lend setup --broker`, macOS `Approver.app`, P2P/TURN & Clash TUN tuning, `lend accept`, `lend status --open`, `lend stop`, headless `lend offer`, and local-lease watch-along (`lend offer --lease`).
- [`references/local-slots.md`](references/local-slots.md) (`device-slot skill show local-slots`) — **Local Android & iOS slot leasing**: `ls`, `lease` (`--boot`) / `renew` / `release` / `--takeover`, `exec --scoped`, unified `ios` verbs, `devtools`, local `screen`, iOS exports, `doctor`, and `unpark`.
- [`references/troubleshooting.md`](references/troubleshooting.md) (`device-slot skill show troubleshooting`) — **Install, lifecycle events & upgrades**: binary-only `install.sh` / Homebrew install, post-error preflight, `borrow_ended`/`borrow_path` events, self-describing errors, and `version --check` / `upgrade`.
- [`references/commands.md`](references/commands.md) (`device-slot skill show commands`) — **Generated CLI contract**: full command & flag signatures, global flags, and exit/error code tables (`device-slot schema` offline equivalent).
