package healthcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

type accountAwareFakeHedge struct {
	liveErr      error
	liveSnap     *cexaccount.HedgeSnapshot
	closeCalls   int
	lastAccount  *db.HedgeAccountIdentity
	orderFilled  bool
	orderSide    string
	orderSizeBTC float64
}

func (f *accountAwareFakeHedge) CloseHedge(ctx context.Context, venue, side string, btcNotional float64, clientOrderID string) (*cexaccount.HedgeCloseResult, error) {
	return f.CloseHedgeForAccount(ctx, venue, "", side, btcNotional, clientOrderID, nil)
}

func (f *accountAwareFakeHedge) QueryHedgeOrder(ctx context.Context, venue, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error) {
	return f.QueryHedgeOrderForAccount(ctx, venue, "", orderID, clientOrderID, nil)
}

func (f *accountAwareFakeHedge) LiveHedgePosition(ctx context.Context, venue string) (*cexaccount.HedgeSnapshot, error) {
	return f.LiveHedgePositionForAccount(ctx, venue, "", nil)
}

func (f *accountAwareFakeHedge) CloseHedgeForAccount(_ context.Context, venue, instrument, side string, btcNotional float64, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeCloseResult, error) {
	f.lastAccount = account
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	f.closeCalls++
	f.orderFilled = true
	f.orderSide = side
	f.orderSizeBTC = btcNotional
	f.liveSnap = &cexaccount.HedgeSnapshot{Venue: venue, Side: "flat", SizeBTC: 0, Account: account}
	return &cexaccount.HedgeCloseResult{
		Venue: venue, Instrument: instrument, Side: side, BTCNotional: btcNotional,
		OrderID: "close-1", ClientOrderID: clientOrderID, Account: account, Status: "filled", ReduceOnly: true,
	}, nil
}

func (f *accountAwareFakeHedge) QueryHedgeOrderForAccount(_ context.Context, venue, instrument, orderID, clientOrderID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOrderStatus, error) {
	f.lastAccount = account
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	if !f.orderFilled {
		return nil, cexaccount.ErrHedgeOrderNotFound
	}
	return &cexaccount.HedgeOrderStatus{
		Venue: venue, Instrument: instrument, OrderID: "close-1", ClientOrderID: clientOrderID,
		Side: f.orderSide, Status: "filled", FilledBTC: f.orderSizeBTC,
	}, nil
}

func (f *accountAwareFakeHedge) LiveHedgePositionForAccount(_ context.Context, _ string, _ string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeSnapshot, error) {
	f.lastAccount = account
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	return f.liveSnap, nil
}

func TestHedgeCloseParksOnAccountIdentityMismatch(t *testing.T) {
	store := &fakeTransactionStore{}
	reviews := &fakeReviewFlagger{}
	notifier := &fakeAnomalyNotifier{enabled: true}
	pinned := &db.HedgeAccountIdentity{APIKeyID: 10, KeyFingerprint: "fp-a", AccountID: "binance:1001"}
	hedge := &accountAwareFakeHedge{
		liveErr: fmt.Errorf("%w: no active binance_futures key matches binance:1001", cexaccount.ErrHedgeAccountIdentityMismatch),
	}
	h := &HealthChecker{repo: store, hedge: hedge, reviews: reviews, anomaly: notifier}

	openRaw, _ := json.Marshal(cexaccount.HedgeOpenResult{
		Venue: "binance_futures", Instrument: "BTCUSDT", Side: "short",
		BTCNotional: 0.01, OrderID: "h-1", Account: pinned,
	})
	tx := &db.Transaction{
		ID:                            7,
		Status:                        db.StatusDexPositionReleased,
		CexHedgingPosition:            db.CexBinance,
		CexCounterPositionOpenDetails: openRaw,
	}

	if err := h.completeReleasedTransaction(context.Background(), tx); err != nil {
		t.Fatalf("completeReleasedTransaction returned error instead of parking: %v", err)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction must NOT be marked complete when exchange account identity mismatches")
	}
	if hedge.lastAccount == nil || hedge.lastAccount.AccountID != "binance:1001" {
		t.Fatalf("pinned account identity was not forwarded to hedge source: %+v", hedge.lastAccount)
	}
	if len(reviews.calls) != 1 {
		t.Fatalf("expected row to be flagged for review, got %+v", reviews.calls)
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("expected anomaly alert, got %+v", notifier.calls)
	}
}

