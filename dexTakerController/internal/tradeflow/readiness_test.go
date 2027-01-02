package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/pretrade"
)

func roboCompletionMeta(t *testing.T, hash string) []byte {
	t.Helper()
	raw, err := db.MarshalDexOfferCreation(db.DexOfferMeta{Execution: map[string]any{"exchange": "robosats", "coordinator_id": "lake", "position_id": "42", "payment_hash": hash}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type auditHolds struct {
	lockCheckRoboWallet
	escrow, bond string
}

func (w auditHolds) TrackHoldPayment(_ context.Context, hash string) (string, error) {
	if hash == "escrow" {
		return w.escrow, nil
	}
	return w.bond, nil
}

func TestReadinessReversedHolds(t *testing.T) {
	for _, tc := range []struct{ escrow, bond string }{
		{"FAILED", "SUCCEEDED"}, {"SUCCEEDED", "SUCCEEDED"}, {"FAILED", "FAILED"}, {"IN_FLIGHT", "FAILED"}, {"SUCCEEDED", "IN_FLIGHT"}, {"SUCCEEDED", "NOT_FOUND"},
	} {
		t.Run(tc.escrow+"_"+tc.bond, func(t *testing.T) {
			base := &roboMemory{fakeStore: newFakeStore(), session: &robosats.Session{
				Funded: true, Phase: robosats.PhaseChatSent,
				Request: robosats.TakeRequest{RequestID: 1, CoordinatorID: "lake", OrderID: "42", CredentialID: 1},
				Payments: map[string]*robosats.Payment{
					"escrow": {Purpose: "escrow", Hash: "escrow", Submitted: true, Status: "IN_FLIGHT"},
					"bond":   {Purpose: "bond", Hash: "bond", Submitted: true, Status: "IN_FLIGHT"},
				},
			}}
			r := &lockTrackingRoboMemory{roboMemory: base}
			tx := &db.Transaction{Dex: db.DexRoboSats, DexOfferCreation: roboCompletionMeta(t, "escrow"), Status: db.StatusDexPositionReleased, TransactionComplete: true, TradeMode: pretrade.TradeModeHedgefullSingleCollateral}
			if err := r.CreateTransaction(tx); err != nil {
				t.Fatal(err)
			}
			c := &robosats.Coordinator{Store: base, Wallet: auditHolds{escrow: tc.escrow, bond: tc.bond}, Token: func(context.Context, int64) (string, error) { return "tok", nil }, Dial: func(string, string) (robosats.OrderAPI, error) { return lockCheckRoboAPI{}, nil }}
			tf := New(happyFake(), r).WithRoboSats(c, true, nil, nil)
			r.job = db.RoboSatsJob{TransactionID: tx.ID, State: "running", OrderData: []byte(`{"Dex":"robosats","QuoteID":"q"}`)}
			err := tf.runRoboSatsJob(t.Context(), r, r.job)
			review := tc.escrow != "IN_FLIGHT" && tc.bond != "IN_FLIGHT"
			if review != (r.job.State == "needs_review") {
				t.Fatalf("job state=%s, err=%v", r.job.State, err)
			}
			if err == nil || len(r.completedIDs) > 0 {
				t.Fatalf("invalid hold outcomes accepted, err=%v", err)
			}
		})
	}
}

func TestReadinessRefillCap(t *testing.T) {
	o := simulationOrder(t)
	// Include the 500 sat routing allowance before rounding to the 1,000 sat lot.
	const limit = .000216
	t.Setenv("MAX_TRADE_BTC", "0.000216")
	o.Dex = "robosats"
	o.TradeMode = pretrade.TradeModeHedgelessDoubleCollateral
	o.RequiredBTCLiquidity = .00019055
	o.SecurityDepositBTC = .00000555
	o.SwapSafetyHeadroomBTC = .00001
	o.RoutingFeeAllowanceSat = 500
	o.BTCAmount = .000184
	o.FiatAmount = 12
	o.RequiredCapital = 12
	o.HedgeNotionalBTC = 0
	o.HedgeVenue = ""
	o.QuoteID = "q"
	o.SelectedOffer = []byte(`{"exchange":"robosats","quote_id":"q","venue_coordinator_id":"lake","offer_id":"offer-1"}`)
	r := o.ResolvedRoute
	r.TradeMode = o.TradeMode
	r.HedgeVenue = ""
	r.HedgeNotional = 0
	r.FiatAmount = 12
	r.BTCAmount = o.BTCAmount
	r.RequiredCapital = 12
	r.RequiredBTCLiquidity = o.RequiredBTCLiquidity
	r.CostInputs.SpotTakerFeeBTC = .000000184
	r.SecurityDepositBTC = o.SecurityDepositBTC
	r.Settlement = "onchain_swap"
	r.NeedsLightning = true
	r.RoutingFeeAllowanceSat = 500
	r.SwapSafetyHeadroomBTC = o.SwapSafetyHeadroomBTC
	r.TotalCostBTC = .000028
	r.NetPremiumPercent = 10
	store := &roboMemory{fakeStore: newFakeStore()}
	svc := simulateBinance(t, 50000, "0.01", false)
	tf := New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: limit}).WithRoboSats(&robosats.Coordinator{Store: store}, true, nil, nil)
	ctx, err := tf.bindSpot(t.Context(), &o)
	if err != nil {
		t.Fatal(err)
	}
	report := &pretrade.Report{SwapRequired: true, ExpectedLockupSat: 10560, EstimatedFundingFeeSat: 440, SwapShortfallSat: 10000}
	if err := tf.CheckFeasibility(ctx, o, report); err == nil || !strings.Contains(err.Error(), "0.00022000") || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("expected gross refill cap rejection, got %v", err)
	}
	if svc.spots.Load() != 0 || svc.withdrawals.Load() != 0 {
		t.Fatal("preview placed an order")
	}
	tf.WithTradeLimits(db.TradeLimits{MaxBTC: .00022})
	t.Setenv("MAX_TRADE_BTC", "0.00022")
	gross, err := tf.plannedSpot(ctx, o, report)
	if err != nil {
		t.Fatal(err)
	}
	o.SwapOverheadSat = 1000
	id, err := createHedgelessRow(store, o, .1, "bc1qtest")
	if err != nil {
		t.Fatal(err)
	}
	store.session = &robosats.Session{Funded: true, Request: robosats.TakeRequest{RequestID: uint64(id), BondFeeSat: 15, EscrowFeeSat: 485}, Payments: map[string]*robosats.Payment{"escrow": {AmountSat: 18500, Hash: "escrow"}}}
	err = recordHedgelessDEXTaken(store, id, o, &DEXFundingResult{Exchange: "robosats", Method: "lightning", AmountBTC: .000185, PaymentHash: "escrow"}, map[string]any{"exchange": "robosats", "robosats_funded": true})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.GetTransaction(id)
	if err != nil {
		t.Fatal(err)
	}
	err = tf.advanceRefill(ctx, tx)
	details, _ := decodeRefillDetails(store.only(t).BTCPoolRefillDetails)
	attempts := details.Attempts
	if len(attempts) == 0 {
		t.Fatalf("no refill attempt, state=%s, err=%v", store.only(t).BTCPoolRefillStatus, err)
	}
	if err != nil || svc.spots.Load() != 1 || svc.withdrawals.Load() != 1 || gross != .00022 || attempts[0].RequestedBTC != gross {
		t.Fatalf("preview=%.8f cap=%.8f refill=%.8f buys=%d withdrawals=%d err=%v", gross, limit, attempts[0].RequestedBTC, svc.spots.Load(), svc.withdrawals.Load(), err)
	}
}

