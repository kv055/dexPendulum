package main

import (
	"database/sql"
	"testing"
	"time"
)

func TestPricedPeachBidReplacesLegacyBook(t *testing.T) {
	db := openLiveStatusDB(t)
	start := time.Now().UTC().Add(-time.Minute)
	old := insertLiveOffer(t, db, "peachbitcoin", "EUR", "bid", start.Add(-time.Minute))
	if _, err := db.Exec(`UPDATE offers SET offer_id = '42' WHERE id = ?`, old); err != nil {
		t.Fatal(err)
	}
	page, _, err := decodePeachBidPage([]byte(`{"offers":[{"id":42,"type":"bid","premium":2,"amount":100000,"prices":{"EUR":61.2},"meansOfPayment":{"EUR":["sepa"]}}],"remaining":0}`))
	if err != nil {
		t.Fatal(err)
	}
	result := peachResult(page.Offers, "bid", "EUR", 60000, true)
	live, ok := saveSnapshotPersisted(db, "peachbitcoin", "EUR", "bid", 60000, result.Offers)
	if !ok || len(live) != 1 || live[0].ID == old {
		t.Fatalf("live = %+v", live)
	}
	market := liveMarket{exchange: "peachbitcoin", fiat: "EUR", direction: "bid"}
	if err := reconcileLiveOfferStatus(db, start, map[liveMarket]struct{}{market: {}}, defaultLiveOfferStaleGrace); err != nil {
		t.Fatal(err)
	}
	if offerIsLive(t, db, old) || !offerIsLive(t, db, live[0].ID) {
		t.Fatal("wrong bid membership after refresh")
	}
	writeBaselineLifecycle(db, live, map[string]int{"EUR": 60000})
	var price, premium float64
	if err := db.QueryRow(`SELECT price, premium_pct FROM order_lifecycle WHERE offer_db_id = ?`, live[0].ID).Scan(&price, &premium); err != nil {
		t.Fatal(err)
	}
	if price != 61200 || premium != 2 {
		t.Fatalf("price=%v premium=%v", price, premium)
	}
}

func TestClosedPeachBidSkipsPlaceholderHistory(t *testing.T) {
	db := openClosedOfferAnalysisDB(t)
	id := insertClosedOfferTimed(t, db, nil, false, time.Now().Add(-24*time.Hour))
	if _, err := db.Exec(`UPDATE offers SET exchange = 'peachbitcoin', price = 60000, avg_ref_price = 59000 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}

	staleID := insertClosedOfferTimed(t, db, nil, false, time.Now().Add(-24*time.Hour))
	if _, err := db.Exec(`UPDATE offers SET exchange = 'peachbitcoin' WHERE id = ?`, staleID); err != nil {
		t.Fatal(err)
	}
	insertLifecycleRow(t, db, staleID, 0, 0, 0, 0, 0)
	analyzeClosedOffers(db)

	for _, id := range []int64{id, staleID} {
		var status string
		var refPrice, premium sql.NullFloat64
		if err := db.QueryRow(`SELECT historical_analysis_status, avg_ref_price, avg_premium_pct FROM offers WHERE id = ?`, id).
			Scan(&status, &refPrice, &premium); err != nil {
			t.Fatal(err)
		}
		// Any status other than ignored_no_lifecycle keeps it out of the next pass.
		if status != "non_premium" || refPrice.Valid || premium.Valid {
			t.Fatalf("got status=%q ref=%v premium=%v, want non_premium/NULL/NULL", status, refPrice, premium)
		}
	}
}

// The analysis leaves a legacy bid's averages empty on purpose. Settling must
// not refill them: it would redo thousands of offers, and for currencies
// without candles (SEK, NOK) ask Kraken for each of them on every run.
func TestSettleSkipsLegacyPeachBids(t *testing.T) {
	db := openClosedOfferAnalysisDB(t)
	closed := time.Now().Add(-24 * time.Hour)
	if _, err := db.Exec(`INSERT INTO ohlc (time, fiat_currency, open, high, low, close) VALUES (?, 'EUR', 60000, 60000, 60000, 60000)`, closed.Add(-30*time.Minute).UTC()); err != nil {
		t.Fatal(err)
	}
	want := map[int64]bool{}
	for _, tc := range []struct {
		exchange, direction string
		offerID             any
		settled             bool
	}{
		{"peachbitcoin", "bid", "42", false},
		{"peachbitcoin", "bid", nil, false},
		{"peachbitcoin", "bid", "bid:42", true},
		{"peachbitcoin", "ask", "43", true},
		{"bisq", "bid", "44", true},
		{"bisq", "bid", nil, true},
	} {
		id := insertClosedOfferTimed(t, db, nil, false, closed)
		if _, err := db.Exec(`UPDATE offers SET exchange = ?::dex_provider, direction = ?, offer_id = ? WHERE id = ?`, tc.exchange, tc.direction, tc.offerID, id); err != nil {
			t.Fatal(err)
		}
		want[id] = tc.settled
	}

	settleClosedOffers(db)

	for id, settled := range want {
		var ref sql.NullFloat64
		var label string
		if err := db.QueryRow(`SELECT avg_ref_price, exchange || ' ' || direction || ' ' || COALESCE(offer_id, 'no id') FROM offers WHERE id = ?`, id).Scan(&ref, &label); err != nil {
			t.Fatal(err)
		}
		if ref.Valid != settled {
			t.Errorf("%s: settled = %t, want %t", label, ref.Valid, settled)
		}
	}
}
