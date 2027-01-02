package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/cex/binance"
	"dexTakerController/internal/pretrade"
)

// TestRefillRules checks the rules themselves. These tests cover what it cannot reach:
// the operator's retry and trades that an older version saved.

// refillRowStore is all that paidDEX needs of a store.
type refillRowStore interface {
	transactionStore
	UpdateTransaction(*db.Transaction) error
}

// paidDEX saves a trade right after the DEX got the BTC from our wallet.
func paidDEX(t *testing.T, store refillRowStore, order Order) uint {
	t.Helper()
	if order.PlannedSpot == nil {
		order.PlannedSpot = &pretrade.SpotBudget{QuantityBTC: order.BTCAmount + .000003}
	}
	id, err := createHedgelessRow(store, order, .1, "bc1qlnd")
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.GetTransaction(id)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	sats := int64(order.RequiredBTCLiquidity*1e8 + .5)
	meta.WalletFunding = &db.WalletFundingIntent{Address: "escrow", TxID: "spent", AmountSat: sats, FeeSat: 300}
	if row.DexOfferCreation, err = db.MarshalDexOfferCreation(meta); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTransaction(row); err != nil {
		t.Fatal(err)
	}
	if err := recordHedgelessDEXTaken(store, id, order, &DEXFundingResult{AmountBTC: order.RequiredBTCLiquidity, TxID: "spent", Method: "onchain", FeeSat: 300, Destination: "escrow"}, map[string]any{"contract_id": "c"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// scriptedRefill fills every purchase and answers order lookups from a script.
type scriptedRefill struct {
	*hedgelessFakeService
	ids    []string
	budget pretrade.SpotBudget // of the last purchase
	lookup func(id string) (*cexaccount.SpotOrderResult, error)
}

func (s *scriptedRefill) MarketBuyBTCForRefill(_ context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.ids, s.refillAmounts, s.budget = append(s.ids, p.SpotClientOrderID), append(s.refillAmounts, amount), p.SpotBudget
	return filledRefill(p.SpotClientOrderID, amount, amount), nil
}

func (s *scriptedRefill) QuerySpotOrder(_ context.Context, _, _, _, id string) (*cexaccount.SpotOrderResult, error) {
	return s.lookup(id)
}

// filledRefill is an order that closed after it bought some or all of the BTC.
func filledRefill(id string, requested, bought float64) *cexaccount.SpotOrderResult {
	status := "filled"
	if bought < requested {
		status = "expired"
	}
	return &cexaccount.SpotOrderResult{Provider: "binance", Pair: "BTCEUR", Side: "BUY", RequestedBTC: requested, OrderID: "order-" + id, ClientOrderID: id,
		Status: status, Execution: &cexaccount.ExecutionDetail{FilledBTC: bought, FilledFiat: bought * 50000, OrderStatus: status}}
}

const refillTestBTC = .018003 // the traded amount and the miner fee

// oldRefill is a trade whose refill an older version saved in this state.
func oldRefill(t *testing.T, status string, edit func(*db.Transaction, map[string]any)) (*TradeFlow, *scriptedRefill, *fakeStore, uint) {
	t.Helper()
	svc, store := &scriptedRefill{hedgelessFakeService: hedgelessService()}, newFakeStore()
	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC, order.RequiredBTCLiquidity = 0, order.BTCAmount
	id := paidDEX(t, store, order)
	row := store.rows[id]
	row.BTCPoolRefillStatus = status
	old := time.Now().Add(-2 * time.Hour)
	saved := map[string]any{"lnd_address": "bc1qlnd", "last_error": "why it stopped",
		"attempts": []map[string]any{{"attempt": 1, "requested_btc": refillTestBTC, "created_at": old}}}
	if edit != nil {
		edit(row, saved)
	}
	var err error
	if row.BTCPoolRefillDetails, err = json.Marshal(saved); err != nil {
		t.Fatal(err)
	}
	return New(svc, store).WithChainConfirmationSource(confirmedChain{}), svc, store, id
}

func firstAttempt(saved map[string]any) map[string]any {
	return saved["attempts"].([]map[string]any)[0]
}

func missingOrder(id string) (*cexaccount.SpotOrderResult, error) {
	return nil, fmt.Errorf("binance: spot order %q: %w", id, binance.ErrSpotOrderNotFound)
}

func TestRefillsOfOlderVersionsFinish(t *testing.T) {
	bought := func(btc float64) func(string) (*cexaccount.SpotOrderResult, error) {
		return func(id string) (*cexaccount.SpotOrderResult, error) { return filledRefill(id, refillTestBTC, btc), nil }
	}
	withReceipt := func(_ *db.Transaction, saved map[string]any) {
		a := firstAttempt(saved)
		a["spot"], a["spot_bought_at"] = filledRefill("rf-1-s1", refillTestBTC, refillTestBTC), time.Now().Add(-time.Hour)
	}
	sent := &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd-old", CexStatus: "completed", Address: "bc1qlnd", TxHash: "refill-tx"}
	for name, tc := range map[string]struct {
		status      string
		edit        func(*db.Transaction, map[string]any)
		lookup      func(string) (*cexaccount.SpotOrderResult, error)
		alreadySent *cexaccount.WithdrawalStatus
		want        string
		orders      []string
		transfers   int
	}{
		"no purchase yet": {status: refillPending, edit: func(_ *db.Transaction, saved map[string]any) { delete(saved, "attempts") },
			want: refillWithdrawalInitiated, orders: []string{"rf-1-s1"}, transfers: 1},
		"last order was empty": {status: refillPending, edit: func(_ *db.Transaction, saved map[string]any) {
			firstAttempt(saved)["nothing_bought"] = "ask above limit"
		},
			want: refillWithdrawalInitiated, orders: []string{"rf-1-s2"}, transfers: 1},
		"order unknown, filled":      {status: refillSpotBuyPending, lookup: bought(refillTestBTC), want: refillWithdrawalInitiated, transfers: 1},
		"order unknown, half filled": {status: refillSpotBuyPending, lookup: bought(.009), want: refillWithdrawalInitiated, orders: []string{"rf-1-s2"}, transfers: 1},
		"order unknown, not found":   {status: refillSpotBuyPending, lookup: missingOrder, want: refillSpotBuyPending},
		"someone else's order": {status: refillSpotBuyPending, lookup: func(string) (*cexaccount.SpotOrderResult, error) {
			return filledRefill("rf-2-s1", refillTestBTC, refillTestBTC), nil
		}, want: refillSpotBuyPending},
		"bought, transfer found":          {status: refillSpotBought, edit: withReceipt, alreadySent: sent, want: refillWithdrawalInitiated},
		"bought, transfer not found":      {status: refillSpotBought, edit: withReceipt, want: refillSpotBought},
		"bought, but the receipt is lost": {status: refillSpotBought, lookup: missingOrder, want: refillSpotBought},
		"on the way to our wallet": {status: refillWithdrawalInitiated, edit: func(tx *db.Transaction, saved map[string]any) {
			withReceipt(tx, saved)
			firstAttempt(saved)["withdrawal"] = WithdrawalResult{Provider: "binance", WithdrawalID: "wd-old", WalletAddress: "bc1qlnd", AmountBTC: refillTestBTC}
		}, alreadySent: sent, want: refillRestored},
	} {
		t.Run(name, func(t *testing.T) {
			tf, svc, store, id := oldRefill(t, tc.status, tc.edit)
			svc.lookup, svc.withdrawAlreadySent, svc.withdrawStatus, svc.balances = tc.lookup, tc.alreadySent, tc.alreadySent, []float64{.1}
			for range 2 {
				if err := tf.advanceRefill(t.Context(), store.rows[id]); err != nil {
					t.Fatal(err)
				}
				if got := store.rows[id].BTCPoolRefillStatus; got == refillWithdrawalInitiated || got == tc.want {
					break
				}
			}
			row := store.rows[id]
			if row.BTCPoolRefillStatus != tc.want || !slices.Equal(svc.ids, tc.orders) || svc.withdrawCallCount != tc.transfers || row.Status != db.StatusDexPositionTaken {
				t.Fatalf("trade=%s refill=%s orders=%v transfers=%d saved=%s", row.Status, row.BTCPoolRefillStatus, svc.ids, svc.withdrawCallCount, row.BTCPoolRefillDetails)
			}
			if tc.transfers == 1 && !sameBTC(svc.lastWithdrawAmount, refillTestBTC) {
				t.Fatalf("sent %.8f BTC", svc.lastWithdrawAmount)
			}
		})
	}
}

// A second order may spend only what the first one left of the approved budget.
func TestRefillOrdersShareOneBudget(t *testing.T) {
	tf, svc, store, id := oldRefill(t, refillSpotBuyPending, nil)
	svc.lookup = func(id string) (*cexaccount.SpotOrderResult, error) {
		return filledRefill(id, refillTestBTC, .009), nil
	}
	for range 2 {
		if err := tf.advanceRefill(t.Context(), store.rows[id]); err != nil {
			t.Fatal(err)
		}
	}
	rc, err := loadRecoveryContext(store.rows[id])
	if err != nil {
		t.Fatal(err)
	}
	whole, err := spotBudget(rc.order, refillTestBTC)
	if err != nil {
		t.Fatal(err)
	}
	got, spent := svc.budget, .009*50000
	if !sameBTC(got.QuantityBTC, refillTestBTC-.009) || got.WithdrawBTC != refillTestBTC || got.MaxPrice != whole.MaxPrice ||
		math.Abs(whole.MaxDebitFiat-spent-got.MaxDebitFiat) > .005 {
		t.Fatalf("second order %+v, whole trade %+v, spent %.2f", got, whole, spent)
	}
}

func TestOperatorRetriesParkedRefill(t *testing.T) {
	found := func(bought float64) func(string) (*cexaccount.SpotOrderResult, error) {
		return func(id string) (*cexaccount.SpotOrderResult, error) {
			if bought == 0 {
				return closedEmpty("binance", id, refillTestBTC), nil
			}
			return filledRefill(id, refillTestBTC, bought), nil
		}
	}
	offline := func(string) (*cexaccount.SpotOrderResult, error) { return nil, errors.New("503") }
	for name, tc := range map[string]struct {
		edit   func(*db.Transaction, map[string]any)
		lookup func(string) (*cexaccount.SpotOrderResult, error)
		want   string   // refill status after the retry, empty when it is refused
		orders []string // that the worker sends afterwards
	}{
		"nothing ordered": {edit: func(_ *db.Transaction, saved map[string]any) { delete(saved, "attempts") }, want: refillPending, orders: []string{"rf-1-s1"}},
		"proven empty": {edit: func(_ *db.Transaction, saved map[string]any) {
			firstAttempt(saved)["nothing_bought"] = "ask above limit"
		},
			want: refillPending, orders: []string{"rf-1-s2"}},
		"partly bought": {edit: func(_ *db.Transaction, saved map[string]any) {
			firstAttempt(saved)["spot"] = filledRefill("rf-1-s1", refillTestBTC, .009)
		}, want: refillPending, orders: []string{"rf-1-s2"}},
		"order missing":      {lookup: missingOrder, want: refillPending, orders: []string{"rf-1-s2"}},
		"order closed empty": {lookup: found(0), want: refillSpotBuyPending, orders: []string{"rf-1-s2"}},
		"order half filled":  {lookup: found(.009), want: refillSpotBuyPending, orders: []string{"rf-1-s2"}},
		"order filled":       {lookup: found(refillTestBTC), want: refillSpotBuyPending},
		"too recent":         {edit: func(_ *db.Transaction, saved map[string]any) { firstAttempt(saved)["created_at"] = time.Now() }, lookup: missingOrder},
		"exchange offline":   {lookup: offline},
		"all bought": {edit: func(_ *db.Transaction, saved map[string]any) {
			firstAttempt(saved)["spot"] = filledRefill("rf-1-s1", refillTestBTC, refillTestBTC)
		}, lookup: found(refillTestBTC)},
		"trade parked":   {edit: func(tx *db.Transaction, _ map[string]any) { tx.Status = db.StatusTransactionNeedsReview }, lookup: missingOrder},
		"refill running": {edit: func(tx *db.Transaction, _ map[string]any) { tx.BTCPoolRefillStatus = refillSpotBuyPending }, lookup: missingOrder},
	} {
		t.Run(name, func(t *testing.T) {
			tf, svc, store, id := oldRefill(t, refillNeedsReview, tc.edit)
			svc.lookup = tc.lookup
			before := *store.rows[id]
			got, err := tf.RetryPoolRefill(t.Context(), id, "kili", "order history is empty")
			if len(svc.ids) != 0 || svc.withdrawCallCount != 0 {
				t.Fatal("the operator action moved funds itself")
			}
			if tc.want == "" {
				after := store.rows[id]
				if !errors.Is(err, ErrRefillNotRetryable) || after.BTCPoolRefillStatus != before.BTCPoolRefillStatus ||
					string(after.BTCPoolRefillDetails) != string(before.BTCPoolRefillDetails) {
					t.Fatalf("not refused: %v, refill %s", err, after.BTCPoolRefillStatus)
				}
				return
			}
			if err != nil || got.BTCPoolRefillStatus != tc.want {
				t.Fatalf("%v %+v", err, got)
			}
			meta, err := db.ParseDexOfferCreation(got.DexOfferCreation)
			if err != nil || len(meta.ReviewResolutions) != 1 {
				t.Fatalf("decision not recorded: %v", err)
			}
			if r := meta.ReviewResolutions[0]; r.Action != db.ReviewRetryRefill || r.Operator != "kili" || r.Note != "order history is empty" || r.PreviousReason != "why it stopped" {
				t.Fatalf("audit record %+v", r)
			}
			for range 2 {
				if store.rows[id].BTCPoolRefillStatus == refillWithdrawalInitiated {
					break
				}
				if err := tf.advanceRefill(t.Context(), store.rows[id]); err != nil {
					t.Fatal(err)
				}
			}
			if row := store.rows[id]; row.BTCPoolRefillStatus != refillWithdrawalInitiated || !slices.Equal(svc.ids, tc.orders) || svc.withdrawCallCount != 1 || !sameBTC(svc.lastWithdrawAmount, refillTestBTC) {
				t.Fatalf("worker: %s orders=%v withdrawals=%d of %.8f", row.BTCPoolRefillStatus, svc.ids, svc.withdrawCallCount, svc.lastWithdrawAmount)
			}
		})
	}
}
