# device-slot

`device-slot` is a standalone Go CLI that does two jobs:

1. **Click-to-lend remote device sharing (`borrow`, `lend`, `ios`, `screen`)** connects a remote developer or coding agent to an Android phone, Android emulator, iOS simulator, or physical iPhone attached to a Mac. It runs with no background daemon, requires per-session owner approval on a local loopback page, encrypts traffic end to end over direct QUIC, TURN/UDP, or a routing-only WebSocket relay, and includes a live browser screen preview.
2. **Exclusive local device slot leasing (`ls`, `lease`, `exec`, `devtools`, `screen`)** coordinates local Android devices, Android emulators, iOS simulators, and physical iOS devices with `flock`, monotonic per-slot fences, generation-named takeover, scoped ADB sockets, loopback Chrome DevTools proxies, and local screen control.

At a terminal, `device-slot` prints readable text (or pass `--pretty`). Off a terminal (or with `--json`), every standard command prints one JSON envelope on stdout.

## Install

### One-line install (macOS, Linux, and Windows WSL2)

```sh
curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh
```

This downloads the latest release tarball, verifies `SHA256SUMS`, installs `device-slot` into `~/.local/bin`, and adds `~/.local/bin` to your shell `PATH` if needed.

At a terminal it then asks two questions:

- whether to install the agent skill (default yes);
- the URL of your team's relay broker, which it saves with `device-slot lend setup --broker` so that no command needs it again. Press Enter to skip. On macOS, saving it also installs `~/Applications/device-slot Approver.app`, which opens lend links.

It does not ask about a skill or broker that is already set up; rerunning it at a terminal updates an already-installed skill. Without a terminal, or with `--no-input`, it asks nothing, installs the binary only (skipping `~/.agents/skills` and `~/.claude/skills` unless `--install-skill` or `--skill-dir <dir>` is passed), and ends with the command that saves a broker.

On **Windows**, `device-slot` currently runs inside **WSL2** (there is no native Windows binary yet). Run the command above in your WSL terminal, or run it directly from PowerShell:

```powershell
wsl -- sh -c "curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh"
```

Pass installer flags via `sh -s --` (for example `--version v2.3.0`, `--dir /usr/local/bin`, `--install-skill`, `--skill-dir <dir>`, `--no-skill`, `--broker <url>`, `--no-input`, or `--no-modify-path`):

```sh
curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- --no-input --broker https://relay.example.com/slot
```

### Homebrew (macOS and Linux)

```sh
brew install loaful/tap/device-slot
```

### Prebuilt binaries

