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
- **Interactive local Android screen WebUI (1 command: leases slot, runs pinned `scrcpy-server` v5.0.1, opens browser UI, and releases on Release/Ctrl-C):**
  ```sh
  # One-command launch for a human to view or control a local Android phone/emulator:
  device-slot screen ui --phone
  # Or target a specific slot/rights (view, interact, debug):
  device-slot screen ui --serial <serial> --rights interact
  ```
  *(Headless/multi-client attach mode: if `device-slot --json screen serve --phone` is already running in another terminal for CLI `screen tap`/`swipe`/`key`/`text`/`shot`, running `device-slot screen ui --serial <serial>` attaches to that live `screen.sock` without starting a second session.)*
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
- **Local `cleanup_pending` recovery**: if reverse-mapping or `scrcpy-server` teardown could not be confirmed on a local Android slot, the slot parks as `cleanup_pending` until verified clean via:
  ```sh
  device-slot unpark <serial>
  ```

## Local iOS selectors and environment exports

`device-slot` discovers local iOS slots with strictly two read-only commands — `xcrun simctl --set <dir> list -j` and `xcrun devicectl list devices --json-output - --timeout 5` — and never boots, installs, launches, or erases devices on your behalf, nor uses the nondeterministic `booted` selector.

- **Selectors** (shared by `ls`, `lease`, and `exec`):
  - `--platform ios` (combine with `--simulator`, `--physical`, `--phone`, `--tablet`, or `--slot <id>`)
  - `--device-set <dir>` pins discovery strictly to simulators in `<dir>` (`DEVICE_SLOT_SIMULATOR_SET` overrides the default `~/Library/Developer/CoreSimulator/Devices` set)
- **Exports** (`lease --export-env`, JSON `data.exports`, and `exec` child env):
  - **iOS simulator**: `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE` -> run `xcrun simctl --set "$SIMULATOR_DEVICE_SET" <verb> "$SIMULATOR_UDID" ...`
  - **Physical iOS device**: `IOS_DEVICE_ID` (for `xcrun devicectl ... --device "$IOS_DEVICE_ID"`), `IOS_DEVICE_UDID` (when reported), `DEVICE_SLOT_LEASE`
  - **Android**: `ANDROID_SERIAL`, `DEVICE_SLOT_LEASE` (plus `ADB_SERVER_SOCKET` under `exec --scoped`)
- **Remote iOS (local pool vs click-to-lend)**: configured `"transport": "remote"` local-pool iOS slots fail closed with `capability_unsupported` (exit 5); remote iOS lending runs through click-to-lend (`borrow --platform ios` / `lend accept`) over `0600` `ios.sock` (`device-slot ios` verbs) under the host-wide virtual-device mutex.