func TestReadinessWrongSpotReceipt(t *testing.T) {
	// This HTTP fixture returns the first fill even on the second order's lookup.
	o := simulationOrder(t)
	o.Dex = "bisq"
	o.BisqPlan = sampleBisqPlan()
	o.BisqPlan.MaxCexFiatSpend = 701
	o.ResolvedRoute.RequiredCapital = 700
	o.RequiredCapital = 700
	o.RequiredBTCLiquidity = .0116
	o.SecurityDepositBTC = .0015
	o.ResolvedRoute.Settlement = "onchain_direct"
	svc := simulateBinance(t, 49900, "0.01", false)
	r := newFakeStore()
	tx := &db.Transaction{Status: db.StatusCexTradeflowStarted}
	if err := r.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	tf := New(svc, r)
	ctx, err := tf.bindSpot(t.Context(), &o)
	if err != nil {
		t.Fatal(err)
	}
	b, err := spotBudget(o, .01162)
	if err != nil {
		t.Fatal(err)
	}
	fill, err := svc.MarketBuyBTC(ctx, .01162, pretrade.Params{Provider: "binance", FiatCurrency: "EUR", RequiredCapital: o.RequiredCapital, SpotClientOrderID: "tf-1-s1", QuotedReferencePrice: 50000, SpotBudget: b})
	if err != nil {
		t.Fatal(err)
	}
	other := &db.Transaction{Status: db.StatusCexTradeflowStarted}
	if err := r.CreateTransaction(other); err != nil {
		t.Fatal(err)
	}
	o.TransactionID = other.ID
	d := &ProductionBisqStepDriver{TF: tf}
	step, err := d.spotBuyStep(o, bisqPreTradeReceipt{SpotAmountBTC: .01162})
	if err != nil {
		t.Fatal(err)
	}
	_, err = step.Reconcile(ctx, db.BisqAction{})
	if err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("reconciling %s for %s: %v", fill.ClientOrderID, spotClientOrderID(other.ID), err)
	}
}

