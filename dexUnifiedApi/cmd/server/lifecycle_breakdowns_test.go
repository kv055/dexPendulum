package main

import (
	"bytes"
	"commons/tradecost"
	"database/sql"
	"dexunifiedapi/internal/lifecycle"
	"dexunifiedapi/internal/testdb"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLifecycleBreakdownsPrefersHedgefullRoute(t *testing.T) {
	hedgeless := tradecost.CostBreakdown{RouteCEX: "binance", BTCAmount: 0.1, TotalCostPct: 0.5}
	o := liveOutOffer{
		CostBreakdown:          tradecost.CostBreakdown{RouteCEX: "kraken", BTCAmount: 0.1, TotalCostPct: 1},
		CostBreakdownMin:       &tradecost.CostBreakdown{RouteCEX: "kraken", BTCAmount: 0.01, TotalCostPct: 2},
		HedgelessOnlyBreakdown: &hedgeless,
		HedgelessOnlyMin:       &hedgeless,
	}

	full, minimum := lifecycleBreakdowns(o)

	if full.RouteCEX != "kraken" || full.TotalCostPct != 1 {
		t.Fatalf("full = %+v, want the hedgefull kraken route", full)
	}
	if minimum == nil || minimum.RouteCEX != "kraken" || minimum.TotalCostPct != 2 {
		t.Fatalf("minimum = %+v, want the hedgefull kraken minimum", minimum)
	}
}

func TestLifecycleBreakdownsFallsBackToHedgelessWithoutHedgeVenue(t *testing.T) {
	o := liveOutOffer{
		// buildOutOffers keeps the trade size on an unroutable hedgefull breakdown.
		CostBreakdown:          tradecost.CostBreakdown{BTCAmount: 0.1},
		CostBreakdownMin:       &tradecost.CostBreakdown{BTCAmount: 0.01},
		HedgelessOnlyBreakdown: &tradecost.CostBreakdown{RouteCEX: "binance", BTCAmount: 0.1, TotalCostPct: 0.5},
		HedgelessOnlyMin:       &tradecost.CostBreakdown{RouteCEX: "binance", BTCAmount: 0.01, TotalCostPct: 1.5},
	}

	full, minimum := lifecycleBreakdowns(o)

	if full.RouteCEX != "binance" || full.TotalCostPct != 0.5 {
		t.Fatalf("full = %+v, want the hedgeless binance route", full)
	}
	if minimum == nil || minimum.RouteCEX != "binance" || minimum.TotalCostPct != 1.5 {
		t.Fatalf("minimum = %+v, want the hedgeless binance minimum", minimum)
	}
}

func TestLifecycleBreakdownsDropsUnroutableMinimum(t *testing.T) {
	o := liveOutOffer{
		CostBreakdown:    tradecost.CostBreakdown{RouteCEX: "kraken", BTCAmount: 0.1, TotalCostPct: 1},
		CostBreakdownMin: &tradecost.CostBreakdown{BTCAmount: 0.01},
	}

	full, minimum := lifecycleBreakdowns(o)

	if full.RouteCEX != "kraken" {
		t.Fatalf("full route = %q, want kraken", full.RouteCEX)
	}
	if minimum != nil {
		t.Fatalf("minimum = %+v, want nil so the raw premium is not stored as net", minimum)
	}
}

func TestLifecycleBreakdownsKeepsEmptyRouteWhenNothingPrices(t *testing.T) {
	o := liveOutOffer{CostBreakdown: tradecost.CostBreakdown{BTCAmount: 0.1}}

	full, minimum := lifecycleBreakdowns(o)

	if full.RouteCEX != "" || full.BTCAmount != 0.1 {
		t.Fatalf("full = %+v, want the unrouted breakdown unchanged", full)
	}
	if minimum != nil {
		t.Fatalf("minimum = %+v, want nil", minimum)
	}
}

// Without any hedge venue a bid has no hedgefull route. Its lifecycle row must
// still get the hedgeless costs, or the closed-offer analysis marks it
// non_premium and Past Offers never shows it as profitable.
func TestInternalLiveOffersEnrichesBidLifecycleWithHedgelessCostsWithoutHedgeVenue(t *testing.T) {
	oldDB := db
	oldHub := hub
	oldPrices := cexPrices
	oldOptimizer := tradeRouteOptimizer
	oldEstimators := tradeCostEstimators
	oldSecret := internalAPISecret
	oldLifecycleRepo := lifecycleRepo
	t.Cleanup(func() {
		db = oldDB
		lifecycleRepo = oldLifecycleRepo
		hub = oldHub
		cexPrices = oldPrices
		tradeRouteOptimizer = oldOptimizer
		tradeCostEstimators = oldEstimators
		internalAPISecret = oldSecret
	})
	internalAPISecret = ""
	// writeLifecycleEntries binds the repository to db only while it is unset.
	lifecycleRepo = lifecycle.Repository{}

	testDB := testdb.Open(t)
	if _, err := testDB.Exec(`
		INSERT INTO offers (id, exchange, fiat_currency, direction, price, btc_min, btc_max, is_live)
		VALUES (1, 'bisq', 'EUR', 'bid', 102.5, 0.01, 0.1, TRUE)
	`); err != nil {
		t.Fatalf("insert offer: %v", err)
	}
	if _, err := testDB.Exec(`
		INSERT INTO order_lifecycle (offer_db_id, price, ref_price, premium_pct)
		VALUES (1, 102.5, 100, 2.5)
	`); err != nil {
		t.Fatalf("insert baseline lifecycle: %v", err)
	}
	db = testDB

	hub = &LiveHub{subscribers: map[chan []byte]liveSubscription{}}
	cexPrices = map[string]float64{"kraken": 100}
	est := tradecost.NewHedgelessOnlyEstimatorForTesting("kraken", "bisq", 0.0025, 0.00015, 0.001, 0.00005)
	tradeCostEstimators = map[string]*tradecost.TradeCostEstimator{"kraken": est}
	tradeRouteOptimizer = tradecost.NewTradeRouteOptimizer(tradeCostEstimators)

	btcMin := 0.01
	btcMax := 0.1
	payload, err := json.Marshal([]LiveOffer{{
		ID:        1,
		Exchange:  "bisq",
		Direction: "bid",
		Price:     102.5,
		BTCMin:    &btcMin,
		BTCMax:    &btcMax,
		FirstSeen: "2026-04-01 12:00:00",
		LastSeen:  "2026-04-01 12:00:00",
	}})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/internal/live_offers", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	handleInternalLiveOffers(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusAccepted)
	}
	if !waitLiveRefreshIdle(5 * time.Second) {
		t.Fatal("live refresh did not finish")
	}

	want := computeHedgelessOnlyBreakdown(2.5, 0.1, 100, "bisq", "bid", 0, nil, nil, "", false, nil)
	wantMin := computeHedgelessOnlyBreakdown(2.5, 0.01, 100, "bisq", "bid", 0, nil, nil, "", false, nil)
	if want == nil || wantMin == nil {
		t.Fatal("test setup: expected hedgeless routes at full and minimum size")
	}

	var tradeCostPct, netPremiumPct, minTradeCostPct, minNetPremiumPct sql.NullFloat64
	if err := testDB.QueryRow(`
		SELECT trade_cost_pct, net_premium_pct, min_trade_cost_pct, min_net_premium_pct
		FROM order_lifecycle WHERE offer_db_id = ?
	`, 1).Scan(&tradeCostPct, &netPremiumPct, &minTradeCostPct, &minNetPremiumPct); err != nil {
		t.Fatalf("select enriched lifecycle: %v", err)
	}
	if !tradeCostPct.Valid || !netPremiumPct.Valid || !minTradeCostPct.Valid || !minNetPremiumPct.Valid {
		t.Fatalf("bid lifecycle not enriched: cost=%v net=%v min_cost=%v min_net=%v",
			tradeCostPct, netPremiumPct, minTradeCostPct, minNetPremiumPct)
	}
	assertFloat(t, tradeCostPct.Float64, tradecost.Round4(want.TotalCostPct))
	assertFloat(t, netPremiumPct.Float64, tradecost.Round4(2.5-want.TotalCostPct))
	if netPremiumPct.Float64 <= 0 {
		t.Fatalf("net premium = %v, want positive so the closed offer is analyzed", netPremiumPct.Float64)
	}
	assertFloat(t, minTradeCostPct.Float64, tradecost.Round4(wantMin.TotalCostPct))

	var routeCEX string
	var hedgeVenue sql.NullString
	var networkFee float64
	if err := testDB.QueryRow(`
		SELECT best_route_cex, hedge_venue, routing_fee_sum FROM offers WHERE id = ?
	`, 1).Scan(&routeCEX, &hedgeVenue, &networkFee); err != nil {
		t.Fatalf("select offer route: %v", err)
	}
	if routeCEX != "kraken" {
		t.Fatalf("best_route_cex = %q, want kraken", routeCEX)
	}
	if hedgeVenue.Valid {
		t.Fatalf("hedge_venue = %q, want NULL for a hedgeless route", hedgeVenue.String)
	}
	// Hedgeless bisq bids go LND -> Bisq and CEX -> LND: two on-chain txs.
	assertFloat(t, networkFee, 0.0001)
}
