# `device-slot-screen/2` Wire Protocol Contract

`device-slot-screen/2` is the versioned dual-codec framing, media, input, and flow-control wire protocol spoken by `device-slot` over per-lease `screen.sock` AF_UNIX sockets, the screen lane of a remote lease (§4.8), and `screenui` WebSockets (`device-slot-screen.v2`). It carries H.264 Annex-B video (Android: `scrcpy-server`; iOS: an encoder on the Host) and, where an iOS Host has no H.264, the MJPEG video of `WebDriverAgent`, behind strictly validated, allowlisted input events with zero new record type numbers beyond `0x01`..`0x07`. `device-slot-screen/1` is removed with no compatibility path.

## 1. Transport Binding

- **Local socket path:** `<stateDir>/leases/<leaseID>/screen.sock`, permissions `0600`, inside the tool-owned `0500` per-lease directory (exported via `DEVICE_SLOT_SCREEN_SOCKET`).
- **WebUI WebSocket binding:** `ws://127.0.0.1:<port>/ws` with required WebSocket subprotocol `device-slot-screen.v2` plus `auth.<session-token>`.
- **Direction labels:**
  - `h2c`: Host (server) to Caller (client).
  - `c2h`: Caller (client) to Host (server).
- **Initial handshake:** Immediately after accepting a connection (or following transient `RecordStatus{state: "booting", boot_phase}` updates while a shutdown iOS simulator boots), the host sends one `RecordHello` (`0x01`) advertising `protocol: "device-slot-screen/2"`, granted `rights`, `codec` (`"h264"` or `"mjpeg"`), `platform` (`"android"` or `"ios"`), `device_kind` (`"physical"`, `"emulator"`, or `"simulator"`), supported `input` ops, active geometry `epoch` (`>= 1`), display `width`/`height`, optional `device_name`, `stream_gen`, and `initial_credits`. Clients MUST fail closed on any `hello` whose `protocol` is not `"device-slot-screen/2"`, whose `codec`/`platform`/`device_kind`/`input` is outside the closed sets, whose `epoch == 0`, or on any retrograde `epoch`/`stream_gen`. The codec changes only together with an advancing `stream_gen` (an iOS screen whose encoder failed goes on in MJPEG as a new capture, §6): a client mounts the decoder of the new codec then, and refuses another codec under the same `stream_gen`.
- **Stream vs. input-only connections:** A client may send `RecordInput` and `RecordControl` (`echo`, `shot`, `stream`, `credit`) immediately after reading `RecordHello`. Video frames are streamed only after the client sends `RecordControl{op: "stream"}` (live stream) or `RecordControl{op: "shot"}` (single-GOP H.264 or single-frame MJPEG snapshot).

## 2. Record Framing & Size Caps

Every record on the wire uses the following big-endian framing:

```text
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                        length (uint32 BE)                     |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|  type (uint8) |              body (length - 1 bytes) ...      |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
```

- `length` (`uint32` big-endian): byte count of `type` plus `body` (`1 + len(body)`).
- **Minimum length:** `1` (`length == 0` MUST be rejected).
- **Maximum record length (`maxWireRecordBytes`):** `8 * 1024 * 1024 + 64` (`8,388,672` bytes). Any record with `length > 8,388,672` MUST be rejected.
- **Non-video body cap (`maxControlRecordBody`):** For every `type != 0x02` (`RecordVideo`), `len(body)` (`length - 1`) MUST be `<= 65,536` (`64 * 1024`) bytes. Larger non-video records MUST be rejected.
- **Strict JSON decoding:** All JSON record bodies (`0x01`, `0x03`, `0x04`, `0x05`, `0x06`, `0x07`) are UTF-8 JSON objects decoded with unknown fields rejected (matching Go `json.Decoder.DisallowUnknownFields()`). Unsigned integer fields (`uint32`/`uint64`) MUST reject negative or fractional values, signed integer fields MUST reject fractional values, and 64-bit integer fields (`id`, `seq`, `credit_seq`, `nonce`, `echo_nonce`, `pointer_id`) MUST preserve full 64-bit integer precision (e.g., `BigInt` in JavaScript/TypeScript rather than IEEE-754 `Number`). Consumers SHOULD also reject top-level `null`, non-object payloads, and trailing tokens after the JSON object.

## 3. Record Types

| Type | Name | Direction | Body Encoding | Summary |
|---|---|---|---|---|
| `0x01` | `RecordHello` | `h2c` | JSON | Session metadata, rights, codec (`h264`/`mjpeg`), platform, device kind, input ops, active geometry epoch, dimensions, initial credits |
| `0x02` | `RecordVideo` | `h2c` | Binary header (25 B) + payload | H.264 Annex-B configuration/keyframe/delta packet, or one complete MJPEG JPEG frame (SOI..EOI, `<= 2 MiB`) |
| `0x03` | `RecordInput` | `c2h` | JSON | Typed allowlisted input event with monotonic `id`, `epoch`, and optional piggybacked `credit_seq` |
| `0x04` | `RecordAck` | `h2c` / `c2h` | JSON | `h2c`: input control-socket write ack or echo reply; `c2h`: standalone cumulative video credit |
| `0x05` | `RecordControl` | `c2h` | JSON | Subscription & session control: `stream`, `stop_stream`, `shot`, `credit`, `echo`, `release_inputs` |
| `0x06` | `RecordEnd` | `h2c` | JSON | Terminal stream/shot completion (`code: "ok"`) or session error/revocation |
| `0x07` | `RecordStatus` | `h2c` | JSON | Transient lifecycle/carrier status (`booting`, `switching`, `reconnecting`, `live`); never terminal, never an error |