func TestReadinessMargin(t *testing.T) {
	for _, stage := range []string{"risk", "/fapi/v1/openOrders", "/fapi/v1/openAlgoOrders", "margin", "leverage"} {
		t.Run(stage, func(t *testing.T) {
			o := simulationOrder(t)
			o.ResolvedRoute.Settlement = "onchain_swap"
			o.ResolvedRoute.NeedsLightning = true
			o.ResolvedRoute.RequiredBTCLiquidity = .0103
			o.RequiredBTCLiquidity = .0103
			o.RoutingFeeAllowanceSat = 30
			o.ResolvedRoute.RoutingFeeAllowanceSat = 30
			r, o := queuedRoboSats(t, o)
			svc := simulateBinanceWithBlock(t, 50050, "0.01", false, stage)

			tf := New(svc, r).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
			err := tf.runRoboSatsJob(t.Context(), r, r.job)
			if svc.spots.Load() > 0 || r.job.State != "done" || !strings.Contains(r.job.LastError, "prepare hedge") {
				t.Fatalf("spot orders=%d hedges=%d status=%s error=%v", svc.spots.Load(), svc.hedges.Load(), r.only(t).Status, errors.Join(err, errors.New(r.job.LastError)))
			}
		})
	}
}

// The RoboSats chat saves the same trade. That must not restart the time limit of an
// unknown purchase.
func TestReadinessChatRecovery(t *testing.T) {
	o := hedgelessOrder("robosats")
	o.QuoteID = "q"
	o.SelectedOffer = []byte(`{"exchange":"robosats","quote_id":"q","venue_coordinator_id":"lake","offer_id":"offer-1"}`)
	store := &roboMemory{fakeStore: newFakeStore(), session: &robosats.Session{Funded: true, Phase: robosats.PhaseChatSent}}
	id, err := createHedgelessRow(store, o, .1, "bc1qtest")
	if err != nil {
		t.Fatal(err)
	}
	store.job = db.RoboSatsJob{TransactionID: id, State: "running", OrderData: []byte(`{"Dex":"robosats","QuoteID":"q"}`)}
	err = recordHedgelessDEXTaken(store, id, o, &DEXFundingResult{Exchange: "robosats", Method: "lightning", AmountBTC: .018, PaymentHash: "escrow"}, map[string]any{"exchange": "robosats", "robosats_funded": true})
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	row := store.only(t)
	meta, _ := db.ParseDexOfferCreation(row.DexOfferCreation)
	meta.CheckingSince = &old
	row.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
	row.BTCPoolRefillStatus = refillSpotBuyPending
	row.BTCPoolRefillDetails, _ = json.Marshal(refillDetails{RequestedBTC: .018, LNDAddress: "bc1qtest", Attempts: []refillAttempt{{Attempt: 1, RequestedBTC: .018, CreatedAt: old}}})
	chatCalls := 0
	svc := hedgelessService()
	tf := New(svc, store).WithRoboSats(&robosats.Coordinator{Store: store}, true, nil, func(_ context.Context, tx *db.Transaction) error {
		// Model the chat callback in main and the timestamp update in TransactionRepository.
		chatCalls++
		tx.CounterpartyPaymentInfo = []byte(`{"source":"chat"}`)
		tx.UpdatedAt = time.Now()
		return store.UpdateTransaction(tx)
	})
	if err := tf.runRoboSatsJob(t.Context(), store, store.job); err != nil {
		t.Fatal(err)
	}
	if err := tf.advanceRefill(t.Context(), store.only(t)); err != nil {
		t.Fatal(err)
	}
	if row := store.only(t); chatCalls < 1 || svc.withdrawCallCount != 0 || row.BTCPoolRefillStatus != refillNeedsReview || row.Status != db.StatusDexPositionTaken {
		t.Fatalf("hour-old unknown purchase is %s after %d chat writes", row.BTCPoolRefillStatus, chatCalls)
	}
}