func TestRoboSatsUnwindsHedgeOnSellerEscrowSettlementBeforeBuyerPayout(t *testing.T) {
	store := &fakeTransactionStore{}
	notifier := &fakeAnomalyNotifier{enabled: true}
	reviews := &fakeReviewFlagger{}
	pinned := &db.HedgeAccountIdentity{APIKeyID: 10, KeyFingerprint: "fp-a", AccountID: "binance:1001"}
	hedge := &accountAwareFakeHedge{
		liveSnap: &cexaccount.HedgeSnapshot{Venue: "binance_futures", Side: "short", SizeBTC: 0.01, Account: pinned},
	}
	orders := &fakeRoboSatsOrders{pos: &robosats.Position{ID: "4242", IsSeller: true, IsTaker: true, Status: robosats.StatusFailedLightning, StatusMessage: "buyer invoice routing failed"}}
	h := &HealthChecker{repo: store, robosats: orders, hedge: hedge, anomaly: notifier, reviews: reviews}

	tx := roboSatsReleasedTransaction(t)
	openRaw, _ := json.Marshal(cexaccount.HedgeOpenResult{
		Venue: "binance_futures", Instrument: "BTCUSDT", Side: "short",
		BTCNotional: 0.01, OrderID: "h-robo-1", Account: pinned,
	})
	tx.CexHedgingPosition = db.CexBinance
	tx.CexCounterPositionOpenDetails = openRaw

	// Tick 1 at StatusFailedLightning (15): must unwind hedge immediately, alert once, keep TransactionComplete=false.
	if err := h.verify(context.Background(), tx); err != nil {
		t.Fatalf("tick 1 failed: %v", err)
	}
	if hedge.closeCalls != 1 {
		t.Fatalf("closeCalls = %d, want 1", hedge.closeCalls)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction should stay incomplete while buyer payout is pending")
	}
	if !hedgeCloseVerified(tx) {
		t.Fatalf("expected verified hedge close proof on tx, got %s", string(tx.CexCounterPositionCloseDetails))
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("expected 1 alert for failed buyer payout, got %d", len(notifier.calls))
	}

	// Next 10 ticks while still at status 13/15: must NOT re-close hedge or spam alerts.
	for i := 0; i < 10; i++ {
		if i%2 == 0 {
			orders.pos.Status = robosats.StatusSendingSats
		} else {
			orders.pos.Status = robosats.StatusFailedLightning
		}
		if err := h.verify(context.Background(), tx); err != nil {
			t.Fatalf("repeat tick %d failed: %v", i, err)
		}
	}
	if hedge.closeCalls != 1 {
		t.Fatalf("duplicate hedge closes during repeated ticks: %d", hedge.closeCalls)
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("duplicate alerts during repeated ticks: %d", len(notifier.calls))
	}
	if tx.TransactionComplete {
		t.Fatal("transaction completed before StatusSuccessfulTrade")
	}

	// Final tick at StatusSuccessfulTrade (14): completes cleanly without placing another close.
	orders.pos.Status = robosats.StatusSuccessfulTrade
	if err := h.verify(context.Background(), tx); err != nil {
		t.Fatalf("final tick failed: %v", err)
	}
	if !tx.TransactionComplete {
		t.Fatal("expected transaction to complete on StatusSuccessfulTrade")
	}
	if hedge.closeCalls != 1 {
		t.Fatalf("unexpected extra close on completion: %d", hedge.closeCalls)
	}
}