Download a release tarball for `darwin/arm64`, `darwin/amd64`, `linux/amd64`, or `linux/arm64` from [GitHub Releases](https://github.com/loaful/device-slot/releases) and verify it against `SHA256SUMS`.

### Build from source

Requires Go 1.27 or later:

```sh
make install   # installs to ~/.local/bin/device-slot
```

### Agent skill and upgrades

Install the embedded `SKILL.md` and reference guides for coding agents:

```sh
device-slot skill install
```

Check for or apply updates:

```sh
device-slot version --check
device-slot upgrade
```

`device-slot upgrade` runs `brew upgrade loaful/tap/device-slot` for Homebrew installs. For standalone binaries, it downloads the release tarball, verifies `SHA256SUMS`, checks the new binary's reported version, swaps it atomically, and rolls back if the post-swap check fails or is interrupted.

## Remote lending (click-to-lend)

A remote lend has two sides: the **Owner** (the Mac that owns the attached devices) and the **Caller** (a remote developer or coding agent). Nothing runs in the background on the Owner's Mac while idle.

### 1. Owner setup (macOS, once)

Run `lend setup` with your team's relay broker URL, unless the installer already saved it:

```sh
device-slot lend setup --broker https://relay.example.com/slot
```

`lend setup` does four things:

- Saves the trusted broker URL in `<stateDir>/lend/config.json`. Links pointing at any unlisted broker fail closed with zero DNS or network calls.
- Installs or repairs `~/Applications/device-slot Approver.app` bound to the CLI path and state root.
- Checks `adb` under the stripped macOS GUI `PATH` and records a non-standard `adb_path` if needed.
- Sets the default transport policy (`--transport auto|direct|relay`, default `auto`), local STUN URI (`--stun`, default `stun:stun.cloudflare.com:3478`, or `--no-stun`), and default keep-awake checkbox (`--keep-awake on` by default; pass `--keep-awake off` to opt out).

Use `--dry-run` to preview changes without writing files. On non-macOS hosts, `lend setup` still writes `lend/config.json` and reports `capability_unsupported` for the macOS applet step.

Optional setup flags:

- **Owner TURN/UDP server** (helps cross symmetric NATs without falling back to WebSocket relay):
  ```sh
  printf '%s' "$TURN_SHARED_SECRET" | device-slot lend setup \
    --turn-uri turn:turn.example.com:3478 --turn-secret-stdin
  ```
- **Remote iOS screen streaming (WebDriverAgent)** on macOS:
  ```sh
  # Build the unsigned WebDriverAgent runner for simulators and fetch sim-video
  device-slot lend setup --ios

  # Build simulator runner plus signed runner for physical iPhones
  device-slot lend setup --ios --apple-team-id <TEAMID>
  ```
  Pass `--wda-project <path>` to build from a local WebDriverAgent directory or `.tar.gz` archive with zero network fetch. See [docs/evidence/v100-ios-physical-runbook.md](docs/evidence/v100-ios-physical-runbook.md) for physical iPhone signing and trust steps.

### 2. Caller borrows a device

Save your team's relay broker URL once on the Caller's machine too (`device-slot lend setup --broker <url>`). Every command that needs a broker uses the saved one; pass `--broker <url>` to use another for one command, or to pick one when several are saved.

Start a borrow session in one command:

```sh
# Interactive preview UI + hold (opens the local browser preview immediately
# in a waiting state, prints lend_link on stderr, and switches to Live on Grant)
device-slot --json borrow --ui

# Headless task session (for SSH or cloud executors without a local browser)
device-slot --json borrow --ttl 15m --hold

# One-shot command (releases automatically when the command exits)
device-slot --json borrow --ttl 15m \
  -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'
```

Common borrow flags:

- `--platform all|android|ios` (default `all`) and `--kind any|physical|simulator` (default `any`) filter which devices the Owner can pick.
- `--rights info|view|interact|debug` (default `debug`) sets minimum privilege:
  - `info`: read-only device metadata (no screen stream).
  - `view`: watch-only screen preview.
  - `interact`: screen preview plus touch, key, and text input.
  - `debug`: `interact` plus scoped ADB on Android or `device-slot ios` commands on iOS.
- `--ttl` sets the requested lend duration (`10s` to `2h`, default `15m`; remote lends are never renewed).
- `--relay-max-fps` (default `20`, at most `60`) and `--relay-bit-rate` (default `1000000`, at most `2000000`) set the H.264 picture while the lease runs over the relay or TURN; a direct path keeps its own 60 fps. `--relay-max-fps 60 --relay-bit-rate 2000000` makes swiping smooth and costs the broker about 155 messages a second instead of 90 while something moves: on Cloudflare's free plan 3.6 instead of 6.2 hours a day. A link that does not carry it goes back to the default. `borrow claim` takes both flags too.
- `--no-open` with `--ui` prints the loopback preview URL instead of opening a browser.

`borrow` prints one JSON `lend_link` event on stderr with `web_url` (`https://<broker>/slot/open#v=2&...`, where invitation secrets stay in the URL fragment), `direct_url` (`device-slot://lend?v=2&...`), `caller_fingerprint`, and `offer_expires_at`. Send `web_url` and `caller_fingerprint` 1:1 to the device Owner, never in a shared channel.

After the Owner clicks **Lend** (Grant):

- **Android (`debug` or `info`).** Stdout prints `ADB_SERVER_SOCKET`, `ANDROID_SERIAL`, `DEVICE_SLOT_LEASE`, and `DEVICE_SLOT_SCREEN_SOCKET` (for `debug`, `interact`, or `view`). Pass `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` to `adb` in the same state root, and keep `adb logcat` bounded (`adb logcat -d -t 200` or `timeout 15s adb logcat ...`). `adb forward`, `adb reverse`, and DevTools are refused in click-to-lend mode.
- **iOS (`debug` or `info`).** Stdout prints `DEVICE_SLOT_IOS_SOCKET` (`0600` `ios.sock`, never a raw UDID), `DEVICE_SLOT_LEASE`, and `DEVICE_SLOT_SCREEN_SOCKET` when screen streaming is active. Run remote iOS operations with `device-slot ios`:
  ```sh
  device-slot ios info
  device-slot ios apps
  device-slot ios install ./MyApp.app
  device-slot ios launch com.example.app --console
  device-slot ios screenshot -o screen.png
  ```
- **Release.** Click **Return** in the preview UI, or run `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`.

### 3. Owner approves, monitors, and stops

1. Click the 1:1 `web_url` (or run `device-slot lend accept` in a terminal and paste the link on stdin).
2. On the local loopback approval page (`127.0.0.1`), compare `caller_fingerprint` against your 1:1 chat, pick a device from the live picker, check the requested rights and deadline, and click **Lend**.
   - Nothing is lent until you click **Lend**. Closing or reloading the approval tab never approves, denies, or revokes.
   - Shutdown iOS simulators can be selected directly; the host boots them on Grant and shuts them down after the lease ends.
   - Virtual devices (Android emulators and iOS simulators) are guarded by a host-wide exclusive mutex. Only one virtual lease can run at a time, and a remote virtual lease does not run alongside another remote lease (`resource_locked`).
   - When keep-awake is checked, the host runs `/usr/bin/caffeinate -i -t <sec> -w <pid>` for the lend duration only.
3. During an active lend, the local page shows the committed path (`direct_lan`, `direct_p2p`, `turn_udp`, or `relay`), live countdown, keep-awake state, and a **Stop** button that revokes access within 500 ms.
4. If you close the browser tab mid-lend, double-click `device-slot Approver.app` in Finder or run `device-slot lend status --open` to reopen it, or run `device-slot lend stop` from a terminal.

### Transport negotiation and link recovery

No ICE, STUN, TURN, or interface probing runs until after the Owner clicks Grant and the Caller sends Accept. In `--transport auto` mode (default), both sides attempt direct encrypted QUIC (`direct_lan` or `direct_p2p`) within `--direct-timeout` (default `5s`, range `1s` to `30s`) and fall back to owner-configured `turn_udp` or WebSocket `relay`.

If the active transport degrades or drops while the lease is still alive:

- The Caller and Host keep the lease, `screen.sock`, and the open browser preview alive, switching or reconnecting on a new link epoch and resuming video from a fresh keyframe.
- A lost path is retried for 2 minutes, so a lease survives either machine moving to another Wi-Fi, a hotspot, or a VPN. The side that moved notices within about a second and tells the other through the broker.
- A lease that runs on the relay moves to a direct path once one qualifies. ADB commands already running finish on the relay; new ones use the direct path.
- When the path is lost, in-flight ADB streams end with EOF and do not replay; re-run the `adb` command against the same socket.
- If either side runs Clash or Surge TUN with `198.18.0.0/15` Fake-IP, add `+.cloudflare.com` (for default STUN) and your broker or TURN domains to `fake-ip-filter` and `DIRECT` rules so STUN DNS is not rejected and relay traffic does not detour through a proxy node.

### Headless pre-authorization (`lend offer`)

On an executor host with no owner at the keyboard, `device-slot --json lend offer --platform android --kind simulator` reserves exactly one device, prints a single-use `claim_url` plus `stop_argv`, and exits while a detached worker waits for the claim. The recipient clicks the link on their Mac (or pipes it to `device-slot borrow claim --ui` on stdin). `lend status` shows `phase: offered|active`; `lend stop --lease <id> --fence <n>` revokes in either phase. On macOS over SSH, keep the session that ran `lend offer` open: once it closes, macOS blocks the worker's local-network traffic and a same-LAN lend falls back to relay.

## Local device slots

Use local slot commands when Android devices, Android emulators, iOS simulators, or physical iOS devices are attached directly to the machine you are working on.

### Quick workflows

```sh
# List Android and local iOS slots, live states, active leases, and fences (read-only)
device-slot ls

# Run a one-shot Android command behind a per-lease scoped ADB socket
device-slot exec --scoped --phone -- ./gradlew connectedDebugAndroidTest

# Run a one-shot command against a booted local iOS simulator
device-slot exec --platform ios --simulator -- \
  sh -c 'xcrun simctl --set "$SIMULATOR_DEVICE_SET" get_app_container "$SIMULATOR_UDID" com.example.app'

# Expose debuggable Android WebView or Chrome DevTools (CDP) on 127.0.0.1
device-slot devtools --phone --profile h5 --enrolled-pkg com.example.app --app com.example.app
```

### Multi-step leases and takeover

When multiple shell commands share one lease:

```sh
eval "$(device-slot lease --phone --ttl 30m --export-env)"
adb -s "$ANDROID_SERIAL" shell getprop ro.product.model
device-slot renew "$ANDROID_SERIAL" --lease "$DEVICE_SLOT_LEASE" --ttl 30m
device-slot release "$ANDROID_SERIAL" --lease "$DEVICE_SLOT_LEASE"
```

- Per-slot fences strictly increase across leases, releases, reaps, takeovers, and process restarts.
- `--takeover --slot <id> --replace-lease <id> --replace-fence <n>` replaces an incumbent lease only when the same principal owns it (`held_by_other` otherwise) and the named generation still matches (`superseded` otherwise).
- Releasing another owner's lease requires `--force --confirm <serial>` (`-y`/`--yes` never confirms), and is refused inside an agent session where any harness session variable (`CLAUDECODE`, `CODEX_THREAD_ID`, `PI_SESSION_ID`, `ANTIGRAVITY_AGENT`) is non-empty (`guard_refused`, exit `6`); `--dry-run` and a normal scoped release stay available there.

### Scoped ADB adapter (`exec --scoped`, `devtools`)

On Android, `exec --scoped` binds a per-lease `0600` AF_UNIX socket inside a `0500` directory (`ADB_SERVER_SOCKET=localfilesystem:<state>/leases/<lease>/adb.sock`) before the child starts:

- Exposes only the leased serial and enforces the `full` or `h5` service allowlist in both the adapter and host bridge (`service_not_allowed` with the exact service string).
- Serves `adb forward` strictly on caller loopback with zero host TCP listeners.
- Rewrites `adb reverse` to host-chosen `0600` AF_UNIX sockets and confirms teardown via `reverse:list-forward`. If cleanup cannot be confirmed, the slot parks as `cleanup_pending` until `device-slot unpark <slot>` verifies zero lingering reverse mappings.
- Synchronously closes all active streams and reverse relays at lease expiry or preemption, delivering zero bytes after revocation.
- `device-slot devtools` exposes WebView (`--app <pkg>` or `--pid <n>`) or Chrome (`--chrome`) CDP on caller `127.0.0.1` without creating any host `adb forward`, and closes when the lease ends.

### Local iOS discovery and environment exports

Local iOS discovery runs only read-only commands (`xcrun simctl --set <dir> list -j` and `xcrun devicectl list devices --json-output - --timeout 5`). Local slot commands never boot, install, launch, or erase iOS devices and never use CoreSimulator's `booted` selector.

Use `--platform ios` with `--simulator`, `--physical`, `--phone`, `--tablet`, `--slot <id>`, or `--device-set <dir>` (which pins discovery to simulators in `<dir>`; `DEVICE_SLOT_SIMULATOR_SET` sets the default simulator set without hiding Android or physical iOS slots).

| Target | Exported environment variables (`lease --export-env`, `exec`) |
| --- | --- |
| Android | `ANDROID_SERIAL`, `DEVICE_SLOT_LEASE` (plus `ADB_SERVER_SOCKET` with `exec --scoped`) |
| iOS simulator | `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE` |
| Physical iOS device | `IOS_DEVICE_ID`, `IOS_DEVICE_UDID` (when reported), `DEVICE_SLOT_LEASE` |

Native `--export-env` unsets inactive managed lease variables before exporting so switching platforms never leaves stale identifiers in the shell. Configured local-pool `"transport": "remote"` iOS slots fail closed with `capability_unsupported` (exit `5`); use click-to-lend (`borrow --platform ios`) for remote iOS.

## Screen streaming and input

`device-slot screen` streams Android H.264 video (backed by an embedded, SHA-256-pinned `scrcpy-server` v5.0.1 binary) or iOS video, and accepts typed touch, key, and text input over a per-lease `0600` AF_UNIX `screen.sock`.

The picture of an iOS simulator is H.264 made by `sim-video` of [facebook/idb](https://github.com/facebook/idb) (MIT), which `lend setup --ios` downloads on Apple silicon (pinned by its SHA-256; one on `PATH` is used otherwise). That of an iPhone, and of a simulator without `sim-video`, is encoded on the Mac from WebDriverAgent's pictures by a small helper that the same setup compiles with `swiftc`. Without an encoder the picture is WebDriverAgent's MJPEG, and the session says why in `fallback`. Touch and keys always go through WebDriverAgent.

```sh
# Terminal 1: start a local Android screen session
device-slot --json screen serve --phone

# Terminal 2: open the loopback browser preview, or drive the screen from the CLI
device-slot screen ui --serial <serial>
device-slot screen tap 540 1200 --serial <serial>
device-slot screen swipe 540 1800 540 600 --ms 300 --serial <serial>
device-slot screen key BACK --serial <serial>
device-slot screen text "hello" --serial <serial>
device-slot screen shot -o screen.png --serial <serial>
device-slot screen watch --frames 60 -o capture.dsscreen --serial <serial>
```

The same `screen ui`, `tap`, `swipe`, `key`, `text`, `shot`, and `watch` subcommands also work against a remote `borrow --hold` session via `DEVICE_SLOT_SCREEN_SOCKET` (or `--socket`). `screen shot` decodes MJPEG to PNG in pure Go and uses `ffmpeg` on `PATH` for H.264-to-PNG conversion (`--format h264` or `--format jpeg` works without `ffmpeg`).

Protocol details and Apache-2.0 notices for the embedded `scrcpy-server` binary live in [docs/screen.md](docs/screen.md) and [docs/screen-wire.md](docs/screen-wire.md).

## Relay broker

Click-to-lend uses an outbound-only, routing-only WebSocket relay broker. Both Owner and Caller dial out to the broker, which pairs `/v1/lend` rendezvous channels, serves the `/v1/room` lease rooms, and forwards opaque ciphertext only. A lease dials its room only when no direct path works, and leaves it again when one does. The broker holds no lease-minting keys and disables WebSocket compression.

You can run the broker in two ways:

- **Self-hosted Go binary.** Run behind a reverse proxy with response buffering off:
  ```sh
  device-slot broker serve --listen 127.0.0.1:8080 --path-prefix /slot
  ```
- **Cloudflare Workers and Durable Objects.** Deploy with Wrangler using [deploy/cf-broker/README.md](deploy/cf-broker/README.md).

Inspect active rendezvous and data channels on a running broker:

```sh
device-slot broker status
```

## Commands

Run `device-slot` with no arguments for root help, `device-slot <command> --help` for flags, or `device-slot schema [target|errors]` for offline machine-readable specs.

| Command | Purpose |
| --- | --- |
| `ls` (`status`) | List local Android and iOS slots, live states, active leases, and fences (read-only). |
| `lease` | Acquire an idle local slot, re-enter your lease, or `--takeover` a named generation. |
| `renew` | Extend TTL on an active local lease without advancing its fence. |
| `release` | Release an active local lease while keeping its persisted fence intact. |
| `unpark` | Verify zero lingering `adb reverse` mappings on a parked Android slot and clear `cleanup_pending`. |
| `exec` | Acquire a one-shot local lease, run a command with isolated lease env, and release on exit. |
| `devtools` | Expose Android WebView or Chrome DevTools (CDP) on caller loopback under an exclusive lease. |
| `screen` | `serve`, `ui`, `tap`, `swipe`, `key`, `text`, `shot`, and `watch` over `screen.sock`. |
| `ios` | Remote iOS verbs (`info`, `apps`, `install`, `uninstall`, `launch`, `terminate`, `logs`, `screenshot`, `pull`, `push`) over `ios.sock`. |
| `borrow` | Click-to-lend Caller verbs (`run`, `release`) for remote Android and iOS devices. |
| `lend` | Click-to-lend Owner verbs (`setup`, `accept`, `offer`, `status`, `stop`). |
| `broker` | Run the routing-only WebSocket relay (`serve`) or inspect active channels (`status`). |
| `doctor` | Read-only check of `adb`, `xcrun`, config, leases, fences, and stale socket directories. |
| `schema` | Print offline JSON schema for commands, flags, input kinds, and exit/error codes. |
| `skill` | Print (`show [topic]`) or atomically install (`install`) the embedded `SKILL.md` guides. |
| `version` | Print build version (`--check` also queries the latest GitHub Release). |
| `upgrade` | Upgrade via Homebrew or a `SHA256SUMS`-verified atomic binary replacement. |

## Output and exit codes

Off a terminal (or with `--json`), standard commands write one JSON envelope `{ok, v: 1, data|error, meta, warnings}` to stdout and keep stderr empty. At a terminal (or with `--pretty` or `lease --export-env`), human or shell text goes to stdout and diagnostics go to stderr.

`exec` is a passthrough command. Once the child starts, it streams child stdout and stderr verbatim and returns the child exit status even when `--json` is set. `--dry-run` previews and pre-launch errors still use the standard envelope or text diagnostics.

| Exit | Class | Meaning |
| --- | --- | --- |
| `0` | ok | Success, `--dry-run` preview, or idempotent no-op |
| `1` | runtime | Runtime or upstream failure (`adb_unavailable`, `broker_unreachable`, `internal`) |
| `2` | usage | Usage, config, or validation error, or missing `--confirm` |
| `3` | auth | Approval, binding, or ticket verification failure |
| `4` | not found | Slot, lease, target, or schema topic does not exist |
| `5` | conflict | Busy, offline, held by another owner, `resource_locked`, `cleanup_pending`, `superseded`, or `capability_unsupported` |
| `6` | guard | Agent-session guard (a harness session variable is set) or security policy refusal (`service_not_allowed`, `share_disabled`) |
| `130` / `143` | signal | Interrupted by SIGINT or terminated by SIGTERM after cleanup |

Run `device-slot schema errors` for the complete list of error codes and retryable flags.

## Migrating from pre-v1.0.0 `adb-slot`

`device-slot` v1.0.0 drops `adb-slot` compatibility mode and no longer reads `ADB_SLOT_*` environment variables, `~/.adb-slot`, or `${XDG_CONFIG_HOME:-~/.config}/adb-slot`. Local Android leases export `DEVICE_SLOT_LEASE` instead of `ADB_SLOT_LEASE`, and state defaults to `~/.device-slot` (or `DEVICE_SLOT_STATE_DIR`).

Before removing old `adb-slot` files or aliases, stop older writers, let active leases drain, and check whether `~/.device-slot` symlinks to `~/.adb-slot`. Keep your canonical state directory and its `fences/` directory intact (either by pointing `DEVICE_SLOT_STATE_DIR` at it, or by removing the symlink and moving the directory to `~/.device-slot`) before deleting obsolete `adb-slot` paths.

## Development

```sh
make build
make check   # before every merge, under 5 minutes
make gate    # the full suite, about 40 minutes
make dist
```

`make check` runs `gofmt`, `go vet`, the race tests under `-short`, and the black-box CLI contract gate. `make gate` runs all of `go test -race -count=1 ./...` and times the leases again without the race detector. GitHub Actions runs `make check` on every pull request, and `make gate` every night and on each release candidate (`vX.Y.Z-rc.N`). A release publishes the files of its last candidate unchanged. Both targets require Go 1.27+, Bash 4.2+ (the Makefile auto-detects Homebrew Bash ahead of macOS `/bin/bash` 3.2, or pass `BASH=/path/to/bash`), `perl`, `python3`, and a real `adb` binary on `PATH` or standard Android SDK paths.

Automated tests are hermetic. They use ephemeral loopback fake servers, fake `adb`/`xcrun` shims, and temporary state directories, and never touch `~/.device-slot`, TCP port 5037, the default CoreSimulator device set, or a paired iPhone. For manual macOS GUI acceptance on a logged-in Mac, run `scripts/macos-lend-acceptance.sh` (results go to `docs/evidence/macos-lend-acceptance.md`).
