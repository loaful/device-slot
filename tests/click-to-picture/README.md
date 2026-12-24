# From a press to the picture

Measures the time from a pointer press in the browser to the changed picture on
the display, on a real phone that another Mac lends, and splits it into stages:

| Stage | From | To |
| --- | --- | --- |
| `input` | the press reaches the page | the touch leaves the Host for the phone |
| `phone_encoder` | | the last byte of the changed picture is back at the Host |
| `network` | | the picture's WebSocket message is in the page |
| `decode` | | `VideoDecoder` gives the frame |
| `draw` | | the display shows the new colour, on this picture or a later one |

Nothing in the product is changed for it, and nothing reads pixels in the page
while a press is timed. The colours of the decoded frames are looked up after
the presses, with a second decoder.

| File | Does |
| --- | --- |
| `marker/` | the app on the phone: a block that changes colour at a press, and rows that scroll |
| `adb_tap.py` | sits between the Host's device-slot and its adb server, notes each touch and each picture, and can add encoder options to the direct tier |
| `clock.py` | the offset between the clocks of the two Macs; its error is at most half the round trip |
| `display_probe.swift` | sees the block's colour from outside the browser |
| `page_hooks.js` | notes WebSocket messages and decoder calls, in the page and in its workers |
| `press.mjs` | presses and swipes over CDP |
| `run.py` | leases, one arm after the other, and the split of each press |
| `report.py` | the evidence file and its rules |
| `fake_screen.mjs`, `make_stream.sh`, `browser_only.py` | the page alone, without a phone |
| `test_split.py` | leases made up from known times: `python3 -I tests/click-to-picture/test_split.py` |

## A run

1. Here: `marker/build.sh marker.apk`, `swiftc -O display_probe.swift -o display_probe`,
   a device-slot for each arm, and a Chrome with a debugging port whose window
   is on a display (`CDP_PORT`, `CHROME_PID`).
2. On the Host Mac, in a scratch folder: a device-slot, `adb_tap.py`, `clock.py`
   and a state folder with the broker URL. Hold the phone in that Mac's pool,
   see that it is unlocked, and install the marker app.
   Its adb server must already run, started from that Mac's own desktop: one that
   starts over ssh loses the phones on Wi-Fi, so `run.py` stops when there is none.
3. Run a copy of this folder, not the folder itself: each lease loads the
   scripts again, so an edit during a run would change the later leases.
   `PRESSES=60 run.py /tmp/…/candidates.jsonl 4 base=./ds worker-canvas=./ds-worker low-latency=./ds,low-latency:int=1 operating-rate=./ds,operating-rate:int=120`,
   then `PRESSES=60 SWIPE_S=8 run.py /tmp/…/final.jsonl 4 before=./ds after=…`.
4. `report.py candidates.jsonl` prints the verdicts;
   with the final run and the notes it writes `docs/evidence/click-to-picture.json`.
   It holds the rules, and writes nothing for an arm that is not what its name
   says or has fewer than 100 presses.
5. Uninstall the marker app, give the phone back, and remove the scratch folders.

The log of a run names the devices and holds the borrower's addresses, so
`run.py` does not write it into a repository. Only the report goes in, and it can
hold no other texts than the few it knows.

It does not defend against hard links to the log, or a device-slot that already
sets encoder options of its own.
