# H.264 for the iOS screen: DeviceKit evaluated

Recorded on 2026-12-24. Nothing in device-slot changed for this. Adopting any
dependency named here is est9's decision.

## Conclusion

Do not move the iOS screen to DeviceKit.

- The endpoint is gone. `GET /h264` was deleted from `mobile-next/devicekit-ios`
  on 2026-05-24 and no release since 0.0.19 has it, although the README of
  0.0.38 still documents it. Its successor, `mobile-next/devicekit-ios-h264`, is
  a ReplayKit broadcast app. That app does not work on a simulator, and on a
  phone somebody or something has to press a consent button for each broadcast.
- The last version with the endpoint is slower than what device-slot has: 33
  pictures a second against 56 from WebDriverAgent, on the same simulator and
  scene. Both take XCTest screenshots, one after the other.
- Everything since that day is under FSL-1.1, which does not fit a tool that does
  much the same thing. The last release with the endpoint, 0.0.18, is Apache-2.0.

H.264 itself is worth having. At the relay's size a picture is 63.6 KiB as
WebDriverAgent makes it and about 21 KB after device-slot has encoded it again for
the relay (`ios-picture.json`: 399 KB/s for 18.7 pictures a second). In H.264 it is
1 to 2 KiB. Two ways to it need no DeviceKit:

- **Simulators:** `sim-video`, a tool in the idb 1.8.0 release (MIT). It gave 60
  pictures a second at 1 Mbit/s, showed a change of the screen 12 ms after it
  happened (WebDriverAgent: 32 ms), needs no runner in the simulator and opens no
  network socket.
- **Phones:** keep WebDriverAgent as the source and encode its pictures on the
  Host. VideoToolbox on the Mac brought the simulator's pictures from 63.8 to 2.2
  KiB each at the relay's size (1 Mbit/s at 55 a second), with less than 2 ms of
  work for each.

The recommendation is to try `sim-video` for simulators first. The page already
decodes H.264 for Android; the wire would have to allow `h264` for iOS.
WebDriverAgent stays either way, because taps go through it.

## Numbers

One iPhone 17 simulator with iOS 27.0, one scene, medians of the runs. "Half" and
"third" are the sizes device-slot asks for on a direct way and on the relay.

| Source | Size | Runs | Pictures/s | First picture | Screen to Host | KiB/picture | Mbit/s |
|---|---|---|---|---|---|---|---|
| WebDriverAgent MJPEG, half | 603x1311 | 4 | 55.9 | 275 ms | 35 ms | 123.2 | 56.4 |
| DeviceKit 0.0.18 `/h264`, half | 602x1310 | 5 | 33.4 | 61 ms | 48 ms | 8.0 | 2.2 |
| DeviceKit 0.0.18 `/h264`, its defaults | 602x1310 | 5 | 28.4 | 54 ms | 52 ms | 16.6 | 3.8 |
| idb 1.8.0 `video_stream`, half | 604x1312 | 5 | 60.0 | 695 ms | 17 ms | 5.1 | 2.5 |
| `sim-video` 1.8.0, half | 604x1312 | 5 | 60.0 | 509 ms | 11 ms | 8.0 | 3.9 |
| WebDriverAgent MJPEG, third | 398x866 | 4 | 55.8 | 44 ms | 32 ms | 63.6 | 29.1 |
| DeviceKit 0.0.18 `/h264`, third | 396x864 | 5 | 35.1 | 51 ms | 43 ms | 2.0 | 0.6 |
| idb 1.8.0 `video_stream`, third | 398x866 | 5 | 60.0 | 141 ms | 17 ms | 1.1 | 0.5 |
| `sim-video` 1.8.0, third | 398x866 | 5 | 60.0 | 384 ms | 12 ms | 2.0 | 1.0 |

The columns compare speed and size, not looks: the encoders were not set to the
same quality.

"First picture" is not measured from the same point. For the two HTTP servers it
runs from the connection to a runner that is already up. For idb it includes the
start of the client process, and for `sim-video` the start of the whole tool. The
first request after a DeviceKit launch took 321 ms (236 to 450).

What the streams contain:

