package main

import (
	"commons/tradecost"
	"dexunifiedapi/internal/testdb"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExecutionQuoteExactHodlHodlAdmission(t *testing.T) {
	oldDB, oldHub, oldOptimizer := db, hub, tradeRouteOptimizer
	t.Cleanup(func() { db, hub, tradeRouteOptimizer = oldDB, oldHub, oldOptimizer })
	db = testdb.Open(t)
	if _, err := db.Exec(`INSERT INTO offers(id,exchange,fiat_currency,direction,price,offer_id,payment_methods,is_live)
	VALUES (1,'hodlhodl','EUR','bid',60000,'offer',ARRAY['SEPA'],TRUE)`); err != nil {
		t.Fatal(err)
	}
	est := tradecost.NewFixedEstimatorWithHedgeForTesting("kraken", "hodlhodl", 0.002, 0.0001, 0.001, 0.00005, 0.00002)
	tradeRouteOptimizer = tradecost.NewTradeRouteOptimizer(map[string]*tradecost.TradeCostEstimator{"kraken": est})
	limit := 1000.0
	id := "offer"
	offer := LiveOffer{ID: 1, Exchange: "hodlhodl", OfferID: &id, FiatCurrency: "EUR", Direction: "bid", Price: 60000, ReferencePrice: 50000, LastSeen: time.Now().UTC().Format("2006-01-02 15:04:05"), PaymentMethods: []string{"SEPA"}}
	hub = &LiveHub{offers: []LiveOffer{offer}, bookRevision: 13, routingSettings: transactionalRoutingSettings{ConfigVersion: 7, TradeMode: tradecost.TradeModeHedgefullSingleCollateral, TargetDirection: "bid", FiatCurrency: "EUR", AmountFiat: &limit, FeeTier: "economic"}}
	quote := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handleExecutionQuotes(rec, httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{"offer_db_id":1,"exchange":"HodlHodl","offer_id":"offer","amount":"0.01","unit":"btc","payment_method":"SEPA"}`)))
		return rec
	}
	rec := quote()
	var resp executionQuoteResponse
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || !resp.Executable || resp.ResolvedRoute == nil || resp.ResolvedRoute.SnapshotRevision != 13 || resp.BTCAmount != .01 || resp.FiatAmount != 600 || resp.ResolvedRoute.HedgeNotional != .01 || resp.ResolvedRoute.NetPremiumPercent <= 0 {
		t.Fatalf("valid quote: %d %s", rec.Code, rec.Body)
	}
	var matches bool
	if err := db.QueryRow(`SELECT btc_amount=0.01 AND fiat_amount=600 AND (route->>'btc_amount')::numeric=btc_amount AND expires_at>clock_timestamp() FROM execution_quotes WHERE id=?`, resp.QuoteID).Scan(&matches); err != nil || !matches {
		t.Fatalf("persisted terms: %v", err)
	}
	for name, change := range map[string]func(*LiveOffer){
		"stale":                  func(o *LiveOffer) { o.LastSeen = time.Now().Add(-6 * time.Minute).Format(time.RFC3339) },
		"wrong method":           func(o *LiveOffer) { o.PaymentMethods = []string{"Cash"} },
		"wrong currency":         func(o *LiveOffer) { o.FiatCurrency = "USD" },
		"wrong side":             func(o *LiveOffer) { o.Direction = "ask" },
		"net loss":               func(o *LiveOffer) { o.Price = 50050 },
		"above configured limit": func(o *LiveOffer) { limit = 499 },
	} {
		t.Run(name, func(t *testing.T) {
			limit = 1000
			hub.offers[0] = offer
			change(&hub.offers[0])
			if rec := quote(); rec.Code != http.StatusConflict {
				t.Fatalf("expected refusal: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestExecutionQuoteRoboSatsBondUnitAndMaxPriceDriftBpsAndMostroProtocolZero(t *testing.T) {
	oldDB, oldHub, oldOptimizer, oldSecret := db, hub, tradeRouteOptimizer, internalAPISecret
	t.Cleanup(func() {
		db, hub, tradeRouteOptimizer, internalAPISecret = oldDB, oldHub, oldOptimizer, oldSecret
	})
	db = testdb.Open(t)
	internalAPISecret = "test-secret"
	if _, err := db.Exec(`INSERT INTO offers(id,exchange,fiat_currency,direction,price,offer_id,payment_methods,is_live)
	VALUES
		(10,'robosats','EUR','bid',60000,'lake:42',ARRAY['SEPA'],TRUE),
		(11,'mostro','EUR','bid',60000,'mostro-1',ARRAY['SEPA'],TRUE)`); err != nil {
		t.Fatal(err)
	}
	est := tradecost.NewFixedEstimatorWithHedgeForTesting("binance", "robosats", 0.001, 0.0001, 0.001, 0.00005, 0.00002)
	est.SetFixedDexFeeForTesting("mostro", 0.0010004) // 1000.4 sat on this order
	tradeRouteOptimizer = tradecost.NewTradeRouteOptimizer(map[string]*tradecost.TradeCostEstimator{"binance": est})
	limit := 1000.0
	roboID := "lake:42"
	mostroID := "mostro-1"
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	hub = &LiveHub{
		offers: []LiveOffer{
			{ID: 10, Exchange: "robosats", OfferID: &roboID, VenueCoordinatorID: "lake", FiatCurrency: "EUR", Direction: "bid", Price: 60000, ReferencePrice: 50000, LastSeen: nowStr, PaymentMethods: []string{"SEPA"}},
			{ID: 11, Exchange: "mostro", OfferID: &mostroID, VenueNodePubKey: strings.Repeat("a", 64), SourceEventID: strings.Repeat("b", 64), ProtocolVersion: 0, FiatCurrency: "EUR", Direction: "bid", Price: 60000, ReferencePrice: 50000, LastSeen: nowStr, PaymentMethods: []string{"SEPA"}},
		},
		bookRevision:    15,
		routingSettings: transactionalRoutingSettings{ConfigVersion: 7, TradeMode: tradecost.TradeModeHedgefullSingleCollateral, TargetDirection: "bid", FiatCurrency: "EUR", AmountFiat: &limit, FeeTier: "economic"},
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(roboNativeTerms{
			CoordinatorID:    "lake",
			OrderID:          "42",
			Price:            "60000",
			BondPercent:      "3",
			FiatAmount:       "600.00",
			Currency:         "EUR",
			PaymentMethod:    "SEPA",
			PrincipalSat:     1_000_000,
			MaxBondSat:       30_000,
			MaxEscrowSat:     1_002_000,
			MaxPriceDriftBps: 25,
			ExpiresAt:        time.Now().Add(2 * time.Minute),
		})
	}))
	defer upstream.Close()
	t.Setenv("TAKER_CONTROLLER_API_URL", upstream.URL)
	t.Setenv("INTERNAL_API_SECRET", "test-secret")

	// 1. RoboSats 3% bond must be treated as 0.03 (not 3.0 -> 300% bond / 410% capital!),
	// preserve MaxPriceDriftBps=25, and allocate routing fees proportionally (not 50/50).
	rec := httptest.NewRecorder()
	handleExecutionQuotes(rec, httptest.NewRequest(http.MethodPost, "/api/execution-quotes",
		strings.NewReader(`{"offer_db_id":10,"exchange":"robosats","offer_id":"lake:42","venue_coordinator_id":"lake","amount":"600","unit":"fiat","payment_method":"SEPA"}`)))
	var roboResp executionQuoteResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &roboResp) != nil || roboResp.ResolvedRoute == nil {
		t.Fatalf("RoboSats quote failed: %d %s", rec.Code, rec.Body)
	}
	if roboResp.ResolvedRoute.RequiredCapital > 900 {
		t.Fatalf("RoboSats RequiredCapital=%.2f inflated by 100x bond%% bug", roboResp.ResolvedRoute.RequiredCapital)
	}
	var rawNative string
	var bondFee, escrowFee int64
	if err := db.QueryRow(`SELECT native_terms, bond_fee_sat, escrow_fee_sat FROM execution_quotes WHERE id=?`, roboResp.QuoteID).Scan(&rawNative, &bondFee, &escrowFee); err != nil {
		t.Fatal(err)
	}
	var persisted roboNativeTerms
	if err := json.Unmarshal([]byte(rawNative), &persisted); err != nil || persisted.MaxPriceDriftBps != 25 {
		t.Fatalf("MaxPriceDriftBps not preserved in native_terms (%v): %s", err, rawNative)
	}
	if escrowFee <= bondFee {
		t.Fatalf("expected escrow routing fee (%d) > bond routing fee (%d)", escrowFee, bondFee)
	}

	// 2. Mostro offer with ProtocolVersion=0 (cleared by migration 20260913162653)
	// must be quotable and include seller fee in max_escrow_sat.
	rec = httptest.NewRecorder()
	handleExecutionQuotes(rec, httptest.NewRequest(http.MethodPost, "/api/execution-quotes",
		strings.NewReader(`{"offer_db_id":11,"exchange":"mostro","offer_id":"mostro-1","amount":"600","unit":"fiat","payment_method":"SEPA"}`)))
	var mostroResp executionQuoteResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &mostroResp) != nil || mostroResp.ResolvedRoute == nil {
		t.Fatalf("Mostro ProtocolVersion=0 quote failed: %d %s", rec.Code, rec.Body)
	}
	var mostroMaxEscrow int64
	if err := db.QueryRow(`SELECT max_escrow_sat FROM execution_quotes WHERE id=?`, mostroResp.QuoteID).Scan(&mostroMaxEscrow); err != nil {
		t.Fatal(err)
	}
	// The taker rounds the seller fee up, so a budget of 1,001,000 is refused.
	if mostroMaxEscrow != 1_001_001 {
		t.Fatalf("Mostro max_escrow_sat=%d, want 1001001 to cover the rounded-up seller fee", mostroMaxEscrow)
	}
}