func TestReadinessSafeAbort(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		safe bool
	}{
		{"before funding", preparationError("balance_check", false, errors.New("wallet unavailable")), true},
		{"uncertain funding", preparationError("lockup_broadcast", true, errors.New("timeout")), false},
		{"unknown failure", errors.New("unspecified failure"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := hedgelessOrder("robosats")
			o.ResolvedRoute = validOrder().ResolvedRoute
			o.ResolvedRoute.TradeMode = o.TradeMode
			o.ResolvedRoute.BTCAmount = o.BTCAmount
			o.ResolvedRoute.Settlement = "onchain_swap"
			o.ResolvedRoute.NeedsLightning = true
			o.ResolvedRoute.RequiredBTCLiquidity = o.RequiredBTCLiquidity
			store, _ := queuedRoboSats(t, o)
			store.session.Phase = robosats.PhaseCreated
			svc := hedgelessService()
			svc.preTradeReport.SwapRequired = true
			svc.preTradeReport.SwapShortfallSat = 50000
			liquidity := &fakeLiquidityExecutor{err: tc.err}
			tf := New(svc, store).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithLiquidityExecutor(liquidity).WithRoboSats(&robosats.Coordinator{Store: store}, true, nil, nil)
			err := tf.runRoboSatsJob(t.Context(), store, store.job)
			if liquidity.ensureCalls != 1 {
				t.Fatalf("did not reach liquidity preparation, job=%s reason=%s err=%v", store.job.State, store.job.LastError, err)
			}
			if !tc.safe {
				if store.job.State != "needs_review" || store.only(t).TransactionComplete || store.only(t).Status != db.StatusLiquidityPreparationNeedsReview {
					t.Fatalf("uncertain funding incorrectly retired: %s %v", store.only(t).Status, err)
				}
				return
			}
			if store.job.State != "done" || !store.only(t).TransactionComplete {
				t.Fatalf("safe failure left job=%s transaction=%s complete=%t session=%s funded=%t, err=%v", store.job.State, store.only(t).Status, store.only(t).TransactionComplete, store.session.Phase, store.session.Funded, err)
			}
		})
	}
}
