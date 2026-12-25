package tradeflow

import (
	"context"
	"errors"
	"sync"
	"testing"

	"dexTakerController/internal/db"
)

type recordingAnomalyAlerter struct {
	mu     sync.Mutex
	events []string
}

func (r *recordingAnomalyAlerter) NotifyAnomaly(_ context.Context, exchange, tradeID, reason, _ string) error {
	r.mu.Lock()
	r.events = append(r.events, exchange+":"+tradeID+":"+reason)
	r.mu.Unlock()
	return nil
}

func TestNotifyNeedsReviewDeduplicatesPerTradeAndStatus(t *testing.T) {
	alerter := &recordingAnomalyAlerter{}
	tf := New(nil, nil).WithAnomalyNotifier(alerter)

	tf.notifyNeedsReview(42, "binance_futures", string(db.StatusHedgeFailedNeedsReview), "hedge failed", "detail")
	tf.notifyNeedsReview(42, "binance_futures", string(db.StatusHedgeFailedNeedsReview), "hedge failed", "detail")
	tf.notifyNeedsReview(42, "binance", string(db.StatusCexTradeflowNeedsReview), "spot unconfirmed", "detail")

	if len(alerter.events) != 2 {
		t.Fatalf("events = %v, want 2 deduplicated alerts", alerter.events)
	}
}

type feeEstimatingHedgelessWallet struct {
	fakeHedgelessWallet
	feeRate int64
	feeErr  error
}

func (w *feeEstimatingHedgelessWallet) EstimateFeeRate(context.Context, int) (int64, error) {
	return w.feeRate, w.feeErr
}

func TestResolveHedgelessFeeRateDynamicAndBounded(t *testing.T) {
	tf := New(nil, nil)

	tf.hedgelessWallet = &feeEstimatingHedgelessWallet{feeRate: 24}
	rate, err := tf.resolveHedgelessFeeRate(context.Background())
	if err != nil || rate != 24 {
		t.Fatalf("got (%d, %v), want (24, nil)", rate, err)
	}

	tf.hedgelessWallet = &feeEstimatingHedgelessWallet{feeErr: errors.New("rpc timeout")}
	if _, err := tf.resolveHedgelessFeeRate(context.Background()); err == nil {
		t.Fatal("expected fail-closed error when fee estimator errors")
	}

	tf.hedgelessWallet = &feeEstimatingHedgelessWallet{feeRate: 600}
	if _, err := tf.resolveHedgelessFeeRate(context.Background()); err == nil {
		t.Fatal("expected fail-closed error above 500 sat/vB safety cap")
	}
}
