//go:build tradesim

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"commons/tradecost"
	"commons/tradesim"
	dbutil "dexunifiedapi/db"
)

// This entrypoint has no listeners, .env loading or exchange clients. One
// invocation produces one fresh, persisted quote from the real quote handler.
func main() {
	if len(os.Args) != 2 {
		log.Fatal("expected init or a simulation trade mode")
	}
	var err error
	db, err = dbutil.Open(tradesim.DatabaseURL())
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	mode := os.Args[1]
	switch mode {
	case "init":
		if err := dbutil.EnsureUnifiedSchema(db); err != nil {
			log.Fatal(err)
		}
		if err := dbutil.SeedPaymentMethods(db); err != nil {
			log.Fatal(err)
		}
		if _, err := db.Exec(`WITH receiving AS (INSERT INTO accounts(provider,is_active) VALUES ('WISE',true) RETURNING id)
 UPDATE payment_methods SET account_id=receiving.id,is_active=true FROM receiving WHERE name='SEPA'`); err != nil {
			log.Fatal(err)
		}
		return
	case tradesim.DepositScenario:
		mode = tradecost.TradeModeHedgelessDoubleCollateral
	case tradecost.TradeModeHedgefullSingleCollateral, tradecost.TradeModeHedgelessDoubleCollateral:
	default:
		log.Fatal("invalid simulation trade mode")
	}
	id := fmt.Sprintf("sim-%d", time.Now().UnixNano())
	var offerDBID int64
	if err := db.QueryRow(`INSERT INTO offers(exchange,fiat_currency,direction,price,offer_id,payment_methods,is_live)
 VALUES ('hodlhodl','EUR','bid',?,?,ARRAY['SEPA'],TRUE) RETURNING id`, tradesim.OfferEUR, id).Scan(&offerDBID); err != nil {
		log.Fatal(err)
	}
	estimator := tradecost.NewSimulationEstimator()
	tradeRouteOptimizer = tradecost.NewTradeRouteOptimizer(map[string]*tradecost.TradeCostEstimator{"kraken": estimator})
	limit := 1000.0
	offer := LiveOffer{ID: offerDBID, Exchange: "hodlhodl", OfferID: &id, FiatCurrency: "EUR", Direction: "bid", Price: tradesim.OfferEUR, ReferencePrice: tradesim.PriceEUR, LastSeen: time.Now().UTC().Format("2006-01-02 15:04:05"), PaymentMethods: []string{"SEPA"}}
	// Synthetic stress case only. The ordinary HodlHodl offer has no deposit.
	if os.Args[1] == tradesim.DepositScenario {
		pct := float64(tradesim.DepositSat) / tradesim.PrincipalSat
		offer.SecurityDepositPct = &pct
	}
	hub = &LiveHub{offers: []LiveOffer{offer}, bookRevision: 1, routingSettings: transactionalRoutingSettings{ConfigVersion: 1, TradeMode: mode, TargetDirection: "bid", FiatCurrency: "EUR", AmountFiat: &limit, FeeTier: "economic"}}
	payload, err := json.Marshal(executionQuoteRequest{OfferDBID: offerDBID, OfferID: id, Exchange: offer.Exchange, Amount: fmt.Sprintf("%.8f", tradesim.PrincipalSat/1e8), Unit: "btc", PaymentMethod: "SEPA"})
	if err != nil {
		log.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handleExecutionQuotes(rec, httptest.NewRequest(http.MethodPost, "/api/execution-quotes", bytes.NewReader(payload)))
	if rec.Code != http.StatusOK {
		log.Fatalf("quote HTTP %d: %s", rec.Code, rec.Body)
	}
	if _, err := rec.Body.WriteTo(os.Stdout); err != nil {
		log.Fatal(err)
	}
}