Unknown record types MUST be rejected by consumers; on `c2h`, the host responds with `RecordAck{ok: false, code: "service_not_allowed"}`.

## 4. Record Schemas

### 4.1 `RecordHello` (`0x01`, `h2c`, JSON)

Sent immediately upon connection accept and again whenever the geometry or encoder configuration `epoch` changes, whatever the connection asked for:

- A connection that streams gets it with the picture: before the first frame of the new `epoch`.
- Any other connection (one that only takes shots, only sends input, or is idle) gets it as soon as the host knows (within 50 ms on the host), without asking for a picture. During a `shot` it waits for the shot's `RecordEnd`, because the shot may still be of the geometry before; that shot is delivered whole.
- An input that names the old `epoch` is refused with `superseded`. On a connection that does not stream, the new `RecordHello` comes before that `RecordAck`, so it is refused once and the next try needs no other picture. On one that streams, the `RecordHello` keeps its place before the first frame of the new picture, whatever is refused. (An input sent while a `shot` of the same connection is under way may be refused before that shot's `RecordEnd`, and the `RecordHello` follows the `RecordEnd`.)

A connection hears of each `epoch` at most once and never of an older one. The first `RecordHello` is always of the present picture.

**A screen that nobody has seen.** A caller that makes a connection for each command is told nothing of a turn between two of them, so its first input after it is refused, once:

- The `screen.sock` keeps the size that was seen last: in a keyframe of a stream or a complete `shot` that was written to any connection, or by a `RecordAck` that refused an input as `superseded`. The first size of a lease counts as seen. A new connection, a `RecordHello` and an `interrupted` answer show nobody anything. Such a record counts from the moment its last byte can be read, so whoever has read it may type at once, over a new connection too; one that was not written in full does not count.
- On a connection that was made while the picture had another size than that, an input is answered `RecordAck{ok: false, code: "superseded"}` and reaches no device, until the size has been seen.
- A capture that ends and starts again, before, with or after the turn (§4.8), changes nothing about this.
- A new capture may bring the same picture in another scale, for another route. Then `text`, keys and buttons go on, and only an input that names a place (`touch`, `scroll`, `tap`, `swipe`, `long_press`) is refused: its place is of the picture before.

This holds for a lease and for an iPhone or a simulator on this Mac, whose `screen.sock` is served in the same way. The `screen.sock` of an Android phone or emulator on this machine has one capture that never starts again and keeps no such note: a new connection there gets the present `RecordHello` and may type at once.

```json
{
  "protocol": "device-slot-screen/2",
  "rights": "interact",
  "codec": "h264",
  "platform": "android",
  "device_kind": "physical",
  "input": ["touch", "scroll", "key", "text", "back_or_screen_on"],
  "epoch": 1,
  "width": 1080,
  "height": 2400,
  "device_name": "Pixel 8",
  "initial_credits": 16,
  "stream_gen": "1"
}
```

| Field | JSON Type | Required | Description |
|---|---|---|---|
| `protocol` | string | yes | Must equal `"device-slot-screen/2"` (`"device-slot-screen/1"` is rejected) |
| `rights` | string | yes | Granted screen rights tier: `"view"`, `"interact"`, or `"debug"` |
| `codec` | string | yes | Closed enum: `"h264"` or `"mjpeg"` (iOS only) |
| `fallback` | string | no | Why an iOS screen is MJPEG and not H.264, only with `codec: "mjpeg"`. Closed enum: `"video_encoder_missing"` (`lend setup --ios` brings it) or `"video_encoder_failed"` |
| `platform` | string | yes | Closed enum: `"android"` or `"ios"` |
| `device_kind` | string | yes | Closed enum: `"physical"`, `"emulator"`, or `"simulator"` |
| `input` | string[] | no | Closed list of input ops supported on this device (omitted on `"view"` rights): Android `["touch","scroll","key","text","back_or_screen_on"]`; iOS `["tap","swipe","long_press","text","home","volume_up","volume_down","lock"]` |
| `epoch` | uint32 | yes | Active geometry/config epoch (`>= 1`); strictly increases on resize, encoder restart, mid-stream SPS/PPS change, or MJPEG SOF0/SOF2 dimension change |
| `width` | uint32 | yes | Active display width in pixels |
| `height` | uint32 | yes | Active display height in pixels |
| `device_name` | string | no | Sanitized device label (omitted when empty) |
| `stream_gen` | string | no | Stream generation: canonical decimal uint64 `>= 1`, no leading zeros. A new value means a new attachment of the same lease-scoped capture (see §4.8). Every remote host sends it, and a client echoes it on every lane-scoped record (§4.5) |
| `initial_credits` | uint32 | no | Baseline initial credit window advertised in the connect `hello` (`16` by default; for `mjpeg` the window of §6 at the preset's frame rate before an RTT is known; omitted or `0` on mid-stream epoch updates). Note: upon `op: "stream"`, the subscriber's actual wire credit window is sized from the RTT, the credit cadence and `targetFPS` (§6) and resized when `rtt_ms` is reported. |

### 4.2 `RecordVideo` (`0x02`, `h2c`, Binary)

Binary header of exactly **25 bytes** (all multi-byte integers are unsigned big-endian) followed immediately by the codec-specific payload (raw H.264 Annex-B NAL unit bytes when `codec == "h264"`, or one complete JPEG frame SOI..EOI `<= 2 MiB` when `codec == "mjpeg"`):

```text
Offset  Size  Field           Type        Description
------  ----  --------------  ----------  ----------------------------------------------------
0       4     epoch           uint32 BE   Geometry/config epoch for this packet (must be >= 1)
4       8     seq             uint64 BE   Strictly increasing session video sequence number
12      8     pts_us          uint64 BE   Presentation timestamp in microseconds (0 for config)
20      1     flags           uint8       Bitmask of video packet flags (see table below)
21      4     capture_age_ms  uint32 BE   Host capture age in ms (0 live; >= 0 cached/snapshot)
25      var   payload         []byte      H.264 Annex-B bytes (h264) or complete JPEG (mjpeg)
```

Bodies shorter than 25 bytes or with `epoch == 0` MUST be rejected. Video frames whose `epoch` exceeds the latest accepted `Hello.epoch` MUST fail closed; frames whose `epoch` is behind the latest accepted `Hello.epoch` are stale and MUST be discarded without forwarding or rendering.

#### Video Flag Bits (`flags`)

| Bit | Value | Constant | Meaning |
|---|---|---|---|
| `0` | `0x01` | `FlagVideoConfig` | H.264 only: packet carries standalone SPS/PPS Annex-B parameter sets (`pts_us == 0`). MUST NEVER be set on `mjpeg` frames |
| `1` | `0x02` | `FlagVideoKeyFrame` | Keyframe: for `h264`, IDR with current-epoch SPS/PPS prepended; for `mjpeg`, ALWAYS set on every complete JPEG frame |
| `2` | `0x04` | `FlagVideoSnapshot` | Packet was served as part of a `shot` response |
| `3..7` | `0xf8` | reserved | Must be `0` when emitted by v2 hosts |

### 4.3 `RecordInput` (`0x03`, `c2h`, JSON)

Sent by callers holding `"interact"` or `"debug"` rights (`"view"` refuses all input with `service_not_allowed`).

Common fields:

| Field | JSON Type | Required | Description |
|---|---|---|---|
| `id` | uint64 | yes | Strictly monotonic per-connection event ID (`id > last_accepted_id`, `id >= 1`) |
| `epoch` | uint32 | yes | Must equal the active geometry `epoch` (`>= 1`), else rejected with `superseded` |
| `op` | string | yes | One of `"touch"`, `"scroll"`, `"key"`, `"text"`, `"back_or_screen_on"` |
| `scrcpy_opcode` | uint8 | no | Optional explicit opcode check; validated against allowlist `{0, 1, 2, 3, 4}` |
| `credit_seq` | uint64 | no | Optional piggybacked cumulative video `seq` credit (zero extra message overhead) |

Operation-specific fields:

- **`op: "touch"`** (maps to `INJECT_TOUCH_EVENT`, opcode `2`):
  - `action`: `"down"` | `"up"` | `"move"` | `"cancel"` (required)
  - `pointer_id`: `int64` (default `0`)
  - `x`, `y`: `int32`, must satisfy `0 <= x <= width` and `0 <= y <= height`
  - `width`, `height`: `uint16` (defaults to current session `width`/`height` if `0`)
  - `pressure`: `float32` (defaults to `1.0` for `down`/`move` when `0`; forced to `0` for `up`/`cancel`)
  - `action_button`, `buttons`: `int32`
- **`op: "scroll"`** (maps to `INJECT_SCROLL_EVENT`, opcode `3`):
  - `x`, `y`: `int32` within `[0, width] x [0, height]`
  - `width`, `height`: `uint16` (defaults to current session dimensions if `0`)
  - `h_scroll`, `v_scroll`: `float32` in `[-16, 16]`
  - `buttons`: `int32`
- **`op: "key"`** (maps to `INJECT_KEYCODE`, opcode `0`):
  - `action`: `"down"` | `"up"` (required)
  - `keycode`: `int32` in `[0, 10000]`
  - `repeat`, `meta_state`: `int32`
- **`op: "text"`** (maps to `INJECT_TEXT`, opcode `1`):
  - `text`: non-empty valid UTF-8 string, `1..300` bytes
- **`op: "back_or_screen_on"`** (maps to `BACK_OR_SCREEN_ON`, opcode `4`):
  - `action`: `"down"` | `"up"` (required)

Any other `op`, or any `scrcpy_opcode` outside `0..4` (including `RESET_VIDEO` `17`, clipboard `8`/`9`, UHID `12..14`, `START_APP` `16`, display power `10`, rotate `11`, camera `18..20`, resize `21`, scan file `22`), is refused with `service_not_allowed`.

**Ordering, coalescing, and disconnect release:**
- `down`, `up`, `cancel`, `scroll`, `key`, `text`, and `back_or_screen_on` are strictly ordered and reliable.
- `touch` `move` events may be coalesced ONLY with a pending queued `move` for the exact same `(client, pointer_id, epoch)` when no reliable touch event intervenes; coalesced events receive `RecordAck{id, ok: true, coalesced: true}`.
- On client disconnect or orderly session close (while the lease generation is still held), the host automatically emits `cancel` for pressed pointers and `up` for pressed keys.

### 4.4 `RecordAck` (`0x04`, `h2c` & `c2h`, JSON)

```json
{"id": 1, "ok": true}
```

| Field | JSON Type | Direction | Description |
|---|---|---|---|
| `id` | uint64 | `h2c` | Input event `id` being acknowledged |
| `seq` | uint64 | `c2h` | Cumulative received video `seq` for standalone flow-control credit |
| `ok` | bool | both | `true` on success / credit ack; `false` on rejected input or control |
| `code` | string | `h2c` | Closed `device-slot` error code when `ok == false` |
| `message` | string | `h2c` | Human-readable error detail when `ok == false` |
| `coalesced` | bool | `h2c` | `true` if a `touch` `move` was coalesced into a later pending move |
| `echo_nonce` | uint64 | `h2c` | Echoed nonce replying to `RecordControl{op: "echo", nonce}` |
| `stream_gen` | string | both | `c2h`: the `Hello.stream_gen` a credit belongs to; `h2c`: the generation an interrupted request was sent under |
| `interrupted` | bool | `h2c` | `true` when the request was lost with a screen lane (`ok: false`, no `code`). It is not an error, but the outcome is **unconfirmed**: an input already handed to the device writer when its lane was lost may or may not have reached the device, and nothing retries it automatically. An input echoing an older `stream_gen` is never executed. An echo can be re-sent |

An input `RecordAck{id, ok: true}` means the host has written the encoded control message to the device's `scrcpy` control socket. It does **not** claim the visual effect has already appeared on screen.

**Input acks (v0.9.0 spec §14).** Discrete inputs (`touch` `down`/`up`/`cancel`, `key`, `text`, `clipboard`, `back_or_screen_on`, `rotate`) and every failure are acked at once. Continuous inputs (`touch` `move`, `scroll`) are coalesced and acked cumulatively: the host may hold an `ok` ack for a continuous input for one credit tick (80 ms direct, 250 ms relay) and drops it when any later ack is sent, so a client MUST treat an `ok` ack for `id = X` as confirming every earlier continuous input of the same `stream_gen` still pending. On a relay lane the caller-side proxy paces continuous inputs to at most 20 Hz (one per 50 ms), or 40 Hz (one per 25 ms) when the Host took a relay picture above 20 fps (for the whole lane, also after a slow route got the default picture back), summing coalesced `scroll` deltas (clamped to ±16) and keeping the latest `move`; a discrete input behind a held `move` releases it first and is never delayed.

### 4.5 `RecordControl` (`0x05`, `c2h`, JSON)

| `op` | Fields | Behavior |
|---|---|---|
| `"stream"` | `fresh` (optional bool) | Subscribes the connection to the live video stream. The first `stream` replays the current contiguous cached GOP (at most 120 frames) if it fits within the credit window; otherwise it triggers a rate-limited host `RESET_VIDEO` (`<= 1/s`) and delivers from the next keyframe. A `stream` sent while the connection already streams (a consumer that overflowed or resumed from a hidden tab) replaces only the video subscription: it keeps the in-flight credit, replays nothing, jumps to the next keyframe (`fresh: true` asks the host for one, deferred while a keyframe is still uncredited in flight), and never releases the connection's held inputs. |
| `"shot"` | `fresh` (optional bool) | Requests one current-epoch cached GOP (`FlagVideoSnapshot` set on each frame) followed by `RecordEnd{code: "ok"}`. When `fresh: false` and the cache is invalid, triggers rate-limited host `RESET_VIDEO` and completes on the next keyframe (including a same-epoch IDR if one arrives before the reset). When `fresh: true`, triggers rate-limited host `RESET_VIDEO` and waits strictly for a keyframe with `epoch >= current_epoch + 1`. |
| `"credit"` | `seq` (optional uint64), `rtt_ms` (optional uint32) | Advances cumulative video credit (`seq`) and/or updates the subscriber's RTT-sized wire credit window (`rtt_ms`). |
| `"echo"` | `nonce` (uint64) | Host immediately replies with `RecordAck{ok: true, echo_nonce: nonce}` for authenticated RTT measurement. |

Unknown `op` values return `RecordAck{ok: false, code: "service_not_allowed"}`.

Every `RecordControl`, `RecordInput`, and `c2h` credit `RecordAck` carries `stream_gen` (string), echoing the latest `Hello.stream_gen`. A remote lease's `screen.sock` refuses a record without it (`invalid_input`; an untagged credit is dropped). No record that echoes another generation acts on the current attachment: an input is answered `RecordAck{id, ok: false, interrupted: true}` and reaches no device, a stale `stream` or `credit` is dropped before it touches any subscription (the first `stream` of a connection may cross the hello of a new capture, and then subscribes to that one), a stale `shot` ends with `RecordEnd{code: "superseded"}`, and `echo` is still answered.

### 4.6 `RecordEnd` (`0x06`, `h2c`, JSON)

```json
{"code": "ok"}
```

| Field | JSON Type | Required | Description |
|---|---|---|---|
| `code` | string | yes | `"ok"` on normal `shot` completion, or a closed `device-slot` error code on termination |
| `message` | string | no | Optional terminal reason |

On live streams, any `RecordEnd` indicates the stream has terminated and the server will close the connection.

### 4.7 `RecordStatus` (`0x07`, `h2c`, JSON)

```json
{"state": "reconnecting", "path": "relay", "reason": "lane_lost"}
```

| Field | JSON Type | Required | Description |
|---|---|---|---|
| `state` | string | yes | `"booting"` (iOS simulator booting on Grant before initial `RecordHello`), `"switching"` (make-before-break path change in progress), `"reconnecting"` (the screen lane was lost with the lease alive), or `"live"` (the new attachment delivered its first keyframe) |
| `boot_phase` | string | no | Closed simulator boot phase enum (`"starting"`, `"booting"`, `"migration"`, `"ready"`, `"failed"`), permitted ONLY when `state == "booting"` |
| `path` | string | no | Committed carrier class: `"direct_lan"`, `"direct_p2p"`, `"turn_udp"`, or `"relay"` |
| `rtt_ms` | uint32 | no | Smoothed carrier RTT when known |
| `reason` | string | no | `"carrier_lost"`, `"lane_lost"`, `"planned_switch"`, `"degraded"`, `"upgrade"`, or `"recovered"` |

Every field is a closed enum; unknown values and unknown fields are rejected. A status record never ends the stream and never carries an error: consumers show it as transient state, keep the connection, and hold new input while the state is not `live`. It carries no address, candidate, URL, or credential.

### 4.8 Lease-scoped continuity (`stream_gen`)

A remote lease has one screen lane: a control stream (records in both directions) and one one-way stream per picture group, over the lease's transport. A network route that dies, stalls or changes ends none of them, so it is no event of this protocol. What can end below a lane that lives on is the **capture**. Each capture is one `stream_gen`.

1. A new capture starts when the route needs another picture tier or when the device side ended the old one. At most two run at once, and two only while the picture goes up.
   - **Tier.** A picture above the relay's ceilings is held for 800 ms when its direct route is lost, then starts over at the relay's tier: the gap of points 2 and 3. A stall of up to 650 ms starts nothing again. It goes up again once direct has served for 500 ms with a still screen and nothing pressed, or after 10 s in any case. TURN is of the relay's tier. That tier is 1024 px, 20 fps and 1 Mbit/s. The Caller may ask for up to 60 fps and 2 Mbit/s there (`relay_max_fps` and `relay_video_bit_rate` of `open_screen`). A relay or TURN route that falls 800 ms behind such a picture while it carries it (§6) gets the default back until the lease ends, so a slow route restarts the encoder once. A route that stands still and catches up keeps the picture it has. A picture asked within the relay's ceilings has one tier, and a route change within a tier restarts no encoder.
   - **Going up** shows no gap. The sharper capture starts beside the running one and takes over with its first keyframe: the Host sends its `RecordHello` and that keyframe with no `RecordStatus` before or after, and ends the old capture then. What the old capture still owed (an ack, a shot) the Host answers as in point 3. A device that fails to run two encoders is remembered for the lease; there the running capture ends first and the change is a gap.
   - **Device side.** When scrcpy-server died or its stream broke while the lease and the approved ADB transport are still up, the Host verifies the old capture's device cleanup and starts a new one, at most 3 times per 60 s; the next one ends the screen with `RecordEnd{code: "slot_offline"}`. An unverified cleanup ends it with `cleanup_pending`, and a device that comes back on another ADB transport is never re-adopted.
2. Where a capture ends before the next one begins, the Host says so with `RecordStatus{state: "reconnecting"}`. At every change it retires the old capture at the device writer before anything else writes: queued inputs are dropped, then every pointer and key the device received as pressed is released (pressed state follows accepted writes, never queued ones). A device write still in progress after 200 ms closes the control socket. A local connection's `release_inputs` is bound to the newest `stream_gen` it sent input under, so closing a connection that only had input on an older capture never releases the current one.
3. The Caller keeps `screen.sock` and every local connection open. It answers every input or echo it still owes as `interrupted` (an unconfirmed outcome, §4.4), ends a `shot` in flight or issued during the gap at once with `RecordEnd{code: "superseded"}` (retry after the next `RecordHello`), and drops video still queued from the old capture. Each local connection has its own bounded queue: one that stops reading drops media or is closed alone and never delays another.
4. The new capture advances `stream_gen` and sends `RecordHello`. A streaming connection then receives the config and a fresh IDR first (never a replay of the old GOP), then `RecordStatus{state: "live"}`. The wish to stream belongs to the lane: a client does not ask again. Consumers restart decoding on the new generation and keep new input held until a frame of that generation is presented (on a video element: a presentation submitted after that generation's first draw began).

**Picture groups.** Between Host and Caller a group is complete in itself: a `RecordHello` that names its capture and geometry, a keyframe, and the deltas that follow it, or a shot and its answer. The Host cancels a group whose delta has been blocked for 100 ms while a newer keyframe waits, never a keyframe under way. The Caller shows groups in order and drops what a newer one overtook. The Host also sends the `RecordHello` of a new `epoch` on the control stream, whether or not anybody streams, and before any `RecordAck` that refuses an input as `superseded`. It may come before or after a group that names the same `epoch`, and before a group of an older one: neither is an error, and the newest `epoch` counts. On the control stream itself the `epoch` of one `stream_gen` never goes back; a Caller ends a lane on which it does. Local connections see records in one stream, as in §3.

A first open that fails for the network before the Host answers is tried again for 2 min, and the waiting local connection gets its `RecordHello` when it succeeds. An answer from the Host (a refusal, or a `RecordEnd`) is final.

`RecordEnd` stays the only terminal record: it is sent for Stop, lease end, device loss, or a capture past its restart bound, never for a network route.

## 5. Epochs, SPS/PPS Prepend, and WebCodecs Integration

### 5.1 Epoch and Keyframe Rules

1. **Epoch transitions:** A session starts at `epoch = 1`. The host increments `epoch` whenever `scrcpy-server` emits a new session meta packet (orientation change, resize, or `RESET_VIDEO` restart) or when SPS/PPS bytes change after frames were already emitted in the current epoch. An iOS encoder answers a request for a keyframe within the epoch: a `shot` with `fresh` gets the first keyframe after the request that was made for it. On every epoch advance, every connection receives an updated `RecordHello` with the new `epoch`, `width`, and `height` (§4.1), and live subscribers enter `awaitingKeyframe` state until the new epoch's keyframe arrives.
2. **SPS/PPS prepend guarantee:** The host caches current-epoch SPS/PPS Annex-B bytes and prepends them to **every** forwarded keyframe (`FlagVideoKeyFrame`) unless already prefixed. Old IDRs are never replayed ahead of mismatched deltas.
3. **Contiguous GOP cache:** The host caches up to `2 MiB` (`2,097,152` bytes) starting from the current epoch's latest IDR. Overflow or any discontinuity invalidates the cache so late joiners and `shot` callers never receive a gapped GOP.

### 5.2 Feeding `@yume-chan/scrcpy-decoder-webcodecs`

Platform WebUI consumers SHOULD decode `RecordVideo` with `@yume-chan/scrcpy-decoder-webcodecs` (version-independent WebCodecs H.264 decoder; do **not** use `@yume-chan/scrcpy`'s protocol client, whose protocol stops at scrcpy 3.3.3).

`@yume-chan/scrcpy-decoder-webcodecs`'s `H264Decoder` expects a `{ type: "configuration", data: Uint8Array }` packet containing Annex-B SPS/PPS before any `{ type: "data", keyframe: boolean, data: Uint8Array }` packet, and automatically prepends `configuration.data` onto the first keyframe passed to `VideoDecoder`. Because `device-slot-screen/2` H.264 late joiners receive a cached `FlagVideoKeyFrame` (with prepended SPS/PPS) without a preceding standalone `FlagVideoConfig` packet, browser consumers MUST:

1. On `FlagVideoConfig` (`flags & 0x01`): if the decoder is already configured with identical parameter-set bytes for the current `epoch` and is not awaiting a keyframe, skip re-feeding the redundant config (because `@yume-chan/scrcpy-decoder-webcodecs`'s `H26xDecoder` resets `#configured = false` on every `configuration` packet and would reject a subsequent delta frame). Otherwise, feed `{ type: "configuration", data: frame.annexb }`, remember the configured SPS/PPS bytes and `epoch`, and set `awaitingKeyframe = true` until the next IDR arrives.
2. On `FlagVideoKeyFrame` (`flags & 0x02`): split leading Annex-B parameter-set NAL units (`nal_unit_type` `7` = SPS, `8` = PPS) from the remaining slice NAL units (`IDR`, etc.):
   - If leading SPS/PPS are present and the decoder is unconfigured, `epoch` changed, or the parameter-set bytes differ from the last configuration, feed `{ type: "configuration", data: spsPpsBytes }` first, then feed `{ type: "data", keyframe: true, data: sliceBytes }` (avoiding double-prepending SPS/PPS).
   - If the decoder is already configured with identical parameter sets for the current `epoch`, feed `{ type: "data", keyframe: true, data: frame.annexb }` (or `sliceBytes`).
3. On delta frames (`(flags & 0x03) === 0`): drop if the decoder has not yet received a keyframe for the current `epoch`; otherwise feed `{ type: "data", keyframe: false, data: frame.annexb }`.

See `tests/screen-browser/src/wire.ts` and `tests/screen-browser/src/consumer.ts` for the reference implementation.

## 6. Flow Control & Credit Semantics

The v0.9.0 input-to-glass pipeline (spec §12) keeps the picture live: a backlog is evicted to the freshest keyframe instead of queueing, and credit means *consumed*, not *received*.

- **Host video queue, decoupled from credit:** Each live subscriber has an evictable host queue of at most `16` frames and `512 KiB` of live video, on the relay at least 800 ms of it (`ceil(0.8 * targetFPS)` frames: `48` at 60 fps, `16` at the default 20), because a relay often stands still for a moment and then catches up; a keyframe at its head that alone exceeds `512 KiB` does not count against that cap, so a valid oversized IDR is queued alone and reaches the wire rather than being evicted by its own first delta, while every keyframe that fits counts like any frame; a frame older than `100 ms` in it counts as pressure. Frames are charged to the wire credit window only when popped for the wire. Contiguous deltas behind one keyframe that is on the wire and not yet credited may exceed that frame cap up to the video of the host's 4 s busy bound (`targetFPS * 4`, at most `240` frames; the byte cap still applies), so a large IDR on a slow link serializes once instead of resetting. On backlog, a keyframe jumps the queue (the queued deltas are dropped and it is queued alone); a delta that no longer fits drops the queue, marks the subscriber `awaitingKeyframe`, and requests a rate-limited host `RESET_VIDEO` (`<= 1/s`, deferred while a keyframe is in flight). Cached-GOP replay frames do not count against the queue.
- **Falling behind:** A frame that leaves the host queue has waited there for some time. By how much longer than the frame before it is what the path fell behind the picture, and a shorter wait takes it back, down to zero. Where no frame left for `300 ms` or more the path stood still, and that counts for at most `100 ms`. A path that catches up after a stall takes back more than that, so stalls never add up, however often they come, while a path that is too slow adds a little with every frame. A keyframe is compared with nothing, because it may have replaced what waited before it. Where hardly more than keyframes leave, three overflows of the queue count as `800 ms`, each with a credit since the one before and none with a delta in between that waited less than `100 ms`. At `800 ms` on the relay or on TURN the picture is too much for the path (§4.8); what was added on a direct route is forgotten.
- **Wire credit window:** `clamp(ceil((rtt + cadence + 50 ms) * targetFPS) + 2, 4, max(targetFPS, 4))`: the RTT plus one credit cadence plus consumer slack, capped at one second of video in flight. For MJPEG, `targetFPS` is the frame rate of the preset. An unknown RTT assumes `150 ms`. A streaming client SHOULD measure RTT with `RecordControl{op: "echo", nonce}` and report it via `RecordControl{op: "credit", rtt_ms}`.
- **Consumed watermarks:** A client credits the cumulative `seq` it has *consumed* (decoded and handed to presentation, or dropped on its way to the next keyframe), never merely received. Local clients report the watermark every `2` frames or `40 ms`, whichever comes first, through:
  1. `RecordInput.credit_seq` (piggybacked on input messages; zero extra frames), or
  2. standalone `RecordAck{seq, ok: true}` or `RecordControl{op: "credit", seq}`.
- **One WAN credit issuer per path:** On a remote lease the caller-side proxy is the only credit issuer toward the Host. It credits the minimum consumed watermark over the local connections that stream (a local connection that reports no watermark counts what its socket writer accepted), at a path-paced cadence: `80 ms` on QUIC, `250 ms` on relay (at most 4 standalone credits per second). Each local connection holds at most `8` queued records; on overflow the proxy evicts that connection's video to the next keyframe and counts the evicted frames as consumed, and a connection that reports watermarks but makes no progress for `1 s` is evicted the same way. A connection that stopped reading asks the Host for no fresh keyframe until it reads again.
- **Clamping:** Credits above the host's `lastSentSeq` are clamped to `lastSentSeq`; a client cannot pre-credit unsent frames.
- **Generations:** Credits are counted per stream generation. A credit echoing another `stream_gen` is dropped, and a client resets its credit pacer and watermark when `Hello.stream_gen` changes.
- **iOS capture:** Each capture is H.264 when the Host has an encoder for the device, under the ceilings of its tier like an Android one. A simulator's encoder is idb's `sim-video`, which encodes what changes and sends nothing while the screen is still; below 60 fps it is stopped between two frames, so that each shows the screen as it is when it is due and none waits in a queue. Without it, and for a physical iPhone, the encoder works on WebDriverAgent's screenshots: WebDriverAgent sends as many a second as the tier allows, scaled as for the MJPEG of the tier (50, and 33 where the picture is at most 1024 px), and the Host turns each upright as its EXIF says, makes it smaller where it is above `max_size`, and encodes the newest one whenever the encoder is free. A JPEG that repeats the one before it is no frame, so a still screen sends nothing; a request for a keyframe encodes the last picture again. A picture that the encoder drops to keep its bit rate is encoded again until it, or a newer one, is sent. Without an encoder, when it sends no first frame within 12 s, and after it ended by itself twice in a lease, this and every later capture of the lease is MJPEG, and its hello says why (`fallback`). Every input goes through WebDriverAgent under either codec.
- **MJPEG host sender & browser renderer (`codec: "mjpeg"`):** Each MJPEG subscriber has a strict depth-1 latest-frame mailbox popped directly by the video writer at the network write seam (newer frames overwrite unsent frames and increment the drop counter; byte-identical consecutive frames are skipped with a 1 Hz keepalive). At the start of each capture the host applies the preset of its tier via WDA `/appium/settings` (`direct_lan`: 60 fps / q60 / scale 50; `direct_p2p`: 60 fps / q45 / scale 50; `turn_udp` & `relay`: 20 fps / q30 / scale 33; 60 is the most that WebDriverAgent takes, so on a direct way the device's own screenshots are the limit), failing closed on screen-only `RecordEnd` if the preset cannot be applied; a new capture starts with the next complete JPEG, never with one from before. WebDriverAgent encodes a scaled screenshot at quality 90 or above, so the host encodes a picture again when it takes it from the mailbox, at the preset's quality of the path that serves at that moment (a direct route may move between `direct_lan` and `direct_p2p` under one capture), and keeps its EXIF (orientation) and ICC segments; on `direct_lan` it goes as it came; the 1 Hz keepalive of a still screen and a `shot` carry the JPEG as it came. The browser mounts its renderer lazily on `Hello.codec`: for `mjpeg`, `VideoDecoder` is never instantiated, a single `MJPEGDecoder` draws onto Canvas2D (`getContext("2d", {alpha: false, desynchronized: true})`) with at most 1 `createImageBitmap` in flight globally across generations plus 1 latest-pending slot, closes every `ImageBitmap` in `finally`, discards stale epoch/generation frames, and performs zero pixel readback.
- **Browser decoder (H.264):** The page's H.264 decoder holds at most `2` frames in the WebCodecs decode queue and at most `4` submitted and not yet output; up to `120` received frames wait in front of it (one bootstrap replay). On overflow it drops to the next config or keyframe, a keyframe behind waiting frames jumps them, outputs are tagged by generation, and a visibility resume asks for a fresh keyframe. Production code does no synchronous pixel readback.

## 7. Error Codes & Transport Failure Semantics

### 7.1 Transport-level Framing vs. JSON Record Errors

- **Framing violations** (length `0`, length `> 8,388,672`, non-video body `> 65,536`, truncated reads): the host closes the connection directly without sending `RecordAck`.
- **Malformed `c2h` `RecordAck` JSON:** silently ignored by the host (`server.go`).
- **Malformed `c2h` `RecordInput` or `RecordControl` JSON:** the host replies with `RecordAck{ok: false, code: "invalid_input"}` (note: Go's `DecodeJSONRecord` uses `json.NewDecoder` on the first JSON value, while strict consumers also reject trailing tokens and non-object payloads).
- **Unknown `c2h` record type or unknown `control.op`:** the host replies with `RecordAck{ok: false, code: "service_not_allowed"}`.

### 7.2 Wire `RecordAck.code` and `RecordEnd.code` Values

`RecordAck.code` (when `ok: false`) and `RecordEnd.code` (when not `"ok"`) reuse the closed `device-slot` error code enum (`internal/envelope/envelope.go`):

| Code | Wire Surface | Typical Occurrence |
|---|---|---|
| `"ok"` | `RecordEnd` | Normal completion of a `shot` request |
| `"invalid_input"` | `RecordAck` | Malformed `input`/`control` JSON, unknown JSON field, negative/fractional unsigned integer, non-monotonic `input.id`, out-of-bounds coordinates, invalid action/keycode, empty or >300 B text |
| `"service_not_allowed"` | `RecordAck` | Input on `"view"` rights, disallowed `op` or `scrcpy_opcode`, unknown `control.op`, or unknown `c2h` record type |
| `"superseded"` | `RecordAck`, `RecordEnd` | `input.epoch` does not match active geometry `epoch` (re-read latest `RecordHello` and retry), or nobody has seen the present picture (§4.1; look at it, then retry); on `RecordEnd` of a `shot`, the screen lane is reconnecting or the shot echoed an old `stream_gen` (retry after the next `RecordHello`) |
| `"preempted"` | `RecordEnd`, `RecordAck` | Lease revoked or preempted by host owner; zero further host writes occur after barrier |
| `"lease_expired"` | `RecordEnd`, `RecordAck` | Lease TTL expired or session closed cleanly |
| `"slot_offline"` | `RecordEnd` | Device disconnected or `scrcpy-server` video stream ended unexpectedly |
| `"screen_budget_exhausted"` | `RecordEnd` | Screen channel reached byte or frame budget ceiling; lease stays active |
| `"internal"` | `RecordEnd`, `RecordAck` | Unexpected host or transport error |

Note: `capability_unsupported` (protocol mismatch or invalid rights tier) and `cleanup_pending` (unconfirmed device teardown / parked slot) are host/CLI lifecycle errors returned by `StartSession`, `Dial`, or post-`RecordEnd` teardown (`CloseWithReason`); they do not normally arrive as mid-stream `RecordEnd.code` values on an already-established session.

## 8. Conformance Vectors

Shared binary conformance vectors live at [`internal/screen/testdata/wire_vectors.json`](../internal/screen/testdata/wire_vectors.json) and are verified byte-for-byte in both languages:

- **Go:** `go test -race -count=1 ./internal/screen/...` (`internal/screen/wire_conformance_test.go`)
- **TypeScript:** `cd tests/screen-browser && npm run test:conformance` (`tests/screen-browser/test/wire_conformance.test.ts`)

Both suites assert exact byte-level encode/decode round-trips for all 6 record types (including 64-bit `seq`/`pts_us` values above `2^32`) and strict rejection of every malformed framing, size-cap, short-video-body, unknown-JSON-field, and invalid-record negative vector.
