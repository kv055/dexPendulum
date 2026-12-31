// Hedge-close lifecycle & settlement gate.
//
// DELIBERATE DESIGN DECISION (do not change back to closing only at BTC release):
// The futures short is closed as soon as the DEX offer is taken
// (StatusDexPositionTaken), NOT held until StatusDexPositionReleased.
//
// Rationale:
//   - Once the DEX offer is taken, the BTC sale price in fiat is fixed. From
//     that point forward, in the normal path where the buyer pays and the trade
//     completes, the BTC is already economically sold; keeping the futures short
//     open across the multi-hour P2P fiat settlement window turns it into naked
//     directional/liquidation risk and funding drag rather than a hedge.
//   - The hedge exists strictly to cover price risk during the pre-take window
//     (CEX spot buy -> withdrawal confirmation -> DEX offer take).
//   - A trade that the DEX ends early stops the unwind. If the BTC comes back
//     after the hedge was closed, it gets one new hedge. See ended_sale.go.
//
// Enforcement across the lifecycle:
//   - verifyDexPositionTaken unwinds any open futures hedge via ensureHedgeClosed
//     as soon as the trade enters DexPositionTaken (and verifyDexFiatHasArrived
//     backstops this if fiat arrives before the next healthcheck tick runs).
//   - completeReleasedTransaction (and verifyBisqPositionReleased /
//     verifyRoboSatsPositionReleased) still calls ensureHedgeClosed as a final
//     settlement gate so a row can never mark TransactionComplete=true while
//     futures exposure remains open. Once closed at DexPositionTaken,
//     hedgeCloseVerified(tx) short-circuits immediately.
//
// Safety invariants of ensureHedgeClosed:
//   - close orders are always reduce-only, so a close can only shrink the
//     position, never grow or flip it — even when the requested size
//     overshoots the live position;
//   - every close attempt's client order id is persisted BEFORE the order is
//     sent, so a timed-out or crashed close is reconciled by id on the next
//     tick instead of being blindly re-placed (recovery/resume);
//   - guarded retry on Binance Futures ONLY: when an unacknowledged close
//     attempt (no venue OrderID) has two recent ErrHedgeOrderNotFound replies
//     separated by hedgeCloseNotFoundGrace and the live position matches the
//     full expected residual, a bounded retry places the next reduce-only close
//     instead of stranding a naked short forever. Kraken and Coinbase (which
//     cannot reliably prove order absence) stay fail-closed and park with
//     periodic re-alerts;
//   - settlement requires a fresh flat position. A complete fill with a
//     remaining position blocks both completion and another close.
//
// Hedgeless rows and rows with no recorded hedge open carry no hedge and
// complete on DEX evidence alone, as before.
package healthcheck

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"time"

	"commons/hedge"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/metrics"
)

