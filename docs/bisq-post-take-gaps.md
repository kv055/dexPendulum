# Bisq post-take trade flow: remaining gaps

Status of the Bisq v1 take → wait-for-fiat → release path, checked against the
code on 2026-12-18. The original investigation found three gaps; all three are
closed. One related item is still open.

## Closed

| Gap | Where it is handled now |
|---|---|
| 1. No Bisq-native fiat-wait fallback: a missed bank notification stalled the trade silently | `Trade.FiatSent()` in `dexTakerController/internal/exchangeconnectors/dex/bisq/tradephase.go` (payment-started flag plus phase/state fallbacks); `verifyBisqPositionTaken` and `maybeEscalateBisqFiatSent` in `dexTakerController/internal/healthcheck/healthcheck.go` send one Telegram anomaly after `BISQ_FIAT_ESCALATION_AFTER` (default 2h, `dexTakerController/main.go`). Escalate-only: the row status is never changed. |
| 2. No post-release verification against the Bisq daemon | `verifyBisqPositionReleased` in `dexTakerController/internal/healthcheck/healthcheck.go`: requires `Trade.PayoutPublished()`, a payout txid that matches persisted metadata, and the txid visible on-chain before setting `TransactionComplete`. Mismatches and failures alert once. |
| 3. Dead `pollBisqDeposit` stub | Removed from `dexTakerController/internal/dexaccount/taker.go`. |

Behaviour is documented in `dexTakerController/internal/healthcheck/README.md`
("Bisq fiat-sent escalation", "Bisq payout verification").

## Still open

- **Bisq dispute / mediation detection.** `checkBisqTradeAnomaly` only alerts
  on `HasFailed` / `ErrorMessage`. The hand-built descriptor in
  `dexTakerController/internal/exchangeconnectors/dex/bisq/client.go` does not
  declare the trade's dispute fields, so a Bisq trade that enters mediation or
  arbitration produces no alert. HodlHodl and Mostro disputes already alert.

Out of scope here and tracked elsewhere: RoboSats release confirmation (`TODO`
in `verifyDexPositionReleased`), the ask-side trade cycle
(`dexTakerController/internal/tradeflow/tradeflow.go`, bid-only by design), and
Bisq v1 trade chat, which the daemon API does not expose
(`dexTakerController/internal/dexaccount/payments.go`).
