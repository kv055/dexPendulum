package tradeflow

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"commons/apierror"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/pretrade"
)

// closedEmpty is what an exchange reports for a price-limited order that found
// no seller at its price.
func closedEmpty(provider, clientID string, requested float64) *cexaccount.SpotOrderResult {
	return &cexaccount.SpotOrderResult{
		Provider: provider, Pair: "BTCEUR", Side: "BUY", RequestedBTC: requested, OrderID: "empty-1", ClientOrderID: clientID,
		Status: "expired", Execution: &cexaccount.ExecutionDetail{OrderStatus: "expired"},
	}
}

func TestSpotOrderWithoutFillEndsTheTrade(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*cexaccount.SpotOrderResult)
		ended  bool
	}{
		"closed empty":    {func(*cexaccount.SpotOrderResult) {}, true},
		"still open":      {func(r *cexaccount.SpotOrderResult) { r.Execution.OrderStatus = "open" }, false},
		"unknown status":  {func(r *cexaccount.SpotOrderResult) { r.Execution.OrderStatus = "unknown" }, false},
		"incomplete poll": {func(r *cexaccount.SpotOrderResult) { r.Execution.PollIncomplete = true }, false},
		"no execution":    {func(r *cexaccount.SpotOrderResult) { r.Execution = nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc := happyFake()
			svc.spotResult = closedEmpty("binance", "", 0.01)
			tc.change(svc.spotResult)
			store := newFakeStore()
			_, err := New(svc, store).Run(t.Context(), persistOrder())
			if err == nil || svc.hedgeCallCount+svc.withdrawCallCount != 0 {
				t.Fatalf("err=%v hedge=%d withdrawal=%d", err, svc.hedgeCallCount, svc.withdrawCallCount)
			}
			row := store.only(t)
			if row.TransactionComplete != tc.ended || isChecking(t, row) == tc.ended {
				t.Fatalf("complete=%t status=%s", row.TransactionComplete, row.Status)
			}
			// A stored receipt would demand a settlement statement for no trade.
			if ended := len(row.CexTransactionDetails) == 0 && row.CexBitcoinAmount == 0; tc.ended && !ended {
				t.Fatalf("empty order left a purchase: %s", row.CexTransactionDetails)
			}
			if !tc.ended {
				return
			}
			if row.StatusReason == nil || !strings.Contains(*row.StatusReason, "empty-1") {
				t.Fatalf("reason lost the order id: %v", row.StatusReason)
			}
			if ae, ok := apierror.As(err); !ok || ae.Status != http.StatusConflict || !strings.Contains(ae.Message, "without buying anything") {
				t.Fatalf("operator message: %v", err)
			}
		})
	}
}

func TestRecoveryEndsATradeWhoseOrderBoughtNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*db.Transaction, *cexaccount.SpotOrderResult)
		ended  bool
	}{
		"closed empty":  {func(*db.Transaction, *cexaccount.SpotOrderResult) {}, true},
		"other order":   {func(_ *db.Transaction, r *cexaccount.SpotOrderResult) { r.ClientOrderID = "tf-99-s1" }, false},
		"other venue":   {func(_ *db.Transaction, r *cexaccount.SpotOrderResult) { r.Provider = "kraken" }, false},
		"still open":    {func(_ *db.Transaction, r *cexaccount.SpotOrderResult) { r.Execution.OrderStatus = "open" }, false},
		"hedge started": {func(tx *db.Transaction, _ *cexaccount.SpotOrderResult) { addHedgeAttempt(t, tx) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			order := persistOrder()
			order.Provider = "binance"
			order.PlannedSpot = &pretrade.SpotBudget{QuantityBTC: order.BTCAmount}
			store := newFakeStore()
			id, err := createTradeflowRow(store, order, "bc1qlnd", "onchain_hub")
			if err != nil {
				t.Fatal(err)
			}
			empty := closedEmpty("binance", spotClientOrderID(id), order.BTCAmount)
			tc.change(store.rows[id], empty)
			svc := &queryableSpotService{fakeService: happyFake(), queriedSpot: empty}
			if err := New(svc, store).ResumeExchangeTrade(t.Context(), store.rows[id]); err != nil {
				t.Fatal(err)
			}
			row := store.rows[id]
			if row.TransactionComplete != tc.ended || isChecking(t, row) == tc.ended {
				t.Fatalf("complete=%t status=%s", row.TransactionComplete, row.Status)
			}
			if svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount != 0 {
				t.Fatal("recovery moved funds")
			}
		})
	}
}

func addHedgeAttempt(t *testing.T, tx *db.Transaction) {
	t.Helper()
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	meta.HedgeAttempts = []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-1-h1"}}
	if tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta); err != nil {
		t.Fatal(err)
	}
}

func TestBisqSpotStepReportsAnEmptyOrder(t *testing.T) {
	order := persistOrder()
	order.Provider, order.Dex, order.TransactionID = "binance", "bisq", 1
	empty := closedEmpty("binance", spotClientOrderID(1), order.BTCAmount)
	svc := &queryableSpotService{fakeService: happyFake(), queriedSpot: empty}
	svc.spotResult = empty
	store := newFakeStore()
	if err := store.CreateTransaction(&db.Transaction{Dex: db.DexBisq, Status: db.StatusCexTradeflowStarted}); err != nil {
		t.Fatal(err)
	}
	step, err := (&ProductionBisqStepDriver{TF: New(svc, store)}).spotBuyStep(order, bisqPreTradeReceipt{SpotAmountBTC: order.BTCAmount})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := step.Perform(t.Context(), ""); !errors.Is(err, cexaccount.ErrSpotNotFilled) {
		t.Fatalf("perform: %v", err)
	}
	if _, err := step.Reconcile(t.Context(), db.BisqAction{}); !errors.Is(err, cexaccount.ErrSpotNotFilled) {
		t.Fatalf("reconcile: %v", err)
	}
	empty.Execution.PollIncomplete = true
	if _, err := step.Reconcile(context.Background(), db.BisqAction{}); err == nil || errors.Is(err, cexaccount.ErrNothingBought) {
		t.Fatalf("unclear order: %v", err)
	}
}
