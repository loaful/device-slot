# device-slot v1.0.0 Physical iPhone WDA Signing and Field Verification Runbook

Operator runbook for signing WebDriverAgent (`v16.15.3`) and executing verification matrix row **O1** (`spec.md` §§5, 7, 11) against an unlocked physical iPhone over USB. Physical unlocked iPhone field verification is **Reserved** for the operator; automated suites never touch a paired iPhone.

## 1. Prerequisites

1. **Provider host:** macOS with Xcode installed (`xcodebuild` and `xcrun devicectl` working) and a valid Apple Developer signing certificate in the login Keychain for your 10-character Apple Team ID (`[A-Z0-9]{10}`).
2. **Physical iPhone:**
   - Connected to the Provider Mac over USB (Wi-Fi-only connections are ignored by `internal/usbmux`, which filters strictly to `ConnectionType == "USB"`).
   - Paired and trusted with the Mac (`Trust This Computer` accepted).
   - **Developer Mode** enabled (`Settings -> Privacy & Security -> Developer Mode -> On`, device rebooted to confirm).
   - **Unlocked** on the home screen before starting a screen-enabled lend.
3. **Click-to-lend broker configured:**
   ```bash
   device-slot lend setup --broker https://<your-broker>/slot
   ```

## 2. Prepare and Sign WebDriverAgent (`lend setup --ios`)

`lend setup` performs **zero** WebDriverAgent download or build unless `--ios` is explicitly passed.

### 2.1 Preview without fetching, building, or writing (dry run)

```bash
device-slot lend setup --ios --apple-team-id <TEAMID> --dry-run
```

Confirm the preview shows:
- `wda_version`: `v16.15.3`
- `wda_bundle_id`: `com.loaful.device-slot.wda.<lower-teamid>` (override with `--wda-bundle-id <reverse-dns>` if your team already owns a specific identifier; `com.apple.*` is refused)
- `would_build_sim: true`, `would_build_physical: true`
- No files written to `<stateDir>/lend/config.json` or `<stateDir>/ios/wda/`.

### 2.2 Build and sign (opt-in pinned fetch or zero-network local source)

Standard opt-in pinned fetch (downloads `https://github.com/appium/WebDriverAgent/archive/refs/tags/v16.15.3.tar.gz` over HTTPS, verifies compiled-in SHA-256 `a232b9faaa47e33d5348dea362910a772ebf6f3b405d2a680ba9d488e30266e5`, extracts root-confined under `<stateDir>/ios/wda/v16.15.3/src`, and runs `xcodebuild build-for-testing` for both `iphonesimulator` and signed `iphoneos`):

```bash
device-slot lend setup --ios --apple-team-id <TEAMID>
```

Zero-network alternative using a pre-vetted local checkout or `.tar.gz`:

```bash
device-slot lend setup --ios --apple-team-id <TEAMID> --wda-project /path/to/WebDriverAgent-16.15.3
```

What is persisted:
- `<stateDir>/lend/config.json` (`version: 1`, mode `0600`) stores only non-secret identifiers under `ios_wda` (`apple_team_id`, `wda_bundle_id`, `wda_version`, `generation`, `sim_wda_port`, `sim_mjpeg_port`).
- No certificate, private key, thumbprint, or `*_ready` boolean is persisted. Eligibility is computed live at picker and reservation time without contacting WDA.
- Built artifacts live under `<stateDir>/ios/wda/v16.15.3/build-sim` (unsigned simulator runner) and `<stateDir>/ios/wda/v16.15.3/build-ios` (signed physical runner `.xctestrun` + `WebDriverAgentRunner-Runner.app`).

### 2.3 Trust the developer signing profile on the iPhone (first run)

If using a Personal Team or first-time Enterprise/Development certificate:
1. On the iPhone, open **Settings -> General -> VPN & Device Management**.
2. Select your **Apple Development** profile and tap **Trust**.
3. Unlock the iPhone and leave it awake on the home screen.

## 3. Field Verification Checklist (Matrix Row O1)

Run each check in order and record Pass/Fail and measurements.

### O1.1 Pre-Grant live eligibility and picker UI

1. Keep the iPhone connected over USB and unlocked.
2. On the Caller machine (or a second terminal with a separate `DEVICE_SLOT_STATE_DIR`), request a screen-enabled lend:
   ```bash
   device-slot borrow --broker https://<your-broker>/slot --platform ios --kind physical --rights interact --ui
   ```
3. On the Provider Mac, accept the invitation (`device-slot lend accept --gui` or click the link).
4. **Verify before clicking Grant:**
   - The iPhone appears under iOS physical devices with `wda_eligibility: "eligible"`.
   - Zero WDA runner process is running (`pgrep -fl WebDriverAgentRunner` returns nothing) and zero WDA connection has been opened.
   - The live view does **not** display `ready` before Commit and runner verification complete.

### O1.2 Zero new Mac TCP listeners during physical usbmux WDA session

1. Before clicking Grant, record existing listening TCP sockets on the Provider Mac:
   ```bash
   lsof -nP -iTCP -sTCP:LISTEN > /tmp/o1-listen-before.txt
   ```
2. Click **Grant** on the Provider lend page.
3. Wait for the Provider live lend view to transition `iOS Screen (WDA)` to `ready` and for the Caller's browser (`screenui`) to display live MJPEG video.
4. While video is actively streaming, capture listening TCP sockets again and diff:
   ```bash
   lsof -nP -iTCP -sTCP:LISTEN > /tmp/o1-listen-during.txt
   diff -u /tmp/o1-listen-before.txt /tmp/o1-listen-during.txt
   ```
