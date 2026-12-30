package tradeflow

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/metrics"
)

// withdrawalLookback bounds how far back the withdrawal history-match guard looks
// when deciding whether a recovery retry would double-withdraw.
const withdrawalLookback = 7 * 24 * time.Hour

// cexDetailsBundle mirrors what bundleCexDetails writes into CexTransactionDetails.
type cexDetailsBundle struct {
	Spot       *cexaccount.SpotOrderResult `json:"spot"`
	Hedge      *cexaccount.HedgeOpenResult `json:"hedge"`
	Withdrawal *WithdrawalResult           `json:"withdrawal"`
}

// recoveryContext is the rebuilt view of a stuck row: its original order plus the
// step results recorded so far.
type recoveryContext struct {
	id      uint
	order   Order
	bundle  cexDetailsBundle
	lndAddr string
}

// loadRecoveryContext reconstructs the order and prior-step results from a row so a
// recovery entrypoint can resume it without the original request.
func loadRecoveryContext(tx *db.Transaction) (*recoveryContext, error) {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil, fmt.Errorf("parse DexOfferCreation: %w", err)
	}
	if len(meta.TradeflowOrder) == 0 {
		return nil, fmt.Errorf("row has no tradeflow order snapshot; cannot recover")
	}
	var order Order
	if err := json.Unmarshal(meta.TradeflowOrder, &order); err != nil {
		return nil, fmt.Errorf("unmarshal tradeflow order snapshot: %w", err)
	}

	var bundle cexDetailsBundle
	if len(tx.CexTransactionDetails) > 0 {
		if err := json.Unmarshal(tx.CexTransactionDetails, &bundle); err != nil {
			return nil, fmt.Errorf("unmarshal cex transaction details: %w", err)
		}
	}

	// The withdrawal target: the LND hub on hub/swap routes, or the direct
	// destination (e.g. our bisq wallet) on the direct route.
	lndAddr := strings.TrimSpace(meta.LNDReceiveAddress)
	if lndAddr == "" {
		lndAddr = strings.TrimSpace(tx.HubAddress)
	}
	if lndAddr == "" {
		lndAddr = strings.TrimSpace(tx.DestinationAddress)
	}
	return &recoveryContext{id: tx.ID, order: order, bundle: bundle, lndAddr: lndAddr}, nil
}

func (rc *recoveryContext) confirmedSpot() bool {
	if _, err := spotWithdrawal(rc.bundle.Spot, rc.order); err != nil {
		return false
	}
	if rc.order.PlannedSpot == nil {
		// Legacy stored receipts can establish only the known principal.
		return spotMatchesOrder(rc.bundle.Spot, rc.order.BTCAmount)
	}
	return rc.matchesPlannedSpot(rc.bundle.Spot)
}

func (rc *recoveryContext) requestedSpotBTC() float64 {
	if rc.order.PlannedSpot != nil {
		return rc.order.PlannedSpot.QuantityBTC
	}
	return rc.order.BTCAmount
}

// ownsFill reports whether a receipt proves how much BTC this trade's own order
// bought, even when the trade cannot continue with that fill.
func (rc *recoveryContext) ownsFill(spot *cexaccount.SpotOrderResult) bool {
	requested := rc.requestedSpotBTC()
	if !terminalSpotFill(spot, requested) || !strings.EqualFold(spot.Provider, rc.order.Provider) {
		return false
	}
	return !strings.EqualFold(rc.order.Provider, "binance") || rc.matchesBinanceOrder(spot, requested)
}

// spentNothing returns the exchange's proof that this trade's own order closed
// empty before any later step started.
func (rc *recoveryContext) spentNothing(tx *db.Transaction, spot *cexaccount.SpotOrderResult) error {
	if rc.bundle.Spot != nil || rc.bundle.Hedge != nil || rc.bundle.Withdrawal != nil || tx.CexBitcoinAmount != 0 ||
		len(hedgeAttempts(tx)) != 0 || !strings.EqualFold(spot.Provider, rc.order.Provider) {
		return nil
	}
	if strings.EqualFold(rc.order.Provider, "binance") && !rc.matchesBinanceOrder(spot, rc.requestedSpotBTC()) {
		return nil
	}
	return spot.Unfilled()
}

