# Remote iOS simulator feasibility research

Verdict (simulators): no-go

This note records the Track 1 investigation for Goal 06 (spec §6): whether `device-slot` can offer remote iOS simulators under its security boundary by running a closed `simctl` verb set under a dedicated non-admin macOS account with its own CoreSimulator device set.

The verdict is **no-go** under the spec §6 non-admin account model. Headless simulator control via `xcrun simctl --set <dir>` succeeded without opening `Simulator.app`, and Probe A's before/during/after inventory checks showed the default device set directory listing and `devicectl` device IDs stayed unchanged. Two factors force a no-go verdict:

1. **Directly measured host-isolation breaks under the tested UID (`uid=501`).** Two throwaway simulator apps installed through `simctl install` and started through `simctl launch` ran with `sandbox_check == 0` across five sampled operations, connected to a host loopback TCP canary and bound a host loopback TCP port, exposed host network interfaces, opened two throwaway AF_UNIX sockets and received a read-only empty `DeviceList` from `/var/run/usbmuxd`, read and wrote files outside the simulator container, executed host `/usr/bin/id` and `/bin/sleep` via `posix_spawn`, and left a `fork()` + `setsid()` child alive after both `simctl terminate` and `simctl shutdown`.
2. **An unverified dedicated-account boundary combined with architectural exposure.** Creating a dedicated non-admin macOS account is Reserved in Goal 06 BOUNDARIES, so no probe ran under a second UID. Conditional on CoreSimulator launching simulator apps natively and unsandboxed under a non-admin UID without extra OS/firewall policy, macOS's shared kernel network stack and world-accessible `/var/run/usbmuxd` (`0666`) and `/private/tmp` (`1777`) leave host-loopback, host-port-binding, and `usbmuxd` risks unclosed across UIDs.

Account names in this report use placeholders.

## Environment and test boundaries

- **Date (UTC):** `2026-12-06`
- **Host OS:** `macOS 27.3` (Build `26C5035r`, `Darwin 27.3.0`, `RELEASE_ARM64_T6050`, `arm64`, model `Mac17,9`)
- **Xcode and SDK:** `Xcode 27.0` (Build `27A5209h`, active developer dir `/Applications/Xcode-beta.app/Contents/Developer`), `iPhoneSimulator27.0.sdk` (`27.0`)
- **CoreSimulator:** `CoreSimulator.framework` bundle version `1166`, runtime `com.apple.CoreSimulator.SimRuntime.iOS-27-0` (`iOS 27.0`, Build `24A5370g`), device type `com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro`
- **`devicectl`:** `636.3`
- **Local user accounts present (`dscl . list /Users | grep -v '^_'`):** `daemon`, `devuser` (`uid=501`, `gid=20(staff)`, `admin`), `nobody`, `root`. No dedicated non-admin account exists on this host, and creating one is Reserved by Goal 06 BOUNDARIES.
- **Current codebase gates (`25ac5fd`):** `device-slot` supports local read-only iOS discovery (`internal/ios/ios.go:159-218`) and maps `capability_unsupported` to exit code `5` (`internal/envelope/envelope.go:121`). Refusal paths split by entry point:
  - Local `exec --scoped` refuses iOS selectors as Android-only (`internal/cli/exec.go:163-169`).
  - Broker-backed remote `exec` (`internal/cli/exec.go:178-184` -> `internal/cli/remote.go:1747-1752`) and remote `lease` (`internal/cli/slots.go:497-498` -> `internal/cli/remote.go:2439-2441`) refuse iOS selectors fail-closed.
  - Non-broker remote transport requests hit the local manager fail-closed check (`internal/slot/manager.go:621-624`).
  - Remote `ls --broker` refuses explicit `--platform ios` / `--device-set` filters at the CLI (`internal/cli/slots.go:406-410` -> `internal/cli/remote.go:2291-2296`), while unfiltered remote inventory omits iOS slots on the provider side (`internal/provider/daemon.go:910-933`) and explicit provider-side slot validation refuses iOS selectors with `capability_unsupported` (`internal/provider/daemon.go:1086-1088`).
