package tradeflow

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/metrics"
)

// terminalSpotFill reports whether the exchange proves how much BTC a finished
// order bought. The fill can be partial. A fill above the requested quantity
// contradicts the order, so its amount is not trusted.
func terminalSpotFill(spot *cexaccount.SpotOrderResult, requested float64) bool {
	if spot == nil || strings.TrimSpace(spot.OrderID) == "" || spot.Execution == nil || spot.Execution.PollIncomplete ||
		!positiveFinite(spot.Execution.FilledBTC) || spot.Execution.FilledBTC > requested+0.5e-8 {
		return false
	}
	switch strings.ToLower(spotFillStatus(spot)) {
	case "filled", "canceled", "cancelled", "expired":
		return true
	default:
		return false
	}
}

// checkSpotFill returns the BTC to withdraw, or why the trade cannot continue
// with a terminal fill.
func checkSpotFill(spot *cexaccount.SpotOrderResult, order Order, requested float64) (float64, error) {
	if !spotMatchesOrder(spot, requested) {
		return 0, fmt.Errorf("spot order %s bought only %.8f of %.8f BTC, not matching the requested amount", spot.OrderID, spot.Execution.FilledBTC, requested)
	}
	return spotWithdrawal(spot, order)
}

// reviewHedgeSize sizes the hedge for a fill the trade cannot continue with. A
// complete fill keeps its planned hedge. A partial fill is rounded down to the
// venue's lot; zero means it is below the venue minimum.
func (tf *TradeFlow) reviewHedgeSize(ctx context.Context, order Order, spot *cexaccount.SpotOrderResult, requested float64) (float64, error) {
	if spotMatchesOrder(spot, requested) {
		return order.HedgeNotionalBTC, nil
	}
	instrument := tf.resolveHedgeInstrument(ctx, order.HedgeVenue, order.HedgeInstrument)
	limit := math.Min(order.HedgeNotionalBTC, spot.Execution.FilledBTC)
	var err error
	// Only reads market rules, so a failed attempt is safe to repeat.
	for attempt := range hedgeMaxAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(hedgeRetryDelay):
			}
		}
		var size float64
		if size, err = tf.svc.HedgeSizeWithin(ctx, order.HedgeVenue, instrument, limit); err == nil {
			return size, nil
		}
	}
	return 0, fmt.Errorf("cannot size hedge on %s: %w", order.HedgeVenue, err)
}

func unhedgedDetail(cause string, filled float64, venue string) string {
	return fmt.Sprintf("%s. UNHEDGED: %.8f BTC is below the minimum order on %s. Sell or hedge it manually", cause, filled, venue)
}

func reviewHedgedDetail(cause string, filled, hedged float64, venue string) string {
	detail := fmt.Sprintf("%s. Hedged %.8f BTC on %s", cause, hedged, venue)
	if rest := filled - hedged; rest >= 0.5e-8 {
		detail += fmt.Sprintf("; %.8f BTC remains unhedged", rest)
	}
	return detail + ". Nothing was withdrawn. Sell the BTC and close the short together"
}

// hedgeFillForReview protects BTC that was bought but cannot be used, then
// parks the trade. It never withdraws. The returned text describes the
// exposure; the error is set only when the outcome could not be saved.
func (tf *TradeFlow) hedgeFillForReview(ctx context.Context, order Order, txID uint, spot *cexaccount.SpotOrderResult, requested float64, cause error) (string, error) {
	persist := tf.store != nil && txID > 0
	filled := spot.Execution.FilledBTC
	size, err := tf.reviewHedgeSize(ctx, order, spot, requested)
	if err == nil && size <= 0 {
		detail := unhedgedDetail(cause.Error(), filled, order.HedgeVenue)
		metrics.HedgeFailures.WithLabelValues(order.HedgeVenue).Inc()
		if persist {
			err = mutateRow(tf.store, txID, func(tx *db.Transaction) { tx.SetStatus(db.StatusCexTradeflowNeedsReview, detail) })
			tf.notifyNeedsReview(txID, order.Provider, string(db.StatusCexTradeflowNeedsReview), "CRITICAL: Unusable spot fill — unhedged BTC", detail)
		}
		return detail, err
	}
	var hedge *cexaccount.HedgeOpenResult
	if err == nil {
		order.HedgeNotionalBTC = size
		hedge, err = tf.openHedgeWithRetry(ctx, order, txID)
	}
	if err != nil {
		failure := fmt.Errorf("%w. UNHEDGED: %.8f BTC, hedge on %s failed: %w", cause, filled, order.HedgeVenue, err)
		metrics.HedgeFailures.WithLabelValues(order.HedgeVenue).Inc()
		var saveErr error
		if persist {
			saveErr = markHedgeFailed(tf.store, txID, spot, failure)
			tf.notifyNeedsReview(txID, order.HedgeVenue, string(db.StatusHedgeFailedNeedsReview), "CRITICAL: Hedge failed after spot buy — unhedged BTC", failure.Error())
		}
		return failure.Error(), saveErr
	}
	return tf.parkHedgedFill(order, txID, spot, hedge, cause)
}

// parkHedgedFill saves an open hedge for an unusable fill and alerts.
func (tf *TradeFlow) parkHedgedFill(order Order, txID uint, spot *cexaccount.SpotOrderResult, hedge *cexaccount.HedgeOpenResult, cause error) (string, error) {
	detail := reviewHedgedDetail(cause.Error(), spot.Execution.FilledBTC, hedge.BTCNotional, order.HedgeVenue)
	var err error
	if tf.store != nil && txID > 0 {
		err = recordReviewHedge(tf.store, txID, order, spot, hedge, detail)
		tf.notifyNeedsReview(txID, order.Provider, string(db.StatusCexTradeflowNeedsReview), "Unusable spot fill hedged — manual review required", detail)
	}
	return detail, err
}
