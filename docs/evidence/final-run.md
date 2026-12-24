# Everything since v2.3.0: what works, what missed, what was not shown

One phone session on 2026-12-24 (07:47 to 08:14, 27 minutes) and one full run of every suite on the final code. The Pixel 9 hung on a second Mac and lent from there; this Mac borrowed. The deployed broker carried the relay, except in the rows with a 400 ms round trip. The build on the phone was `18b777d`; the fix of the relay start came after it. Figures: [final-run.json](final-run.json), [relay-picture.json](relay-picture.json).

## In short

Nothing broke: no command, transfer or picture of any lease ended before its time, and every upload arrived whole. v2.3.0 and this build work with each other both ways. With the default setting the picture is as good as that of v2.3.0, and the relay leases that started took 5.7 s in the median, against 6.2 s. One did not start.

Three rows missed their number:

| Missed | Number | What a user notices |
| --- | --- | --- |
| Start of a relay lease | 1 start of 21 failed; 0 of 20 with v2.3.0 | `borrow` ends with `broker_unreachable` after about 24 s; the next try works |
| Relay at 60 pictures a second, 400 ms round trip | 29.4 of 30 | a drag slightly less smooth than asked for |
| Relay at 60 pictures a second, deployed broker | 24.3 of 30 | a drag that is visibly less smooth than asked for; the default asks for 20 |

The last two concern only who passes `--relay-max-fps 60 --relay-bit-rate 2000000`.

## What works, on the Pixel 9

| | This build | v2.3.0 in the same session | Leases |
| --- | --- | --- | --- |
| v2.3.0 lends, this build borrows (direct and relay) | everything carried | | 4 |
| This build lends, v2.3.0 borrows (direct and relay) | everything carried | | 4 |
| Picture on the direct route | 59.7 a second | 59.7 | 3 each |
| Picture on the relay, default setting | 20.1 a second | 20.0 | 3 each |
| Median start of a relay lease | 5.7 s | 6.2 s | 20 each |
| Drag on the relay, default setting, 400 ms round trip | 18.8 a second | 18.9 | 5 each |

Beside the picture ran commands, uploads with a check of their hash, and one long command. The rows with a 400 ms round trip went through a broker on this Mac behind a fixed delay.

## What missed, and why

### The start of a relay lease

**The rate, both versions.** In the session 1 of 21 starts of this build failed and 0 of 20 of v2.3.0. Afterwards each build started 60 leases over the deployed broker, in turn, with an emulator on this Mac: none failed, and 17 of each took more than 5 s. Of these 34 slow starts 31 fell into the same two periods of about three minutes. Outside of them the median was 2.8 s, against 3.3 s with v2.3.0. One failure in 21 does not show a difference between the builds.

**The cause is not proven.** Only the code `broker_unreachable` was kept, not the message, so the step that failed is not known. The claim returned after about 24 s, so it did not fail at once. That time fits the 20 s that a lease gives the relay to come up. Whether a retry would have helped is open.

One mechanism that fits is in the code of both builds. A relay lease opens six connections. When the broker's answer to one of them got lost, that one was tried again only after 20 s, and the start was over. With one request of eight unanswered, 109 of 200 simulated starts failed with either build.

Connections from this Mac do fail at times. In 40 minutes of bare WebSocket probes without device-slot, an hour after the session, 52 of 280 from this Mac failed and none of 300 from the other, at the same time and through the same broker. Nearly all of them ended with a closed TLS connection. Which part of the way is at fault was not isolated. The slow periods above are not fully explained by it: during the second one no probe failed.

**What was done.** The first unanswered request is given up after 5 s and made again. Of the same simulated starts 25 of 200 fail now (`59f2a83`), and 84 take more than 5 s: the second request gets the full 20 s, so that a broker that is only slow still gets through, and a start fails when that one is lost too (so in all 25, run again with a trace). This was not measured on the phone.

### Longer waits for a relay picture

The row met its number, but the longest wait for a picture was 374, 951 and 981 ms with this build and 384, 407 and 435 ms with v2.3.0. Three leases each prove nothing, so both builds were compared without the phone. **No sign was found that this build stalls more often.**

| Simulated line, 12 leases each | Waits over 400 ms a lease | Longest wait, median | Longest of all |
| --- | --- | --- | --- |
| Steady | 0 and 0 | 59 and 55 ms | 60 and 60 ms |
| Stands still for about 0.3 s now and then | 5.1 and 5.0 | 500 and 503 ms | 803 and 806 ms |
| Stands still for about 0.8 s now and then | 11.6 and 11.8 | 1542 and 1356 ms | 2930 and 1718 ms |

The first figure is this build, the second v2.3.0. Three more lines with little bandwidth look alike. With the longest stalls this build had one wait of 2.9 s; one round cannot say whether that is more than chance.

On an emulator, 23 and 22 leases, the median longest wait was 142 and 140 ms. The three longest of all, 506 to 602 ms, were this build's, all while other work loaded this Mac (load 23 to 36).

Waits of about a second on the phone would fit the lending Mac's way to the broker, where one echo in a hundred took more than 1.0 s an hour later. What caused those two was not recorded.

