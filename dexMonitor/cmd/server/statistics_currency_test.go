package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatisticsFiltersOffersByFiat(t *testing.T) {
	withTempOrdersDB(t)
	resetStatisticsCache()
	_, err := db.Exec("DELETE FROM offers")
	if err != nil {
		t.Fatal(err)
	}
	for _, fiat := range []string{"EUR", "USD"} {
		_, err = db.Exec("INSERT INTO offers (exchange,fiat_currency,direction,price,btc_min,btc_max,payment_method,offer_id,avg_ref_price,avg_premium_pct,avg_net_premium_pct,first_seen,last_seen,is_live) VALUES ('hodlhodl',?,'bid',105,.1,1,'SEPA',?,100,5,3,datetime('now','-2 hours'),datetime('now','-1 hour'),1)", fiat, fiat)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest("POST", "/api/statistics", strings.NewReader("{\"hours\":24,\"cex\":\"kraken\",\"fiat\":\"EUR\"}"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleStatistics(w, req)
	var response statisticsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(w.Code, err)
	}
	if response.Live.ActiveOffers != 1 {
		t.Errorf("EUR-only request counted %d offers after inserting 1 EUR and 1 USD", response.Live.ActiveOffers)
	}
}
