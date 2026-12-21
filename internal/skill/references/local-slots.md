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

  # Local iOS simulator lease (injects explicit SIMULATOR_UDID + SIMULATOR_DEVICE_SET):
  device-slot exec --platform ios --simulator -- sh -c 'xcrun simctl --set "$SIMULATOR_DEVICE_SET" list devices "$SIMULATOR_UDID"'
  ```
- **Interactive local Android or iOS screen WebUI (1 command, returns at once):** leases the slot, runs pinned `scrcpy-server` v5.0.1 (Android, H.264) or verified WebDriverAgent from `lend setup --ios` (iOS, MJPEG, `/usr/sbin/lsof` loopback gate), serves `screen.sock`, opens the browser UI, and exits 0 while a detached worker holds the lease:
  ```sh
  device-slot --json screen serve --serial <serial> --ui --detach
  device-slot --json screen serve --platform ios --simulator --ui --detach
  ```
  Report `data.stop_argv` (`device-slot release <serial> --owner <owner> --lease <id> --fence <n>`); the UI's **Release lease** button and the lease TTL also end it. `--rights view|interact|debug` sets what the page allows (a `view` page has no Release button). `--no-open` puts a single-use `data.screen_ui_url` in the envelope for the local human only: never relay or log it. `--wait <d>` waits for a busy slot. Without `--ui`, `screen serve --detach` holds `screen.sock` for `screen tap`/`swipe`/`key`/`text`/`shot`/`watch` with no browser.
  *(Foreground alternatives: `device-slot screen ui --phone`, `device-slot screen ui --platform ios --simulator`, or `--serial <serial>` holds the terminal until Release or Ctrl-C. If a `screen serve` already serves the slot's `screen.sock`, `device-slot screen ui --serial <serial>` attaches to it without a second session.)* Local iOS requires a verified WDA build (`device-slot lend setup --ios`) and targets already-booted simulators or online physical iOS devices.
- **Expose debuggable Android WebView / Chrome DevTools (CDP) on `127.0.0.1`:**
  ```sh
  device-slot devtools --phone --profile h5 --enrolled-pkg com.example.app --app com.example.app
  ```

## Explicit multi-step local lease (`lease` -> `renew` -> `release`)

When several commands must share one local lease across separate invocations:

```sh
eval "$(device-slot lease --phone --ttl 30m --export-env)"
adb -s "$ANDROID_SERIAL" shell getprop ro.product.model
device-slot release "$ANDROID_SERIAL" --lease "$DEVICE_SLOT_LEASE"
```

- **Generation-named takeover (`--takeover`)**: replaces an incumbent lease owned by the **same principal** only when `--replace-lease <id>` and `--replace-fence <n>` match the active generation (`held_by_other` if another principal holds it; `superseded` if generation moved).
- **Local `cleanup_pending` recovery**: if reverse-mapping / `scrcpy-server` teardown on Android or WDA / simulator-shutdown teardown on iOS could not be confirmed, the slot parks as `cleanup_pending` until verified clean via:
  ```sh
  device-slot unpark <serial>
  ```

## Local iOS selectors and environment exports

`device-slot` discovers local iOS slots with strictly two read-only commands — `xcrun simctl --set <dir> list -j` and `xcrun devicectl list devices --json-output - --timeout 5` — and never boots, installs, launches, or erases devices on your behalf, nor uses the nondeterministic `booted` selector.

- **Selectors** (shared by `ls`, `lease`, `exec`, `screen serve`, and `screen ui`):
  - `--platform ios` (combine with `--simulator`, `--physical`, `--phone`, `--tablet`, or `--slot <id>`)
  - `--device-set <dir>` pins discovery strictly to simulators in `<dir>` (`DEVICE_SLOT_SIMULATOR_SET` overrides the default `~/Library/Developer/CoreSimulator/Devices` set)
- **Exports** (`lease --export-env`, JSON `data.exports`, and `exec` child env):
  - **iOS simulator**: `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE` -> run `xcrun simctl --set "$SIMULATOR_DEVICE_SET" <verb> "$SIMULATOR_UDID" ...`
  - **Physical iOS device**: `IOS_DEVICE_ID` (for `xcrun devicectl ... --device "$IOS_DEVICE_ID"`), `IOS_DEVICE_UDID` (when reported), `DEVICE_SLOT_LEASE`
  - **Android**: `ANDROID_SERIAL`, `DEVICE_SLOT_LEASE` (plus `ADB_SERVER_SOCKET` under `exec --scoped`)
- **Remote iOS (local pool vs click-to-lend)**: configured `"transport": "remote"` local-pool iOS slots fail closed with `capability_unsupported` (exit 5); remote iOS lending runs through click-to-lend (`borrow --platform ios` / `lend accept`) over `0600` `ios.sock` (`device-slot ios` verbs) under the host-wide virtual-device mutex.
