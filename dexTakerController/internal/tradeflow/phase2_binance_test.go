package tradeflow

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/pretrade"
)

type failingRefillService struct {
	*hedgelessFakeService
	refillErr error
}

func (s *failingRefillService) MarketBuyBTCForRefill(context.Context, float64, pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.refillCalls++
	return nil, s.refillErr
}

type queryableSpotService struct {
	*fakeService
	queriedSpot   *cexaccount.SpotOrderResult
	queriedErr    error
	lastQueryCID  string
	queryCalls    int
	lastSpotBuyID string
}

func (s *queryableSpotService) MarketBuyBTC(ctx context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.lastSpotBuyID = p.SpotClientOrderID
	return s.fakeService.MarketBuyBTC(ctx, amount, p)
}

func (s *queryableSpotService) QuerySpotOrder(_ context.Context, _, _, _, clientOrderID string) (*cexaccount.SpotOrderResult, error) {
	s.queryCalls++
	s.lastQueryCID = clientOrderID
	return s.queriedSpot, s.queriedErr
}

type phase2AnomalyRecorder struct {
	calls int
	last  string
}

func (a *phase2AnomalyRecorder) NotifyAnomaly(_ context.Context, _, _, reason, _ string) error {
	a.calls++
	a.last = reason
	return nil
}

func TestBinanceBTCCommissionGrossUpCoversFeeAndWithdrawsNet(t *testing.T) {
	svc := happyFake()
	store := newFakeStore()
	order := persistOrder()
	order.Provider = "binance"
	order.BTCAmount = 0.01
	order.CEXWithdrawalFeeBTC = 0.00005
	order.ResolvedRoute.CostInputs.ReferencePrice = 65000
	order.ResolvedRoute.CostInputs.SpotTakerFeeBTC = 0.00001 // 0.1%

	// Simulate Binance filling the grossed-up buy and deducting 0.1% commission in BTC.
	wantReserve := spotFeeReserveBTC(order, 0.01005)
	if wantReserve <= 0 {
		t.Fatalf("expected positive Binance BTC fee reserve, got %v", wantReserve)
	}
	gross := 0.01005 + wantReserve
	btcFee := math.Round(gross*0.001*1e8) / 1e8
	svc.spotResult = &cexaccount.SpotOrderResult{
		Provider:     "binance",
		Pair:         "BTCEUR",
		Side:         "BUY",
		RequestedBTC: gross,
		OrderID:      "bin-spot-1",
		Status:       "filled",
		Execution: &cexaccount.ExecutionDetail{
			FilledBTC:   gross,
			AverageRate: 65000,
			FilledFiat:  gross * 65000,
			OrderStatus: "filled",
			Fees:        []cexaccount.FeeLine{{Asset: "BTC", Amount: btcFee}},
		},
	}

	res, err := New(svc, store).Run(context.Background(), order)
	if err != nil {
		t.Fatalf("expected Binance grossed-up BTC commission trade to succeed, got: %v", err)
	}
	if res.Withdrawal == nil {
		t.Fatal("expected withdrawal result")
	}
	wantNet := gross - btcFee
	if !sameBTC(res.Withdrawal.AmountBTC, wantNet) {
		t.Fatalf("withdraw amount = %.8f, want net %.8f (gross %.8f - fee %.8f)", res.Withdrawal.AmountBTC, wantNet, gross, btcFee)
	}
	if wantNet+0.5e-8 < 0.01005 {
		t.Fatalf("net %.8f must cover principal + withdrawal reserve 0.01005", wantNet)
	}
}

func TestBinanceBTCCommissionExceedingBudgetStillParks(t *testing.T) {
	svc := happyFake()
	store := newFakeStore()
	order := persistOrder()
	order.Provider = "binance"
	order.BTCAmount = 0.01
	order.ResolvedRoute.CostInputs.SpotTakerFeeBTC = 0.00001 // 0.1% budgeted
	gross := 0.01 + spotFeeReserveBTC(order, 0.01)
	svc.spotResult = &cexaccount.SpotOrderResult{
		Provider:     "binance",
		OrderID:      "bin-spot-2",
		Status:       "filled",
		RequestedBTC: gross,
		Execution: &cexaccount.ExecutionDetail{
			FilledBTC:   gross,
			OrderStatus: "filled",
			// 1% fee — 10x higher than budgeted 0.1%, must park!
			Fees: []cexaccount.FeeLine{{Asset: "BTC", Amount: 0.0001}},
		},
	}

	if _, err := New(svc, store).Run(context.Background(), order); err == nil {
		t.Fatal("expected excessive BTC commission to park trade")
	}
	if svc.hedgeCallCount != 1 || svc.withdrawCallCount != 0 || store.only(t).Status != db.StatusCexTradeflowNeedsReview {
		t.Fatalf("excessive BTC fee was not hedged and parked: hedge=%d wd=%d status=%s", svc.hedgeCallCount, svc.withdrawCallCount, store.only(t).Status)
	}
}

