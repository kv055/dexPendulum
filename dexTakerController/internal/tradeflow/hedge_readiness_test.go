package tradeflow

import (
	"errors"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/pretrade"
)

func TestRoboSatsBusyHedgePreventsCommitment(t *testing.T) {
	o := simulationOrder(t)
	o.ResolvedRoute.Settlement = "onchain_swap"
	o.ResolvedRoute.NeedsLightning = true
	o.ResolvedRoute.RequiredBTCLiquidity = .0103
	o.RequiredBTCLiquidity = .0103
	o.RoutingFeeAllowanceSat = 30
	o.ResolvedRoute.RoutingFeeAllowanceSat = 30
	r, o := queuedRoboSats(t, o)
	svc := simulateBinance(t, 50050, "0.01", false)
	// The existing simulation returns -0.01 BTC from positionRisk whenever
	// this counter is nonzero. Seed a pre-existing, unrelated short.
	svc.hedges.Store(1)
	tf := New(svc, r).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
	err := tf.CheckFeasibility(t.Context(), o, &pretrade.Report{})
	t.Logf("feasibility=%v", err)
	err = tf.runRoboSatsJob(t.Context(), r, r.job)
	t.Logf("worker=%v spot buys=%d new hedges=%d withdrawals=%d", err, svc.spots.Load(), svc.hedges.Load()-1, svc.withdrawals.Load())
	if svc.spots.Load() != 0 || svc.hedges.Load() != 1 || svc.withdrawals.Load() != 0 {
		t.Error("trade made a financial commitment despite an existing short")
	}
}

// Simulate resumption after a saved pretrade_check with changed futures exposure.
func TestBisqResumeBlocksSpotAfterHedgePositionChanges(t *testing.T) {
	o := simulationOrder(t)
	o.Dex = "bisq"
	o.BisqPlan = sampleBisqPlan()
	o.RequiredBTCLiquidity = .0116
	o.SecurityDepositBTC = .0015
	o.ResolvedRoute.Settlement = "onchain_direct"
	o.ResolvedRoute.RequiredCapital = 700
	o.RequiredCapital = 700
	o.BisqPlan.MaxCexFiatSpend = 701
	svc := simulateBinance(t, 49900, "0.01", false)
	store := newFakeStore()
	tx := &db.Transaction{Dex: db.DexBisq, FiatCurrency: "EUR", Status: db.StatusCexTradeflowStarted}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	o.TransactionID = tx.ID
	tf := New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithChainConfirmationSource(&fakeBisqChainSource{})
	tf.WithBisqStepDriver(&ProductionBisqStepDriver{TF: tf, Bisq: &fakeBisqDaemon{}, Whitelist: fakeBisqWhitelist{addrs: []string{o.BisqPlan.FundingAddress}}})
	if err := tf.BisqReady(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	var actions []db.BisqAction
	for _, kind := range []string{bisqActionPreTradeCheck, bisqActionSpotBuy, bisqActionOpenHedge} {
		if kind == bisqActionSpotBuy {
			svc.hedges.Store(1)
		}
		step, err := tf.NextBisqStep(t.Context(), o, actions)
		if err != nil || step == nil || step.Kind != kind {
			t.Fatalf("next %s: %v", kind, err)
		}
		receipt, err := step.Perform(t.Context(), kind)
		t.Logf("%s err=%v spot buys=%d", kind, err, svc.spots.Load())
		if err != nil {
			if kind != bisqActionSpotBuy || !errors.Is(err, cexaccount.ErrSpotNotSubmitted) {
				t.Fatal(err)
			}
			break
		}
		actions = append(actions, db.BisqAction{Kind: kind, Receipt: receipt, State: "confirmed"})
	}
	if svc.spots.Load() != 0 {
		t.Error("spot buy made using stale Bisq preflight")
	}
}
