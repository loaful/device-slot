# Generated CLI Reference

Run `device-slot` with no arguments for root help (text on a TTY or `--pretty`; full `schema` JSON off a TTY or `--json`, exit 0). Use `device-slot <group> --help` or `device-slot schema <target>` for progressive inspection.

## Commands

<!-- BEGIN GENERATED: commands -->
- `device-slot ls [--platform <platform>] [--device-set <path>] [--fields <fields>] [--limit <n>]` — list Android and iOS device slots, live states, active leases, and persisted fences (read-only)
  - `--platform`: filter slots by platform: android or ios
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--fields`: comma-separated item fields to include in JSON output
  - `--limit`: maximum number of slot items to return
- `device-slot lease [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--boot] [--profile <profile>] [--owner <id>] [--bind-pid <n>] [--ttl <duration>] [--wait <duration>] [--export-env] [--takeover] [--replace-lease <id>] [--replace-fence <n>] [--dry-run]` — acquire an idle Android or iOS slot, idempotently re-enter your lease, or take over a named generation (mutating, --dry-run)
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
  - `--boot`: opt-in: boot a shutdown iOS simulator on acquire and shut it down on release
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
- `device-slot renew [serial] [--owner <id>] [--lease <id>] [--fence <n>] [--ttl <duration>] [--dry-run]` — extend TTL on an active lease without advancing its fence generation (mutating, --dry-run)
  - `<serial>` (id): optional slot id/serial; defaults to the caller's active lease
  - `--owner`: explicit lease owner identifier
  - `--lease`: require active lease_id to match before renewing
  - `--fence`: require active fence generation to match before renewing
  - `--ttl`: new lease time-to-live (1s..4h)
  - `--dry-run`: preview renewal without mutating state
- `device-slot release [serial] [--owner <id>] [--device-set <path>] [--lease <id>] [--fence <n>] [--force] [--confirm <id>] [--dry-run]` — release an active lease while keeping the persisted per-slot fence intact (mutating, --dry-run, needs --confirm)
  - `<serial>` (id): optional slot id/serial; required with --force (unless --dry-run)
  - `--owner`: explicit lease owner identifier
  - `--device-set`: CoreSimulator device set directory for verifying an unleased simulator serial
  - `--lease`: scope release to this lease_id (stale generations are ignored)
  - `--fence`: scope release to this fence generation (stale generations are ignored)
  - `--force`: release another owner's lease (requires --confirm <serial> unless --dry-run; refused inside an agent session unless --dry-run)
  - `--confirm`: must repeat <serial> to authorize --force (-y/--yes never counts)
  - `--dry-run`: preview release without mutating state
- `device-slot doctor [--device-set <path>]` — inspect local adb and xcrun discovery, config validity, active leases, fences, and stale socket directories (read-only)
  - `--device-set`: CoreSimulator device set directory to inspect
- `device-slot unpark <slot> [--device-set <path>] [--dry-run]` — verify cleanup on a parked Android or iOS slot and clear cleanup_pending (mutating, --dry-run)
  - `<slot>` (id): parked Android serial or iOS UDID/identifier to verify and unpark
  - `--device-set`: CoreSimulator device set directory for verifying a parked iOS simulator
  - `--dry-run`: verify cleanup and preview unpark without mutating state
- `device-slot exec [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--boot] [--profile <profile>] [--scoped] [--enrolled-pkg <packages>] [--chrome-devtools] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--dry-run] -- <cmd...>` — acquire a dedicated one-shot lease, run a command with lease env injected into that child only, and release on exit (mutating, --dry-run)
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
  - `--boot`: opt-in: boot a shutdown iOS simulator on acquire and shut it down on exit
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
- `device-slot screen serve [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--rights <name>] [--max-size <n>] [--max-fps <n>] [--bit-rate <n>] [--ui] [--no-open] [--detach] [--dry-run]` — lease a local Android or iOS slot, run pinned scrcpy-server (Android) or verified WDA (iOS), and serve screen.sock (mutating, --dry-run)
  - `--platform`: select a slot platform: android or ios
  - `--phone`: select a phone role slot
  - `--fold`: select an Android foldable/resizable role slot
  - `--tablet`: select a tablet role slot (e.g. iPad simulator)
  - `--emulator`: select an Android emulator slot
  - `--simulator`: select an iOS simulator slot
  - `--physical`: select a physical device slot (Android USB or iOS)
  - `--serial`: explicit slot serial, simulator UDID, or devicectl identifier
  - `--slot`: alias for --serial
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--owner`: lease owner identifier
  - `--ttl`: lease TTL (1s..4h)
  - `--wait`: bounded wait for a free slot
  - `--rights`: rights: view, interact, or debug
  - `--max-size`: H.264 max video dimension (<= 1920)
  - `--max-fps`: H.264 max video FPS (<= 60)
  - `--bit-rate`: H.264 video bit rate bps (<= 8000000)
  - `--ui`: also serve the loopback screen WebUI for this lease and open it in the default browser
  - `--no-open`: with --ui: put the single-use screen_ui_url in the output instead of opening a browser
  - `--detach`: exit 0 once a detached worker holds the lease and serves screen.sock (and the WebUI with --ui)
  - `--dry-run`: preview slot, codec, and readiness without mutating
