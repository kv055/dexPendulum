package tradeflow

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/pretrade"
)

func TestBisqApprovedSpendAppliesToFillAndReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fiat, fee float64
		ok        bool
	}{
		{"at limit", 499.75, .25, true},
		{"over limit", 505, 0, false},
		{"fees cross limit", 499.99, .02, false},
		{"missing cost", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := simulationOrder(t)
			o.Dex = "bisq"
			o.ResolvedRoute.RequiredCapital = 500
			o.ResolvedRoute.CostInputs.SpotTakerFeeBTC = 0
			o.ResolvedRoute.NetPremiumPercent = 6
			o.ResolvedRoute.FiatAmount = 550
			o.RequiredCapital = 500
			o.CEXWithdrawalFeeBTC = 0
			o.BisqPlan = &db.BisqExecutionPlan{MaxCexFiatSpend: 500, TradeAmountSats: 1000000, TotalToPaySats: 1000000}
			store := newFakeStore()
			tx := &db.Transaction{Dex: db.DexBisq, FiatCurrency: "EUR"}
			if err := store.CreateTransaction(tx); err != nil {
				t.Fatal(err)
			}
			o.TransactionID = tx.ID
			svc := &fakeBisqCexService{hedgelessFakeService: hedgelessService()}
			svc.spotResult.Execution = &cexaccount.ExecutionDetail{FilledBTC: .01, FilledFiat: tc.fiat, OrderStatus: "filled", Fees: []cexaccount.FeeLine{{Asset: "EUR", Amount: tc.fee}}}
			driver := ProductionBisqStepDriver{TF: New(svc, store)}
			step, err := driver.spotBuyStep(o, bisqPreTradeReceipt{SpotAmountBTC: .01})
			if err != nil {
				t.Fatal(err)
			}
			performed, performErr := step.Perform(t.Context(), "spot")
			reconciled, reconcileErr := step.Reconcile(t.Context(), db.BisqAction{})
			if performErr != nil || reconcileErr != nil {
				t.Fatalf("perform=%v reconcile=%v", performErr, reconcileErr)
			}
			for _, raw := range []json.RawMessage{performed, reconciled} {
				var got bisqSpotReceipt
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				// A rejected fill may only be hedged, never withdrawn.
				if (got.ReviewReason == "") != tc.ok || (got.WithdrawBTC > 0) != tc.ok || (got.HedgeBTC == o.HedgeNotionalBTC) == tc.ok {
					t.Fatalf("accepted=%v receipt=%+v", tc.ok, got)
				}
			}
			// A previously confirmed action can also be loaded directly from the ledger.
			pre, _ := json.Marshal(bisqPreTradeReceipt{SpotAmountBTC: .01})
			receipt, _ := json.Marshal(bisqSpotReceipt{Spot: svc.spotResult, WithdrawBTC: .01})
			_, err = driver.nextHedgefull(t.Context(), o, o.BisqPlan, map[string]db.BisqAction{
				bisqActionPreTradeCheck: {State: "confirmed", Receipt: pre},
				bisqActionSpotBuy:       {State: "confirmed", Receipt: receipt},
			})
			if (err == nil) != tc.ok {
				t.Fatalf("stored fill accepted=%v expected=%v, error=%v", err == nil, tc.ok, err)
			}
			if svc.spotCallCount != 1 || svc.hedgeCallCount+svc.withdrawCallCount != 0 || len(store.only(t).CexTransactionDetails) == 0 {
				t.Fatal("missing fill evidence, repeated purchase, or unsafe continuation")
			}
		})
	}
}

func TestSpotBudgetReservesCapitalAndNormalizesAgainstGross(t *testing.T) {
	o := simulationOrder(t)
	o.ResolvedRoute.RequiredCapital = 700
	o.RequiredCapital = 700
	o.BisqPlan = sampleBisqPlan()
	b, err := spotBudget(o, .01163)
	if err != nil {
		t.Fatal(err)
	}
	// 0.0116 BTC + 0.00001 BTC withdrawal + 0.00001 BTC quoted fee.
	if math.Abs(b.MaxDebitFiat-581) > 1e-8 || b.MaxPrice*.01163*(1+quotedSpotFeeRate(o)) > 581.000000001 {
		t.Fatalf("collateral or commission available to spend: %+v", b)
	}
	for _, bad := range []float64{0, -1, math.Inf(1), math.NaN()} {
		o.BisqPlan.MaxCexFiatSpend = bad
		if _, err := spotBudget(o, .01163); err == nil {
			t.Fatalf("accepted invalid cap %v", bad)
		}
	}
}

