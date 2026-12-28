package tradeflow

import (
	"context"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/pretrade"
)

func TestUnbudgetedBTCCommissionIsHedgedButNotWithdrawn(t *testing.T) {
	svc := happyFake()
	svc.spotResult.Execution.Fees = []cexaccount.FeeLine{{Asset: "BTC", Amount: .00001}}
	store := newFakeStore()
	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil || svc.hedgeCallCount != 1 || svc.withdrawCallCount != 0 || store.only(t).Status != db.StatusCexTradeflowNeedsReview {
		t.Fatalf("unfunded trade continued or stayed unhedged: %v", err)
	}
}

func TestRefillIgnoresUnconfirmedChange(t *testing.T) {
	svc := hedgelessService()
	svc.balances = []float64{.0009, 0}
	store := newFakeStore()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl"}, DepositAddress: "bc1qescrow"}}
	wallet := &fakeHedgelessWallet{}
	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = .0002
	order.BTCAmount = .0002
	order.FiatAmount = 10
	order.RequiredCapital = 11
	_, err := New(svc, store).WithHedgelessExecution(dex, wallet).Run(context.Background(), order)
	if err != nil {
		t.Fatal(err)
	}
	if len(svc.refillAmounts) != 1 || !sameBTC(svc.refillAmounts[0], .000203) {
		t.Fatalf("sent %d sats, ordered %v BTC refill while change unconfirmed", wallet.lastSendSat, svc.refillAmounts)
	}
}

func TestPendingRefillCannotBuyUnrelatedDeficit(t *testing.T) {
	svc := hedgelessService()
	svc.balances = []float64{0}
	store := newFakeStore()
	order := hedgelessOrder("hodlhodl")
	order.PlannedSpot = &pretrade.SpotBudget{QuantityBTC: order.BTCAmount + .000003}
	id, err := createHedgelessRow(store, order, 0.2, "pool")
	if err != nil {
		t.Fatal(err)
	}
	row := store.only(t)
	meta, _ := db.ParseDexOfferCreation(row.DexOfferCreation)
	meta.WalletFunding = &db.WalletFundingIntent{Address: "escrow", TxID: "spent", AmountSat: 2000000, FeeSat: 300}
	row.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
	if err := store.UpdateTransaction(row); err != nil {
		t.Fatal(err)
	}
	if err := recordHedgelessDEXTaken(store, id, order, &DEXFundingResult{AmountBTC: order.RequiredBTCLiquidity, TxID: "spent", Method: "onchain", FeeSat: 300, Destination: "escrow"}, map[string]any{"contract_id": "c"}); err != nil {
		t.Fatal(err)
	}
	tf := New(svc, store)
	tx := *store.only(t)
	if err := tf.advanceRefill(context.Background(), &tx); err != nil {
		t.Fatal(err)
	}
	if err := tf.advanceRefill(context.Background(), &tx); err == nil {
		t.Fatal("stale worker authorized a second purchase")
	}
	if len(svc.refillAmounts) != 1 || !sameBTC(svc.refillAmounts[0], order.BTCAmount+.000003) || svc.withdrawCallCount != 1 {
		t.Fatalf("refill amounts %v", svc.refillAmounts)
	}
}

func TestCommissionCurrencyIsRespectedDuringRefillAndRecovery(t *testing.T) {
	for _, currency := range []string{"BTC", "btc", "EUR", "BNB"} {
		t.Run(currency, func(t *testing.T) {
			svc := hedgelessService()
			svc.refillFees = []cexaccount.FeeLine{{Asset: currency, Amount: .00001}}
			store := newFakeStore()
			order := hedgelessOrder("hodlhodl")
			id, err := createHedgelessRow(store, order, .1, "wallet")
			if err != nil {
				t.Fatal(err)
			}
			tf := New(svc, store)
			spot, _, err := tf.startRefill(context.Background(), id, order, pretrade.Params{}, "wallet", order.BTCAmount, 1)
			rc := recoveryContext{order: order, bundle: cexDetailsBundle{Spot: spot}}
			if currency == "BTC" || currency == "btc" {
				if err == nil || svc.withdrawCallCount != 0 || store.only(t).BTCPoolRefillStatus != refillNeedsReview || rc.confirmedSpot() {
					t.Fatalf("BTC fee ignored: %v", err)
				}
			} else if err != nil || svc.withdrawCallCount != 1 || !rc.confirmedSpot() {
				t.Fatalf("unrelated fee changed BTC availability: %v", err)
			}
		})
	}
}