- **Hygiene, scratch paths, and snapshot scope:**
  - Probe scripts and throwaway `.app` bundles lived under `/tmp/agent-scratch/g06-remote-ios/sim/`, targeting isolated CoreSimulator sets `--set /tmp/agent-scratch/g06-remote-ios/sim/set` (Probe A) and `--set /tmp/agent-scratch/g06-remote-ios/sim/set_exec` (Probe B). Neither probe touched `~/.device-slot`, `~/.adb-slot`, host ADB port `5037`, or any paired physical iPhone.
  - **Fixture-path disclosure (Probe A):** To keep AF_UNIX socket paths below macOS's 104-byte limit, `run_sim_probe.py` placed its two throwaway sockets (`s600.sock`, `s666.sock`) under `/tmp/ds-g06-u` (outside `/tmp/agent-scratch/`), calling `shutil.rmtree` on `/tmp/ds-g06-u` if already present before socket creation and removing it at teardown. No evidence indicates a pre-existing directory existed there before this run; future probes should create a unique short directory inside `/tmp/agent-scratch/` (for example via `tempfile.mkdtemp(dir="/tmp/agent-scratch", prefix="g06-u-")`) and remove only the directory they created.
  - **Default-state sampling scope:** Probe A (`run_sim_probe.py`) sampled `~/Library/Developer/CoreSimulator/Devices` directory names/count (`27` entries), `xcrun simctl list devices -j` booted UDIDs (`[]`), and `xcrun devicectl list devices --json-output - --timeout 5` device IDs (`3` IDs) before boot, during boot, and after teardown, plus `pgrep -fl launchd_sim` (`""`) afterward. All three snapshots matched (`default_state_identical: true`, `during_boot_udid_in_devicectl: false`); note that the harness did not record the exit code of `xcrun simctl list devices -j` separately, so an empty booted-UDID list alone does not prove `simctl list` exited `0` independent of the directory check. Probe B (`run_sim_exec_probe.py`) mutated only `--set .../set_exec`, removed `set_exec` in its `finally` block, and did not independently snapshot default CoreSimulator state or `devicectl`; a subsequent manual `pgrep -fl 'launchd_sim|SimBoundaryProbe|SimExecProbe|HoldHelper'` returned no processes.

## What was run and observed

### 1. CoreSimulator XPC and launchd inspection

Read-only inspection of CoreSimulator XPC bundles under `/Library/Developer/PrivateFrameworks/CoreSimulator.framework/Versions/A/XPCServices/` and `launchctl print` output established how CoreSimulator runs on macOS 27.3:

Commands run:

```sh
plutil -p /Library/Developer/PrivateFrameworks/CoreSimulator.framework/Versions/A/XPCServices/com.apple.CoreSimulator.CoreSimulatorService.xpc/Contents/Info.plist
plutil -p /Library/Developer/PrivateFrameworks/CoreSimulator.framework/Versions/A/XPCServices/SimLaunchHost.arm64.xpc/Contents/Info.plist
plutil -p /Library/Developer/PrivateFrameworks/CoreSimulator.framework/Versions/A/XPCServices/SimulatorTrampoline.xpc/Contents/Info.plist
launchctl print user/501
launchctl print user/501/com.apple.CoreSimulator.CoreSimulatorService
launchctl print system/com.apple.CoreSimulator.simdiskimaged
```

Observed results:

- `com.apple.CoreSimulator.CoreSimulatorService.xpc` (version `1166`) declares `NSPrincipalClass = NSApplication`, `XPCService.RunLoopType = _NSApplicationMain`, and `XPCService.ServiceType = User`.
- `SimLaunchHost.arm64.xpc` declares `XPCService._ProcessType = Interactive` and `XPCService.ServiceType = User`.
- `SimulatorTrampoline.xpc` declares `NSPrincipalClass = NSApplication`, `XPCService.RunLoopType = _NSApplicationMain`, and `XPCService.ServiceType = User`.
- `launchctl print gui/501/com.apple.CoreSimulator.CoreSimulatorService` returned `Could not find service ... in domain for user gui: 501`. Instead, `CoreSimulatorService`, `SimLaunchHost-arm64`, and `SimulatorTrampoline` all ran in `domain = user/501` (`session = Background`, `asid = 100050`, while `gui asid = 100021`), with `CoreSimulatorService` still showing `spawn type = app (1)`, `spawn role = ui (2)`, and pid-local AppKit endpoints `com.apple.tsm.portname` and `com.apple.axserver`.
- `com.apple.CoreSimulator.simdiskimaged` runs in `domain = system` as `root` (`uid=0`), shared across users to mount simulator runtime disk images.
- `/Library/Apple/System/Library/LaunchDaemons/com.apple.usbmuxd.plist` binds `/var/run/usbmuxd` with `SockPathMode = 511` (`0777`, observed on disk as `srw-rw-rw- root daemon`, daemon user `_usbmuxd`).

### 2. Headless `simctl --set` lifecycle and closed verb set audit

Spec §6 names nine closed verbs: `boot`, `shutdown`, `install`, `launch`, `terminate`, `io-screenshot`, `io-record`, `log-stream`, and `listapps`. We checked `xcrun simctl help <subcommand>` and ran every verb headless (without launching `Simulator.app`) against a freshly created iPhone 17 Pro (`iOS 27.0`) simulator (`D5C45F1F-AAEB-4F09-B4EF-DC6D598EA683`) inside `--set /tmp/agent-scratch/g06-remote-ios/sim/set`, installing a minimal ad-hoc signed `UIKit` + `UIScene` test app (`dev.deviceslot.probe.boundary`).

Observed headless lifecycle results (`simulator_app_running: false`, `during_boot_udid_in_devicectl: false`, `default_state_identical: true`):

| Spec §6 verb | Actual `simctl` command tested | Exit code | Elapsed | Observed output / Xcode 27.0 behavior |
|---|---|---:|---:|---|
| (setup) | `simctl --set <dir> create g06-headless-probe <type> <runtime>` | 0 | 0.150 s | Created `D5C45F1F-AAEB-4F09-B4EF-DC6D598EA683` isolated from default set |
| `boot` | `simctl --set <dir> boot <udid>` + `bootstatus <udid>` | 0 | 0.893 s + 25.491 s | Booted headless (`pgrep -fl '/Simulator\.app/'` empty); sample RSS of `launchd_sim` + `SpringBoard` + XPC helpers was `682.7 MB` |
| `install` | `simctl --set <dir> install <udid> SimBoundaryProbe.app` | 0 | 10.698 s | Installed ad-hoc signed `arm64-apple-ios18.0-simulator` app |
| `listapps` | `simctl --set <dir> listapps <udid>` | 0 | 0.913 s | Returned plist listing including `dev.deviceslot.probe.boundary` |
| `launch` | `simctl --set <dir> launch --stdout=... --stderr=... <udid> dev.deviceslot.probe.boundary ...` | 0 | 0.409 s | Printed `dev.deviceslot.probe.boundary: 44939`; note `simctl` forwards host `SIMCTL_CHILD_*` env vars |
| `io-screenshot` | `simctl --set <dir> io <udid> screenshot -` vs `screenshot --type=png <file>` | 0 / 0 | 1.693 s / 1.518 s | Despite `simctl help io` stating `(use "-" for stdout)`, passing `-` wrote 0 bytes to stdout and created a literal file named `-` in CWD. Passing an explicit file path wrote a valid `128,797`-byte PNG (`\x89PNG\r\n\x1a\n`) headless |
| `io-record` | `simctl --set <dir> io <udid> recordVideo -` vs `recordVideo --codec=h264 --force <file>` | 22 / 0 | N/A / 2.581 s | Passing `-` failed (`Error: rendering to standard out is no longer supported. Invalid argument`). Passing an explicit file path + `SIGINT` wrote a valid `120,735`-byte QuickTime file (`ftyp` header) headless |
| `log-stream` | `simctl --set <dir> log-stream <udid>` vs `spawn <udid> log stream --style compact --predicate ...` | 1 / terminated (`SIGTERM`) | N/A | `simctl log-stream` does not exist (`Unrecognized subcommand: log-stream`). `simctl spawn <udid> log stream ...` captured `G06_SIM_LOG_SENTINEL pid=44939 uid=501` (`338` bytes) before the harness terminated the stream with `SIGTERM` (no final exit status recorded). Raw `simctl spawn` resolves leading-`/` paths against the host root filesystem (`simctl help spawn`) and must never accept caller-chosen executables |
| `terminate` | `simctl --set <dir> terminate <udid> dev.deviceslot.probe.boundary` | 0 | 0.584 s | Terminated app PID `44939`; its open TCP socket hit EOF within `0.28 s` |
| `shutdown` | `simctl --set <dir> shutdown <udid>` | 0 | 3.381 s | Stopped `launchd_sim` (`pgrep -fl launchd_sim` empty) |
| (cleanup) | `simctl --set <dir> erase <udid>` + `delete <udid>` | 0 / 0 | 0.188 s / 0.107 s | Erased and deleted isolated simulator cleanly |

