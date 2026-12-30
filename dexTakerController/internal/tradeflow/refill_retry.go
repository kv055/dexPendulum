package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
)

// ErrRefillNotRetryable means the refill does not wait for a purchase, or
// another purchase could spend twice.
var ErrRefillNotRetryable = errors.New("pool refill cannot be retried")

// RetryPoolRefill hands a parked replacement purchase back to the refill worker
// with a new retry window. It places no order itself. The operator has checked
// that the exchange shows no purchase for this trade and that nobody bought the
// BTC by hand. An unresolved order is looked up again here, because the check by
// eye must agree with the exchange.
func (tf *TradeFlow) RetryPoolRefill(ctx context.Context, transactionID uint, operator, note string) (*db.Transaction, error) {
	if tf.store == nil {
		return nil, fmt.Errorf("tradeflow: transaction store is not configured")
	}
	unlock, err := tf.store.LockExecution(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	tx, details, err := loadRefill(tf.store, transactionID)
	if err != nil {
		return nil, err
	}
	reject := func(format string, args ...any) (*db.Transaction, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{ErrRefillNotRetryable}, args...)...)
	}
	if tx.TradeMode != cexaccount.TradeModeHedgelessDoubleCollateral || tx.BTCPoolRefillStatus != refillNeedsReview || tx.TransactionComplete {
		return reject("it is not parked for review")
	}
	switch tx.Status {
	case db.StatusDexPositionTaken, db.StatusDexFiatHasArrived, db.StatusDexPositionReleased:
	default:
		return reject("resolve the trade itself first, its status is %s", tx.Status)
	}
	rc, err := loadRecoveryContext(tx)
	if err != nil {
		return nil, err
	}

	status := refillPending
	if n := len(details.Attempts); n > 0 {
		last := &details.Attempts[n-1]
		switch {
		case !boughtNothing(details.Attempts[:n-1]):
			return reject("an earlier purchase is unresolved")
		case last.NothingBought != "":
		case last.Withdrawal != nil || !last.SpotBoughtAt.IsZero():
			return reject("the BTC was already bought, check its withdrawal to the pool instead")
		default:
			if status, err = tf.resolveRefillOrder(ctx, tx.ID, rc.order, last, operator); err != nil {
				return nil, err
			}
		}
	} else if tx.Dex == db.DexBisq {
		return reject("the Bisq worker recorded no purchase to repeat, buy the BTC by hand and close the trade")
	}

	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil, err
	}
	meta.ReviewResolutions = append(meta.ReviewResolutions, db.ReviewResolution{
		Action: db.ReviewRetryRefill, Operator: operator, Note: note, At: time.Now().UTC(),
		PreviousStatus: tx.Status, PreviousReason: details.LastError,
	})
	if tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta); err != nil {
		return nil, err
	}
	details.RetryUntil, details.LastError = time.Time{}, ""
	if tx.BTCPoolRefillDetails, err = json.Marshal(details); err != nil {
		return nil, err
	}
	tx.BTCPoolRefillStatus = status
	if err := tf.store.UpdateTransaction(tx); err != nil {
		return nil, err
	}
	tf.rearmAlerts(tx.ID, "refill:"+refillNeedsReview, "refill:retrying")
	return tf.store.GetTransaction(tx.ID)
}

// resolveRefillOrder settles what an unclear purchase attempt did and returns
// the refill state to continue from.
func (tf *TradeFlow) resolveRefillOrder(ctx context.Context, txID uint, order Order, attempt *refillAttempt, operator string) (string, error) {
	clientID := refillSpotClientOrderID(txID, attempt.Attempt)
	spot, err := tf.lookupRefillOrder(cexaccount.WithRecordedSpot(ctx, order.SpotBinding), txID, order, *attempt)
	if cexaccount.SpotOrderMissing(err) {
		if time.Since(attempt.CreatedAt) < refillRecoveryGrace {
			return "", fmt.Errorf("%w: order %s is only seconds old and may still appear on %s", ErrRefillNotRetryable, clientID, order.Provider)
		}
		attempt.NothingBought = fmt.Sprintf("%s has no order %s, confirmed by %s", order.Provider, clientID, operator)
		return refillPending, nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s can't say what happened to order %s (%v)", ErrRefillNotRetryable, order.Provider, clientID, err)
	}
	if empty := spot.Unfilled(); empty != nil {
		attempt.Spot, attempt.NothingBought = spot, empty.Error()
		return refillPending, nil
	}
	if !spotMatchesOrder(spot, attempt.RequestedBTC) {
		return "", fmt.Errorf("%w: order %s has no complete fill on %s", ErrRefillNotRetryable, clientID, order.Provider)
	}
	if _, err := spotWithdrawal(spot, order); err != nil {
		return "", fmt.Errorf("%w: order %s was filled but can't be withdrawn (%v)", ErrRefillNotRetryable, clientID, err)
	}
	// The worker adopts this fill and withdraws it.
	return refillSpotBuyPending, nil
}
