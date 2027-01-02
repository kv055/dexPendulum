package tradeflow

import (
	"encoding/json"
	"strings"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
)

func reviewSimulationOrder(t *testing.T) Order {
	o := simulationOrder(t)
	o.Dex = "hodlhodl"
	o.ResolvedRoute.Settlement = "onchain_hub"
	return o
}

func rowReason(tx *db.Transaction) string {
	if tx.StatusReason == nil {
		return ""
	}
	return *tx.StatusReason
}

// assertReviewHedge checks that the short is on record and the trade is parked
// where no worker continues to the withdrawal.
func assertReviewHedge(t *testing.T, svc *simulatedBinance, tx *db.Transaction, size float64) {
	t.Helper()
	var hedge cexaccount.HedgeOpenResult
	if err := json.Unmarshal(tx.CexCounterPositionOpenDetails, &hedge); err != nil {
		t.Fatalf("hedge evidence missing: %v", err)
	}
	if tx.Status != db.StatusCexTradeflowNeedsReview || !sameBTC(hedge.BTCNotional, size) || tx.CexHedgingPosition == "" ||
		svc.spots.Load() != 1 || svc.hedges.Load() != 1 || svc.withdrawals.Load() != 0 {
		t.Fatalf("status=%s hedge=%.8f want %.8f, buys=%d hedges=%d withdrawals=%d reason=%q",
			tx.Status, hedge.BTCNotional, size, svc.spots.Load(), svc.hedges.Load(), svc.withdrawals.Load(), rowReason(tx))
	}
}

func TestUnusableSpotFillIsHedgedThenParked(t *testing.T) {
	for _, tc := range []struct {
		name           string
		share, fee     float64
		size           float64
		reason, orElse string
		rejected       bool
	}{
		{name: "half filled", share: .5, size: .005, reason: "bought only 0.00502000 of 0.01003000 BTC", orElse: "0.00002000 BTC remains unhedged"},
		{name: "rounds down to the futures lot", share: .27, size: .002, reason: "bought only", orElse: "remains unhedged"},
		{name: "commission above quote", fee: .002, size: .01, reason: "BTC commission", orElse: "Hedged 0.01000000 BTC"},
		{name: "below the futures minimum", share: .05, reason: "UNHEDGED: 0.00050000 BTC", orElse: "below the minimum order"},
		{name: "hedge rejected", share: .5, rejected: true, reason: "UNHEDGED: 0.00502000 BTC", orElse: "in 3 attempts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store := simulateBinance(t, 49900, "0.01", false), newFakeStore()
			svc.fillShare, svc.btcFeeRate, svc.rejectHedge = tc.share, tc.fee, tc.rejected
			tf := New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02})
			_, err := tf.Run(t.Context(), reviewSimulationOrder(t))
			row := store.only(t)
			if err == nil || !strings.Contains(rowReason(row), tc.reason) || !strings.Contains(rowReason(row), tc.orElse) {
				t.Fatalf("err=%v reason=%q", err, rowReason(row))
			}
			if tc.size > 0 {
				assertReviewHedge(t, svc, row, tc.size)
				return
			}
			want := db.StatusCexTradeflowNeedsReview
			if tc.rejected {
				want = db.StatusHedgeFailedNeedsReview
			}
			if row.Status != want || svc.spots.Load() != 1 || svc.hedges.Load() != 0 || svc.withdrawals.Load() != 0 {
				t.Fatalf("status=%s hedges=%d withdrawals=%d", row.Status, svc.hedges.Load(), svc.withdrawals.Load())
			}
		})
	}
}

// The reply to the purchase is lost. The trade finds the partial fill and hedges it once.
func TestLostPurchaseReplyStillHedgesPartialFill(t *testing.T) {
	svc, store := simulateBinance(t, 49900, "0.01", true), newFakeStore()
	svc.fillShare = .5
	tf := New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02})
	if _, err := tf.Run(t.Context(), reviewSimulationOrder(t)); err == nil {
		t.Fatal("expected the partial fill to stop the trade")
	}
	assertReviewHedge(t, svc, store.only(t), .005)
}

// A hedge whose reply and lookup both fail is adopted later at the size that was
// actually ordered, and still never leads to a transfer.
func TestResumeAdoptsReducedHedge(t *testing.T) {
	svc, store := simulateBinance(t, 49900, "0.01", false), newFakeStore()
	svc.fillShare, svc.loseHedgeResponse, svc.hideHedge = .5, true, true
	tf := New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02})
	if _, err := tf.Run(t.Context(), reviewSimulationOrder(t)); err == nil {
		t.Fatal("expected an unconfirmed hedge")
	}
	if row := store.only(t); !isChecking(t, row) {
		t.Fatalf("status=%s", row.Status)
	}
	svc.hideHedge = false
	if err := tf.ResumeExchangeTrade(t.Context(), store.only(t)); err != nil {
		t.Fatal(err)
	}
	assertReviewHedge(t, svc, store.only(t), .005)
}
