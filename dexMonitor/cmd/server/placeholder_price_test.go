package main

import "testing"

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