// hedgeCloseSource executes and observes futures hedge closes. Satisfied by
// *cexaccount.Service; declared here so healthcheck depends only on what the
// settlement gate needs.
type hedgeCloseSource interface {
	CloseHedge(ctx context.Context, venue, side string, btcNotional float64, clientOrderID string) (*cexaccount.HedgeCloseResult, error)
	QueryHedgeOrder(ctx context.Context, venue, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePosition(ctx context.Context, venue string) (*cexaccount.HedgeSnapshot, error)
}

type instrumentHedgeCloseSource interface {
	CloseHedgeInstrument(ctx context.Context, venue, instrument, side string, btcNotional float64, clientOrderID string) (*cexaccount.HedgeCloseResult, error)
	QueryHedgeOrderInstrument(ctx context.Context, venue, instrument, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePositionForInstrument(ctx context.Context, venue, instrument string) (*cexaccount.HedgeSnapshot, error)
}

type accountHedgeCloseSource interface {
	CloseHedgeForAccount(ctx context.Context, venue, instrument, side string, btcNotional float64, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeCloseResult, error)
	QueryHedgeOrderForAccount(ctx context.Context, venue, instrument, orderID, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePositionForAccount(ctx context.Context, venue, instrument string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeSnapshot, error)
}

func (h *HealthChecker) closeHedgeLeg(ctx context.Context, leg *hedgeOpenLeg, side string, btcNotional float64, clientOrderID string) (*cexaccount.HedgeCloseResult, error) {
	if acctSrc, ok := h.hedge.(accountHedgeCloseSource); ok && leg != nil {
		return acctSrc.CloseHedgeForAccount(ctx, leg.venue, leg.instrument, side, btcNotional, clientOrderID, leg.account)
	}
	if instSrc, ok := h.hedge.(instrumentHedgeCloseSource); ok && leg != nil && strings.TrimSpace(leg.instrument) != "" {
		return instSrc.CloseHedgeInstrument(ctx, leg.venue, leg.instrument, side, btcNotional, clientOrderID)
	}
	return h.hedge.CloseHedge(ctx, leg.venue, side, btcNotional, clientOrderID)
}

func (h *HealthChecker) queryHedgeLegOrder(ctx context.Context, leg *hedgeOpenLeg, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error) {
	if acctSrc, ok := h.hedge.(accountHedgeCloseSource); ok && leg != nil {
		return acctSrc.QueryHedgeOrderForAccount(ctx, leg.venue, leg.instrument, orderID, clientOrderID, leg.account)
	}
	if instSrc, ok := h.hedge.(instrumentHedgeCloseSource); ok && leg != nil && strings.TrimSpace(leg.instrument) != "" {
		return instSrc.QueryHedgeOrderInstrument(ctx, leg.venue, leg.instrument, orderID, clientOrderID)
	}
	return h.hedge.QueryHedgeOrder(ctx, leg.venue, orderID, clientOrderID)
}

func (h *HealthChecker) liveHedgeLegPosition(ctx context.Context, leg *hedgeOpenLeg) (*cexaccount.HedgeSnapshot, error) {
	if acctSrc, ok := h.hedge.(accountHedgeCloseSource); ok && leg != nil {
		return acctSrc.LiveHedgePositionForAccount(ctx, leg.venue, leg.instrument, leg.account)
	}
	if instSrc, ok := h.hedge.(instrumentHedgeCloseSource); ok && leg != nil && strings.TrimSpace(leg.instrument) != "" {
		return instSrc.LiveHedgePositionForInstrument(ctx, leg.venue, leg.instrument)
	}
	return h.hedge.LiveHedgePosition(ctx, leg.venue)
}

const (
	// hedgeCloseFlatDustBTC is the residual at or below which a hedge counts
	// as flat: one satoshi. Anything above it is real exposure that must be
	// closed (or explicitly reviewed) before the transaction completes.
	hedgeCloseFlatDustBTC = 1e-8
	// hedgeCloseConfirmAttempts/hedgeCloseConfirmInterval bound the post-place
	// fill check: a market close should be visible on the venue almost
	// immediately, so a few quick polls separate propagation lag from a
	// genuinely unconfirmed close. Anything still unproven when the budget is
	// exhausted is reconciled from the durable attempt log on later ticks.
	hedgeCloseConfirmAttempts = 4
	hedgeCloseConfirmInterval = 500 * time.Millisecond
	// hedgeCloseNotFoundGrace is the minimum time after an unacknowledged
	// Binance close attempt before ErrHedgeOrderNotFound is treated as
	// eligible for reconciliation against the live position.
	hedgeCloseNotFoundGrace = 15 * time.Second
	// Do not infer non-placement from aged-out exchange history.
	hedgeCloseRetryWindow = 24 * time.Hour
	// maxBinanceNotFoundRetries caps total close attempts when retrying
	// unacknowledged Binance reduce-only closes before parking for review.
	maxBinanceNotFoundRetries = 3
	// hedgeCloseRealertInterval repeats parked hedge-close Telegram alerts
	// while live exposure remains open instead of alerting only once forever.
	hedgeCloseRealertInterval = 15 * time.Minute
)

// hedgeOpenLeg is the recorded futures hedge a settlement must unwind.
type hedgeOpenLeg struct {
	venue      string
	instrument string
	side       string // open side: "short" (bid) or "long" (ask)
	sizeBTC    float64
	account    *db.HedgeAccountIdentity
}

// hedgeCloseDetails is the audit record persisted to
// CexCounterPositionCloseDetails once the close is verified.
type hedgeCloseDetails struct {
	Venue       string                   `json:"venue"`
	Instrument  string                   `json:"instrument,omitempty"`
	Account     *db.HedgeAccountIdentity `json:"account,omitempty"`
	OpenSide    string                   `json:"open_side"`
	CloseSide   string                   `json:"close_side"`
	OpenSizeBTC float64                  `json:"open_size_btc"`
	ClosedBTC   float64                  `json:"closed_btc"`
	ResidualBTC float64                  `json:"residual_btc"`
	Proof       string                   `json:"proof"`
	OrderIDs    []string                 `json:"order_ids,omitempty"`
	LiveSide    string                   `json:"live_side,omitempty"`
	LiveSizeBTC float64                  `json:"live_size_btc,omitempty"`
	VerifiedAt  string                   `json:"verified_at"`
}

// completeReleasedTransaction marks a DEX-verified row complete — but only
// after its futures hedge is durably closed and verified flat. It returns nil
// without completing while the close is still in flight; the next tick
// resumes from the durable close-attempt log.
func (h *HealthChecker) completeReleasedTransaction(ctx context.Context, tx *db.Transaction) error {
	closed, err := h.ensureHedgeClosed(ctx, tx)
	if err != nil {
		return err
	}
	if !closed {
		return nil
	}
	tx.SetStatus(db.StatusDexPositionReleased, "")
	tx.TransactionComplete = true
	if err := h.repo.UpdateTransaction(tx); err != nil {
		tx.TransactionComplete = false
		return fmt.Errorf("persist completion: %w", err)
	}
	return nil
}

// ensureHedgeClosed drives the durable hedge-close lifecycle for a released
// row. It reports whether the trade's hedge exposure is reconciled flat and
// the row may complete. A false with a nil error means the close is in flight
// or parked for review: progress (if any) is already persisted and the next
// tick resumes it.
func (h *HealthChecker) ensureHedgeClosed(ctx context.Context, tx *db.Transaction) (bool, error) {
	return h.hedgeClosed(ctx, tx, true)
}

// hedgeClosed is ensureHedgeClosed. Without mayClose it only finds out how the close
// orders that were already sent ended. A hedge without such orders counts as open.
func (h *HealthChecker) hedgeClosed(ctx context.Context, tx *db.Transaction, mayClose bool) (bool, error) {
	leg, err := hedgeOpenLegOf(tx)
	if err != nil {
		return false, h.parkHedgeClose(ctx, tx, "hedge_close_unusable", "hedge close needs review: "+err.Error())
	}
	if leg == nil {
		return true, nil // no hedge to unwind
	}
	if hedgeCloseVerified(tx) {
		return true, nil // already closed and reconciled flat on an earlier tick
	}
	if raw := strings.TrimSpace(string(tx.CexCounterPositionCloseDetails)); raw != "" && raw != "null" && raw != "{}" {
		return false, h.parkHedgeClose(ctx, tx, "hedge_proof_mismatch", "existing close proof does not match the recorded hedge")
	}
	attempts := hedgeCloseAttemptsOf(tx)
	if !mayClose && len(attempts) == 0 {
		return false, nil
	}
	if h.hedge == nil {
		return false, fmt.Errorf("hedge close is not configured")
	}

	closed, pending, working, absentAttempts := h.reconcileCloseFills(ctx, leg, attempts)
	if working {
		for _, a := range attempts {
			at, err := time.Parse(time.RFC3339, a.At)
			if err != nil || h.nowTime().Sub(at) >= hedgeCloseRealertInterval {
				return false, h.parkHedgeClose(ctx, tx, "hedge_close_working", "working hedge close overdue; reconcile without replacing")
			}
		}
		// Even a flat snapshot cannot terminate a still-working order. Its
		// remaining quantity could consume another trade's hedge later.
		return false, nil
	}
	if hedgeResidualFlat(leg.sizeBTC - closed) {
		live, err := h.liveHedgeLegPosition(ctx, leg)
		if err != nil {
			if errors.Is(err, cexaccount.ErrHedgeAccountIdentityMismatch) {
				return false, h.parkHedgeClose(ctx, tx, "hedge_account_identity_mismatch", err.Error())
			}
			return false, err
		}
		if live == nil {
			return false, fmt.Errorf("empty live hedge snapshot")
		}
		if !hedgeLiveFlat(live) {
			return false, h.parkHedgeClose(ctx, tx, "hedge_close_live_residual", fmt.Sprintf("close orders filled %.8f BTC, but live %s position is still %s %.8f BTC; reconcile manually", closed, leg.venue, live.Side, live.SizeBTC))
		}
		h.recordCloseProof(tx, leg, closed, "order_fills", live)
		return true, h.repo.UpdateTransaction(tx)
	}

	live, liveErr := h.liveHedgeLegPosition(ctx, leg)
	if liveErr != nil && errors.Is(liveErr, cexaccount.ErrHedgeAccountIdentityMismatch) {
		return false, h.parkHedgeClose(ctx, tx, "hedge_account_identity_mismatch", liveErr.Error())
	}
	if liveErr == nil && hedgeLiveFlat(live) {
		h.recordCloseProof(tx, leg, closed, "live_flat", live)
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}

	if !mayClose {
		return false, liveErr
	}
	if pending {
		// A logged close may have filled an unknown amount: placing another
		// one now could close another trade's position on the shared
		// instrument. Park for review instead of re-placing blindly.
		return false, h.parkHedgeClose(ctx, tx, "hedge_close_ambiguous", "hedge close outcome is unconfirmed while exposure remains; parked for review without retry")
	}

	// A changed aggregate position cannot be attributed to this trade.
	// Reduce-only alone cannot prevent closing someone else's short.
	size := leg.sizeBTC - closed
	if liveErr != nil {
		return false, liveErr
	}
	if live == nil || live.Side != leg.side || !(size > hedgeCloseFlatDustBTC) || !(math.Abs(live.SizeBTC-size) <= hedgeCloseFlatDustBTC) {
		return false, h.parkHedgeClose(ctx, tx, "hedge_close_inconsistent", fmt.Sprintf("live hedge does not match expected residual %.8f BTC", size))
	}
	if len(absentAttempts) > 0 && len(attempts) >= maxBinanceNotFoundRetries {
		return false, h.parkHedgeClose(ctx, tx, "hedge_close_retry_exhausted", "Binance retry budget exhausted")
	}

	// One negative lookup, even long after a timeout, cannot establish
	// absence. Require two observations separated across sweeps, with
	// matching exposure each time. A restart must preserve the first one.
	for _, a := range absentAttempts {
		now := h.nowTime().UTC()
		if a.FirstNotFoundAt == nil {
			a.FirstNotFoundAt = &now
			return false, h.recordHedgeCloseAttempt(tx, a)
		}
		at, _ := time.Parse(time.RFC3339, a.At) // checked by binanceRetryCandidate
		if a.FirstNotFoundAt.Before(at) || a.FirstNotFoundAt.After(now) {
			return false, h.parkHedgeClose(ctx, tx, "hedge_close_bad_time", "invalid Binance absence observation")
		}
		if now.Sub(*a.FirstNotFoundAt) < hedgeCloseNotFoundGrace {
			return false, nil
		}
	}

	if err := h.placeHedgeClose(ctx, tx, leg, size); err != nil {
		if errors.Is(err, cexaccount.ErrHedgeAccountIdentityMismatch) {
			return false, h.parkHedgeClose(ctx, tx, "hedge_account_identity_mismatch", err.Error())
		}
		var park *hedgeClosePark
		if errors.As(err, &park) {
			return false, h.parkHedgeClose(ctx, tx, park.kind, park.reason)
		}
		return false, err
	}

	// The just-placed close was given a moment to fill; reconcile everything
	// uniformly before deciding.
	closed, _, working, _ = h.reconcileCloseFills(ctx, leg, hedgeCloseAttemptsOf(tx))
	if working {
		// Even a flat snapshot cannot terminate a still-working order. Its
		// remaining quantity could consume another trade's hedge later.
		return false, nil
	}
	if hedgeResidualFlat(leg.sizeBTC - closed) {
		live, err := h.liveHedgeLegPosition(ctx, leg)
		if err != nil {
			if errors.Is(err, cexaccount.ErrHedgeAccountIdentityMismatch) {
				return false, h.parkHedgeClose(ctx, tx, "hedge_account_identity_mismatch", err.Error())
			}
			return false, err
		}
		if live == nil {
			return false, fmt.Errorf("empty live hedge snapshot")
		}
		if !hedgeLiveFlat(live) {
			return false, h.parkHedgeClose(ctx, tx, "hedge_close_live_residual", fmt.Sprintf("close orders filled %.8f BTC, but live %s position is still %s %.8f BTC; reconcile manually", closed, leg.venue, live.Side, live.SizeBTC))
		}
		h.recordCloseProof(tx, leg, closed, "order_fills", live)
		return true, h.repo.UpdateTransaction(tx)
	}
	if live, liveErr := h.liveHedgeLegPosition(ctx, leg); liveErr != nil && errors.Is(liveErr, cexaccount.ErrHedgeAccountIdentityMismatch) {
		return false, h.parkHedgeClose(ctx, tx, "hedge_account_identity_mismatch", liveErr.Error())
	} else if liveErr == nil && hedgeLiveFlat(live) {
		h.recordCloseProof(tx, leg, closed, "live_flat", live)
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}
	return false, nil
}

// hedgeClosePark is a non-error park: the close cannot proceed without an
// operator, the row is flagged, and the tick ends quietly.
type hedgeClosePark struct {
	kind   string
	reason string
}

func (e *hedgeClosePark) Error() string { return e.reason }

// parkHedgeClose flags the row for review and alerts periodically (every
// hedgeCloseRealertInterval while exposure remains open), returning nil so
// the tick ends quietly and retries on later ticks.
func (h *HealthChecker) parkHedgeClose(ctx context.Context, tx *db.Transaction, kind, reason string) error {
	metrics.HedgeFailures.WithLabelValues(string(tx.CexHedgingPosition)).Inc()
	tradeID := ""
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil {
		tradeID = meta.ContractID()
	}
	if tradeID == "" {
		tradeID = fmt.Sprintf("tx-%d", tx.ID)
	}
	detail := fmt.Sprintf("tx=%d status=%s %s", tx.ID, tx.Status, reason)
	_ = h.flagForReview(ctx, tx, "Hedge close needs review")
	return h.notifyAnomalyPeriodic(ctx, tx, tradeID, kind, "hedge close needs review", detail, hedgeCloseRealertInterval)
}

func (h *HealthChecker) nowTime() time.Time {
	if h != nil && h.now != nil {
		return h.now()
	}
	return time.Now()
}

// binanceRetryCandidate reports whether an unacknowledged Binance
// close attempt may start or continue the two-observation waiting period.
// Missing history is ambiguous outside the short retry window.
func (h *HealthChecker) binanceRetryCandidate(leg *hedgeOpenLeg, attempt db.HedgeAttemptMeta, qerr error, now time.Time) bool {
	if leg == nil || leg.venue != "binance_futures" {
		return false
	}
	if strings.TrimSpace(attempt.OrderID) != "" {
		return false
	}
	if !errors.Is(qerr, cexaccount.ErrHedgeOrderNotFound) {
		return false
	}
	attemptAt, err := time.Parse(time.RFC3339, strings.TrimSpace(attempt.At))
	if err != nil {
		return false
	}
	age := now.Sub(attemptAt)
	return age >= 0 && age < hedgeCloseRetryWindow
}

// reconcileCloseFills totals the proven fills of this trade's logged close
// orders. Unqueryable attempts (Kraken only keeps seconds-old orders,
// transport failures) contribute nothing and set pending; callers fall back
// to the live residual read instead of treating an absence as a zero.
// Recent unacknowledged Binance attempts with an explicit negative lookup
// are returned separately for further checks by ensureHedgeClosed.
func (h *HealthChecker) reconcileCloseFills(ctx context.Context, leg *hedgeOpenLeg, attempts []db.HedgeAttemptMeta) (closedBTC float64, pending, working bool, absentAttempts []db.HedgeAttemptMeta) {
	closeSide := hedgeCloseSide(leg.side)
	now := h.nowTime()
	for _, attempt := range attempts {
		if strings.TrimSpace(attempt.ClientOrderID) == "" && strings.TrimSpace(attempt.OrderID) == "" {
			pending = true
			continue
		}
		status, qerr := h.queryHedgeLegOrder(ctx, leg, attempt.OrderID, attempt.ClientOrderID)
		if qerr != nil || status == nil {
			if h.binanceRetryCandidate(leg, attempt, qerr, now) {
				absentAttempts = append(absentAttempts, attempt)
				continue
			}
			pending = true
			continue
		}
		if (attempt.ClientOrderID != "" && status.ClientOrderID != "" && status.ClientOrderID != attempt.ClientOrderID) ||
			(attempt.OrderID != "" && status.OrderID != "" && status.OrderID != attempt.OrderID) ||
			(status.Instrument != "" && leg.instrument != "" && !strings.EqualFold(status.Instrument, leg.instrument)) ||
			!(status.FilledBTC >= 0 && status.FilledBTC <= leg.sizeBTC+hedgeCloseFlatDustBTC) {
			pending = true
			continue
		}
		if s := strings.TrimSpace(status.Side); s != "" && !strings.EqualFold(s, closeSide) {
			pending = true // wrong side on our own close id: do not attribute
			continue
		}
		switch strings.ToLower(strings.TrimSpace(status.Status)) {
		case "new", "pending", "open", "partially_filled":
			working = true
		case "filled":
			closedBTC += status.FilledBTC
		case "cancelled", "canceled", "rejected", "expired":
			closedBTC += status.FilledBTC // usually zero; a capped reduce-only may still have filled partly
		default:
			pending = true // unknown: may yet fill
		}
	}
	return closedBTC, pending, working, absentAttempts
}

// placeHedgeClose logs one reduce-only close attempt durably BEFORE sending
// it, places the order, and gives the venue a moment to fill. A placement
// error is reconciled by id: a proven fill is attributed (no duplicate), a
// terminal cancellation permits a residual close next tick, and anything ambiguous
// parks for review — never a blind re-place.
func (h *HealthChecker) placeHedgeClose(ctx context.Context, tx *db.Transaction, leg *hedgeOpenLeg, sizeBTC float64) error {
	attempts := hedgeCloseAttemptsOf(tx)
	attempt := len(attempts) + 1
	for _, a := range attempts {
		if a.Attempt >= attempt {
			attempt = a.Attempt + 1
		}
	}
	clientID := hedgeCloseClientOrderID(tx.ID, attempt)
	if err := h.recordHedgeCloseAttempt(tx, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: leg.venue, Instrument: leg.instrument, Account: leg.account}); err != nil {
		return fmt.Errorf("hedge close attempt %d not logged (client_order_id=%s): %v; parked without placing", attempt, clientID, err)
	}

	res, err := h.closeHedgeLeg(ctx, leg, hedgeCloseSide(leg.side), sizeBTC, clientID)
	if err != nil {
		if errors.Is(err, cexaccount.ErrHedgeAccountIdentityMismatch) {
			return err
		}
		return h.reconcileCloseError(ctx, tx, leg, attempt, clientID, err)
	}
	if res == nil || strings.TrimSpace(res.OrderID) == "" {
		return &hedgeClosePark{kind: "hedge_close_no_receipt", reason: fmt.Sprintf("hedge close attempt %d returned no order id on %s (client_order_id=%s); parked for review", attempt, leg.venue, clientID)}
	}
	acct := leg.account
	if res.Account != nil && res.Account.IsPinned() {
		acct = res.Account
	}
	_ = h.recordHedgeCloseAttempt(tx, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: leg.venue, Instrument: leg.instrument, Account: acct, OrderID: strings.TrimSpace(res.OrderID)})
	h.confirmCloseFill(ctx, leg, clientID, res.OrderID)
	return nil
}

// reconcileCloseError resolves a failed close placement by id.
func (h *HealthChecker) reconcileCloseError(ctx context.Context, tx *db.Transaction, leg *hedgeOpenLeg, attempt int, clientID string, placeErr error) error {
	status, qerr := h.queryHedgeLegOrder(ctx, leg, "", clientID)
	if qerr == nil && hedgeCloseFillProven(status, hedgeCloseSide(leg.side)) {
		_ = h.recordHedgeCloseAttempt(tx, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: leg.venue, OrderID: strings.TrimSpace(status.OrderID)})
		return nil // attributed: the error hid an accepted close; reconcile totals it
	}
	if qerr == nil && hedgeCloseOrderDead(status) {
		return nil // proven absence: retry with a fresh id next tick
	}
	return &hedgeClosePark{kind: "hedge_close_ambiguous", reason: fmt.Sprintf("hedge close placement failed (%v) and reconciliation is inconclusive; parked for review without retry", placeErr)}
}

