# device-slot broker on Cloudflare Workers

A routing-only `device-slot` broker that runs on Cloudflare Workers and
SQLite-backed Durable Objects, so a public broker needs no server of your own.
It speaks the same wire protocol as `device-slot broker serve`
(`internal/broker`), and the stock Go CLI works against it unchanged:

```sh
device-slot broker status   --broker wss://device-slot.example.com/slot
device-slot auth login      --principal alice --broker wss://device-slot.example.com/slot
device-slot provider serve  --broker wss://device-slot.example.com/slot --host mac-01
```

## What runs where

| Route under `PATH_PREFIX` (default `/slot`) | Served by |
| --- | --- |
| `GET /open` (static approval page) | the Worker itself; no Durable Object wakes |
| `GET /healthz`, `GET /v1/status` | `ControlBroker` Durable Object |
| `POST /v1/auth/login`, `/v1/auth/logout`, `/v1/auth/status` | `ControlBroker` |
| `GET /v1/control` (WebSocket) | `ControlBroker` |
| `GET /v1/data?lease_id=&channel=&role=` (WebSocket) | one `DataChannel` Durable Object per `<lease_id>/<channel>` |

`/open` is the approval page a caller's `approve_web_url` points at
(`https://<broker-host>/slot/open#v=1&host=...&req=...&code=...`). It is one
static, self-contained page with a hash-pinned Content-Security-Policy. It reads
the request from the URL fragment, which the browser never sends, so the broker
never sees the code. It refuses any query string with a fixed message, checks
the fragment as strictly as `device-slot provider approve --url` does, and opens
`device-slot://approve?...` on the owner's Mac, with an "Open device-slot
Approver" button as a fallback. The page bytes are generated from
`internal/broker/openpage.html` into `src/openpage.ts`; regenerate with
`go test ./internal/broker -run TestWorkerOpenPageDoesNotDrift -update`.

`ControlBroker` is a single Durable Object instance. It keeps broker auth
sessions (SHA-256 token hashes only), host route ownership, and each connected
host's announced slots in its SQLite storage. Every control WebSocket is
accepted through the WebSocket Hibernation API with its per-connection state
in the socket attachment, so connected but idle providers and callers let the
object hibernate and accrue no duration charges.

Each data channel gets its own `DataChannel` object, so a busy splice never
keeps the control plane awake. It pairs the host's and the caller's sockets
(holding frames that arrive before the partner, for up to the rendezvous
timeout), takes an active slot from `ControlBroker`, and only then forwards
every frame opaquely with its text/binary type intact. The frames are
end-to-end encrypted tunnel frames; the broker cannot read them. When either
side leaves, both are closed. A paired channel that sits idle hibernates like
the control sockets do.

`ControlBroker` keeps a reservation row per pending or active channel in
SQLite, so the broker-wide `MAX_PENDING_RENDEZVOUS` and `MAX_ACTIVE_CHANNELS`
caps and the `active_channels` status field work across objects. Each row is
tagged with the pairing attempt that holds it (attempts on a channel are
numbered in increasing order), so a late call from an ended attempt cannot
revive, displace, or drop another's slot. Active rows expire after two hours
unless the channel's alarm renews them, which it does hourly while the channel
lives. A pair whose row lapsed is closed rather than left running uncounted,
and an alarm that finds its sockets gone releases the row.

## Free plan guardrails for data channels

A runaway stream (an unfiltered `adb logcat`, say) keeps its `DataChannel`
awake and bills every incoming frame. The Free plan allows 13,000 GB-s of
Durable Object duration and 100,000 requests a day, and incoming WebSocket
messages bill at 20 messages per request. Each channel is therefore capped,
and a channel that hits a cap is closed on both sides. Lifetime and idleness
are checked on every frame and by the channel's alarm while it is silent;
frames held before pairing count toward the byte and frame caps.

| Var | Default | Cap |
| --- | --- | --- |
| `DATA_MAX_LIFETIME_SEC` | `14400` (4 h, the longest lease TTL) | Wall-clock life of a paired channel, even while frames flow. |
| `DATA_IDLE_TIMEOUT_SEC` | `3600` | Time without a frame in either direction. Relay tunnels send no keepalives, so a lease left silent this long loses its data channel. |
| `DATA_MAX_BYTES` | `1073741824` (1 GiB) | Bytes in both directions. |
| `DATA_MAX_FRAMES` | `200000` | Frames in both directions, about 10,000 billed requests. |

