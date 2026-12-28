# Screen Streaming and Input (`device-slot screen`)

`device-slot screen` provides host-managed H.264 screen streaming and typed input for leased Android devices (physical phones and emulators) backed by an embedded, SHA-256-pinned `scrcpy-server` v5.0.1 binary.

## Pinned Server Artifact

- **Upstream release:** `https://github.com/Genymobile/scrcpy/releases/tag/v5.0.1`
- **Artifact:** `scrcpy-server-v5.0.1`
- **Exact size:** `733930` bytes
- **Exact SHA-256:** `764eb6f79811d5211fe9df341120882ba9994c7a61b897d7bf3fb662e53bc536`
- **License:** Apache License, Version 2.0

### Apache-2.0 NOTICE

```text
device-slot embeds the unmodified official scrcpy-server v5.0.1 binary
from Genymobile/scrcpy.

scrcpy
Copyright (C) 2018 Genymobile
Copyright (C) 2018-2026 Romain Vimont

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
```

## Architecture & Security Boundaries

- **Package confinement (`internal/screen`):** transitively zero `os/exec` and zero TCP/UDP/HTTP listeners (AST-enforced in `internal/archtest`). All device I/O runs exclusively through `adbbridge.HostBridge`.
- **Host-internal abstract socket gate:** `HostBridge.OpenScrcpySocket(ctx, scid)` opens only the generated `localabstract:scrcpy_<8-hex-scid>`. Caller-facing `adbproto.Policy.AuthorizeDeviceService` continues refusing `localabstract:scrcpy*` on every profile (`full`, `h5`, `info`).
- **Write-ahead journal & verified upload:**
  1. Before any device side effect, `internal/screen` persists `{lease_id, fence, scid, jar_path, started_at}`, one entry per server and one for the jar of a remote lease, in `<stateDir>/screen_journals/<serial>.json` (`0600`, atomic + fsync).
  2. The embedded `scrcpy-server-v5.0.1` bytes are checked against the compiled-in SHA-256, uploaded via ADB `sync:` `SEND` to `/data/local/tmp/ds-screen-<fence>-<id>.jar`, and read back via `sync:` `RECV` to verify exact size and SHA-256 before execution.
  3. A remote lease whose rights include the screen pushes the jar once, in the background when the lease begins, and keeps it for all its captures. It is read back and verified the same way before every launch; one that was altered or removed is pushed again. It is removed at the end of the lease, and by crash recovery through its own journal entry. `screen serve` brings and removes its own.
  4. At most one server of a remote lease waits on the device for the next capture. From the commit of the lease on it is one for the route the lease then has and a picture nobody asked anything special of, so the first picture costs no push and no launch. While a picture above the relay's ceilings is shown it is one of the relay's tier, so losing the direct route costs none either. A capture takes it when it needs a server with the same arguments. Otherwise the capture launches its own, and the one that waits stays only if the lane can still get to its tier. scrcpy-server starts its encoder only once both sockets are connected, and waits for them without a time limit: the one that waits runs no encoder and holds no picture, only the memory of its process, for as long as the lease if nobody opens the screen. It has its own journal entry and ends with the lane, at the end of the lease, at Stop, and by crash recovery like any other; one that died in the meantime is replaced by a launch. A preparation that failed is verified gone at the end of the lease, so it never parks the slot of a running one.
  5. A lease with screen rights therefore has something to clean up even if nobody opened its screen: its slot is free once the device has confirmed that the server and the jar are gone, and after a crash of the Host's worker the slot is parked until `device-slot unpark <serial>` or the next local lease has cleaned the device.
- **Host-built launch wrapper & exact connect order:**
  - The server is launched through a host-built `shell:` wrapper holding stdin open; stdin EOF kills only the exact `scid=<scid>` server process. The jar stays for the Host to remove.
  - Fixed scrcpy v5.0.1 options are enforced (`video_source=display audio=false control=true tunnel_forward=true cleanup=false power_on=false stay_awake=false show_touches=false power_off_on_close=false clipboard_autosync=false send_device_meta=true send_frame_meta=true send_dummy_byte=true send_stream_meta=true video_codec=h264 video_codec_options=i-frame-interval:int=4`). Callers may only lower `max_size`, `max_fps`, and `video_bit_rate` below path defaults (direct: `1920`, `60`, `8000000`; relay and TURN: `1024`, `20`, `1000000`). For the relay and TURN alone a borrower may ask for more, up to `60` and `2000000`, with `borrow --relay-max-fps` and `--relay-bit-rate`; a route that does not carry it falls back to the default once.
  - Connect sequence strictly honors scrcpy v5 `DesktopConnection`: connect video socket `#1` -> read 1-byte dummy byte (3 s timeout) -> connect control socket `#2` -> read and validate 64-byte device meta + 4-byte `h264` codec header + initial 12-byte session meta on `#1` (3 s timeout).