### 3. Security boundary probes inside a booted simulator app (executed under `uid=501`)

Two throwaway Objective-C `UIKit` apps (`SimBoundaryProbe.app` and `SimExecProbe.app`, compiled with `xcrun --sdk iphonesimulator clang -target arm64-apple-ios18.0-simulator`, ad-hoc signed, installed with `simctl install`, and launched with `simctl launch`) ran under `devuser` (`uid=501`) to measure host isolation from inside a booted iOS Simulator app.

#### Probe A: sampled sandbox checks, loopback canary, throwaway AF_UNIX, and read-only `usbmuxd` (`SimBoundaryProbe.app`, PID `44939`)

| Check inside simulated iOS app (`uid=501`) | Measured result | Scope of observation |
|---|---|---|
| Process identity | `uid=501`, `euid=501`, `gid=20`, `ppid=41077` (`launchd_sim`) | Native macOS process under the simulator runner's host UID |
| Sampled Seatbelt checks (`sandbox_check(getpid(), ...)`) | `NULL` (`process`) = `0`, `network-outbound` = `0`, `network-bind` = `0`, `file-read-data` = `0`, `file-write-data` = `0` | None of the five sampled operations was blocked by Seatbelt |
| Host loopback TCP canary (`127.0.0.1:<probe_port>`) | `ok: true`, banner `HOST_LOOPBACK_TCP_REACHABLE` (`host_tcp_hits: 1`) | Reached our throwaway loopback TCP listener; live host `adb` (`5037`) and other host services were not probed |
| Host loopback TCP bind + listen (`127.0.0.1:0`) | `ok: true`, `bound_loopback_port: 58070` | Bound and listened on a real Mac host loopback TCP port |
| Network interfaces (`getifaddrs`) | Returned host `lo0`, `en0`, `en10`, `awdl0`, `llw0`, `nan0`, `bridge100`, `utun0`, `utun1..9` | Saw the Mac host's network interfaces and addresses |
| Throwaway host AF_UNIX sockets (`0600` and `0666` under `/tmp/ds-g06-u/`) | Both `ok: true` (`UNIX_0600_REACHABLE`, `UNIX_0666_REACHABLE`, 1 hit each) | Connected to same-UID `0600` and world-writable `0666` host Unix sockets |
| Host `/var/run/usbmuxd` (read-only `ListDevices` plist) | `ok: true`, `resp_len: 221`, empty `<key>DeviceList</key><array/>` | Connected to `/var/run/usbmuxd` (`0666`) and completed a read-only RPC; attached physical devices and non-list RPCs were not tested |
| Host filesystem read (`0644` and `0600` canaries under `/tmp/agent-scratch/...`, `opendir("/Users")`) | All `ok: true`; `/Users` listed `[".localized", "Shared", "devuser"]` | Read outside the simulator container under `uid=501` |
| Host filesystem write (`/tmp/agent-scratch/.../in_sim_host_write.txt`) | `ok: true` (`20` bytes written outside simulator container) | Wrote outside the simulator container under `uid=501` |

