# device-slot broker on Cloudflare Workers

A routing-only click-to-lend `device-slot` broker that runs on Cloudflare
Workers and SQLite-backed Durable Objects, so a public broker needs no server
of your own. It speaks the same HTTP and WebSocket surface as
`device-slot broker serve` (`internal/broker`):

```sh
device-slot broker status --broker https://device-slot.example.com/slot
device-slot borrow        --broker https://device-slot.example.com/slot -- adb shell getprop ro.product.model
```

## What runs where

| Route under `PATH_PREFIX` (default `/slot`) | Served by |
| --- | --- |
| `GET /open` (static bridge page) | the Worker itself; no Durable Object wakes |
| `GET /healthz`, `GET /v1/status` | `ChannelLedger` Durable Object |
| `GET /v1/lend?id=&role=[&exp=]` (WebSocket) | one `DataChannel` Durable Object per `/lend/<rid>` |
| `GET /v1/data?lease_id=&channel=&role=` (WebSocket) | one `DataChannel` Durable Object per `<lease_id>/<channel>` |

`/open` is the static bridge page a borrower's invitation URL points at
(`https://<broker-host>/slot/open#v=2&b=...&r=...&c=...&i=...&x=...`). It is
self-contained with a hash-pinned Content-Security-Policy, reads the invitation
strictly from the URL fragment (which the browser never sends to the Worker),
refuses any query string with a fixed message, and opens `device-slot://lend?...`
on the owner's Mac. The page bytes are generated from
`internal/broker/openpage.html` into `src/openpage.ts`; regenerate with
`go test ./internal/broker -run TestWorkerOpenPageDoesNotDrift -update`.

`ChannelLedger` is a singleton SQLite-backed Durable Object that keeps the
broker id (`broker_id`), enforces the per-minute `/v1/lend` rate window, and
holds one reservation row per pending or active `/v1/data` and `/v1/lend`
channel so broker-wide caps and `/v1/status` counts work across objects. Each
row is tagged with the pairing attempt generation (`gen`), so a late call from
an ended attempt cannot revive, displace, or drop another's slot. Active data
rows expire after two hours unless the channel's alarm renews them (hourly);
active lend rows are bounded by the paired lend deadline (`exp` plus
`LEND_PAIRED_GRACE_SEC`, default 35 s) plus 5 s.

Each `/v1/lend` rendezvous and `/v1/data` splice gets its own `DataChannel`
object, so busy channels never keep unrelated objects awake. A v0.4.0 relay
lease opens two concurrent `/v1/data` channels (`channel=data` and
`channel=ctl`), each routed to its own `<lease_id>/<channel>` Durable Object
and occupying one slot in `ChannelLedger` (`MAX_ACTIVE_CHANNELS` /
`MAX_PENDING_RENDEZVOUS`) so control traffic stays isolated from bulk data. For
`/v1/lend`, pairing is strictly caller-first: a host arriving with no live
waiting caller receives `404` immediately without upgrading, a waiting caller
hibernates with a Durable Object alarm capped at 10 minutes, and frames sent
before pairing are refused (`1008`). Unpaired offers expire strictly at `exp`
and accept no late pairing; once paired before `exp`, the `/v1/lend` channel
survives until `exp + LEND_PAIRED_GRACE_SEC` (default 35 s) so post-Grant
direct/relay path negotiation finishes cleanly within the existing byte and
frame caps. For `/v1/data`, peers pair within the
rendezvous timeout (default 20 s) with bounded early-frame buffering. Once
paired, frames are forwarded opaquely byte-for-byte with their text/binary type
intact; when either side leaves, both are closed.

## Free plan guardrails

A runaway stream (an unfiltered `adb logcat`, say) keeps its `DataChannel`
awake and bills every incoming frame. The Free plan allows 13,000 GB-s of
Durable Object duration and 100,000 requests a day, and incoming WebSocket
messages bill at 20 messages per request. Each channel is therefore capped,
and a channel that hits a cap is closed on both sides. Lifetime and idleness
are checked on every frame and by the channel's alarm while it is silent;
frames held before pairing count toward the byte and frame caps. Paired
bidirectional byte and frame budgets use eviction-safe chunked reservations
persisted to the WebSocket attachment before forwarding (unspent allowance is
treated as spent after Durable Object eviction/hibernation wake), while
lifecycle transitions persist immediately and `last` activity timestamps are
quantized to at most 1 s.