- DeviceKit: Constrained Baseline, SPS and PPS in front of every keyframe, a
  keyframe every 60 pictures when 60 a second are asked for. Because only 33 come,
  that is one every 1.8 s. At its defaults it is every 30 pictures, 1.05 s.
- idb: High, SPS and PPS with every keyframe, one about every 4 s.
- `sim-video`: High, one keyframe in the 6 s of each run, as asked (10 s).
- None has B-frames, and ffmpeg decoded every picture of every run without an
  error.

DeviceKit sent 2.2 Mbit/s where 4 were asked, and 0.6 where 1 was. In its source it
stamps the pictures as if all 60 a second came. The sizes fit that: 4 Mbit/s are
8.1 KiB a picture at 60 a second and 16.3 at the 30 of its defaults, 1 Mbit/s is
2.0, and only 33 to 35 pictures come.

What holds DeviceKit back is the work in the runner, not the screenshots. Its own
`/mjpeg` sent 53.3 pictures a second (median of 3 runs) at full size, where 0.0.18
passes the screenshot on as it came, and 36.8 at half size, where it scales each
one before it takes the next. `/h264` also decodes, scales and converts each one
before it takes the next.

The pictures of the WebDriverAgent runs were afterwards encoded on the same Mac
with ffmpeg's `h264_videotoolbox` (hardware only, no B-frames, medians of 4 runs):

| Pictures | Asked | KiB/picture before | after | Work for each picture | SSIM against the JPEG |
|---|---|---|---|---|---|
| half | 4 Mbit/s | 118.4 | 8.9 | 2.2 ms | 0.995 |
| half | 1 Mbit/s | 118.4 | 2.3 | 2.2 ms | 0.984 |
| third | 1 Mbit/s | 63.8 | 2.2 | 1.6 ms | 0.991 |
| third | 600 kbit/s | 63.8 | 1.4 | 1.5 ms | 0.986 |

The work is the time of the whole ffmpeg run, with its start and the decoding of
the JPEGs, divided by the pictures. It is throughput on files. What a live encoder
adds in latency was not measured. ffmpeg only stood in for an encoder here.
device-slot is built without cgo, so it cannot call VideoToolbox itself and would
need a helper process. Which one was not looked at.

## How the frames are made

Read in the source, except where it says that it was run.

- **`devicekit-ios` up to 0.0.18.** An XCTest runner asks the test daemon for a JPEG
  screenshot, decodes it, scales it and gives it to VideoToolbox, and only then
  asks for the next one. On a phone it needs what WebDriverAgent needs: a runner
  signed with a developer team. It asks for no broadcast consent. It was run on
  the simulator, where it listened on 127.0.0.1 only.
- **`devicekit-ios` since 0.0.19.** The routes are `/ws`, `/rpc`, `/health`,
  `/shutdown` and `/mjpeg`.
- **`devicekit-ios-h264`.** A host app and a ReplayKit broadcast upload extension,
  so two bundle identifiers to sign. iOS shows its picker, and the broadcast starts
  when the button there is pressed. The vendor's own CLI presses it with its
  XCTest runner, so an unattended phone needs that runner too. The video goes to
  TCP port 12005 on the phone's loopback. When the user taps the red recording
  pill, the broadcast pauses and no more pictures come.
- **ReplayKit on a simulator, run.** The app was built, installed and launched, and
  its button was pressed by the app itself and by one injected touch. ReplayKit
  logged `RPSystemBroadcastPickerView buttonPressed:` and nothing after it. No
  picker appeared, no `replayd` was among the simulator's services, and nothing
  listened on port 12005. So there are no numbers for it.
- **The vendor does not use DeviceKit for simulators either.** Since 1.0.29 its CLI
  streams them with a macOS tool that reads the simulator's screen through
  CoreSimulator and encodes it on the Host, which is also how idb works.

## Licence

This is a reading by an engineer, not legal advice.

- **`devicekit-ios` 0.0.10 to 0.0.18: Apache-2.0.** The next commit, `5f17f66` of
  2026-05-24, replaces the licence with FSL-1.1 and changes no other file. The
  commit after it, eight minutes later, deletes `/h264`. No release ever had both
  the endpoint and FSL-1.1.