- **Pump, GOP cache, and flow control:**
  - Tracks geometry epoch across session meta, resize, and config changes.
  - Caches current-epoch SPS/PPS and prepends cached config to every forwarded keyframe.
  - Maintains a contiguous bounded GOP cache (`<= 2 MiB`) for instant late joins and static-screen snapshots; overflow or discontinuity invalidates the cache and triggers rate-limited `RESET_VIDEO` (`<= 1/s`).
  - Separates an evictable host queue (16 frames, on the relay 800 ms of video, 512 KiB, keyframe jump on backlog) from an RTT-sized cumulative credit window; clients credit the frames they consumed (piggybacked on input or standalone), and a remote lease's proxy issues one path-paced WAN credit (80 ms QUIC, 250 ms relay) from the slowest local consumer (`docs/screen-wire.md` §6).
- **Rights & strict input allowlist:**
  - Rights tiers: `view` (video only; refuses all input), `interact` (video + allowlisted input), and `debug` (video + allowlisted input on the managed session; `debug` also grants ADB shell outside the managed session, so the server pin protects only the managed session).
  - Allowlisted caller opcodes: `INJECT_KEYCODE`, `INJECT_TEXT`, `INJECT_TOUCH_EVENT`, `INJECT_SCROLL_EVENT`, `BACK_OR_SCREEN_ON`. Clipboard, UHID, `START_APP`, camera, display power, rotate, resize, scan-file, panel, and `RESET_VIDEO` opcodes are refused with `service_not_allowed`.
  - Single control-socket writer with monotonic event IDs, active geometry epoch validation, reliable `DOWN`/`UP`/`CANCEL`, per-`(pointer_id, epoch)` `MOVE` coalescing, and automatic release of pressed pointers/keys on disconnect while the lease generation is still held.
- **Revocation barrier & fail-closed teardown:**
  - `RevokeDataBarrier` closes media/input lanes and device video/control streams synchronously inside `HostBridge.Revoke`, ensuring zero newly admitted host writes after the barrier returns.
  - Teardown closes wrapper stdin and verifies exact absence of the server process (matching `com.genymobile.scrcpy.Server` + `scid=<scid>`, never bare PIDs) within 3 s, and at the end of the lease also of the jar path. If unconfirmed, the journal stays on disk, the slot is parked as `cleanup_pending`, and new screen sessions are refused until reattach reconciliation or `device-slot unpark <serial>` confirms absence.

## Wire Protocol (`device-slot-screen/1`)

Served over a per-lease `0600` AF_UNIX socket `<stateDir>/leases/<leaseID>/screen.sock` inside the `0500` per-lease directory:

- Framing: `[length: uint32 BE][type: uint8][body: length-1 bytes]`
- Record types:
  - `0x01` `hello` (JSON): `{protocol, rights, codec, epoch, width, height, device_name, initial_credits}`
  - `0x02` `video` (binary header + raw Annex-B): `[epoch:4][seq:8][pts_us:8][flags:1(config|key|snapshot)][capture_age_ms:4][annexb...]`
  - `0x03` `input` (JSON): `{id, epoch, op, ... , credit_seq}`
  - `0x04` `ack` (JSON): `{id, seq, ok, code, message, coalesced, echo_nonce}`
  - `0x05` `control` (JSON): `{op: "stream"|"shot"|"credit"|"echo", fresh, seq, nonce}`
  - `0x06` `end` (JSON): `{code, message}`

## CLI Usage

```sh
# Start a local screen session for an Android slot (prints JSON startup info with socket path)
device-slot screen serve --serial emulator-5554

# Inject input over screen.sock (returns after host control-socket write ack)
device-slot screen tap 540 1200 --serial emulator-5554
device-slot screen swipe 540 1800 540 600 --ms 300 --serial emulator-5554
device-slot screen key BACK --serial emulator-5554
device-slot screen text "hello" --serial emulator-5554

# Capture a screenshot from the cached GOP (or force a fresh epoch with --fresh)
device-slot screen shot -o screen.png --serial emulator-5554
device-slot screen shot -o screen.png --fresh --serial emulator-5554
device-slot screen shot -o screen.h264 --format h264 --serial emulator-5554

# Stream framed device-slot-screen/1 records or raw H.264 to a file or stdout
device-slot screen watch -o capture.dsscreen --frames 60 --serial emulator-5554
device-slot screen watch --format h264 --frames 10 -o clip.h264 --serial emulator-5554
```

On a lease, and for an iPhone or simulator on this Mac, the first input after the picture turned is refused as `superseded` when nobody has seen the turned picture: take a shot, then send it again (`docs/screen-wire.md` §4.1).

`screen shot` decodes cached config+GOP Annex-B frames to PNG using fixed-argv, PATH-resolved `ffmpeg`. When `ffmpeg` is absent from `PATH`, `screen shot` returns `dependency_missing` (exit 1) with a `--format h264` fallback hint.
