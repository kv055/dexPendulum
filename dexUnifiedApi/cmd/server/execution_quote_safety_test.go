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