- **`devicekit-ios` since 0.0.19, and all of `devicekit-ios-h264`: FSL-1.1 with
  Apache-2.0 as the future licence** (SPDX `FSL-1.1-ALv2`). The file is not the
  published text word for word: the paragraph that limits liability is missing and
  the grant of the future licence is worded differently. A lawyer should read that
  file, not the SPDX entry.
- **The future licence** starts for each version two years after that version became
  available: 2028-11-13 for `devicekit-ios` 0.0.38, 2028-09-19 for
  `devicekit-ios-h264` 1.0.3.

FSL-1.1 allows every purpose except a competing use, which is offering the software
to others in a commercial product or service that replaces it, replaces another
product of the licensor that uses it, or does substantially the same. device-slot
shows and controls phones and simulators, as the licensor's own CLI does, so only
the word "commercial" stands between device-slot and that exclusion. For
device-slot this means:

- **Calling** a DeviceKit that the user installed: device-slot passes on no copy.
  The user needs the right to use it, and has it for internal use.
- **Downloading** it on the user's machine: the user gets the copy from the
  licensor, but device-slot arranges it. It is defensible while device-slot is not
  commercial, and every company that builds a product on device-slot takes over the
  question.
- **Bundling** it: device-slot would redistribute it, must ship its terms, and could
  no longer call the whole package open source.

0.0.18 may be called, downloaded and bundled under Apache-2.0. But it is abandoned,
and it contains files under Facebook's BSD licence without the notices that 0.0.38
adds. idb is MIT.

The device-slot repository has no licence file of its own at `4b66639`. That should
be settled before anything is bundled.

## How it was measured

- Versions: `devicekit-ios` at `9562f3a` (tag 0.0.18), built from source with
  Xcode 27.0 for the simulator; its newest commit is `cba819d` (0.0.38).
  `devicekit-ios-h264` at `015f93b`. idb 1.8.0 from its GitHub release, checked
  against the published SHA-256. WebDriverAgent v16.15.3 as device-slot builds and
  starts it.
- Xcode 27 no longer puts XCTest into a runner, so 0.0.18 was packed with the
  `patch-runner.sh` of 0.0.38. Its code was not changed.
- The scene is `tests/ios-picture/Scene.swift` with one addition: every 0.73 s the
  band changes its colour and the app writes the time into a file. The simulator
  and the Host share a clock, so "screen to Host" is the time from that change
  until the last byte of the first picture that shows it had arrived. No tap is in
  it, and no network, decoder or browser.
- Five rounds, every source in turn, 6 s a run on an Apple M5 Pro. Each round began
  when the CPU was at least 55 percent idle. The rate and the bytes leave out the
  first second. One start of WebDriverAgent failed (its answer about the window
  size timed out), so it has four runs.
- idb was driven through its Python client over a Unix socket, with the request
  that `idb video-stream --format h264` makes. With its default the companion would
  open a TCP port.
- The simulator lived in a throwaway device set and was deleted afterwards.
- `docs/evidence/ios-picture.json` measured WebDriverAgent alone at 55.9 (half) and
  55.4 (third) pictures a second, which agrees with the table. Its 52.6 and 18.6
  are whole leases with a browser at the end and cannot be compared with this
  table.

## Limits and what was not verified

- No phone was touched. What is said about phones comes from the source, and a
  phone's screenshots may come at another rate than a simulator's.
- While `/h264` ran, the DeviceKit runner logged an error for its pictures,
  `CVPixelBufferCreate returned err -6680`. What it costs was not determined, so
  0.0.18 may be faster on an older iOS than on 27.0.
- No H.264 source was put behind device-slot's screen session, relay or page. The
  gain on a lease is therefore not measured.
- On a Mac under very heavy load, before the rounds, the first `/h264` request once
  got no byte within 10 s. It did not happen again in five fresh starts, and the
  cause is not known.
- `sim-video` and idb use Apple's private CoreSimulator framework, and the release
  needs macOS 15. Another Xcode can break them. How `sim-video` behaves when the
  simulator rotates, shuts down or shows a still picture was not tried.
- The command `idb video-stream` itself was not run, because its client takes only a
  host and a port.