func (rc *recoveryContext) matchesBinanceOrder(spot *cexaccount.SpotOrderResult, requested float64) bool {
	return rc.id != 0 && spot.ClientOrderID == spotClientOrderID(rc.id) && strings.EqualFold(spot.Side, "buy") &&
		strings.EqualFold(spot.Pair, "BTC"+rc.order.FiatCurrency) && sameBTC(spot.RequestedBTC, requested)
}

// reviewCause explains why recovery cannot continue with an owned fill.
func (rc *recoveryContext) reviewCause() error {
	if _, err := checkSpotFill(rc.bundle.Spot, rc.order, rc.requestedSpotBTC()); err != nil {
		return err
	}
	return fmt.Errorf("spot fill does not match the approved purchase")
}

func (rc *recoveryContext) matchesPlannedSpot(spot *cexaccount.SpotOrderResult) bool {
	plan := rc.order.PlannedSpot
	if plan == nil || rc.id == 0 || plan.QuantityBTC < rc.order.BTCAmount-0.5e-8 ||
		!spotMatchesOrder(spot, plan.QuantityBTC) || !strings.EqualFold(spot.Provider, rc.order.Provider) {
		return false
	}
	if rc.order.ResolvedRoute != nil && rc.order.ResolvedRoute.SnapshotRevision > 0 {
		if !positiveFinite(plan.MaxPrice) || !positiveFinite(plan.MaxDebitFiat) {
			return false
		}
		cost := spot.Execution.FilledFiat
		if cost == 0 {
			cost = spot.Execution.FilledBTC * spot.Execution.AverageRate
		}
		if !positiveFinite(cost) || cost > plan.MaxPrice*plan.QuantityBTC+1e-9 ||
			cost+spot.FeeInCurrency(rc.order.FiatCurrency) > plan.MaxDebitFiat+1e-9 ||
			spot.FeeInCurrency("BTC") > plan.MaxCommissionBTC {
			return false
		}
	}
	if strings.EqualFold(rc.order.Provider, "binance") {
		return rc.matchesBinanceOrder(spot, plan.QuantityBTC)
	}
	return true
}

