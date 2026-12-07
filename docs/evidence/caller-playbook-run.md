# Caller playbook run on hermetic fixtures

Recorded by `DEVICE_SLOT_PLAYBOOK_TRANSCRIPT=$PWD/docs/evidence/caller-playbook-run.md go test ./internal/cli -run TestCallerPlaybookRunsEndToEnd -count=1`.
The test reads the example command from the embedded `SKILL.md` (`<!-- playbook-example -->`), fills it from the host's `provider share` card (including its `--ttl`), runs the block through `sh` with a recording `device-slot` shim, and runs the argv the shim saw in-process.

## Fixtures

- Two state roots: a host root (`<host-state>`) and a caller root (`<caller-state>`), each with its own HOME, under `/tmp`.
- Mock broker: the real `device-slot` broker handler on a loopback `httptest` server (`ws://127.0.0.1:49255/slot`).
- Host: a `provider.Daemon` on the host root, one physical slot `SER1`, executor `cloud-ci` enrolled `trust: shared_uid` through `provider enroll`.
- Fake adb: a fake device on a loopback TCP port behind the host (answers `getprop ro.product.model`, a `logcat -d` snapshot, and an endless `logcat` stream); the caller's child runs the stock `adb` client against the injected `ADB_SERVER_SOCKET`.

## 1. Host share card (`device-slot provider share`)

```json
{
  "ok": true,
  "v": 1,
  "data": {
    "ready": true,
    "source": "live",
    "availability": "free",
    "broker": "ws://127.0.0.1:49255/slot",
    "host_id": "devbox-01",
    "host_pub": "lI07leHJ2GW6iJJ1vzc8N1AJd7jhom3Z0uMuS/kPREA=",
    "host_pub_fp": "8f1360cbd76f8750",
    "executor": {
      "name": "cloud-ci",
      "trust": "shared_uid",
      "audience": "every user of executor cloud-ci",
      "max_ttl_sec": 300
    },
    "slot": "SER1",
    "approval_ttl_sec": 120,
    "caller_env": {
      "DEVICE_SLOT_BROKER": "ws://127.0.0.1:49255/slot",
      "DEVICE_SLOT_HOST_PUB": "lI07leHJ2GW6iJJ1vzc8N1AJd7jhom3Z0uMuS/kPREA="
    },
    "caller_exec": "device-slot --json exec --device-code --transport relay --broker ws://127.0.0.1:49255/slot --host devbox-01 --host-pub lI07leHJ2GW6iJJ1vzc8N1AJd7jhom3Z0uMuS/kPREA= --executor cloud-ci --slot SER1 --ttl 5m --wait 3m -- <command>"
  },
  "meta": {
    "command": "provider.share",
    "as_of": "2026-12-07T06:08:39Z",
    "complete": true
  },
  "warnings": []
}

```

## 2. Caller: the playbook example

```sh
device-slot --json exec --device-code --transport relay --broker ws://127.0.0.1:49255/slot --host devbox-01 --host-pub lI07leHJ2GW6iJJ1vzc8N1AJd7jhom3Z0uMuS/kPREA= --executor cloud-ci --slot SER1 --ttl 5m --wait 3m -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'
```

First stderr line (the event the playbook posts to the human):

```json
{"event":"approval_required","request_id":"apr-74290f1445ff","code":"0H5R-59NN-MVD0-NZFC","host":"devbox-01","slot":"SER1","executor":"cloud-ci","profile":"full","expires_at":"2026-12-07T06:10:39Z","approve_cmd":"device-slot provider approve apr-74290f1445ff --show-prompt","approve_url":"device-slot://approve?v=1&host=devbox-01&req=apr-74290f1445ff&code=0H5R-59NN-MVD0-NZFC"}
```

## 3. Host: single-step approve with the posted link

```sh
device-slot provider approve --url 'device-slot://approve?v=1&host=devbox-01&req=apr-74290f1445ff&code=0H5R-59NN-MVD0-NZFC'
```

At the terminal the host renders every prompt field on stderr and the owner types `full` (shared full-rights grant). Stdout:

```text
approved apr-74290f1445ff -> lease=sl-384fed82db5e fence=1 slot=SER1 expires=2026-12-07T06:13:39Z
```

## 4. Caller result

Exit code: 0 (elapsed 200ms). Child stdout:

```text
Pixel_Playbook
12-07 10:00:00.000  1234  1234 I PlaybookApp: started
12-07 10:00:00.100  1234  1234 I PlaybookApp: ready
```

The slot is `free` again afterwards.

## 5. Unbounded logcat stand-in

The same exec with the child `sh -c 'timeout 3 adb logcat'` (a bare stream bounded only by `timeout`; `timeout` found on PATH). A new request, approved the same way.

- The fake device streamed 60 lines; 59 of them reached the caller's stdout through the relay. The stream never ended on its own.
- The host reported `SER1` as `leased` while lines were streaming (observed: true).
- `timeout` ended it: exec exited 124 (timeout's 124) after 3.1s, and the slot returned to `free`.

Without `timeout`, the stream would hold the relay data path and the lease until the lease TTL. That is why the playbook allows only `adb logcat -d -t <N>` snapshots or a `timeout`-bounded stream.