### 60 pictures a second over the relay

The direct route showed 59.7 a second on the same phone, so the phone and its encoder can do it. Neither cause is fully isolated.

- **400 ms row, 29.4.** The way between the two Macs delivers unevenly: 12 % of small messages arrive together with the one before. Moves of the finger that arrive together leave fewer pictures to show. In the simulation that takes a drag from 39.9 to 35.3 pictures a second. An emulator on this Mac showed 38.7 to 52.5 in the same row. The rest of the difference is unexplained.
- **Deployed row, 24.3.** The lending Mac's way to the broker is a likely contributor: 23 % of its echoes took more than twice the median, against 0.5 % from this Mac. An emulator behind a relay that stands still for 0.2 to 0.8 s every two seconds shows a median of 22.7. One lease with an emulator on this Mac as the lender showed 39.3 through the same broker. Every lease on the phone may have restarted its encoder, two of them more than once; why is not known.

No bound was changed, and nothing was tuned.

## The one full run

On 2026-12-24 from 13:29 to 14:54, at commit `1495333`; what came after it changes only `docs/`. **Every suite passed, each run once.** The Mac was quiet: load 2.6 to 6.5 at the start and the end of each suite, with one short peak of 10 from the tests themselves.

| Suite | What it is | Result | Time |
| --- | --- | --- | --- |
| `quic-patch` | the patched QUIC library against its own tests | passed | 19 s |
| `gate` | `make gate`: every test under the race detector, the timed ones again without it, 424 checks of the commands | passed | 38 min |
| `all-tests` | every Go test without the race detector | passed | 24 min |
| `reentry-record` | the way back to a direct route, five leases a row | passed | 3 min |
| `browser` | 141 tests of the three pages | passed | 67 s |
| `worker` | 113 tests of the relay on Cloudflare | passed | 31 s |

Benchmarks and the tests that start a real simulator stay off by default, here too. One more test skipped itself: `TestDistScriptReproducible` wants a clean checkout, and the record of the run had just been written into it. It ran alone right after the run, on the clean commit `2558946`, whose code is the same, and passed: two builds of the release archives are identical byte for byte.

The tests that once failed on a busy Mac ran 20 times each under the race detector on two processors:

**17 tests, 340 runs, no failure.** The load rose to 22, nearly all of it from these tests. Their names are in [final-run.json](final-run.json), under `load_tests`.

It was the third attempt. The first two failed in tests, not in the product. The tests were repaired, and every suite above ran again on the final commit.

- **First, `ba2aaeb`.** Five tests failed. Four of them timed the first run of a program they had just written. macOS asks Apple about each new program and holds it back for up to 3 s when no answer comes: `screen serve --detach` then took 6.9 s and `lend offer` 2.8 to 3.8 s, against the promised 2 s. The fifth waited for a slot to be free that the next in line may take at once.
- **Second, `59f2a83`.** One test failed on a quiet Mac: it took a process that was already exiting for one that had survived a stop. Three of the load tests failed while other programs used the Mac (load 15 to 40): `TestScreenServeDetachWithUI` 3 of 20, `TestLendOfferHoldsNoCallerDescriptor` and `TestLendGUIUnattendedPickerEndToEnd` 1 of 20 each. The browser suite passed, and the record misread its last line.
- An earlier round of the load tests was stopped because other programs held the Mac at a load of up to 71. Four processes of `TestReentry` had failed in it.

**The 2 s of `--detach` are measured after each program has run once.** Without that, 15 fresh copies of `device-slot` answered `lend offer` in 713 to 754 ms on a quiet Mac. On a Mac that cannot reach Apple, the first command after an install or an upgrade can take up to 3 s longer. That is macOS, and device-slot does not change it.

2 s are judged without the race detector, in the gate and in the run of all tests. Under the race detector they are only logged.

## What was not shown

- **A real iPhone.** The iOS picture was measured on a simulator (52.6 pictures a second on a local network, 18.6 on the relay, [ios-picture.json](ios-picture.json)). A device needs est9.
- **A cut or filtered direct path, and a lost network, on real networks.** est9 cancelled those rows; no Mac was taken offline. `TestMatrix` and `TestReentry` cover them in simulation.
- **The stages of a press**, from the click to the picture. The recording was cancelled, and none of its three candidates is in.
- **The repair of the relay start on a phone.**
- **The start of a relay lease on an uplink of 1 or 0.5 Mbit/s**, last measured before Goal 08's final fixes.
- **A second phone.** Every row used the Pixel 9.
- **The return to the direct route after 4.4 s**, seen once in ten in Goal 04; its cause is still unknown.

## Open, none of them new

- The first request of a claim has no limit on the wait for its answer. If that answer gets lost, `borrow claim` waits until somebody ends it. To repeat the request is not safe, because the broker may have paired it already.
- A relay connection that opens and then stays silent is replaced after 5 s, and in the simulation (`59f2a83`) 6 of 200 starts failed that way, 47 with v2.3.0. The others took up to 18.1 s.