// ResumeFromTradeflowStarted recovers a row stuck at CexTradeflowStarted. If the spot
// fill was already recorded (so the buy definitely happened), it resumes from the
// hedge step. A proven fill the trade cannot use is hedged and parked for review.
// An order that provably bought nothing ends the trade. If the spot outcome is
// unknown it cannot safely re-buy, so it parks the row at CexTradeflowNeedsReview
// for a human. It never calls MarketBuyBTC.
func (tf *TradeFlow) ResumeFromTradeflowStarted(ctx context.Context, tx *db.Transaction) (err error) {
	defer func() { metrics.TradeflowRecoveries.WithLabelValues("tradeflow_started", metrics.Result(err)).Inc() }()
	if tf.store == nil {
		return fmt.Errorf("tradeflow: recovery requires a transaction store")
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return err
	}
	ctx = cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding)

	if !rc.confirmedSpot() && !rc.ownsFill(rc.bundle.Spot) {
		if querier, ok := tf.svc.(spotOrderQuerier); ok {
			queried, qerr := querier.QuerySpotOrder(ctx, rc.order.Provider, rc.order.FiatCurrency, "", spotClientOrderID(tx.ID))
			if qerr == nil && queried != nil {
				if empty := rc.spentNothing(tx, queried); empty != nil {
					slog.Info("tradeflow recovery: spot order bought nothing; trade ended", "transaction_id", tx.ID, "order_id", queried.OrderID)
					return retireUnspentRow(tf.store, tx.ID, empty)
				}
			}
			if qerr == nil && rc.ownsFill(queried) {
				if err := recordSpotBuy(tf.store, tx.ID, queried, queried.Execution.FilledBTC); err != nil {
					return fmt.Errorf("tradeflow recovery: persist reconciled spot buy: %w", err)
				}
				rc.bundle.Spot = queried
				slog.Warn("tradeflow recovery: reconciled spot order by client_order_id",
					"transaction_id", tx.ID, "provider", rc.order.Provider, "order_id", queried.OrderID, "filled_btc", queried.Execution.FilledBTC)
			}
		}
	}

	usable := rc.confirmedSpot()
	if !usable && !rc.ownsFill(rc.bundle.Spot) {
		slog.Error("tradeflow recovery: spot-buy outcome unknown — parking for manual review",
			"transaction_id", tx.ID, "provider", rc.order.Provider)
		reason := "spot-buy outcome is missing and cannot be retried safely"
		if err := mutateRow(tf.store, tx.ID, func(t *db.Transaction) {
			t.SetStatus(db.StatusCexTradeflowNeedsReview, reason)
		}); err != nil {
			return err
		}
		tf.notifyNeedsReview(tx.ID, rc.order.Provider, string(db.StatusCexTradeflowNeedsReview), "Tradeflow recovery parked — spot-buy outcome unknown", reason)
		return nil
	}

	// A crash can leave a logged attempt without its final hedge receipt.
	// Reconcile that attempt by ID, never by opening another position.
	if rc.bundle.Hedge == nil && len(hedgeAttempts(tx)) != 0 {
		if err := markHedgeFailed(tf.store, tx.ID, rc.bundle.Spot, fmt.Errorf("interrupted hedge placement requires reconciliation")); err != nil {
			return err
		}
		tf.notifyNeedsReview(tx.ID, rc.order.HedgeVenue, string(db.StatusHedgeFailedNeedsReview), "Interrupted hedge placement parked for reconciliation", "attempting automated order-ID reconciliation")
		return tf.RecoverHedge(ctx, tx)
	}
	hedge := rc.bundle.Hedge
	if hedge == nil {
		// A legacy row can predate durable hedge attempts. Never add to
		// an existing position when recovering a missing receipt.
		snap, checkErr := tf.liveHedgePosition(ctx, rc.order.HedgeVenue, rc.order.HedgeInstrument, rc.order.HedgeAccount)
		if checkErr != nil || snap == nil || snap.Side != "flat" || snap.SizeBTC != 0 || strings.EqualFold(rc.order.HedgeVenue, "kraken_futures") {
			reason := fmt.Errorf("missing hedge receipt: verify position and instrument before resuming")
			if err := markHedgeFailed(tf.store, tx.ID, rc.bundle.Spot, reason); err != nil {
				return err
			}
			tf.notifyNeedsReview(tx.ID, rc.order.HedgeVenue, string(db.StatusHedgeFailedNeedsReview), "Recovery parked — missing hedge receipt", reason.Error())
			return nil
		}
		if !usable {
			_, err := tf.hedgeFillForReview(ctx, rc.order, tx.ID, rc.bundle.Spot, rc.requestedSpotBTC(), rc.reviewCause())
			return err
		}
		hedge, err = tf.openHedgeWithRetry(ctx, rc.order, tx.ID)
		if err != nil {
			slog.Error("tradeflow recovery: hedge still failing — parking at HedgeFailedNeedsReview",
				"transaction_id", tx.ID, "hedge_venue", rc.order.HedgeVenue, "err", err)
			if perr := markHedgeFailed(tf.store, tx.ID, rc.bundle.Spot, err); perr != nil {
				return perr
			}
			tf.notifyNeedsReview(tx.ID, rc.order.HedgeVenue, string(db.StatusHedgeFailedNeedsReview), "CRITICAL: Recovery hedge failed — unhedged BTC", err.Error())
			return nil
		}
	}
	if !usable {
		_, err := tf.parkHedgedFill(rc.order, tx.ID, rc.bundle.Spot, hedge, rc.reviewCause())
		return err
	}
	if err := recordHedge(tf.store, tx.ID, rc.order, rc.bundle.Spot, hedge); err != nil {
		return fmt.Errorf("tradeflow recovery: persist hedge: %w", err)
	}
	slog.Info("tradeflow recovery: resumed from CexTradeflowStarted, hedge open",
		"transaction_id", tx.ID, "venue", hedge.Venue)
	return nil
}

