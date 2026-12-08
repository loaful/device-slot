# Hermetic Two-State-Root Click-to-Lend E2E Run

- **Binary**: hardened `device-slot` (`internal/cli` `TestLendBorrowRealBinaryPTYEndToEnd`)
- **Consent method**: **pty-driven TTY session** (`python3 pty.openpty()` + `TIOCSCTTY` driving real `device-slot lend accept`, verifying hidden `ECHO` while pasting the invitation link, exact spec §6 consent text, explicit `grant`, and restored `termios.ECHO` on exit)
- **Topology**: two isolated state roots (`provState` and `callState`), loopback Go broker (`/slot/v1/lend` + `/slot/v1/data`), hermetic fake upstream ADB TCP server (`USB-PTY-E2E`, `Pixel_9_Pro`, `transport_id=17`), and real stock `adb` client
- **Post-run checks**: 0 active lends, 1 `caller_released` history record, both processes exited 0, 0 leftover provider `ctl` sockets/leases/per-`rid` lock files, 0 leftover caller `bctl` sockets or `/tmp/ds-brw-*` adapter socket roots, and zero direct URL or standalone `i=` seed echo on the PTY

## Recorded Commands and JSON Events

### 1. `provider_lend_setup`

Command: `device-slot --json lend setup --broker http://127.0.0.1:58112/slot --adb-path /tmp/ds-pty-phm-1803771032/fake-adb --max-ttl 30m`

Exit: `0`

```json
{
  "data": {
    "adb": {
      "available": true,
      "devices": [
        {
          "device": "panther",
          "model": "Pixel_9_Pro",
          "product": "panther",
          "props": {
            "device": "panther",
            "model": "Pixel_9_Pro",
            "product": "panther",
            "transport_id": "17"
          },
          "serial": "USB-PTY-E2E",
          "state": "device",
          "transport_id": 17
        }
      ],
      "resolved_path": "/tmp/ds-pty-phm-1803771032/fake-adb",
      "source": "config"
    },
    "changed": true,
    "config": {
      "adb_path": "/tmp/ds-pty-phm-1803771032/fake-adb",
      "brokers": [
        "http://127.0.0.1:58112/slot"
      ],
      "max_ttl_sec": 1800,
      "version": 1
    },
    "config_path": "/tmp/ds-pty-pst-2833386767/lend/config.json",
    "dry_run": false
  },
  "meta": {
    "as_of": "2026-12-07T17:44:19Z",
    "command": "lend.setup",
    "complete": true
  },
  "ok": true,
  "v": 1,
  "warnings": []
}
```

### 2. `caller_borrow_lend_link`

Command: `device-slot --json borrow --broker <loopback-broker> --ttl 5m --hold`

```json
{
  "broker": "http://127.0.0.1:58112/slot",
  "caller_fingerprint": "9036c924bcc9dddb",
  "direct_url": "device-slot://lend?v=2&b=aHR0cDovLzEyNy4wLjAuMTo1ODExMi9zbG90&r=9926f240228d01a630873130a9cee2d7&c=g29kBb9TeV1l5nscH1cNq96BbkP-tZPk5tYuMIegqt0&i=<redacted>&x=1796666060",
  "event": "lend_link",
  "offer_expires_at": "2026-12-07T17:54:20Z",
  "rid": "9926f240228d01a630873130a9cee2d7",
  "rights": "debug",
  "ttl_sec": 300,
  "web_url": "http://127.0.0.1:58112/slot/open#v=2&b=aHR0cDovLzEyNy4wLjAuMTo1ODExMi9zbG90&r=9926f240228d01a630873130a9cee2d7&c=g29kBb9TeV1l5nscH1cNq96BbkP-tZPk5tYuMIegqt0&i=<redacted>&x=1796666060"
}
```

### 3. `caller_borrow_hold_ready`

```json
{
  "data": {
    "adb_server_socket": "localfilesystem:/tmp/ds-brw-1475532028/leases/sl-67e197780fb45842/adb.sock",
    "android_serial": "USB-PTY-E2E",
    "control_socket": "/tmp/ds-pty-cst-873447400/bctl/sl-67e197780fb45842.sock",
    "device_slot_lease": "sl-67e197780fb45842",
    "expires_at": "2026-12-07T17:49:20Z",
    "fence": 1,
    "lease_id": "sl-67e197780fb45842",
    "rights": "debug",
    "serial": "USB-PTY-E2E",
    "ttl_sec": 300
  },
  "meta": {
    "as_of": "2026-12-07T17:44:20Z",
    "command": "borrow.run",
    "complete": true
  },
  "ok": true,
  "v": 1,
  "warnings": []
}
```

### 4. `provider_lend_status_active`

Command: `device-slot --json lend status`

Exit: `0`