| Var | Default | Cap |
| --- | --- | --- |
| `DATA_MAX_LIFETIME_SEC` | `14400` (4 h) | Wall-clock life of a paired `/v1/data` channel, even while frames flow. |
| `DATA_IDLE_TIMEOUT_SEC` | `3600` | Time without a frame in either direction. |
| `DATA_MAX_BYTES` | `1073741824` (1 GiB) | Bytes in both directions on `/v1/data`. |
| `DATA_MAX_FRAMES` | `200000` | Frames in both directions on `/v1/data`. |
| `LEND_MAX_WAIT_SEC` | `600` (10 m, hard cap) | Max unpaired wait deadline (`exp`) on `/v1/lend`. |
| `LEND_PAIRED_GRACE_SEC` | `35` (hard cap `300`) | Post-expiry grace after `exp` for an already-paired `/v1/lend` channel (unpaired offers still expire strictly at `exp`). |
| `LEND_MAX_BYTES` | `262144` (256 KiB) | Bytes in both directions on `/v1/lend`. |
| `LEND_MAX_FRAMES` | `256` | Frames in both directions on `/v1/lend`. |

`0` disables a data cap.

## Security invariants

- Routing-only: the broker forwards opaque TLS 1.3 (`/v1/lend`) and E2EE
  tunnel (`/v1/data`) frames and holds no lease-minting keys.
- `permessage-deflate` is never negotiated: `wrangler.toml` sets the
  `no_web_socket_compression` compatibility flag.
- `/v1/lend` and `/v1/data` keys and quotas are strictly isolated in
  `ChannelLedger`, so `/v1/lend` traffic cannot exhaust `/v1/data` slots.
- Error codes, HTTP statuses, and JSON shapes match `internal/broker`.

## Limits (`[vars]`)

| Var | Default | Meaning |
| --- | --- | --- |
| `PATH_PREFIX` | `/slot` | Mount point of every route. |
| `BROKER_ID` | random, minted once | Fixed broker id; otherwise `brk-<hex>` is created on first use and kept in SQLite. |
| `MAX_ACTIVE_CHANNELS` | `512` | Spliced `/v1/data` channels; more get `429 resource_locked` before upgrade. |
| `MAX_PENDING_RENDEZVOUS` | `1024` | `/v1/data` sockets waiting for their partner; more are accepted and closed. |
| `RENDEZVOUS_TIMEOUT_SEC` | `20` | How long a `/v1/data` socket waits for its partner. |
| `LEND_MAX_PENDING` | `512` | Waiting `/v1/lend` callers; more get `429 resource_locked`. |
| `LEND_MAX_ACTIVE` | `256` | Paired `/v1/lend` bootstrap channels; more get `429 resource_locked`. |
| `LEND_RATE_PER_MIN` | `120` | Per-minute `/v1/lend` admission rate cap across callers and hosts. |

## Test

```sh
npm ci
npm test               # tsc, wrangler config validation (deploy --dry-run), Workers-runtime unit + DO + /open page tests
npm run test:interop   # runs the bundled Worker on bare `workerd` to verify permessage-deflate is never negotiated
```

Local `wrangler dev` negotiates `permessage-deflate` when a client offers it,
because Miniflare's own entry worker sits in front of this one with
compression on. The compression test therefore runs the bundled Worker on the
bare `workerd` binary, the runtime Cloudflare deploys.

End-to-end Go-binary <-> Worker `/v1/data` interop (formerly tested via retired
Pool mode in `interop/relay.test.ts`) is carried over to Goal 02, which
replaces `hashicorp/yamux` with `xtaci/smux` v2 over `/v1/data` and validates
end-to-end click-to-lend traffic against a local `wrangler dev` Worker.

## Deploy

Deploying needs your Cloudflare account; nothing here logs in or deploys for
you.

> Drain active lends before deploying the v3 `deleted_classes=["ControlBroker"]`
> migration: dropping `ControlBroker` resets any auto-generated `broker_id` and
> in-flight rate-limit/reservation counters at cutover.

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

3. Point the CLI at `https://device-slot.example.com/slot`.

The Workers Free plan covers SQLite-backed Durable Objects. Its daily limits
(requests, Durable Object duration, SQLite rows written) apply to the broker
as a whole; idle connections cost nothing while the object hibernates.