// RecoverHedge reconciles a row stuck at HedgeFailedNeedsReview: a hedge that
// errored during Run may have actually opened (delayed fill / lost
// confirmation). It advances to CexTradeSuccessful only when the venue proves
// that THIS trade's order — one of the client order ids logged on the row —
// filled at the expected side and size, and the live position covers that
// fill. Aggregate position size alone never advances the row: the instrument is
// shared, so any open position could belong to another trade. Anything
// unproven — no logged attempts, ambiguous order queries, an unreadable or
// inconsistent live position — leaves the row for manual review.
func (tf *TradeFlow) RecoverHedge(ctx context.Context, tx *db.Transaction) (err error) {
	defer func() { metrics.TradeflowRecoveries.WithLabelValues("hedge", metrics.Result(err)).Inc() }()
	if tf.store == nil {
		return fmt.Errorf("tradeflow: recovery requires a transaction store")
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return err
	}
	ctx = cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding)
	usable := rc.confirmedSpot()
	if !usable && !rc.ownsFill(rc.bundle.Spot) {
		return fmt.Errorf("tradeflow recovery: HedgeFailedNeedsReview row has no recorded spot fill")
	}

	attempts := hedgeAttempts(tx)
	if len(attempts) == 0 {
		// No order-level proof is possible (rows written before attempt logging
		// existed, or a hedge that never reached placement): advancing on
		// position size would risk attributing another trade's position.
		slog.Info("tradeflow recovery: no logged hedge attempts; leaving for manual review",
			"transaction_id", tx.ID, "venue", rc.order.HedgeVenue)
		return nil
	}

	side := strings.ToLower(strings.TrimSpace(rc.order.HedgeSide))
	var filled *cexaccount.HedgeOrderStatus
	var filledInst string
	var filledAccount *db.HedgeAccountIdentity
	for _, attempt := range attempts {
		if strings.TrimSpace(attempt.ClientOrderID) == "" && strings.TrimSpace(attempt.OrderID) == "" {
			return nil
		}
		attemptInst := strings.TrimSpace(attempt.Instrument)
		if attemptInst == "" {
			attemptInst = strings.TrimSpace(rc.order.HedgeInstrument)
		}
		attemptAccount := attempt.Account
		if attemptAccount == nil || !attemptAccount.IsPinned() {
			attemptAccount = rc.order.HedgeAccount
		}
		status, qerr := tf.queryHedgeOrder(ctx, rc.order.HedgeVenue, attemptInst, attempt.OrderID, attempt.ClientOrderID, attemptAccount)
		if qerr != nil {
			// One ambiguous attempt poisons the verdict: it may have filled
			// alongside (or instead of) the others, so no fill can be safely
			// attributed until every attempt resolves.
			slog.Warn("tradeflow recovery: hedge order query inconclusive; leaving for manual review",
				"transaction_id", tx.ID, "instrument", attemptInst, "client_order_id", attempt.ClientOrderID, "err", qerr)
			return nil
		}
		expected := attempt.SizeBTC
		if expected <= 0 {
			expected = rc.order.HedgeNotionalBTC // Logged before attempts stored their size.
		}
		if hedgeFillEnough(status, side, expected) {
			if filled != nil {
				slog.Warn("tradeflow recovery: multiple logged hedge orders filled; possible double hedge, leaving for manual review",
					"transaction_id", tx.ID, "first_order_id", filled.OrderID, "second_order_id", status.OrderID)
				return nil
			}
			filled = status
			filledInst = strings.TrimSpace(status.Instrument)
			if filledInst == "" {
				filledInst = attemptInst
			}
			filledAccount = attemptAccount
		} else if !hedgeOrderDead(status) {
			// An open or partially filled sibling could add exposure.
			return nil
		}
	}
	if filled == nil {
		// None of this trade's orders filled — still unhedged. Never place a
		// fresh hedge from here and never read the aggregate position as ours.
		return nil
	}

	snap, err := tf.liveHedgePosition(ctx, rc.order.HedgeVenue, filledInst, filledAccount)
	if err != nil {
		slog.Warn("tradeflow recovery: hedge order filled but live position unreadable; leaving for manual review",
			"transaction_id", tx.ID, "order_id", filled.OrderID, "err", err)
		return nil
	}
	if snap == nil || snap.Side != side || !sameBTC(snap.SizeBTC, filled.FilledBTC) {
		slog.Warn("tradeflow recovery: hedge order filled but live position disagrees; leaving for manual review",
			"transaction_id", tx.ID, "order_id", filled.OrderID, "filled_btc", filled.FilledBTC)
		return nil
	}
	if (filledAccount == nil || !filledAccount.IsPinned()) && snap.Account != nil && snap.Account.IsPinned() {
		filledAccount = snap.Account
	}

	hedge := &cexaccount.HedgeOpenResult{
		Venue:         rc.order.HedgeVenue,
		Instrument:    filled.Instrument,
		Side:          side,
		BTCNotional:   filled.FilledBTC,
		OrderID:       filled.OrderID,
		ClientOrderID: filled.ClientOrderID,
		Account:       filledAccount,
		Status:        "open_reconciled_during_recovery",
	}
	if strings.TrimSpace(hedge.ClientOrderID) == "" {
		hedge.ClientOrderID = filledClientOrderID(attempts, filled.OrderID)
	}
	if !usable {
		_, err := tf.parkHedgedFill(rc.order, tx.ID, rc.bundle.Spot, hedge, rc.reviewCause())
		return err
	}
	if err := recordHedge(tf.store, tx.ID, rc.order, rc.bundle.Spot, hedge); err != nil {
		return fmt.Errorf("tradeflow recovery: persist recovered hedge: %w", err)
	}
	slog.Warn("tradeflow recovery: this trade's hedge order proven filled — advancing to CexTradeSuccessful",
		"transaction_id", tx.ID, "venue", rc.order.HedgeVenue, "order_id", filled.OrderID, "filled_btc", filled.FilledBTC)
	return nil
}