- `device-slot screen tap <x> <y> [--hold-ms <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject a touch tap at (x, y) over screen.sock (mutating, --dry-run)
  - `<x>` (id): X pixel coordinate
  - `<y>` (id): Y pixel coordinate
  - `--hold-ms`: down-to-up dwell ms
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen swipe <x1> <y1> <x2> <y2> [--ms <n>] [--steps <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject a touch swipe from (x1, y1) to (x2, y2) over screen.sock (mutating, --dry-run)
  - `<x1>` (id): start X
  - `<y1>` (id): start Y
  - `<x2>` (id): end X
  - `<y2>` (id): end Y
  - `--ms`: swipe duration ms
  - `--steps`: move steps
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen key <code> [--meta <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject an Android keycode down+up over screen.sock (mutating, --dry-run)
  - `<code>` (id): Android keycode integer or name (e.g. BACK, HOME, ENTER)
  - `--meta`: Android KeyEvent metastate
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen text <text> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject UTF-8 text (1..300 bytes) over screen.sock (mutating, --dry-run)
  - `<text>` (single_line): UTF-8 text to inject
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen shot [--out <path>] [--format <name>] [--fresh] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — capture the current screen frame as PNG (pure-Go for MJPEG, ffmpeg for H.264), raw JPEG, or raw H.264 (mutating, --dry-run)
  - `-o`, `--out`: output file path (required)
  - `--format`: output format: png (pure-Go for MJPEG, ffmpeg for H.264), jpeg (MJPEG), or h264 (H.264)
  - `--fresh`: force a fresh encoder epoch or next MJPEG frame first
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen watch [--out <path>] [--format <name>] [--frames <n>] [--duration <duration>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — stream device-slot-screen/2 framed records (or raw H.264) to stdout or a file (read-only, --dry-run)
  - `-o`, `--out`: output file path (omit for stdout)
  - `--format`: stream format: wire or h264
  - `--frames`: stop after N video frames (0 = unbounded)
  - `--duration`: optional max duration
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen ui [--no-open] [--owner <id>] [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--device-set <path>] [--ttl <duration>] [--wait <duration>] [--rights <name>] [--max-size <n>] [--max-fps <n>] [--bit-rate <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — open an embedded loopback WebUI to watch and control a local Android or iOS device in one command or attach to an existing screen.sock (mutating, --dry-run)
  - `--no-open`: print the single-use launch URL instead of opening the default browser
  - `--owner`: lease owner identifier for one-command local launch or attach-mode release authorization
  - `--platform`: one-command local launch: select slot platform (android or ios)
  - `--phone`: one-command local launch: select phone role slot
  - `--fold`: one-command local launch: select Android fold role slot
  - `--tablet`: one-command local launch: select tablet role slot (e.g. iPad simulator)
  - `--emulator`: one-command local launch: select Android emulator slot
  - `--simulator`: one-command local launch: select iOS simulator slot
  - `--physical`: one-command local launch: select physical device slot (Android USB or iOS)
  - `--device-set`: one-command local launch: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--ttl`: one-command local launch: lease TTL (1s..4h)
  - `--wait`: one-command local launch: bounded wait for a free slot
  - `--rights`: one-command local launch: rights (view, interact, or debug)
  - `--max-size`: one-command local launch: H.264 max video dimension (<= 1920)
  - `--max-fps`: one-command local launch: H.264 max video FPS (<= 60)
  - `--bit-rate`: one-command local launch: H.264 video bit rate bps (<= 8000000)
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot ios info [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — read zero-secret device info over ios.sock or a locally leased iOS target (read-only, --dry-run)
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios apps [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — list installed applications on the borrowed or locally leased iOS target (read-only, --dry-run)
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios install <path> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — install a .app directory, .tar/.tar.gz, or .ipa archive on the borrowed or locally leased iOS target (mutating, --dry-run)
  - `<path>` (path): local path to a .app directory, .tar/.tar.gz, or .ipa archive
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios uninstall <bundle-id> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — uninstall an application bundle on the borrowed or locally leased iOS target (mutating, --dry-run)
  - `<bundle-id>` (id): reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios launch <bundle-id> [--terminate-existing] [--console] [--env <single_line>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run] -- <cmd...>` — launch an installed iOS application with optional args, env, and --console streaming (mutating, --dry-run)
  - `<bundle-id>` (id): reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)
  - `--terminate-existing`: terminate any existing running copy before launching
  - `--console`: stream launched app stdout/stderr until exit or interrupt
  - `--env`: comma-separated KEY=VALUE child env pairs (DYLD_* denied)
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios terminate <bundle-id> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — terminate a running iOS application on the borrowed or locally leased target (mutating, --dry-run)
  - `<bundle-id>` (id): reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios logs <bundle-id> [--duration <duration>] [--max-bytes <n>] [--out <path>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — stream bounded NDJSON logs for a simulator application over ios.sock or a local lease (read-only, --dry-run)
  - `<bundle-id>` (id): reverse-DNS bundle identifier to filter simulator logs
  - `--duration`: max log stream duration (1s..60s)
  - `--max-bytes`: max bytes to stream
  - `-o`, `--out`: write NDJSON log stream to file instead of stdout
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios screenshot [--out <path>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — capture a PNG screenshot from the borrowed or locally leased iOS target (read-only, --dry-run)
  - `-o`, `--out`: output PNG file path (omit to return base64 PNG in JSON)
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios pull <bundle-id> <remote-path> <local-path> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — download a file from an iOS app's data container over ios.sock or a local lease (read-only, --dry-run)
  - `<bundle-id>` (id): reverse-DNS bundle identifier
  - `<remote-path>` (path): clean relative path inside the app's data container
  - `<local-path>` (path): local destination file path
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot ios push <bundle-id> <local-path> <remote-path> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--owner <id>] [--dry-run]` — upload a local file into an iOS app's data container over ios.sock or a local lease (mutating, --dry-run)
  - `<bundle-id>` (id): reverse-DNS bundle identifier
  - `<local-path>` (path): local source file path
  - `<remote-path>` (path): clean relative path inside the app's data container
  - `--socket`: explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)
  - `--serial`: target a locally leased iOS simulator UDID or physical device identifier
  - `--slot`: alias for --serial
  - `--lease`: require active local lease_id to match (or DEVICE_SLOT_LEASE)
  - `--owner`: explicit local lease owner identifier (or DEVICE_SLOT_OWNER)
  - `--dry-run`: validate arguments and target without I/O
- `device-slot broker serve [--listen <addr>] [--path-prefix <path>] [--broker-id <id>] [--dry-run]` — run the routing-only WebSocket relay broker on a single HTTP path prefix (zero lease authority) (read-only, --dry-run)
  - `--listen`: TCP listen address (e.g. 127.0.0.1:8080)
  - `--path-prefix`: URL path prefix served behind a reverse proxy (e.g. /slot)
  - `--broker-id`: optional broker instance identifier
  - `--dry-run`: preview listen address and path prefix without binding a socket
- `device-slot broker status [--broker <url>]` — inspect active data and lend channels on a broker (read-only)
  - `--broker`: broker base URL (default: the only saved one)
- `device-slot lend setup [--broker <single_line>] [--remove-broker <single_line>] [--adb-path <path>] [--clear-adb-path] [--max-ttl <duration>] [--transport <name>] [--stun <single_line>] [--no-stun] [--turn-uri <single_line>] [--turn-secret-stdin] [--clear-turn] [--keep-awake <name>] [--ios] [--apple-team-id <id>] [--wda-bundle-id <single_line>] [--wda-project <path>] [--sim-wda-port <n>] [--sim-mjpeg-port <n>] [--uninstall] [--dry-run]` — configure trusted click-to-lend brokers, adb path, keep-awake default, and macOS URL-handler applet (mutating, --dry-run)
  - `--broker`: add and trust an exact broker URL (https/wss; loopback http/ws for tests)
  - `--remove-broker`: remove a previously configured broker URL
  - `--adb-path`: record an explicit absolute path to the adb binary for lend discovery
  - `--clear-adb-path`: clear a previously recorded adb_path
  - `--max-ttl`: maximum duration this host will grant per lend (default 30m, hard cap 2h)
  - `--transport`: default owner transport policy persisted in lend/config.json: auto (default), direct, or relay
  - `--stun`: local STUN server URI (stun:host[:port]) persisted in lend/config.json and enabling STUN; never accepted from peer
  - `--no-stun`: disable STUN gathering on this host (persisted in lend/config.json; cannot be combined with --stun)
  - `--turn-uri`: owner-only TURN/UDP server URI (turn:host[:port]) persisted in lend/config.json (UDP only; requires --turn-secret-stdin unless a secret is already saved; never echoed or sent to peer)
  - `--turn-secret-stdin`: read owner-scoped TURN REST shared secret on stdin (never argv) for local short-lived HMAC-SHA1 credential derivation
  - `--clear-turn`: clear configured TURN URI and shared secret from lend/config.json
  - `--keep-awake`: default keep-awake checkbox state on the macOS lend page: on (default) or off
  - `--ios`: macOS: prepare iOS screens and input: WebDriverAgent (fetch pinned archive or use --wda-project, build simulator runner, and build signed physical runner when --apple-team-id is set) and, on Apple silicon, sim-video for H.264 of simulators (fetch pinned archive; not with --wda-project)
  - `--apple-team-id`: 10-character [A-Z0-9] Apple Team ID for automatic signing of the physical iPhone WDA runner (requires --ios)
  - `--wda-bundle-id`: reverse-DNS bundle identifier for WDA (default: com.loaful.device-slot.wda.<lower-team>; requires --ios)
  - `--wda-project`: local WebDriverAgent directory or .tar.gz archive override (zero network fetch; requires --ios)
  - `--sim-wda-port`: fixed per-host loopback port for simulator WDA HTTP (default 8100; requires --ios)
  - `--sim-mjpeg-port`: fixed per-host loopback port for simulator WDA MJPEG (default 9100; requires --ios)
  - `--uninstall`: macOS: unregister and remove ~/Applications/device-slot Approver.app without modifying lend/config.json
  - `--dry-run`: validate and preview config, applet install/uninstall, iOS WDA plan, and adb health without writing, fetching, or building
- `device-slot lend accept [--gui]` — accept a click-to-lend invitation link on stdin and serve one ephemeral phone lend (mutating)
  - `--gui`: macOS only: open the ephemeral loopback lend page in the default browser instead of prompting on a TTY (used by the URL-handler applet)
- `device-slot lend offer [--broker <single_line>] [--device <id>] [--lease <id>] [--owner <name>] [--platform <name>] [--kind <name>] [--rights <name>] [--no-screen] [--ttl <duration>] [--claim-ttl <duration>] [--transport <name>] [--stun <single_line>] [--no-stun] [--dry-run]` — pre-authorize one device for one claimer: print a single-use claim_url and exit while a detached worker waits for the claim (mutating, --dry-run)
  - `--broker`: relay broker URL (default: the only saved one); must be one of `lend setup --broker` when any are saved
  - `--device`: exact device serial, or the redacted iOS id a --dry-run printed
  - `--lease`: attach a screen-only remote watch-along (--rights view|interact) to an active local lease you own
  - `--owner`: principal owner matching --lease (defaults to current session owner)
  - `--platform`: android or ios (default: any)
  - `--kind`: any (default), physical, or simulator (Android emulators and iOS simulators)
  - `--rights`: view, interact (default), debug, or info (info requires --no-screen)
  - `--no-screen`: offer no screen; only with --rights info
  - `--ttl`: lease duration once claimed (default 15m, at most the owner max-ttl, hard cap 2h)
  - `--claim-ttl`: how long the link stays claimable (default 5m, 10s..10m)
  - `--transport`: narrow the owner transport policy for this offer: auto, direct, or relay
  - `--stun`: local STUN server URI (stun:host[:port]) for this offer's direct path
  - `--no-stun`: disable STUN for this offer (cannot be combined with --stun)
  - `--dry-run`: preview the device and terms without reserving, spawning, dialing, or minting a link
- `device-slot lend status [--open] [--gui]` — list active click-to-lend leases from pool lease files and recent ended lends, or reopen live lend pages on macOS (read-only)
  - `--open`: macOS: ask each live lend over its LeaseControlSocket for a fresh lend page URL and open it
  - `--gui`: macOS (with --open): show a native dialog if nothing is currently lent (used by the Finder applet)
- `device-slot lend stop [slot] [--slot <id>] [--lease <id>] [--fence <n>] [--dry-run]` — stop a live click-to-lend worker via its generation-bound control socket (mutating, --dry-run)
  - `<slot>` (id): device serial of the live lend to stop (optional when only one lend is active)
  - `--slot`: device serial of the live lend to stop
  - `--lease`: require exact matching lease id
  - `--fence`: require exact matching generation fence
  - `--dry-run`: resolve and preview the live lend generation that would be stopped without revoking
- `device-slot borrow run [--broker <single_line>] [--open-origin <single_line>] [--platform <name>] [--kind <name>] [--rights <name>] [--ttl <duration>] [--offer-ttl <duration>] [--transport <name>] [--direct-timeout <duration>] [--stun <single_line>] [--no-stun] [--relay-max-fps <n>] [--relay-bit-rate <n>] [--hold] [--ui] [--no-open] [--detach] [--dry-run] -- <cmd...>` — emit a single-use click-to-lend link, wait for owner consent, and run one command or hold a scoped remote device session (mutating, --dry-run)
  - `--broker`: relay broker URL (https/wss; loopback http/ws for tests; default: the only saved one); used for this borrow and not saved
  - `--open-origin`: origin for the clickable /open# web link (default: broker origin; or DEVICE_SLOT_OPEN_ORIGIN)
  - `--platform`: filter remote devices by platform: all (default), android, or ios
  - `--kind`: filter remote devices by kind class: any (default), physical, or simulator (matches Android emulators and iOS simulators)
  - `--rights`: explicit lend rights to request: info, view, interact, or debug (default)
  - `--ttl`: requested lend duration (10s..2h, default 15m; never renewed)
  - `--offer-ttl`: how long the invitation waits for owner consent (10s..10m, default 10m)
  - `--transport`: data-plane path mode after owner Accept: auto (default, ICE/QUIC direct with relay fallback), direct (fail closed if direct unreachable), or relay (never constructs ICE)
  - `--direct-timeout`: budget for post-Accept ICE/QUIC direct setup before auto fallback or direct failure (1s..30s, default 5s)
  - `--stun`: local STUN server URI (stun:host[:port]) for bounded post-Accept srflx gathering; never sent to or accepted from peer
  - `--no-stun`: disable STUN gathering and use host candidates only (cannot be combined with --stun)
  - `--relay-max-fps`: H.264 max video FPS while the lease runs over the relay or TURN (<= 60, default 20); more is smoother and costs the broker more messages; a direct path keeps its own 60
  - `--relay-bit-rate`: H.264 video bit rate bps while the lease runs over the relay or TURN (<= 2000000, default 1000000); a direct path keeps its own 8000000
  - `--hold`: task mode: print lease endpoints (ADB_SERVER_SOCKET and/or DEVICE_SLOT_SCREEN_SOCKET, ANDROID_SERIAL, DEVICE_SLOT_LEASE) after Grant and hold until borrow release, Ctrl-C, deadline, or owner stop
  - `--ui`: open the loopback screen WebUI immediately (waiting for provider grant, then streaming live) and hold the session; implies --hold
  - `--no-open`: with --ui: include single-use screen_ui_url in lend_link / output instead of opening the default browser
  - `--detach`: print web_url and a request_id, then exit 0 while a detached worker waits for consent and holds the session (implies --hold; follow with borrow wait|status|release --request)
  - `--dry-run`: validate flags, broker URL, open origin, and command without contacting the broker or creating files
- `device-slot borrow claim [--gui] [--ui] [--no-open] [--hold] [--detach] [--transport <name>] [--direct-timeout <duration>] [--stun <single_line>] [--no-stun] [--relay-max-fps <n>] [--relay-bit-rate <n>] [--dry-run] -- <cmd...>` — claim a device a Provider pre-authorized with `lend offer`: read its claim link on stdin and run one command or hold the session (mutating, --dry-run)
  - `--gui`: applet path (the /open claim button): no terminal; open the screen WebUI and report a pre-network failure in a native dialog
  - `--ui`: open the loopback screen WebUI (connecting, then live) and hold the session; implies --hold
  - `--no-open`: with --ui: print the single-use screen_ui_url instead of opening the default browser
  - `--hold`: task mode: print lease endpoints after Grant and hold until borrow release, Ctrl-C, deadline, or owner stop
  - `--detach`: exit 0 with a request_id once a detached worker claimed the offer; follow with borrow wait|status|release --request (implies --hold)
  - `--transport`: data-plane path mode: auto, direct, or relay (default: this Mac's lend setup transport, auto when unset)
  - `--direct-timeout`: budget for direct ICE/QUIC setup before auto fallback or direct failure (1s..30s, default 5s)
  - `--stun`: local STUN server URI (stun:host[:port]) for bounded srflx gathering; never sent to or accepted from peer
  - `--no-stun`: disable STUN gathering and use host candidates only (cannot be combined with --stun)
  - `--relay-max-fps`: H.264 max video FPS while the lease runs over the relay or TURN (<= 60, default 20); more is smoother and costs the broker more messages; a direct path keeps its own 60
  - `--relay-bit-rate`: H.264 video bit rate bps while the lease runs over the relay or TURN (<= 2000000, default 1000000); a direct path keeps its own 8000000
  - `--dry-run`: read and check the link (grammar, clock, trusted broker) and print its terms without contacting the broker
- `device-slot borrow exec [--request <id>] [--lease <id>] [--dry-run] -- <cmd...>` — run one command with an active remote borrow's env injected without releasing the borrow (mutating, --dry-run)
  - `--request`: request id printed by borrow --detach or borrow claim --detach (br-...)
  - `--lease`: exact lease id of an active borrow --hold or borrow --ui session (or DEVICE_SLOT_LEASE)
  - `--dry-run`: resolve live borrow endpoints and command without running the command
- `device-slot borrow wait [--request <id>] [--timeout <duration>]` — wait for a `borrow --detach` request to go live and print its endpoints (read-only)
  - `--request`: request id printed by borrow --detach (br-...)
  - `--timeout`: how long to wait for live (0..10m, default 5m); never cancels the request
- `device-slot borrow status [--request <id>]` — show the phase of a `borrow --detach` request: pending, connecting, live, or ended with its outcome (read-only)
  - `--request`: request id printed by borrow --detach (br-...)
- `device-slot borrow release [--lease <id>] [--request <id>] [--dry-run]` — release an active `borrow --hold` task session by explicit lease id, or a `borrow --detach` request in any phase (mutating, --dry-run)
  - `--lease`: exact lease id of the active borrow --hold session (or DEVICE_SLOT_LEASE; never attaches to latest)
  - `--request`: request id printed by borrow --detach: releases it while pending, connecting, or live
  - `--dry-run`: check whether the named borrow --hold control socket exists without releasing
- `device-slot version [--check]` — print the build version; --check also looks up the latest release (read-only)
  - `--check`: also look up the latest published release and how this install upgrades (network)
- `device-slot upgrade [--check] [--dry-run]` — upgrade to the latest release: via brew for a Homebrew install, else a checksum-verified atomic replace (mutating, --dry-run)
  - `--check`: only report the latest release and the upgrade plan; change nothing
  - `--dry-run`: print the upgrade plan (brew command or download, checksum, and target path); change nothing
- `device-slot schema [target]` — describe every command, flag, input kind, and exit code as JSON (read-only)
  - `<target>` (name): a command id such as skill.install, a group name, or errors
- `device-slot skill show [topic]` — print the embedded SKILL.md (or a named references/<topic>.md doc) (read-only)
  - `<topic>` (single_line): optional reference topic: provider, local-slots, troubleshooting, or commands
- `device-slot skill install [--dir <path>] [--dry-run]` — write SKILL.md and references/ to <dir>/device-slot, skills-switch's catalog, or ~/.agents/skills/device-slot (mutating, --dry-run)
  - `--dir`: skills directory: write only <dir>/device-slot/SKILL.md and references/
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
| 6 | guard | agent-session guard or security policy refusal |
| 130 | interrupted | interrupted by SIGINT after cleanup |
| 143 | terminated | terminated by SIGTERM after cleanup |

| code | exit | retryable | meaning |
|---|---|---|---|
| `adb_unavailable` | 1 | true | adb binary is missing, not executable, timed out, or exited non-zero |
| `broker_rate_limited` | 1 | true | the relay broker is at capacity or rate-limiting connections; retry after bounded backoff |
| `broker_unreachable` | 1 | true | remote broker could not be reached |
| `dependency_missing` | 1 | false | a required local helper binary (such as ffmpeg) is missing from PATH; check hint for fallback |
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
| `device_prompt_required` | 5 | false | an on-device confirmation prompt or OEM security setting blocked the operation (for example INSTALL_FAILED_USER_RESTRICTED) |
| `fence_mismatch` | 5 | false | the presented lease id or fence does not match the active generation |
| `held_by_other` | 5 | false | the slot is leased by another owner or principal; nothing was changed |
| `lease_expired` | 5 | false | the lease expired before the operation completed |
| `lease_pending` | 5 | true | the borrow request is not live yet (waiting for owner consent or connecting); call borrow wait --request again |
| `lend_route_occupied` | 5 | true | another connection is already handling this lend invitation route; cancel the other approval window and retry while unexpired |
| `no_free_slot` | 5 | true | all online matching slots are currently leased; retry or pass --wait |
| `preempted` | 5 | false | the lease was preempted by the host owner |
| `resource_locked` | 5 | true | another device-slot process holds the pool lock; retry after details.retry_after_ms |
| `reverse_unsupported` | 5 | false | reverse port forwarding is not supported on this platform or trust mode |
| `screen_budget_exhausted` | 5 | false | the screen session reached its channel byte or message budget ceiling and ended; the lease remains active |
| `slot_offline` | 5 | false | no matching slot is online; hint lists how to bring one online |
| `superseded` | 5 | false | a concurrent or prior transition already replaced the expected lease generation |
| `capability_not_trusted` | 6 | false | requested capability is disallowed under the executor's trust mode |
| `executor_isolation_unverified` | 6 | false | executor tenant isolation is unverified and the profile is not enrolled |
| `guard_refused` | 6 | false | a safety or policy guard refused the operation (such as --force release in an agent session or a protected system target) |
| `lend_own_invitation` | 6 | false | the lend invitation belongs to a running borrow in this state root; send the link to the phone owner instead |
| `service_not_allowed` | 6 | false | the ADB service string is refused under the active lease profile |
| `share_disabled` | 6 | false | retired: device-slot share was removed and no command emits this code |
<!-- END GENERATED: exit-codes -->