func TestRunHedgelessUnclearRefillKeepsDEXPositionActiveAndParksRefillOnly(t *testing.T) {
	svc := &failingRefillService{
		hedgelessFakeService: hedgelessService(),
		refillErr:            errors.New("binance 503 service unavailable"),
	}
	store := newFakeStore()
	alerts := &phase2AnomalyRecorder{}
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{
		Execution:      map[string]any{"contract_id": "contract-9", "exchange": "hodlhodl"},
		DepositAddress: "bc1qescrow",
	}}
	wallet := &fakeHedgelessWallet{}
	tf := New(svc, store).WithHedgelessExecution(dex, wallet).WithAnomalyNotifier(alerts)

	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = order.BTCAmount

	res, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("refill failure after LND spend must not fail the live DEX trade: %v", err)
	}
	if res.PoolRefill == nil || res.PoolRefill.Status != refillSpotBuyPending || alerts.calls != 0 {
		t.Fatalf("PoolRefill = %+v, want status=%q", res.PoolRefill, refillSpotBuyPending)
	}
	// The worker cannot find out what the order did, so it parks the refill.
	editRefill(t, store, func(d *refillDetails) { d.Attempts[0].CreatedAt = time.Now().Add(-2 * refillRecoveryGrace) })
	if err := tf.advanceRefill(t.Context(), store.only(t)); err != nil {
		t.Fatal(err)
	}
	row := store.only(t)
	if row.Status != db.StatusDexPositionTaken {
		t.Fatalf("row.Status = %q, want %q so DEX settlement continues", row.Status, db.StatusDexPositionTaken)
	}
	if row.BTCPoolRefillStatus != refillNeedsReview {
		t.Fatalf("row.BTCPoolRefillStatus = %q, want %q", row.BTCPoolRefillStatus, refillNeedsReview)
	}
	if svc.refillCalls != 1 || alerts.calls != 1 || !strings.Contains(alerts.last, "refill") {
		t.Fatalf("expected operator refill alert, got calls=%d last=%q", alerts.calls, alerts.last)
	}
}