```json
{
  "data": {
    "active": [
      {
        "broker": "http://127.0.0.1:58112/slot",
        "caller_fp": "9036c924bcc9dddb",
        "control_socket": "/tmp/ds-pty-pst-2833386767/ctl/sl-67e197780fb45842.sock",
        "expires_at": "2026-12-07T17:49:20Z",
        "fence": 1,
        "lease_id": "sl-67e197780fb45842",
        "model": "Pixel_9_Pro (panther)",
        "remaining_sec": 300,
        "rights": "debug",
        "serial": "USB-PTY-E2E",
        "started_at": "2026-12-07T17:44:20Z",
        "ttl_sec": 300
      }
    ],
    "recent": []
  },
  "meta": {
    "as_of": "2026-12-07T17:44:20Z",
    "command": "lend.status",
    "complete": true
  },
  "ok": true,
  "v": 1,
  "warnings": []
}
```

### 5. `caller_stock_adb_1`

Command: `adb devices`

Exit: `0`

```text
List of devices attached
USB-PTY-E2E	device
```

### 6. `caller_stock_adb_2`

Command: `adb shell echo pty-e2e-step-1`

Exit: `0`

```text
pty-e2e-step-1
```

### 7. `caller_stock_adb_3`

Command: `adb shell echo pty-e2e-step-2`

Exit: `0`

```text
pty-e2e-step-2
```

### 8. `caller_borrow_release`

Command: `device-slot --json borrow release --lease sl-67e197780fb45842`

Exit: `0`

```json
{
  "data": {
    "confirmed": true,
    "control_socket": "/tmp/ds-pty-cst-873447400/bctl/sl-67e197780fb45842.sock",
    "dry_run": false,
    "lease_id": "sl-67e197780fb45842",
    "released": true
  },
  "meta": {
    "as_of": "2026-12-07T17:44:20Z",
    "command": "borrow.release",
    "complete": true
  },
  "ok": true,
  "v": 1,
  "warnings": []
}
```

### 9. `caller_borrow_ended`

Exit: `0`

```json
{
  "cause": "caller_released",
  "event": "borrow_ended",
  "fence": 1,
  "lease_id": "sl-67e197780fb45842",
  "release_confirmed": true,
  "serial": "USB-PTY-E2E"
}
```

### 10. `provider_lend_status_after`

Command: `device-slot --json lend status`

Exit: `0`

```json
{
  "data": {
    "active": [],
    "recent": [
      {
        "broker": "http://127.0.0.1:58112/slot",
        "caller_fp": "9036c924bcc9dddb",
        "cause": "caller_released",
        "detail": "caller released",
        "ended_at": "2026-12-07T17:44:20Z",
        "expires_at": "2026-12-07T17:49:20Z",
        "fence": 1,
        "lease_id": "sl-67e197780fb45842",
        "model": "Pixel_9_Pro (panther)",
        "rights": "debug",
        "serial": "USB-PTY-E2E",
        "started_at": "2026-12-07T17:44:20Z",
        "ts": "2026-12-07T17:44:20Z"
      }
    ]
  },
  "meta": {
    "as_of": "2026-12-07T17:44:20Z",
    "command": "lend.status",
    "complete": true
  },
  "ok": true,
  "v": 1,
  "warnings": []
}
```

## Provider PTY Session Transcript (`device-slot lend accept`)

Notice the pasted invitation link never appears in the terminal transcript because `lend accept` disables `ECHO` before prompting and restores it immediately after reading the single invitation line.

```text
Paste click-to-lend invitation link (input hidden, or press Enter to cancel): 

Click-to-lend request
  Caller:      [UNVERIFIED REMOTE CALLER]
  Fingerprint: 9036c924bcc9dddb
  Broker:      http://127.0.0.1:58112/slot
  Rights:      debug
  Duration:    5m0s (until 09:49 local)
  Advisory:    task session (borrow --hold) (advisory and unverified — caller may run anything allowed by granted rights)

Physical Android phones:
  [1] Pixel_9_Pro (panther) (USB-PTY-E2E) — ready

Grant full ADB debugging on Pixel_9_Pro (panther)
Anyone using the caller's computer account can install, run, and read app data on this phone until 09:49. Apps installed or changes made remain after the lend ends.
Type "grant" to Grant full ADB debugging on Pixel_9_Pro (panther), "deny" to refuse, or press Enter to Cancel [Cancel]: grant
Lend active: Pixel_9_Pro (panther) (USB-PTY-E2E) lease=sl-67e197780fb45842 fence=1 rights=debug until 09:49:20 (Ctrl-C or `device-slot lend stop USB-PTY-E2E` to stop)
lend ended (caller_released): serial=USB-PTY-E2E lease=sl-67e197780fb45842 fence=1 rights=debug
```