`0` disables a cap. A 150 MB APK install is about 2,300 tunnel frames of
64 KiB, well inside the defaults.

## Security invariants kept from `internal/broker`

- Routing-only: the broker relays control requests and holds no lease-minting
  key. Hosts verify every routed payload themselves.
- `auth login` is an Ed25519 proof of possession over
  `device-slot-broker-login-v1`, within ±300 s of the broker clock. Sessions
  last 24 h by default and at most 7 days. `auth logout` revokes server-side
  and closes that caller's live control sockets; every caller request
  re-checks expiry and revocation.
- Control sockets authenticate inside the WebSocket with an Ed25519
  challenge-response bound to the broker id and a fresh nonce. Named callers
  need a valid broker session (`REQUIRE_CALLER_AUTH`, on by default, as with
  `broker serve`). Diskless `--device-code` callers are admitted only without
  a principal or token.
- A host route stays bound to the key that first claimed it while it is
  connected and for `HOST_OWNER_TTL_SEC` after it leaves.
- `permessage-deflate` is never negotiated: `wrangler.toml` sets the
  `no_web_socket_compression` compatibility flag.
- Messages are re-encoded exactly as the Go broker re-encodes them (field
  order, `omitempty`, HTML escaping, uint64 values above 2^53, raw payloads).
  Error codes, HTTP statuses, and messages match `internal/broker`.

## Limits (`[vars]`)

| Var | Default | Meaning |
| --- | --- | --- |
| `PATH_PREFIX` | `/slot` | Mount point of every route. |
| `BROKER_ID` | random, minted once | Fixed broker id; otherwise `brk-<hex>` is created on first use and kept in SQLite. |
| `REQUIRE_CALLER_AUTH` | `true` | `false` admits named callers without a broker session. |
| `MAX_CONTROL_CONNS` | `512` | Open control WebSockets; more get `429 resource_locked`. |
| `MAX_AUTH_SESSIONS` | `4096` | Live broker sessions; more logins get `429 resource_locked`. |
| `MAX_HOST_OWNERS` | `1024` | Retained host route owners; the oldest disconnected one is evicted. |
| `HOST_OWNER_TTL_SEC` | `3600` | How long a disconnected host's route stays bound to its key. |
| `MAX_ACTIVE_CHANNELS` | `512` | Spliced data channels; more get `429 resource_locked` before the upgrade. |
| `MAX_PENDING_RENDEZVOUS` | `1024` | Data sockets waiting for their partner; more are accepted and closed. |
| `RENDEZVOUS_TIMEOUT_SEC` | `15` | How long a data socket waits for its partner. |

## Test

```sh
npm ci
npm test               # tsc, wrangler config validation (deploy --dry-run), Workers-runtime unit + DO tests
npm run test:interop   # builds the Go CLI from this checkout and runs it against `wrangler dev`:
                       # broker status, auth login/status/logout, provider serve, and
                       # `exec --transport relay` whose ADB traffic crosses /v1/data
```

`npm run test:interop` needs Go on `PATH`. It is hermetic: temp state dirs, a
fake `adb` (`ADB_PATH`), a fake ADB server on an ephemeral port, and an
ephemeral `wrangler dev` with a temp `--persist-to`.

Local `wrangler dev` negotiates `permessage-deflate` when a client offers it,
because Miniflare's own entry worker sits in front of this one with
compression on. The compression test therefore runs the bundled Worker on the
bare `workerd` binary, the runtime Cloudflare deploys.

## Deploy

Deploying needs your Cloudflare account; nothing here logs in or deploys for
you.

1. `npx wrangler login`
2. Keep account-specific settings out of the tracked `wrangler.toml`. Either
   pass them on the command line:

   ```sh
   npx wrangler deploy --domain device-slot.example.com
   ```

   or copy `wrangler.toml` to `wrangler.local.toml` (git-ignored), add your
   `account_id` and a custom domain, and deploy with it:

   ```toml
   account_id = "<your account id>"
   routes = [{ pattern = "device-slot.example.com", custom_domain = true }]
   ```

   ```sh
   npx wrangler deploy -c wrangler.local.toml
   ```

3. Point the CLI at `wss://device-slot.example.com/slot`.

The Workers Free plan covers SQLite-backed Durable Objects. Its daily limits
(requests, Durable Object duration, SQLite rows written) apply to the broker
as a whole; idle connections cost nothing while the object hibernates.