// confirmCloseFill polls the venue for the just-placed close's fill so a
// fast market close completes in the same tick. The result is advisory: the
// caller re-reconciles the durable log uniformly afterwards, and anything
// still unproven is picked up by later ticks (or the live-flat fallback).
func (h *HealthChecker) confirmCloseFill(ctx context.Context, leg *hedgeOpenLeg, clientOrderID, orderID string) {
	for i := 0; i < hedgeCloseConfirmAttempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(hedgeCloseConfirmInterval):
			}
		}
		status, qerr := h.queryHedgeLegOrder(ctx, leg, orderID, clientOrderID)
		if qerr != nil || status == nil {
			continue // propagation lag or ambiguity: consume budget, reconcile later
		}
		switch strings.ToLower(strings.TrimSpace(status.Status)) {
		case "filled", "cancelled", "canceled", "rejected", "expired":
			return
		default:
			continue // still open: keep polling, then let later ticks reconcile
		}
	}
}

// recordHedgeCloseAttempt appends a close attempt to the durable log (or
// attaches the venue's order id to an already-logged client id) and persists
// the row. The client id must be on disk before the order is sent.
func (h *HealthChecker) recordHedgeCloseAttempt(tx *db.Transaction, attempt db.HedgeAttemptMeta) error {
	if strings.TrimSpace(attempt.ClientOrderID) == "" {
		return fmt.Errorf("client order id is required")
	}
	if strings.TrimSpace(attempt.At) == "" {
		attempt.At = h.nowTime().UTC().Format(time.RFC3339)
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	updated := false
	for i := range meta.HedgeCloseAttempts {
		if strings.EqualFold(strings.TrimSpace(meta.HedgeCloseAttempts[i].ClientOrderID), strings.TrimSpace(attempt.ClientOrderID)) {
			if attempt.FirstNotFoundAt != nil {
				meta.HedgeCloseAttempts[i].FirstNotFoundAt = attempt.FirstNotFoundAt
			}
			if strings.TrimSpace(attempt.OrderID) != "" {
				meta.HedgeCloseAttempts[i].OrderID = strings.TrimSpace(attempt.OrderID)
			}
			if strings.TrimSpace(attempt.Venue) != "" {
				meta.HedgeCloseAttempts[i].Venue = strings.TrimSpace(attempt.Venue)
			}
			if strings.TrimSpace(attempt.Instrument) != "" {
				meta.HedgeCloseAttempts[i].Instrument = strings.TrimSpace(attempt.Instrument)
			}
			if attempt.Account != nil && attempt.Account.IsPinned() {
				meta.HedgeCloseAttempts[i].Account = attempt.Account
			}
			updated = true
			break
		}
	}
	if !updated {
		meta.HedgeCloseAttempts = append(meta.HedgeCloseAttempts, attempt)
	}
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	tx.DexOfferCreation = raw
	return h.repo.UpdateTransaction(tx)
}

func (h *HealthChecker) recordCloseProof(tx *db.Transaction, leg *hedgeOpenLeg, closedBTC float64, proof string, live *cexaccount.HedgeSnapshot) {
	verifiedAt := time.Now().UTC()
	if h.now != nil {
		verifiedAt = h.now().UTC()
	}
	details := hedgeCloseDetails{
		Venue:       leg.venue,
		Instrument:  leg.instrument,
		Account:     leg.account,
		OpenSide:    leg.side,
		CloseSide:   hedgeCloseSide(leg.side),
		OpenSizeBTC: leg.sizeBTC,
		ClosedBTC:   closedBTC,
		ResidualBTC: leg.sizeBTC - closedBTC,
		Proof:       proof,
		VerifiedAt:  verifiedAt.Format(time.RFC3339),
	}
	if details.Account == nil && live != nil && live.Account != nil && live.Account.IsPinned() {
		details.Account = live.Account
	}
	// ClosedBTC is attributable fills only. A verified live-flat snapshot
	// independently proves zero remaining exposure even without order history.
	if proof == "live_flat" && hedgeLiveFlat(live) || details.ResidualBTC < 0 {
		details.ResidualBTC = 0
	}
	for _, a := range hedgeCloseAttemptsOf(tx) {
		if id := strings.TrimSpace(a.OrderID); id != "" {
			details.OrderIDs = append(details.OrderIDs, id)
		}
	}
	if live != nil {
		details.LiveSide = strings.ToLower(strings.TrimSpace(live.Side))
		details.LiveSizeBTC = live.SizeBTC
	}
	if raw, err := json.Marshal(details); err == nil {
		tx.CexCounterPositionCloseDetails = raw
	}
}

// hedgeOpenLegOf extracts the recorded futures hedge from the row. A nil leg
// with a nil error means the row carries no hedge (hedgeless mode, or no open
// ever recorded) and settlement completes on DEX evidence alone.
func hedgeOpenLegOf(tx *db.Transaction) (*hedgeOpenLeg, error) {
	if tx == nil {
		return nil, nil
	}
	if strings.EqualFold(strings.TrimSpace(tx.TradeMode), "hedgeless_double_collateral") {
		return nil, nil
	}
	hasOpen := len(strings.TrimSpace(string(tx.CexCounterPositionOpenDetails))) > 0 &&
		strings.TrimSpace(string(tx.CexCounterPositionOpenDetails)) != "null"
	if !hasOpen && strings.TrimSpace(string(tx.CexHedgingPosition)) == "" {
		return nil, nil
	}
	leg := &hedgeOpenLeg{}
	var instrument string
	if hasOpen {
		var open struct {
			Instrument  string                   `json:"instrument"`
			Venue       string                   `json:"venue"`
			Side        string                   `json:"side"`
			BTCNotional float64                  `json:"btc_notional"`
			Account     *db.HedgeAccountIdentity `json:"account,omitempty"`
		}
		if err := json.Unmarshal(tx.CexCounterPositionOpenDetails, &open); err != nil {
			return nil, fmt.Errorf("hedge open details are not parseable: %w", err)
		}
		instrument = strings.ToUpper(strings.TrimSpace(open.Instrument))
		leg.instrument = instrument
		leg.venue = strings.ToLower(strings.TrimSpace(open.Venue))
		leg.side = strings.ToLower(strings.TrimSpace(open.Side))
		leg.sizeBTC = open.BTCNotional
		if open.Account != nil && open.Account.IsPinned() {
			leg.account = open.Account
		}
	}
	if leg.account == nil {
		if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil {
			if len(meta.TradeflowOrder) > 0 {
				var snap struct {
					HedgeAccount *db.HedgeAccountIdentity `json:"hedge_account,omitempty"`
				}
				if json.Unmarshal(meta.TradeflowOrder, &snap) == nil && snap.HedgeAccount != nil && snap.HedgeAccount.IsPinned() {
					leg.account = snap.HedgeAccount
				}
			}
			if leg.account == nil {
				for i := len(meta.HedgeAttempts) - 1; i >= 0; i-- {
					if meta.HedgeAttempts[i].Account != nil && meta.HedgeAttempts[i].Account.IsPinned() {
						leg.account = meta.HedgeAttempts[i].Account
						break
					}
				}
			}
		}
	}
	if leg.venue == "" {
		leg.venue = hedgeVenueFromCex(tx.CexHedgingPosition)
	}
	if leg.venue == "kraken_futures" {
		if instrument == "" || leg.sizeBTC <= 0 {
			return nil, fmt.Errorf("legacy or unidentified Kraken hedge %q requires manual reconciliation", instrument)
		}
		if _, err := hedge.NormalizeInstrument(hedge.VenueKrakenFutures, instrument); err != nil {
			return nil, fmt.Errorf("legacy or unidentified Kraken hedge %q requires manual reconciliation", instrument)
		}
	}
	if leg.side == "" {
		leg.side = "short"
		if strings.EqualFold(strings.TrimSpace(tx.Direction), "ask") {
			leg.side = "long"
		}
	}
	if leg.side != "short" && leg.side != "long" {
		return nil, fmt.Errorf("unknown hedge side %q", leg.side)
	}
	switch leg.venue {
	case "kraken_futures", "coinbase_futures", "binance_futures":
	default:
		return nil, fmt.Errorf("unknown hedge venue %q", leg.venue)
	}
	if leg.sizeBTC <= 0 {
		leg.sizeBTC = tx.CexBitcoinAmount
	}
	if !(leg.sizeBTC > 0) || math.IsInf(leg.sizeBTC, 0) {
		return nil, fmt.Errorf("hedge size is unknown (open details carry no notional and no spot fill is recorded)")
	}
	return leg, nil
}

// hedgeCloseAttemptsOf loads the durable close-attempt log from a row.
func hedgeCloseAttemptsOf(tx *db.Transaction) []db.HedgeAttemptMeta {
	if tx == nil {
		return nil
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil
	}
	return meta.HedgeCloseAttempts
}

// hedgeCloseSide returns the close direction for an open side.
func hedgeCloseSide(openSide string) string {
	if strings.EqualFold(strings.TrimSpace(openSide), "long") {
		return "short"
	}
	return "long"
}

// hedgeResidualFlat reports whether the trade's own reconciled residual —
// open size minus this trade's proven close fills — is dust.
func hedgeResidualFlat(residualBTC float64) bool {
	return residualBTC <= hedgeCloseFlatDustBTC
}

func hedgeLiveFlat(live *cexaccount.HedgeSnapshot) bool {
	return live != nil && strings.EqualFold(live.Side, "flat") && live.SizeBTC == 0
}

// hedgeCloseVerified reports whether CexCounterPositionCloseDetails already
// holds a durable verified hedge-close proof for this transaction.
func hedgeCloseVerified(tx *db.Transaction) bool {
	if tx == nil {
		return false
	}
	raw := strings.TrimSpace(string(tx.CexCounterPositionCloseDetails))
	if raw == "" || raw == "null" || raw == "{}" {
		return false
	}
	var details hedgeCloseDetails
	if err := json.Unmarshal(tx.CexCounterPositionCloseDetails, &details); err != nil {
		return false
	}
	leg, err := hedgeOpenLegOf(tx)
	if err != nil || leg == nil || details.Venue != leg.venue || details.Instrument != leg.instrument || details.OpenSide != leg.side ||
		math.Abs(details.OpenSizeBTC-leg.sizeBTC) > hedgeCloseFlatDustBTC || details.LiveSide != "flat" || details.LiveSizeBTC != 0 {
		return false
	}
	if leg.account.IsPinned() && (details.Account == nil || *details.Account != *leg.account) {
		return false
	}
	if _, err := time.Parse(time.RFC3339, details.VerifiedAt); err != nil {
		return false
	}
	// Older live_flat records stored unattributed fills as a positive
	// residual. Never let a later position resurrect that retired leg.
	return details.Proof == "live_flat" || (details.Proof == "order_fills" && hedgeResidualFlat(details.ResidualBTC) && hedgeResidualFlat(leg.sizeBTC-details.ClosedBTC))
}

// hedgeCloseFillProven reports whether the venue confirms a close order
// filled (fully or partly) on the expected close side.
func hedgeCloseFillProven(status *cexaccount.HedgeOrderStatus, closeSide string) bool {
	if status == nil {
		return false
	}
	if s := strings.TrimSpace(status.Side); s != "" && !strings.EqualFold(s, closeSide) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "filled", "partially_filled":
		return status.FilledBTC > hedgeCloseFlatDustBTC
	default:
		return false
	}
}

