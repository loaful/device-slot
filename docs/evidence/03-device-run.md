# Goal 03 Real-Device Run Evidence (`docs/evidence/03-device-run.md`)

Device, app, lease, and CDP target identifiers use placeholders. The bridge names and action names in the commands and quoted logs also use placeholders. The report records end-to-end verification of `device-slot`'s scoped ADB adapter (`internal/adbadapter`), host bridge (`internal/adbbridge`), `exec --scoped`, and `devtools` on an attached physical phone.

## Environment and boundaries

- **Timestamp (UTC):** `2026-12-06T05:42:01Z` – `2026-12-06T05:42:20Z`
- **Device:** Physical Android 13 phone, shown as serial `USB0001`
- **Host ADB client/server:** stock `adb` 1.0.41 (37.0.1) running on host port `5037`
- **Target app (already installed, debuggable):** `com.example.app` (PID `25146`, embedded WebView `Chrome/158.0.8127.92`, abstract socket `localabstract:webview_devtools_remote_25146`)
- **Exclusivity and hygiene:**
  - Held under an explicit `adb-slot` lease (`sl-00000001`, owner `g03-device-evidence`, 15m TTL) for the full duration of the run and released immediately afterwards (`adb-slot ls` back to `free`).
  - Nothing installed, uninstalled, cleared, or written to device storage.
  - Reverse mapping (`tcp:18787`) was added and automatically removed by the same run; host `adb` server on port `5037` remained running throughout and after.
  - Isolated temporary state root (`DEVICE_SLOT_STATE_DIR=/tmp/ds-g03-run`) used so the run never touched `~/.device-slot` or `~/.adb-slot`.

## 1. H5 scoped lease and allowlist enforcement (`exec --scoped`)

Command executed:

```sh
DEVICE_SLOT_STATE_DIR=/tmp/ds-g03-run \
  ./bin/device-slot exec --scoped --slot USB0001 --profile h5 \
    --enrolled-pkg com.example.app --ttl 15s --owner g03-device-run -- \
    python3 run_device_evidence.py
```

Observed inside the child process (which received only `ADB_SERVER_SOCKET=localfilesystem:/tmp/ds-g03-run/leases/sl-0000000000000001/adb.sock`, `ANDROID_SERIAL=USB0001`, and `ADB_SLOT_LEASE=sl-0000000000000001`):

- Per-lease directory mode: `0500`; adapter smart-socket mode: `0600`.
- `adb devices` -> exit `0` (`12.2 ms`):
  ```text
  List of devices attached
  USB0001	device
  ```
- `adb shell id` -> exit `1` (`12.0 ms`, `< 1s`):
  ```text
  error: service_not_allowed: shell,v2,TERM=dumb,raw:id
  ```
- `adb forward tcp:0 localabstract:chrome_devtools_remote` -> exit `1` (`11.0 ms`, `< 1s`):
  ```text
  adb: error: service_not_allowed: localabstract:chrome_devtools_remote
  ```

## 2. Local dev server over `reverse` and page load in WebView

Because `com.example.app` enforces `usesCleartextTraffic=false` (`net::ERR_CLEARTEXT_NOT_PERMITTED` on plain `http://127.0.0.1:18787/`), the local workspace dev server served HTTPS + WSS on loopback `127.0.0.1:53787` (with a throwaway self-signed cert for `127.0.0.1`/`localhost` accepted via CDP `Security.setIgnoreCertificateErrors`).

