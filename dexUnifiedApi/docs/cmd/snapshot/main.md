# `cmd/snapshot/main.go`

## Purpose

This file contains the DEX adapters and the serial side-effect phase of one
snapshot pass. Network scheduling is isolated in
[`fetch_scheduler.go`](fetch_scheduler.md).

## Runtime Role

`main` initializes tracing and PostgreSQL, loads the payment-method registry,
discovers RoboSats coordinators, and obtains reference prices and Kraken OHLC
data. It then delegates remote offer retrieval to the bounded scheduler.

When all fetches finish, `main` processes their results in the same stable order
used before concurrency was introduced. It filters dust, persists observed
offers, records outcomes, identifies complete committed markets, and runs the
transactional live-state reconciliation. All database and shared-state mutation
therefore stays on the main goroutine.

The final phases write baseline lifecycle rows, request a live-hub reload from
PostgreSQL, analyze closed offers, record the aggregate snapshot log, and exit.

## Function Map

### `main`

Builds and executes one snapshot pass. Fatal initialization errors exit the
process. Individual market failures are recorded and do not abort unrelated
markets or authorize missing-offer closure.

### DEX fetchers

Signatures follow this internal contract:

```go
func fetchDEXCurrency(ctx context.Context, direction, currency string, btcPrice int) *fetchResult
```

Bisq, Bisq2, HodlHodl, Peach, and RoboSats return a `fetchResult` classified as
complete, incomplete, or failed. Only complete results are candidates for
authoritative reconciliation. HTTP and gRPC requests derive from the scheduler
context while retaining their existing source-specific timeout behavior.

The Bisq v1 daemon allows one `GetOffers` call per second across all clients
and rejects any call inside that window with `PERMISSION_DENIED`. The two
scheduler workers would otherwise reach it within the same second, so
`fetchBisqCurrency` sends its calls through `bisqOffersPacer`
(`bisq_offers_pacer.go`). The pacer runs them one at a time and starts each
call at least 1.1 s after the previous one returned. If the daemon still reports
the limit, e.g. because another client called in between, the call is retried
once after the same spacing and logged as `bisq getoffers rate-limited, retrying`.

RoboSats polls every federated coordinator per market and logs each request
as one structured `robosats coordinator poll` event (`coordinator` alias,
`attempt`, `outcome`, `ok`, `http_status`, `offer_count`, `duration_ms`,
`error`). A served book, including an HTTP 404 `not_found` empty book, is
`answered` at INFO; every other outcome is logged at WARN. A request that
fails before or while its response arrives (`request_error`, `read_error`:
Tor circuit failures, timeouts, dropped connections) is retried once, after
the market's other coordinators and at least `robosatsRetryDelay` (10 s)
after the failure, as `attempt` 2. On prod most such failures cleared within
seconds. An HTTP error or an undecodable body is not retried. A coordinator
whose last attempt failed makes the market incomplete. The Venue connectivity
dashboard splits RoboSats reliability per coordinator from these events.

Peach's search endpoints have no currency filter, so every Peach market needs
the whole buy or sell book. Asks are fetched via `POST /v1/offer/search`
(`{"type":"ask"}`), while bids use the v069-backed public
`GET /v1/offer/search/buy` endpoint with explicit `minPremium`/`maxPremium`
bounds so only genuinely priced buy offers are ingested (their numeric IDs are
stored with the `bid:` prefix from `commons/offerprice` to avoid colliding
with legacy Peach offer IDs on `(exchange, fiat_currency, offer_id)`).
`peachBookCache` (`peach_books.go`) downloads
each direction's book once per run and serves every currency from it; markets
that need the same book while it downloads wait for it. Only a complete book
is shared: after an incomplete download the next market of that direction
downloads again. Each page that fails with a transport error, a failed body
read or an HTTP 5xx is retried once after `peachRetryDelay` (3 s), logged as
`peach page retry`; Cloudflare's 503/521 answers on prod lasted about a
second. A bid or ask book that carries offers but none with the expected fields
fails the download (`peach book unreadable`) instead of confirming an empty
book, so a Peach format change does not close every live offer. Each download logs one `peach book download` event
(`direction`, `pages`, `offers`, `complete`, `duration_ms`).

### `saveSnapshotPersisted`

Signature:

```go
func saveSnapshotPersisted(sdb *dbutil.DB, exchange, fiat, direction string, btcPrice float64, offers []offer) ([]livePayload, bool)
```

Writes the market snapshot marker and offer upserts in one transaction. A
failed transaction returns `false`; callers downgrade that market to incomplete
so it cannot close absent offers.

### `reconcileLiveOfferStatus`

Signature:

```go
func reconcileLiveOfferStatus(sdb *dbutil.DB, snapshotStart time.Time, confirmed map[liveMarket]struct{}, staleGrace time.Duration) error
```

Marks freshly persisted offers live, closes offers absent from complete
committed markets, records `live_market_observation.last_complete_at`, and
applies stale-grace expiry in one transaction. Incomplete and failed censuses do
not advance the last-complete timestamp.

### `writeBaselineLifecycle`

Persists price, reference-price, and directional-premium samples for observed
offers before the API refresh. This preserves price-path data even when the API
is unavailable.

### `pushLiveRefreshToServer`

Posts an authenticated refresh trigger to `/internal/live_offers`. The request
does not carry the authoritative book; the unified API reloads rows where
`offers.is_live = TRUE` from PostgreSQL.

### `writeSnapshotLog`

Writes per-exchange offer IDs, summed market-fetch effort, aggregate census
status, hard-failure count, and total cycle wall time to `snapshot_log`.
Two additive top-level keys carry per-market diagnostics: `markets` maps each
attempted `exchange/fiat/direction` job to its persisted offer count, final
census status, and fetch duration (a `count: 0` entry with status `complete`
proves the book was fetched and empty; a missing entry was never attempted),
and `skipped_currencies` lists fiats dropped for lack of a reference price.
`bisq` additionally carries `network`: the daemon's own connectivity report
from `Wallets.GetNetworkStatus` (P2P peers, bootstrap state, age of the last
non-keep-alive message from a peer, Bitcoin peers, chain and DAO sync), asked
once per run after the offer fetch. The RPC exists only on our patched daemon
(`bisq-patches/wallets-network-status.patch`); when the daemon is unreachable
or unpatched the key is omitted rather than written as zero peers.
Per-exchange entries keep their exact shape because `dbmetrics` derives
`dex_exchange_up`, the `dex_exchange_fetch_status` state set (the entry's
`status`) and the `dex_exchange_p2p_*` / `dex_exchange_btc_*` /
`dex_exchange_dao_in_sync` gauges (the entry's `network`) from them via
`jsonb_each`.

## Failure Behavior

- A failed census persists nothing and cannot confirm absence.
- A non-empty incomplete census may persist offers it did observe, but cannot
  confirm missing offers or an empty book.
- A complete empty census may close all prior offers in that exact market.
- A complete non-empty census becomes authoritative only after its transaction
  commits.
- API refresh and lifecycle failures are logged without retroactively changing
  the committed live membership.