// filledClientOrderID finds the logged client id for a reconciled venue order id.
func filledClientOrderID(attempts []db.HedgeAttemptMeta, orderID string) string {
	for _, attempt := range attempts {
		if strings.TrimSpace(attempt.OrderID) != "" && strings.EqualFold(strings.TrimSpace(attempt.OrderID), strings.TrimSpace(orderID)) {
			return attempt.ClientOrderID
		}
	}
	return ""
}

// ResumeWithdrawal only adopts a receipt identified by the original client key.
// An incomplete exchange history cannot rule out a successful submission.
func (tf *TradeFlow) ResumeWithdrawal(ctx context.Context, tx *db.Transaction) (err error) {
	defer func() { metrics.TradeflowRecoveries.WithLabelValues("withdrawal", metrics.Result(err)).Inc() }()
	if tf.store == nil {
		return fmt.Errorf("tradeflow: recovery requires a transaction store")
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return err
	}
	ctx = cexaccount.WithRecordedSpot(ctx, rc.order.SpotBinding)
	if !rc.confirmedSpot() || rc.bundle.Hedge == nil {
		return fmt.Errorf("tradeflow recovery: CexTradeSuccessful row missing spot/hedge details")
	}
	if rc.lndAddr == "" {
		return fmt.Errorf("tradeflow recovery: no LND withdrawal address on row %d", tx.ID)
	}
	settlement, err := settlementFor(rc.order)
	if err != nil {
		return err
	}

	withdrawAmountBTC, err := spotWithdrawal(rc.bundle.Spot, rc.order)
	if err != nil {
		return err
	}
	clientReqID := fmt.Sprintf("tradeflow-%d", tx.ID)

	// Guard: has a matching withdrawal already gone out?
	if existing, err := tf.svc.WithdrawalAlreadySent(ctx, rc.order.Provider, clientReqID, withdrawAmountBTC, rc.lndAddr, withdrawalLookback); err != nil {
		slog.Warn("tradeflow recovery: withdrawal history check failed; not issuing to avoid double-send",
			"transaction_id", tx.ID, "err", err)
		return err
	} else if existing != nil {
		slog.Warn("tradeflow recovery: withdrawal already exists on venue — recording, not resending",
			"transaction_id", tx.ID, "withdrawal_id", existing.WithdrawalID)
		result := withdrawalResultFrom(rc.order.Provider, existing, clientReqID, rc.lndAddr, withdrawAmountBTC)
		return recordWithdrawal(tf.store, tx.ID, rc.order, rc.bundle.Spot, rc.bundle.Hedge, result, rc.lndAddr, settlement)
	}

	reason := "Withdrawal has no matching receipt. Reconcile with the exchange before any new transfer."
	if err := mutateRow(tf.store, tx.ID, func(row *db.Transaction) {
		row.SetStatus(db.StatusCexTradeflowNeedsReview, reason)
	}); err != nil {
		return err
	}
	tf.notifyNeedsReview(tx.ID, rc.order.Provider, string(db.StatusCexTradeflowNeedsReview), "Withdrawal recovery parked — receipt missing", reason)
	return nil
}

// withdrawalResultFrom builds a Result around an already-existing withdrawal found by
// the history-match guard.
func withdrawalResultFrom(provider string, status *cexaccount.WithdrawalStatus, clientReqID, lndAddr string, filledBTC float64) *Result {
	addr := strings.TrimSpace(status.Address)
	if addr == "" {
		addr = lndAddr
	}
	return &Result{
		Withdrawal: &WithdrawalResult{
			Provider:        provider,
			WithdrawalID:    status.WithdrawalID,
			ClientRequestID: clientReqID,
			WalletAddress:   addr,
			AmountBTC:       filledBTC,
			CexStatus:       status.CexStatus,
		},
	}
}
