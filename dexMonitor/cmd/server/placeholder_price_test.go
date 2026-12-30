package main

import (
	"database/sql"
	"testing"
)

func TestStatisticsLivePeachBidIgnoresStaleLifecycle(t *testing.T) {
	stale := map[int64]offerLifecycleSnapshot{1: {RefPrice: 50000}}
	for name, lifecycle := range map[string]map[int64]offerLifecycleSnapshot{"no rows": nil, "stale row": stale} {
		offer := map[string]any{"id": int64(1), "exchange": "peachbitcoin", "direction": "bid", "price": 60000.0, "is_live": true}
		if got := computeStatisticsOfferMetrics(offer, lifecycle, 0); got.hasRaw || got.hasNetFull || got.hasProfitFull {
			t.Errorf("%s: unexpected bid metrics %+v", name, got)
		}
	}
}

func TestStatisticsClosedPeachBidIgnoresPlaceholderAverages(t *testing.T) {
	offer := map[string]any{"exchange": "peachbitcoin", "direction": "bid", "avg_premium_pct": 0.0}
	if got := computeStatisticsOfferMetrics(offer, nil, 0); got.hasRaw {
		t.Errorf("unexpected bid metrics %+v", got)
	}
	offer["direction"] = "ask"
	if got := computeStatisticsOfferMetrics(offer, nil, 0); !got.hasRaw || got.rawPremium != 0 {
		t.Errorf("lost quoted ask at market: %+v", got)
	}
}

func TestStatisticsPricedPeachBidKeepsPremium(t *testing.T) {
	offer := map[string]any{"exchange": "peachbitcoin", "direction": "bid", "offer_id": "bid:123", "avg_premium_pct": 2.5}
	if got := computeStatisticsOfferMetrics(offer, nil, 0); !got.hasRaw || got.rawPremium != 2.5 {
		t.Errorf("lost priced bid %+v", got)
	}
}

// Loads the offers through the real query: the placeholder check needs
// offer_id, and without that column every priced bid counts as a placeholder.
func TestStatisticsContextKeepsPricedPeachBids(t *testing.T) {
	oldDB := db
	t.Cleanup(func() { db = oldDB })
	testDB, err := sql.Open("sqlite", t.TempDir()+"/orders.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testDB.Close() })
	db = testDB
	if _, err := db.Exec(legacySQLiteOrdersSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO offers (exchange, direction, price, btc_min, btc_max, offer_id, avg_ref_price, avg_premium_pct, first_seen, last_seen, is_live) VALUES
			('peachbitcoin', 'bid', 102, 0.1, 0.1, 'bid:123', 100, 2, datetime('now', '-2 hours'), datetime('now', '-1 hours'), 0),
			('peachbitcoin', 'bid', 103, 0.1, 0.1, '456', 100, 0, datetime('now', '-2 hours'), datetime('now', '-1 hours'), 0)`); err != nil {
		t.Fatal(err)
	}
	ctx, err := loadStatisticsContextForParams(dashboardAnalyticsParams{Hours: 24})
	if err != nil {
		t.Fatal(err)
	}
	if len(ctx.offers) != 2 {
		t.Fatalf("offers = %d, want 2", len(ctx.offers))
	}
	for i, offer := range ctx.offers {
		priced := offerFloat(offer, "price") == 102
		if got := computeStatisticsOfferMetrics(offer, ctx.liveLifecycle, 0); got.hasRaw != priced {
			t.Errorf("price %v: has premium = %t, want %t", offer["price"], got.hasRaw, priced)
		}
		if got := ctx.generalOffers[i].PriceDiffPercent != nil; got != priced {
			t.Errorf("price %v: counted in premium summary = %t, want %t", offer["price"], got, priced)
		}
	}
}
