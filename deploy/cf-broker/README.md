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
| `GET /v1/room?name=&role=&lane=` (WebSocket) | one `LeaseRoom` Durable Object per lease; a join that proves nothing is refused by the Worker itself |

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
holds one row per pending or active `/v1/lend` channel and per occupied room,
so broker-wide caps and `/v1/status` counts work across objects. Each row is
tagged with the generation (`gen`) of its pairing attempt or stay, so a late
call from an ended one cannot revive, displace, or drop another's slot. A row
expires on its own shortly after its channel or stay must have ended.

Each `/v1/lend` rendezvous gets its own `DataChannel` object, so busy channels
never keep unrelated objects awake. Pairing is strictly caller-first: a host
arriving with no live waiting caller receives `404` immediately without
upgrading, a waiting caller hibernates with a Durable Object alarm capped at 10
minutes, and frames sent before pairing are refused (`1008`). Unpaired offers
expire strictly at `exp` and accept no late pairing; once paired before `exp`,
the channel survives until `exp + LEND_PAIRED_GRACE_SEC` (default 35 s) so
post-Grant path negotiation finishes cleanly within the byte and frame caps.
Once paired, frames are forwarded opaquely byte-for-byte with their text/binary
type intact; when either side leaves, both are closed.

## The lease room

`/v1/room` carries the packets of one lease while no direct route does. Each
role (`caller`, `host`) holds at most one socket per lane (`interactive`,
`picture`, `bulk`), and a newer join replaces it (the older socket closes with
`4001`). A binary message goes to the other role's socket on the same lane, in
order and unread; with no such socket it is dropped.

Nothing is registered beforehand. A join shows its role token in
`Authorization: Bearer <64 hex>` and the SHA-256 of the other role's token in
`Device-Slot-Peer`; the room name is the SHA-256 of both tokens' hashes, caller
first, over raw bytes. The Worker recomputes the name before it addresses any
Durable Object, and passes on neither header. `internal/relayproto/room.go`
holds the wire.

A stay begins with the first join, from either role, and ends when the last
socket leaves or a limit is reached. The room then deletes its storage and its
alarm, and the next join begins a new stay with fresh limits. An occupied room
is one `active_channels`, whatever its lanes; `MAX_ACTIVE_CHANNELS` refuses new
rooms (`429`) but never a join to an occupied one. `ChannelLedger` numbers the
stays, so a late release of an ended stay cannot free the next one.

| Var | Default | Cap on one stay, all lanes and both directions |
| --- | --- | --- |
| `ROOM_MAX_LIFETIME_SEC` | `14400` (4 h) | Wall-clock life. |
| `ROOM_MAX_UNPAIRED_SEC` | `60` | Wall-clock life of a stay that only one role ever joined. Once both have been in it, `ROOM_MAX_LIFETIME_SEC` applies, also if one leaves again. |
| `ROOM_MAX_MESSAGES` | `1500000` | Messages, dropped ones included. A two-hour relay lease is about 640,000 while something moves all the time, and 1,120,000 when the Caller asked for the fastest picture. |
| `ROOM_MAX_BYTES` | `4294967296` (4 GiB) | Bytes. |

These caps cannot be disabled. `internal/broker` has the same defaults.

## Free plan guardrails

The Free plan allows 13,000 GB-s of Durable Object duration and 100,000 requests
a day, and incoming WebSocket messages bill at 20 messages per request. Each
`/v1/lend` channel is therefore capped, and one that hits a cap is closed on
both sides. Its life is checked on every frame and by the channel's alarm while
it is silent. The byte and frame budgets are reserved in chunks that are written
to the WebSocket attachment before forwarding; what an eviction or hibernation
leaves unspent counts as spent.

| Var | Default | Cap |
| --- | --- | --- |
| `LEND_MAX_WAIT_SEC` | `600` (10 m, hard cap) | Max unpaired wait deadline (`exp`). |
| `LEND_PAIRED_GRACE_SEC` | `35` (hard cap `300`) | Post-expiry grace after `exp` for an already-paired channel (unpaired offers still expire strictly at `exp`). |
| `LEND_MAX_BYTES` | `262144` (256 KiB) | Bytes in both directions. |
| `LEND_MAX_FRAMES` | `256` | Frames in both directions. |

## Security invariants

- Routing-only: the broker forwards opaque TLS 1.3 records (`/v1/lend`) and
  encrypted lease packets (`/v1/room`) and holds no lease-minting keys.
- The room never replies to, stores, or logs a message, and never keeps or logs
  a role token; a token in the URL is refused.
- `permessage-deflate` is never negotiated: `wrangler.toml` sets the
  `no_web_socket_compression` compatibility flag.
- `/v1/lend` and `/v1/room` keys and quotas are strictly isolated in
  `ChannelLedger`, so `/v1/lend` traffic cannot exhaust the rooms' slots.
- Error codes, HTTP statuses, and JSON shapes match `internal/broker`.

## Limits (`[vars]`)

| Var | Default | Meaning |
| --- | --- | --- |
| `PATH_PREFIX` | `/slot` | Mount point of every route. |
| `BROKER_ID` | random, minted once | Fixed broker id; otherwise `brk-<hex>` is created on first use and kept in SQLite. |
| `MAX_ACTIVE_CHANNELS` | `512` | Occupied rooms; more get `429 resource_locked` before upgrade. |
| `LEND_MAX_PENDING` | `512` | Waiting `/v1/lend` callers; more get `429 resource_locked`. |
| `LEND_MAX_ACTIVE` | `256` | Paired `/v1/lend` bootstrap channels; more get `429 resource_locked`. |
| `LEND_RATE_PER_MIN` | `120` | Per-minute `/v1/lend` admission rate cap across callers and hosts. |

## Test

```sh
npm ci
npm test               # tsc, wrangler config validation (deploy --dry-run), Workers-runtime unit + DO + /open page tests
npm run test:interop   # runs the bundled Worker on bare `workerd`: no permessage-deflate, Offer-to-Claim, and the room contract beside the Go broker
npm run evidence:room  # the last of these alone; writes docs/evidence/v230-room-conformance.json
```

`internal/broker/testdata/room_cases.json` is the one table of cases for the
room on both brokers. After changing it, a room limit, or the room's behavior,
run `npm run evidence:room` (needs Go).

Local `wrangler dev` negotiates `permessage-deflate` when a client offers it,
because Miniflare's own entry worker sits in front of this one with
compression on. The compression test therefore runs the bundled Worker on the
bare `workerd` binary, the runtime Cloudflare deploys.

## Deploy

Deploying needs your Cloudflare account; nothing here logs in or deploys for
you.

> Drain active lends before deploying the v3 `deleted_classes=["ControlBroker"]`
> migration: dropping `ControlBroker` resets any auto-generated `broker_id` and
> in-flight rate-limit/reservation counters at cutover.

> The v4 migration only adds the `LeaseRoom` class. A deploy disconnects every
> open socket, so drain active leases first.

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