func TestBinanceSimulationHedgelessRefill(t *testing.T) {
	o := simulationOrder(t)
	o.TradeMode = pretrade.TradeModeHedgelessDoubleCollateral
	o.HedgeVenue = ""
	o.HedgeNotionalBTC = 0
	o.RequiredBTCLiquidity = o.BTCAmount
	o.ResolvedRoute.TradeMode = o.TradeMode
	o.ResolvedRoute.HedgeVenue = ""
	o.ResolvedRoute.HedgeNotional = 0
	o.ResolvedRoute.RequiredBTCLiquidity = o.RequiredBTCLiquidity
	wallet, dex, store := &fakeHedgelessWallet{}, &fakeHedgelessDEX{}, newFakeStore()
	svc := simulateBinance(t, 50600, "0.01", false)
	tf := New(svc, store).WithHedgelessExecution(dex, wallet)
	if _, err := tf.Run(t.Context(), o); err == nil || !strings.Contains(err.Error(), "approved price limit") {
		t.Fatalf("pre-funding guard: %v", err)
	}
	if wallet.sendCalls+wallet.payCalls+dex.takeCalls+len(store.rows) != 0 {
		t.Fatal("wallet or DEX committed before the price check")
	}
	// Recovery may start with a pre-existing funded DEX trade. The refill
	// must independently enforce the original budget after a restart.
	tx := &db.Transaction{Status: db.StatusDexPositionTaken, BTCPoolRefillStatus: refillPending}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	ctx, err := tf.bindSpot(t.Context(), &o)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = tf.startRefill(ctx, tx.ID, o, pretrade.Params{Provider: "binance", FiatCurrency: "EUR", RequiredCapital: 1000}, "bc1qtest", .01003, 1)
	if err == nil || !strings.Contains(err.Error(), "approved price limit") || svc.spots.Load()+svc.withdrawals.Load() != 0 {
		t.Fatalf("recovered refill crossed budget: %v", err)
	}
}

func TestSpotBudgetRejectsLossEvenWithPositivePremiumLabel(t *testing.T) {
	o := simulationOrder(t)
	o.ResolvedRoute.FiatAmount = 505
	if _, err := spotBudget(o, .01); err == nil {
		t.Fatal("accepted break-even proceeds")
	}
	o.ResolvedRoute.FiatAmount = 509
	o.ResolvedRoute.NetPremiumPercent = 0
	if _, err := spotBudget(o, .01); err == nil {
		t.Fatal("accepted missing premium")
	}
}

func TestAdmittedProfitFloorLimitsSpotSpend(t *testing.T) {
	o := simulationOrder(t)
	o.MinProfitMinor = 401
	if _, err := spotBudget(o, .01); err == nil {
		t.Fatal("admitted less than minimum net profit")
	}
	o.MinProfitMinor = 100
	b, err := spotBudget(o, .01)
	if err != nil {
		t.Fatal(err)
	}
	o.MinProfitMinor = 300
	tighter, err := spotBudget(o, .01)
	if err != nil || b.MaxDebitFiat-tighter.MaxDebitFiat < 1.9999 || tighter.MaxPrice >= b.MaxPrice {
		t.Fatalf("profit floor not reserved: %+v %+v %v", b, tighter, err)
	}
}

// With no limit set by the user, a Bisq trade must survive a normal price
// rise after the quote, but never spend past the slippage or profit limits.
func TestDefaultBisqSpendLeavesRoomForPriceMoves(t *testing.T) {
	t.Setenv("SPOT_MAX_SLIPPAGE_PCT", "")
	t.Setenv("BINANCE_SPOT_MAX_SLIPPAGE_PCT", "")
	for _, tc := range []struct {
		name             string
		premium, fiat    float64
		minProfit        int64
		wantLow, wantTop float64 // allowed price range
	}{
		{"slippage binds", 6, 550, 0, 50700, 50800},
		{"small profit binds", 1, 509, 0, 50300, 50440},
		{"minimum profit kept", 6, 550, 2900, 50000, 50100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := simulationOrder(t)
			o.Dex, o.TradeMode = "bisq", pretrade.TradeModeHedgelessDoubleCollateral
			o.CEXWithdrawalFeeBTC, o.MinProfitMinor = .00001, tc.minProfit
			o.BisqPlan = sampleBisqPlan()
			r := o.ResolvedRoute
			r.NetPremiumPercent, r.FiatAmount, o.BisqPlan.MinFiatProceeds = tc.premium, tc.fiat, tc.fiat
			ref := r.CostInputs.ReferencePrice
			gross := bisqQuotedSpotBTC(o)
			r.RequiredCapital = gross * ref
			o.RequiredCapital = r.RequiredCapital

			o.BisqPlan.MaxCexFiatSpend = r.RequiredCapital
			if b, err := spotBudget(o, gross); err != nil || b.MaxPrice >= ref {
				t.Fatalf("quoted capital alone should leave no room: %+v %v", b, err)
			}
			o.BisqPlan.MaxCexFiatSpend = DefaultBisqCexSpend(r)
			b, err := spotBudget(o, gross)
			if err != nil || b.MaxPrice < tc.wantLow || b.MaxPrice > tc.wantTop {
				t.Fatalf("max price %.2f, want %.0f-%.0f (%v)", b.MaxPrice, tc.wantLow, tc.wantTop, err)
			}
			// The balance checked before the trade covers the dearest buy.
			if need := bisqCapitalNeeded(o); need+1e-9 < b.MaxDebitFiat || need > r.RequiredCapital*1.02 {
				t.Fatalf("balance check %.2f does not match the largest buy %.2f", need, b.MaxDebitFiat)
			}
			// A generous limit must not demand that much idle balance.
			o.BisqPlan.MaxCexFiatSpend = 1e6
			if need := bisqCapitalNeeded(o); need > r.RequiredCapital*1.02 {
				t.Fatalf("demanded %.2f for a %.2f trade", need, r.RequiredCapital)
			}
		})
	}
}