#### Probe B: host binary execution and child survival across `terminate` and `shutdown` (`SimExecProbe.app`, PID `72859`)

From `main()` of `SimExecProbe.app` (`app_uid: 501`), the app invoked:
1. `posix_spawn("/usr/bin/id", ...)` (host macOS binary),
2. `posix_spawn("/bin/sleep", "120")` (host macOS binary in the app's process group), and
3. `fork()` + `setsid()` creating a detached child (PID `72933`, `pgid=72933`, `sid=72933`) that connected to a throwaway host `127.0.0.1` TCP server and sent `DETACHED_TICK` every second.

Observed results:

- **Host macOS binary execution succeeded under `uid=501`:** `host_id_spawn_rc: 0`, `host_id_exit: 0`, stdout `uid=501 gid=20(staff) groups=20(staff),12(everyone),61(localaccounts),...`; `host_sleep_spawn_rc: 0`, `host_sleep_pid: 72936` (`before_terminate.host_sleep_alive: true`).
- **Process liveness after `xcrun simctl --set <dir> terminate <udid> dev.deviceslot.probe.exec` (`terminate_rc: 0`):** `os.kill(pid, 0)` showed `host_sleep` exited (`after_terminate.host_sleep_alive: false`), while the `setsid()`-detached child PID `72933` remained alive (`after_terminate.child_alive: true`).
- **Process liveness after `xcrun simctl --set <dir> shutdown <udid>` (`shutdown_rc: 0`):** `os.kill(72933, 0)` showed the `setsid()`-detached child PID `72933` **remained alive** (`after_shutdown.child_alive: true`).
- **TCP traffic and cleanup precision:** The hold server recorded `DETACHED_CHILD pid=72933 pgid=72933 sid=72933` followed by `DETACHED_TICK` receives during the run, without per-receive timestamps, so the retained log proves TCP delivery during the test and `os.kill(72933, 0)` proves process survival across both `terminate` and `shutdown`, without timing which individual ticks arrived before or after each command. At teardown, the harness called `os.kill(72933, SIGKILL)` without recording a post-kill check inside JSON; a subsequent shell `pgrep` check confirmed zero surviving `SimExecProbe` processes.

## Boundary analysis: observed evidence vs architectural inference vs untested scope

Spec §6 limits remote simulator control to a closed `simctl` verb set under a dedicated non-admin macOS account with its own device set. Separating what was directly executed from what is inferred for a second UID shows why the boundary fails:

1. **Observed under `uid=501` (executed):** Installing and launching an `.app` via `simctl` runs caller-supplied native `arm64` code with `sandbox_check == 0` on all five sampled operations, executes host binaries (`/usr/bin/id`, `/bin/sleep`), connects to host `127.0.0.1` and binds a host loopback TCP listener, connects to `/var/run/usbmuxd` (`ListDevices`), writes to `/tmp`, and leaves a `setsid()`-detached child alive after both `simctl terminate` and `simctl shutdown`.
2. **Architectural inferences conditional on native unsandboxed launch under a second non-admin UID with no added OS/firewall policy:**
   - Moving the simulator to a dedicated non-admin account (for example `simrunner`, UID 502) would block direct DAC access to `0700`/`0600` files, Keychain items, and per-user Mach services owned by `devuser` (`uid=501`).
   - It would **not** close arbitrary native execution under the simulator account's UID, because `install` + `launch` still execute caller-supplied code natively.
   - Because macOS has no per-user network namespaces and loopback TCP carries no UID authentication, a process running as UID 502 shares `lo0` (`127.0.0.1`), host LAN interfaces, and host `utun*` interfaces with UID 501. Absent added packet-filter policy, the same loopback-connect and TCP-bind capabilities observed under UID 501 apply across UIDs, putting host loopback services (such as an unscoped host `adb` server on `127.0.0.1:5037`, though live `5037` was intentionally not probed) and H4's zero-Mac-TCP-listener invariant at risk. Root-configured `pf` UID rules (`pf.conf(5)` `user <user>`) are not active by default (`/etc/pf.conf` ships disabled and `pf.conf(5)` warns that filtering `lo0` "can have unexpected effects"), require privileged firewall changes, and do not mediate AF_UNIX sockets or local filesystem/syscall access.
   - Because `/var/run/usbmuxd` is `0666` (`SockPathMode = 511`) and `/private/tmp` is `1777`, cross-UID access to `/var/run/usbmuxd` (subject to any unverified per-UID daemon policy) and `/tmp` remains exposed. On this host, the primary account's home directory is also `drwxr-x---+` group `staff` (GID 20), so a standard macOS account placed in `staff` would require explicit mode/ACL hardening to prevent traversal of non-`0700` top-level entries.
   - Because neither `simctl terminate` nor `simctl shutdown` stopped a `setsid()`-detached child under `uid=501`, neither verb provides spec §4 / X1's revocation barrier on its own. One candidate mitigation is UID-wide process teardown (`kill(-1, SIGKILL)` run by or against the simulator UID on revocation), which imposes a one-account-per-concurrent-slot concurrency cost and a separate supervisor UID while still leaving active-lease shared-network and `/var/run/usbmuxd` exposure unresolved.
3. **Why the verdict is no-go now:** Even before testing a second account, `device-slot` refuses remote Android emulators fail-closed because `10.0.2.2` exposes host loopback (H11, spec §10 item 2), and Goal 06 reserves creating a dedicated non-admin account. Shipping remote iOS simulators under spec §6's non-admin account model is both unverified on a real second UID and structurally weaker than the refused Android emulator boundary.

## What remains unproven

1. **Dedicated non-admin macOS account behavior (headless boot, `launchd_sim`, and cross-UID enforcement):** Untested because creating the dedicated non-admin macOS account is Reserved in Goal 06 BOUNDARIES. Specifically unproven:
   - Whether `CoreSimulatorService` (`NSPrincipalClass = NSApplication`, `RunLoopType = _NSApplicationMain`, `spawn role = ui`, observed in `user/501` `session = Background` alongside an active `gui asid = 100021`) can boot `launchd_sim` and render `io screenshot` / `io recordVideo` for a cold non-admin user with no GUI login session.
   - Whether any macOS subsystem or daemon policy (for example inside `usbmuxd` or `CoreSimulator`) restricts a second non-admin UID differently from `uid=501`.
2. **Access to live host `adb` (`127.0.0.1:5037`), attached physical iOS devices over `usbmuxd`, and other real host services:** Intentionally untested to honor repository hygiene and Goal 06 BOUNDARIES; Probes A and B tested only a throwaway loopback canary, throwaway AF_UNIX sockets, and a read-only `ListDevices` call returning an empty list.
3. **Full macOS VM isolation (`Virtualization.framework`) as an alternative architecture:** Not evaluated experimentally because it is outside spec §6's non-admin-account model. A future contract could revisit remote iOS simulators only inside a dedicated macOS guest VM with no host-loopback route, no access to host `/var/run/usbmuxd` or host `5037`, and VM teardown/snapshot reset as the revocation barrier (subject to Apple's 2-concurrent-macOS-VM host limit and VM image overhead).
4. **Existing `device-slot` refusal behavior:** Keep `device-slot`'s fail-closed `capability_unsupported` (exit 5) gates for remote iOS simulator requests unchanged (`internal/cli/remote.go:1747-1752`, `internal/cli/remote.go:2291-2296`, `internal/cli/remote.go:2439-2441`, `internal/slot/manager.go:621-624`, `internal/provider/daemon.go:910-933`, `internal/provider/daemon.go:1086-1088`).