5. **Verify:**
   - **Zero** new Mac TCP listeners exist for WDA, `iproxy`, or port `8100`/`9100` (only the ephemeral `127.0.0.1:<port>` loopback WebUI listener of `lendui`, if opened after the baseline snapshot). All physical WDA HTTP and MJPEG traffic runs in-process over AF_UNIX `/var/run/usbmuxd`.

### O1.3 Relay and Direct `--ui` sessions (screen/2 MJPEG + input + shot)

1. **Relay tier** (`--transport relay --ui`):
   - Confirm live view renders in `screenui` without errors or browser CSP violations (open DevTools Console: zero `Content-Security-Policy` errors).
   - Confirm the relay preset (`8 fps`, quality `30`, scale `33%`) stays responsive and smooth.
   - Verify **tap**, **swipe**, **long press**, **Home**, **Lock/Unlock**, **Volume +/-**, and **text input** on the iPhone.
   - From a Caller shell with `DEVICE_SLOT_SCREEN_SOCKET` set (using `--hold`), verify pure-Go PNG conversion and raw JPEG capture:
     ```bash
     device-slot screen shot --out /tmp/o1-shot.png
     file /tmp/o1-shot.png   # PNG image data
     device-slot screen shot --format jpeg --out /tmp/o1-shot.jpg
     file /tmp/o1-shot.jpg   # JPEG image data
     ```
2. **Direct tier** (`--transport direct --ui` on the same LAN or P2P):
   - Confirm `direct_lan` (`30 fps`, quality `60`, scale `50%`) or `direct_p2p` (`20 fps`, quality `45`, scale `50%`) commits and renders crisper/higher-fps MJPEG video and responsive touch input.

### O1.4 Owner Stop (`<= 500 ms`, zero surviving runner/listeners, zero raw UDID)

1. During an active MJPEG stream and touch interaction, click **Stop lending now** in `lendui` (or run `device-slot lend stop`).
2. **Verify:**
   - Access revokes within `<= 500 ms` (Caller browser stream terminates immediately; further `ios` or `screen` commands fail closed).
   - Zero surviving `xcodebuild` or `WebDriverAgentRunner` host processes (`pgrep -fl xcodebuild` shows no `device-slot` runner).
   - Post-barrier housekeeping terminates the in-device WDA runner app via `devicectl` and removes the crash-recovery journal under `<stateDir>/ios/wda-runners/`.
   - Inspect `<stateDir>/lend/history.jsonl` and `<stateDir>/audit.jsonl`: confirm `platform: "ios"`, `device_kind: "physical"`, `codec: "mjpeg"`, `wda: "ready"`, and **zero** raw iPhone UDID or secrets anywhere in the persisted records or Caller environment (`env | grep -i udid` is empty on Caller).

### O1.5 CLI-only fallback (pre-Grant and post-Commit)

1. **Pre-Grant ineligible iPhone** (test with a fresh `DEVICE_SLOT_STATE_DIR` that has no `ios_wda`, or lock the iPhone):
   - With `--rights view --ui` (`require_screen=true`): confirm `lendui` disables the iPhone row, shows `"CLI only (<reason>): device-slot lend setup --ios --apple-team-id <TEAM>"`, and denies with `wda_unavailable`.
   - With `--rights debug --hold` (`require_screen=false`): confirm `lendui` displays the **"Grant CLI-only access"** CTA; once granted, `device-slot ios info`, `ios apps`, and `ios screenshot` work over `DEVICE_SLOT_IOS_SOCKET`, while `DEVICE_SLOT_SCREEN_SOCKET` is omitted.
2. **Post-Commit verification failure** (lock the iPhone immediately after clicking Grant on an eligible setup, or revoke trust on the runner profile):
   - Under `--rights debug --hold` (`require_screen=false`): confirm the live lend view transitions `iOS Screen (WDA)` from empty to `wda_unavailable(runner_failed)` (never showing `ready`), `screen shot` fails with `capability_unsupported` (`wda_unavailable(runner_failed)`), and `device-slot ios info` / `ios apps` **stay alive** on the same lease.
   - Under `--rights view --hold` or `--ui` (`require_screen=true`): confirm the Caller treats `wda_unavailable(runner_failed)` as terminal, releases the lease automatically, and exits with code **5** (`capability_unsupported`).

## 4. Known iOS 17+ Field Risk and Troubleshooting

- **iOS 17+ `usbmuxd Connect` without a CoreDevice tunnel (`spec.md` §14):** On iOS 17+, if `internal/usbmux` `Connect` to ports `8100`/`9100` returns a connection refusal because WDA requires a RemoteXPC/CoreDevice tunnel (out of 1.0.0 scope), post-Commit verification fails cleanly with `wda_unavailable(runner_failed)` and physical iPhones degrade to CLI-only (`cap/info` + `cap/ios`), while iOS simulators continue serving full MJPEG live screen. Capture the exact error from `lendui` / `history.jsonl` and `xcrun devicectl list devices --json-output -` when filing the field observation.
- **Orphan runner recovery after SIGKILL:** If the Provider process is force-killed (`kill -9`) mid-lease, the next `device-slot lend accept` automatically reaps orphaned host `xcodebuild` process groups and terminates the in-device WDA runner app from `<stateDir>/ios/wda-runners/*.json`.
- **Clean up temporary diff files:**
  ```bash
  rm -f /tmp/o1-listen-before.txt /tmp/o1-listen-during.txt /tmp/o1-shot.png /tmp/o1-shot.jpg
  ```
