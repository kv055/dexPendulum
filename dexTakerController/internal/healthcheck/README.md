# healthcheck

## Purpose

The `healthcheck` package periodically reconciles incomplete transaction rows
with external systems. It advances lifecycle states when the venue provides a
safe confirmation, recovers interrupted tradeflow steps, and alerts an operator
when a structured DEX reports an anomalous or stalled trade.

The worker does not own every incomplete state. Live tradeflow, `dexrelay`, the
hedgeless refill worker, `dexFiatController`, and `dexrelease` retain ownership of
their respective stages.

## Main Flows

### Periodic dispatch

`RunPeriodic` calls `Run` immediately and then on every
`HEALTHCHECK_INTERVAL`. `Run` loads active transactions plus released rows that
are not independently verified, then dispatches each row by status. An error on
one row is logged without blocking the remaining rows.

| Status | Healthcheck behavior |
|---|---|
| `FiatToCexInitiated`, `FiatToCexArrived` | No-op; bank-transfer progression is external. |
| `CexTradeflowStarted`, `CexTradeSuccessful` | After the recovery grace period, continue the purchase, hedge or transfer. |
| `CexTradeflowNeedsReview`, `HedgeFailedNeedsReview` | No-op; the row remains parked for an operator. |
| Hedgeless funding/refill states | No-op; owned by the refill worker. |
| CEX withdrawal states | No-op; owned by `dexrelay`. |
| `DexPositionOpen` | Check venue-specific take/chat state. Bisq failures are reported as anomalies. |
| `DexPositionTaken` | Check the venue and unwind the short on a funded sale. Leave the short alone if the trade stopped. |
| `DexFiatHasArrived` | Retry an outstanding unwind, monitor disputes and alert on a stalled release. The release worker owns payout. |
| `DexPositionReleased` | Resolve any outstanding hedge before waiting for DEX settlement. A Bisq trade still needs a visible payout transaction and RoboSats needs status 14. |
| `TransactionNeedsReview` with `refund_hedge` | Continue the new hedge for returned BTC until it is open or given up. |

### Hedge lifecycle

A funded sale fixes the fiat price. The short covers BTC price changes from
the spot purchase until the take. Keeping it through fiat settlement adds
directional and liquidation risk.

After saving the take, the Bisq executor and DEX relay call `AfterTake` while
holding the financial lock. The periodic worker resumes after a crash or
timeout.

Each reduce-only close has a durable client order ID. A working order blocks
another close. A verified flat position retires the leg permanently, even
when fill history is missing. A later short on that account belongs to a
separate position.

Binance Futures allows up to three total close attempts after an ambiguous
submission. A retry requires an unacknowledged order less than 24 hours old,
two explicit missing-order responses at least 15 seconds apart, and a live
position matching the expected residual on both checks. Other venues and
unresolved discrepancies require review. Alerts repeat every 15 minutes.

### Trades that the DEX ends early

A DEX can cancel a trade or put it in dispute after the hedge was closed.
[The rule](../../docs/exchange-rules.md#when-the-dex-ends-a-trade-early) is the
same for every DEX, and `ended_sale.go` applies it. Each DEX only has a function
that reads its trade: does it still run, why did it stop, and is there proof that
the BTC came back.

If the BTC is back and its hedge was closed, `TradeFlow.HedgeReturnedBTC` opens one
new hedge with the same code as the first one. It saves `refund_hedge` and enters
`TransactionNeedsReview` before it sends anything. The operator then sells the BTC
and closes the short together. An unresolved row blocks new trades.

### Resolve a parked trade

A parked row blocks every new trade. The dashboard's trade history offers three
ways out, all through `POST /api/transactions/{id}/resolve-review`:

- **Resume release** hands a paid trade back to the release worker. The worker
  reads the live DEX trade first, so a payout that already went out is adopted
  and not sent again.
- **Retry refill** hands a hedgeless pool refill back to the refill worker, also
  while the DEX sale is still running. The worker already tries for an hour by
  itself to buy everything. If the result of its last order is unknown, the
  exchange must now report what it bought, or confirm that it does not exist. The
  worker then buys what is still missing. The price limit stays the one approved
  for the trade. If the market has moved above it, buy the rest by hand and close
  the trade after the DEX sale ends.
- **Close** ends the row after the operator settled it by hand, and frees its
  reservations. `VerifyHedgeFlat` must first prove that no hedge position or
  hedge order is left. A running Bisq or RoboSats worker or an unsettled
  submarine swap also blocks the close. A note is required.

All decisions are stored on the row in `review_resolutions` with the operator
name. A closed trade still needs its settlement statement before the next trade.

### Tradeflow recovery

`TradeFlow.Run` persists the spot buy, hedge, and withdrawal stages. If the
request dies between stages, healthcheck delegates recovery to the
consumer-side `TradeflowRecoverer` interface instead of duplicating execution
logic.

`CexTradeflowStarted` and `CexTradeSuccessful` rows must be older than
`TRADEFLOW_RECOVERY_GRACE` before recovery acts. This avoids racing a live
request. A row whose last result is still unknown is checked again without that
grace period.

### Payment marked as sent, but no money seen

For a Bisq row that remains in `DexPositionTaken`, healthcheck makes one
`GetPosition` call per tick and checks both protocol failures and whether the
buyer marked fiat payment as sent. `Trade.FiatSent()` recognizes the daemon's
explicit payment-started boolean and compatible phase/state fallbacks.

RoboSats reports the same with its order status. Both use the same alert.

The escalation timer starts when this process first observes the fiat-sent
signal. If the row is still pending after `BISQ_FIAT_ESCALATION_AFTER`, an
enabled Telegram anomaly notifier sends one alert asking the operator to verify
bank receipt manually. Successful alerts are deduplicated in memory. A restart
forgets both the first-observed time and the dedupe marker, so it restarts the
delay and may eventually produce one additional reminder.

This safety net never changes `tx.Status` and never releases BTC. The normal
`dexFiatController` evidence path remains responsible for advancing the row to
`DexFiatHasArrived`; `dexrelease` remains responsible for payout.

### Bisq disputes

For Bisq rows in `DexPositionTaken` or `DexFiatHasArrived`, healthcheck reads
the trade's `dispute_state` (exposed by
`dexUnifiedApi/bisq-patches/trade-dispute-state.patch`; stock daemons do not
send it) and `trade_period_state`. A dispute or an expired trade period
flags the row for attention. The release worker independently refuses disputed trades.