- Caller ran `adb reverse tcp:18787 tcp:53787` through the scoped adapter -> exit `0` (`15.0 ms`).
- Host bridge created host-chosen AF_UNIX socket `/tmp/ds-g03-run/rev/sl-0000000000000001/18787.sock` with mode `0600` and registered `reverse:forward:norebind:tcp:18787;localfilesystem:/tmp/ds-g03-run/rev/sl-0000000000000001/18787.sock`.
- Independent host check `lsof -nP -iTCP:18787 -sTCP:LISTEN` returned empty (no TCP port opened on the host).
- Navigated `com.example.app`'s live WebView (`target_id: <target-id>`) via CDP `Page.navigate` to `https://127.0.0.1:18787/`:
  - Dev server received `GET / HTTP/1.1` and `GET /favicon.ico HTTP/1.1` over the reverse unix socket relay.
  - WebView opened `wss://127.0.0.1:18787/hmr` over `reverse` and sent:
    ```json
    {"type": "hello", "version": 1, "title": "device-slot-g03-hmr-v1"}
    ```
  - CDP `Runtime.evaluate` inside the loaded page returned:
    ```json
    {
      "href": "https://127.0.0.1:18787/",
      "title": "device-slot-g03-hmr-v1",
      "hmr": "v1:initial",
      "replyBridge": "object",
      "appJs": "object",
      "bridgeVersion": "1.0.0"
    }
    ```

## 3. WebSocket hot reload (HMR) over `reverse`

- Local dev server pushed `{"type":"hmr-update","version":2,"payload":"hot-reloaded-v2"}` over the live reverse WebSocket `wss://127.0.0.1:18787/hmr`.
- The phone's WebView applied the update to `document.title` and `#hmr-status`, and sent an acknowledgement back across `reverse`:
  ```json
  {
    "type": "hmr-ack",
    "version": 2,
    "title": "device-slot-g03-hmr-v2",
    "dom": "v2:hot-reloaded-v2"
  }
  ```
- Independent CDP DOM readback confirmed `{"title": "device-slot-g03-hmr-v2", "hmr": "v2:hot-reloaded-v2"}`.

## 4. JSBridge observations and boundary status

Executed inside the reverse-loaded page `https://127.0.0.1:18787/` in `com.example.app`'s WebView:

1. **Verified app-native JS -> Android Kotlin bridge calls (`window.APPJs` / `window.__exampleReplyBridge` -> `com.example.app` Kotlin `WebBridge` / `WebPage`):**
   - `window.APPJs.setTitle('device-slot-g03-ok')` updated the app's native Compose top bar title on screen.
   - `window.APPJs.log('info', 'g03-bridge-1796535721')` delivered directly to PID `25146`:
     ```text
     12-06 13:42:02.371 25146 25146 D WebPage : page info: g03-bridge-1796535721
     ```
   - `window.__exampleReplyBridge.postMessage(JSON.stringify({action: "needRefresh"}))` was executed by Kotlin `WebBridge` and reloaded the WebView page (closing the in-flight `Runtime.evaluate` with `Inspected target navigated or closed`).
   - Reply-bearing native actions on `com.example.app` (`auth/getToken`, `saveMedia`, `identityCheck`, `identityCompare`) all reached Kotlin `WebBridge` and stopped at the app's authentication gate:
     ```text
     12-06 13:42:02.372 25146 25146 D WebBridge: bridge action auth/getToken needs a signed-in user
     12-06 14:04:27.831 25146 25146 D WebBridge: bridge action saveMedia needs a signed-in user
     12-06 14:04:27.834 25146 25146 D WebBridge: bridge action identityCompare needs a signed-in user
     ```
2. **Unverified (blocked by Goal 03 phone boundaries): app-native Kotlin -> JS reply payload:**
   - Every reply-bearing native JSBridge action in the installed `com.example.app` build requires a signed-in user session, and no other installed debuggable app on `USB0001` exposes an unauthenticated WebView JSBridge.
   - Because Goal 03 BOUNDARIES forbid installing a fixture APK or mutating/signing into app state on the phone, an app-native Kotlin -> JS reply payload is **unverified** on this phone and requires explicit authorization from the device owner (either signing a test account into `com.example.app`, authorizing a minimal debuggable WebView fixture APK, or accepting the verified JS -> Kotlin calls + CDP binding round trip below).
