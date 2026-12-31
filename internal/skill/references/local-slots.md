# Local Android & iOS Slot Leasing

Use this reference when devices, Android emulators, or iOS simulators are attached **directly to the machine you run on**.

## Fast paths (1 command)

- **Inspect available Android & iOS slots, live states, and active leases:**
  ```sh
  device-slot ls
  ```
- **Run a one-shot command under an exclusive lease (auto-releases on exit):**
  ```sh
  # Scoped Android lease (enforces allowlist + deadline via per-lease ADB_SERVER_SOCKET):
  device-slot exec --scoped --phone -- ./gradlew connectedDebugAndroidTest

  # Local iOS simulator lease (injects explicit SIMULATOR_UDID + SIMULATOR_DEVICE_SET; add --boot to boot a shutdown simulator and shut it down on exit):
  device-slot exec --platform ios --simulator --boot -- device-slot ios info
  ```
- **Headless local screen control (default, no browser UI):** leases the slot, runs pinned `scrcpy-server` v5.0.1 (Android, H.264) or verified WebDriverAgent from `lend setup --ios` (iOS: input, `/usr/sbin/lsof` loopback gate; the picture is H.264 when that setup brought an encoder, otherwise MJPEG with the reason in `data.fallback`), serves `screen.sock` for `screen shot`/`tap`/`swipe`/`key`/`text`/`watch`, and exits 0 while a detached worker holds the lease:
  ```sh
  device-slot --json screen serve --phone --detach
  device-slot --json screen serve --platform ios --simulator --detach
  ```
  Report `data.stop_argv` (`device-slot release <serial> --owner <owner> --lease <id> --fence <n>`); the lease TTL also ends it. `--wait <d>` waits for a busy slot. `screen shot --json` returns both scaled frame dimensions (`width`/`height`, for `device-slot screen tap`) and effective physical device dimensions (`device_width`/`device_height`, for `adb shell input tap` / `uiautomator`).
  - **Opt-in browser WebUI (`--ui`):** add `--ui` **only** when the user explicitly asks to mirror/preview in a browser (local physical phones are already in front of the user), or attach later with `device-slot screen ui --serial <serial>` against an active `screen.sock`. `--rights view|interact|debug` sets what the page allows (a `view` page has no Return button); `--no-open` returns a single-use `data.screen_ui_url` for the local human only (never relay or log it). Local iOS requires a verified WDA build (`device-slot lend setup --ios`) and targets already-booted simulators or online physical iOS devices.
- **Expose debuggable Android WebView / Chrome DevTools (CDP) on `127.0.0.1`:**
  ```sh
  device-slot devtools --phone --profile h5 --enrolled-pkg com.example.app --app com.example.app
  ```

## Explicit multi-step local lease (`lease` -> `renew` -> `release`)

When several commands must share one local lease across separate invocations (env vars do not persist across shells, so pass `ANDROID_SERIAL` / `--lease` explicitly on each call):

```sh
eval "$(device-slot lease --phone --ttl 30m --export-env)"
adb -s "$ANDROID_SERIAL" shell getprop ro.product.model
device-slot release "$ANDROID_SERIAL" --lease "$DEVICE_SLOT_LEASE"
```

- **Remote WebUI watch-along (`lend offer --lease`)**: to lease a free local device and give a human on their own Mac a live preview link in one command (skip `ls` unless a specific device was named), run `eval "$(device-slot lease --export-env)" && device-slot --json lend offer --lease "$DEVICE_SLOT_LEASE" --rights interact` (use `--rights view` only for read-only) and send `data.claim_url` 1:1 (see [`references/provider.md`](provider.md)).
- **Generation-named takeover (`--takeover`)**: replaces an incumbent lease owned by the **same principal** only when `--replace-lease <id>` and `--replace-fence <n>` match the active generation (`held_by_other` if another principal holds it; `superseded` if generation moved).
- **Local `cleanup_pending` recovery**: if reverse-mapping / `scrcpy-server` teardown on Android or WDA / simulator-shutdown teardown on iOS could not be confirmed, the slot parks as `cleanup_pending` until verified clean via:
  ```sh
  device-slot unpark <serial>
  ```

## Local iOS selectors and environment exports

`device-slot` discovers local iOS slots with strictly two read-only commands — `xcrun simctl --set <dir> list -j` and `xcrun devicectl list devices --json-output - --timeout 5` — and never boots or shuts down simulators unless you explicitly opt in with `--boot` on `lease` or `exec` (nor uses the nondeterministic `booted` selector).

- **Opt-in simulator boot (`--boot`)** on `lease` and `exec`:
  - Default `ls`, `doctor`, `lease`, and `exec` without `--boot` stay strictly read-only on CoreSimulator and refuse shutdown simulators with `slot_offline`.
  - Passing `--boot` (iOS simulators only; invalid with `--platform android` or `--physical`) prefers a free already-booted simulator; if none is free, acquires the lease first under `pool.lock` (`lease_booted: true`), boots the shutdown simulator outside `pool.lock`, and shuts it down on `release` or `exec` teardown (parking `cleanup_pending` recoverable via `device-slot unpark <udid>` if shutdown fails).
- **Unified `device-slot ios` verbs on local leases**:
  - `device-slot ios info|apps|install|uninstall|launch|terminate|logs|screenshot|pull|push` works identically against a remote borrowed `ios.sock` (`--socket` or `DEVICE_SLOT_IOS_SOCKET`, taking precedence when `--serial`/`--slot` is omitted) **and** against a locally leased iOS simulator or physical device (resolved via `--serial`/`--slot`, `SIMULATOR_UDID`/`IOS_DEVICE_ID`, and `--lease`/`DEVICE_SLOT_LEASE`, verified under `pool.lock` for active lease ownership and lease ID match).
  - Enforces the same `com.apple.*` / WDA / `DYLD_*` / `..` / archive-staging safety rules locally and returns the exact same JSON fields as remote `ios *`.
- **Selectors** (shared by `ls`, `lease`, `exec`, `screen serve`, and `screen ui`):
  - `--platform ios` (combine with `--simulator`, `--physical`, `--phone`, `--tablet`, or `--slot <id>`)
  - `--device-set <dir>` pins discovery strictly to simulators in `<dir>` (`DEVICE_SLOT_SIMULATOR_SET` overrides the default `~/Library/Developer/CoreSimulator/Devices` set)
- **Exports** (`lease --export-env`, JSON `data.exports`, and `exec` child env):
  - **iOS simulator**: `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE` -> run `xcrun simctl --set "$SIMULATOR_DEVICE_SET" <verb> "$SIMULATOR_UDID" ...`
  - **Physical iOS device**: `IOS_DEVICE_ID` (for `xcrun devicectl ... --device "$IOS_DEVICE_ID"`), `IOS_DEVICE_UDID` (when reported), `DEVICE_SLOT_LEASE`
  - **Android**: `ANDROID_SERIAL`, `DEVICE_SLOT_LEASE` (plus `ADB_SERVER_SOCKET` under `exec --scoped`)
- **Remote iOS (local pool vs click-to-lend)**: configured `"transport": "remote"` local-pool iOS slots fail closed with `capability_unsupported` (exit 5); remote iOS lending runs through click-to-lend (`borrow --platform ios` / `lend accept`) over `0600` `ios.sock` (`device-slot ios` verbs) under the host-wide virtual-device mutex.