### Stuck release

The release worker checks the bank events for each required channel and the
approval tied to the final event. A manual confirmation follows its own
operator and timestamp checks. Bisq needs a buyer payment signal. RoboSats
needs the bound seller order with locked escrow and status 10.

When a venue is waiting for the buyer, the worker stores `awaiting_buyer_since`
with the cleared release intent. After 24 hours it parks the row for review.
An existing intent always goes through read-only reconciliation first.
The earlier `DEX_FIAT_ARRIVED_ALERT_AFTER` reminder defaults to 30 minutes.
A process restart can repeat the reminder but preserves the buyer deadline.

### RoboSats release verification

`dexrelease` confirms fiat receipt and records `DexPositionReleased`. Healthcheck
then reads the order through the trade's pinned RoboSats client and sets
`TransactionComplete=true` once the coordinator reports a successful trade
(status 14); the durable RoboSats runner then frees the robot reservation.
Dispute statuses (11, 16, 17, 18) and expired/cancelled orders (4, 5, 12) send
one anomaly per order status and flag the row for review. Other statuses are
still settling and are retried next tick.

### Bisq payout verification

`dexrelease` records `DexPositionReleased` after submitting
`ConfirmPaymentReceived`; that status alone is not final verification.
Healthcheck continues loading the row while `TransactionComplete=false` and
requires all of the following before completing it:

1. the Bisq daemon reports payout publication;
2. the daemon exposes a payout txid that agrees with persisted metadata; and
3. the exact txid is visible in mempool or a block through the Bitcoin source.

Successful verification records the txid, verification time, chain status, and
confirmation count in execution metadata, then sets `TransactionComplete=true`.
Transitional states are retried. Bisq failures and txid conflicts alert the
operator once per process and never trigger another release attempt.

## Entry Points

### `NewHealthChecker`

```go
func NewHealthChecker(
    repo *db.TransactionRepository,
    btc *bitcoin.NetworkDataFetcher,
    hh *hodlhodl.Client,
    recoverer TradeflowRecoverer,
) *HealthChecker
```

The constructor sets a three-minute recovery grace period and a two-hour Bisq
fiat escalation delay. Builder methods attach the payment resolver, Telegram
relay/notifier, Bisq client, and configuration overrides.

### `RunPeriodic`

```go
func (h *HealthChecker) RunPeriodic(ctx context.Context, interval time.Duration)
```

Runs until the context is canceled. In `main.go`, it starts only when
`ENABLE_AUTOMATED_TRADEFLOW_WORKERS=true`.

### `Run`

```go
func (h *HealthChecker) Run(ctx context.Context) error
```

Loads and verifies active and released-but-unverified rows once. This is also
useful for a manual or test-triggered reconciliation pass.

## Operational Notes

| Variable | Default | Meaning |
|---|---:|---|
| `ENABLE_AUTOMATED_TRADEFLOW_WORKERS` | `false` | Starts healthcheck, DEX relay, and automated hedgeless workers when `true`. |
| `HEALTHCHECK_INTERVAL` | `30s` | Poll interval for incomplete transactions. |
| `TRADEFLOW_RECOVERY_GRACE` | `3m` | Minimum row age before interrupted live tradeflow recovery. |
| `BISQ_FIAT_ESCALATION_AFTER` | `2h` | Time from first observed Bisq or RoboSats fiat-sent signal to a manual-verification alert. Set to `0` or a negative duration to disable. |
| `DEX_FIAT_ARRIVED_ALERT_AFTER` | `30m` | Time a row may stay in `DexFiatHasArrived` before a stuck-release alert. Set to `0` or a negative duration to disable. |

Bisq alerts also require a configured, enabled Telegram anomaly notifier. If
Telegram is disabled or a send fails, the escalation is not consumed and will
be retried on a later tick after notification becomes available.
