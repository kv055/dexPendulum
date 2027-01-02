# Bisq post-take trade flow: remaining gaps

Status of the Bisq v1 take → wait-for-fiat → release path, checked against the
code on 2026-12-30. The original investigation found three gaps; they and the
related dispute-detection item are closed.

## Closed

| Gap | Where it is handled now |
|---|---|
| 1. No Bisq-native fiat-wait fallback: a missed bank notification stalled the trade silently | `Trade.FiatSent()` in `dexTakerController/internal/exchangeconnectors/dex/bisq/tradephase.go` (payment-started flag plus phase/state fallbacks); `verifyBisqPositionTaken` and `maybeEscalateBisqFiatSent` in `dexTakerController/internal/healthcheck/healthcheck.go` send one Telegram anomaly after `BISQ_FIAT_ESCALATION_AFTER` (default 2h, `dexTakerController/main.go`). Escalate-only: the row status is never changed. |
| 2. No post-release verification against the Bisq daemon | `verifyBisqPositionReleased` in `dexTakerController/internal/healthcheck/healthcheck.go`: requires `Trade.PayoutPublished()`, a payout txid that matches persisted metadata, and the txid visible on-chain before setting `TransactionComplete`. Mismatches and failures alert once. |
| 3. Dead `pollBisqDeposit` stub | Removed from `dexTakerController/internal/dexaccount/taker.go`. |
| 4. Mediation or arbitration went unnoticed | The patched daemon reports `TradeInfo.dispute_state` (`dexUnifiedApi/bisq-patches/trade-dispute-state.patch`); `checkBisqDispute` in `dexTakerController/internal/healthcheck/healthcheck.go` acts on `Trade.InDispute()`. A daemon without the patch reports no dispute. |

Behaviour is documented in `dexTakerController/internal/healthcheck/README.md`
("Bisq fiat-sent escalation", "Bisq payout verification").

Out of scope here and tracked elsewhere: RoboSats release confirmation (`TODO`
in `verifyDexPositionReleased`), the ask-side trade cycle
(`dexTakerController/internal/tradeflow/tradeflow.go`, bid-only by design), and
Bisq v1 trade chat, which the daemon API does not expose
(`dexTakerController/internal/dexaccount/payments.go`).
