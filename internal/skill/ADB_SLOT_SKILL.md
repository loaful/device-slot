---
name: adb-slot
description: Lease and release a shared Android device or emulator slot over ADB before running adb, Gradle, android-cli, or android-debug-mcp when multiple agents or sessions share devices.
---

# adb-slot

Coordinates exclusive Android device leases across concurrent agents and terminal sessions using file locks (`flock`), persisted per-slot fences, TTL expiry, and dead-PID auto-reaping.

## Slot Pool Resolution

1. **Optional config**: reads `$ADB_SLOT_CONFIG` (or `$DEVICE_SLOT_CONFIG`), otherwise `${XDG_CONFIG_HOME:-~/.config}/adb-slot/config.json`:
   ```json
   {
     "slots": [
       {
         "serial": "emulator-5554",
         "role": "phone",
         "kind": "emulator",
         "avd": "Pixel_API_35",
         "label": "Phone Emulator",
         "offline_hint": "emulator @Pixel_API_35 -port 5554 -no-window"
       }
     ]
   }
   ```
2. **Zero-config auto-discovery**: when no config file exists, discovers connected devices via `adb -P ${ADB_SLOT_ADB_PORT:-5037} devices -l` (plus emulator AVD name lookup via `ro.boot.qemu.avd_name` / `emu avd name`), ordering emulators before physical USB devices and inferring `role="fold"` when model/device/product/AVD hints contain `fold` or `resizable` (else `"phone"` for emulators, `"physical"` for USB devices).

## Standard Agent Flow

```bash
slot_env="$(adb-slot lease --export-env)" || exit "$?"
eval "$slot_env" || exit "$?"
trap 'adb-slot release' EXIT

# Pass $ANDROID_SERIAL explicitly to every device command:
adb -s "$ANDROID_SERIAL" devices
ANDROID_SERIAL="$ANDROID_SERIAL" ./gradlew :app:installDebug

# Release immediately once verification finishes:
adb-slot release
```

## Commands

- `adb-slot ls` (`status`) — list slots, live `adb` states, and active leases (`--fields`, `--limit`)
- `adb-slot lease` — acquire an idle slot (`--phone`, `--fold`, `--emulator`, `--physical`, `--serial <id>`, `--wait <dur>`, `--ttl <dur>`, `--export-env`, `--dry-run`)
- `adb-slot renew [<serial>]` — extend TTL on your active lease
- `adb-slot release [<serial>]` — release your active lease (taking over another owner requires `--force --confirm <serial>`; `-y` is rejected, and `ME_UNATTENDED=1` refuses `--force` with exit 6)
- `adb-slot schema [verb|errors]` — print machine-readable CLI contract (zero I/O)
- `adb-slot skill` — print this embedded usage guide
- `adb-slot version` — print CLI version