// hedgeCloseOrderDead reports whether the venue confirms a close order can
// never fill further.
func hedgeCloseOrderDead(status *cexaccount.HedgeOrderStatus) bool {
	if status == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "cancelled", "canceled", "rejected", "expired":
		return true
	default:
		return false
	}
}

// hedgeVenueFromCex maps the legacy per-trade hedging-exchange column to a
// futures venue id. Open details carry the venue directly; this covers rows
// whose open receipt predates it.
func hedgeVenueFromCex(exchange db.CexExchange) string {
	switch strings.ToLower(strings.TrimSpace(string(exchange))) {
	case "kraken":
		return "kraken_futures"
	case "coinbase":
		return "coinbase_futures"
	case "binance":
		return "binance_futures"
	default:
		return strings.ToLower(strings.TrimSpace(string(exchange)))
	}
}

// hedgeCloseClientOrderID derives the deterministic per-attempt idempotency
// key for a persisted trade's close. The "tf-<txid>-c<attempt>" form fits
// every venue (INTX allows at most 18 chars); absurdly large ids fall back to
// a deterministic compact hash of the same inputs so resumed runs reuse the
// same key. Close keys never collide with open keys ("-h").
func hedgeCloseClientOrderID(txID uint, attempt int) string {
	if txID == 0 {
		return ephemeralHedgeCloseBase() + fmt.Sprintf("-c%d", attempt)
	}
	id := fmt.Sprintf("tf-%d-c%d", txID, attempt)
	if len(id) <= 18 {
		return id
	}
	h := fnv.New64a()
	fmt.Fprintf(h, "close/%d/%d", txID, attempt)
	return fmt.Sprintf("cx%012x", h.Sum64()&0xffffffffffff)
}

// ephemeralHedgeCloseBase mints a unique-per-invocation key base for closes
// without a persisted row id.
func ephemeralHedgeCloseBase() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("c0-%x", uint32(time.Now().UnixNano()))
	}
	return "c0-" + hex.EncodeToString(b[:])
}