func TestResumeFindsThePurchaseByItsID(t *testing.T) {
	base := happyFake()
	svc := &queryableSpotService{
		fakeService: base,
		queriedSpot: &cexaccount.SpotOrderResult{
			Provider:      "binance",
			Pair:          "BTCEUR",
			Side:          "BUY",
			RequestedBTC:  0.01,
			OrderID:       "bin-recovered-1",
			ClientOrderID: "tf-1-s1",
			Status:        "filled",
			Execution: &cexaccount.ExecutionDetail{
				FilledBTC:   0.01,
				AverageRate: 65000,
				FilledFiat:  650,
				OrderStatus: "filled",
			},
		},
	}
	store := newFakeStore()
	order := persistOrder()
	order.Provider = "binance"
	order.BTCAmount = 0.01
	order.PlannedSpot = &pretrade.SpotBudget{QuantityBTC: 0.01}
	txID, err := createTradeflowRow(store, order, "bc1qlnd", "onchain_hub")
	if err != nil {
		t.Fatalf("createTradeflowRow: %v", err)
	}
	tx := store.rows[txID]

	tf := New(svc, store)
	if err := tf.ResumeExchangeTrade(context.Background(), tx); err != nil {
		t.Fatalf("ResumeExchangeTrade: %v", err)
	}
	if svc.queryCalls != 1 || svc.lastQueryCID != spotClientOrderID(txID) {
		t.Fatalf("queryCalls=%d cid=%q, want 1 / %q", svc.queryCalls, svc.lastQueryCID, spotClientOrderID(txID))
	}
	if svc.spotCallCount != 0 {
		t.Fatalf("recovery must never call MarketBuyBTC, got %d", svc.spotCallCount)
	}
	if svc.hedgeCallCount != 1 {
		t.Fatalf("expected recovery to proceed to hedge after reconciling spot order, got %d hedge calls", svc.hedgeCallCount)
	}
	if store.rows[txID].Status != db.StatusCexCryptoWithdrawalInitiated || svc.withdrawCallCount != 1 {
		t.Fatalf("recovered row status = %q, transfers = %d", store.rows[txID].Status, svc.withdrawCallCount)
	}
}
func TestAuditSpotRecovery(t *testing.T) {
	o := simulationOrder(t)
	budget, err := spotBudget(o, .01002)
	if err != nil {
		t.Fatal(err)
	}
	o.PlannedSpot = &budget
	store := newFakeStore()
	id, _ := createTradeflowRow(store, o, "bc1qtest", "onchain_hub")
	tx, _ := store.GetTransaction(id)
	f := happyFake()
	f.livePositions = append([]*cexaccount.HedgeSnapshot{{Side: "flat"}}, f.livePositions...)
	q := &cexaccount.SpotOrderResult{Provider: "binance", Pair: "BTCEUR", Side: "BUY", RequestedBTC: .03, OrderID: "123", ClientOrderID: spotClientOrderID(id), Status: "filled", Execution: &cexaccount.ExecutionDetail{FilledBTC: .03, FilledFiat: 1500, OrderStatus: "filled"}}
	svc := &queryableSpotService{fakeService: f, queriedSpot: q}
	err = New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).ResumeExchangeTrade(t.Context(), tx)
	if err != nil || !isChecking(t, store.only(t)) || svc.hedgeCallCount > 0 {
		t.Fatalf("order=%.5f cap=.02 fill=.03 hedge calls=%d status=%s err=%v", o.BTCAmount, svc.hedgeCallCount, store.only(t).Status, err)
	}
}
func TestAuditBisqExposure(t *testing.T) {
	o := simulationOrder(t)
	o.Dex = "bisq"
	o.TradeMode = pretrade.TradeModeHedgelessDoubleCollateral
	o.HedgeNotionalBTC = 0
	o.BisqPlan = sampleBisqPlan()
	o.BisqPlan.MaxFundingFeeSats = 3000
	o.RequiredBTCLiquidity = .0116
	o.SecurityDepositBTC = .0015
	o.ResolvedRoute.RequiredBTCLiquidity = .01163
	o.ResolvedRoute.Settlement = "onchain_direct"
	x, err := tradeExposure(o)
	if err != nil {
		t.Fatal(err)
	}
	gross, err := New(happyFake(), nil).normalizedSpot(t.Context(), o, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !sameBTC(x, .01163+o.CEXWithdrawalFeeBTC) || gross >= .01163 {
		t.Fatalf("exposure=%.8f replacement=%.8f wallet can debit .01163000", x, gross)
	}
}

func TestLookedUpPurchaseMustBelongToTheTrade(t *testing.T) {
	order := simulationOrder(t)
	steps := &exchangeSteps{id: 1, order: order, requested: .01002}
	spot := &cexaccount.SpotOrderResult{Provider: "binance", Pair: "BTCEUR", Side: "BUY", RequestedBTC: .01002, OrderID: "123", ClientOrderID: spotClientOrderID(1), Status: "filled", Execution: &cexaccount.ExecutionDetail{FilledBTC: .01002, FilledFiat: 501, OrderStatus: "filled"}}
	if !steps.ownsPurchase(spot) {
		t.Fatal("own purchase rejected")
	}
	for _, change := range []func(*cexaccount.SpotOrderResult){
		func(p *cexaccount.SpotOrderResult) { p.Pair = "BTCUSD" },
		func(p *cexaccount.SpotOrderResult) { p.Side = "SELL" },
		func(p *cexaccount.SpotOrderResult) { p.ClientOrderID = "other" },
		func(p *cexaccount.SpotOrderResult) { p.RequestedBTC = .03 },
		func(p *cexaccount.SpotOrderResult) { p.Provider = "other" },
	} {
		changed := *spot
		change(&changed)
		if steps.ownsPurchase(&changed) {
			t.Fatalf("foreign purchase accepted: %+v", changed)
		}
	}
	spot.Execution.FilledFiat = 600
	if _, err := checkSpotFill(spot, order, .01002); err == nil {
		t.Fatal("purchase above the approved price accepted")
	}
}