3. **Observed host-mediated CDP `Runtime.addBinding` Promise round trip (NOT an app-native Kotlin reply):**
   - Recorded separately to verify concurrent bidirectional CDP Runtime messaging alongside the reverse WSS channel on the same H5 lease and its revocation at deadline:
   - Page invoked `window.__g03CallBridge('jb-1', 'native.echo', 'hello-from-webview')`; host received `Runtime.bindingCalled` with `{"id":"jb-1","method":"native.echo","payload":"hello-from-webview"}` and resolved the Promise via `window.__g03ResolveBridge` to `{"id":"jb-1","ok":true,"echo":"hello-from-webview","servedBy":"host-jsbridge-handler"}`, updating DOM `#jsb-status` to `"roundtrip:jb-1:hello-from-webview"`.

## 5. DevTools CDP sessions (zero host `adb forward`)

Both caller-local `adb forward` under `exec --scoped` and the standalone `device-slot devtools` verb were exercised against `com.example.app`:

1. **Inside `exec --scoped`:** `adb forward tcp:0 localabstract:webview_devtools_remote_25146` bound caller loopback port `53795`. Independent host check `adb forward --list` returned empty (`""`). `/json/version` returned `"Android-Package": "com.example.app"`, `"Browser": "Chrome/158.0.8127.92"`, `"Protocol-Version": "1.3"`.
2. **Standalone `device-slot devtools` verb:**
   ```sh
   DEVICE_SLOT_STATE_DIR=/tmp/ds-g03-run \
     ./bin/device-slot devtools --slot USB0001 --profile h5 \
       --enrolled-pkg com.example.app --app com.example.app --ttl 3s --owner g03-dt-check
   ```
   - Startup JSON envelope reported `lease_id: "sl-0000000000000002"`, `fence: 2` (strictly monotonic above the first run's `fence: 1`), `base_url: "http://127.0.0.1:53906"`, `target: {"service":"localabstract:webview_devtools_remote_25146","kind":"webview","pid":25146,"package":"com.example.app"}`.
   - `GET http://127.0.0.1:53906/json/version` succeeded before deadline; at the 3s lease deadline the command exited `0` automatically and subsequent `curl http://127.0.0.1:53906/json/version` failed with `curl: (7) Failed to connect to 127.0.0.1 port 53906 ... Couldn't connect to server`.

## 6. Revocation of all three at lease deadline

With the reverse WSS HMR channel, JSBridge binding channel, and DevTools CDP WebSocket all open simultaneously, the `exec --scoped` lease (`--ttl 15s`) expired automatically at `14.96 s`:

| Surface | Post-revocation observation |
|---|---|
| Reverse WSS hot reload (`wss://127.0.0.1:18787/hmr`) | Closed immediately (`reverse_wss_closed: true`) |
| DevTools CDP WebSocket (`ws://127.0.0.1:53795/devtools/page/...`) | Closed immediately (`EOFError: CDP websocket closed`) |
| Caller CDP HTTP endpoint (`http://127.0.0.1:53795/json/version`) | Closed immediately (`URLError: [Errno 61] Connection refused`) |
| JSBridge channel | Blocked (`jsbridge_after_revocation_blocked: true`) |
| Scoped `adb devices` | Exit `1` (`10.7 ms`): `error: lease_expired: lease is no longer active` |
| Host `adb -s USB0001 reverse --list` | Empty (`""`) |
| Host `adb forward --list` | Empty (`""`) |
| Host reverse socket `/tmp/ds-g03-run/rev/sl-0000000000000001/18787.sock` | Deleted (`false`) |
| Per-lease `0500` dir `/tmp/ds-g03-run/leases/sl-0000000000000001` | Deleted (`leases/` empty) |
| Persisted fence `/tmp/ds-g03-run/fences/USB0001.json` | Preserved (`fence: 1` after `exec --scoped`, `fence: 2` after `devtools`) |
| Host `adb` server on port `5037` | Running cleanly (`adb devices -l` lists `USB0001`) |
