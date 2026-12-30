package main

import (
	"context"
	"testing"

	"dexunifiedapi/internal/testdb"
)

func TestLivePeachBidExcludesLegacyPlaceholders(t *testing.T) {
	testDB := testdb.Open(t)
	if _, err := testDB.Exec(`
		INSERT INTO offers (id, exchange, fiat_currency, direction, price, payment_methods, offer_id, is_live) VALUES
			(1, 'peachbitcoin', 'CHF', 'bid', 56000, ARRAY['Twint'], 'none', TRUE),
			(2, 'peachbitcoin', 'EUR', 'bid', 60000, ARRAY['SEPA'], 'stale', TRUE),
			(3, 'peachbitcoin', 'EUR', 'ask', 61000, ARRAY['SEPA'], 'ask', TRUE),
			(4, 'peachbitcoin', 'EUR', 'bid', 61200, ARRAY['SEPA'], 'bid:42', TRUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`
		INSERT INTO order_lifecycle (offer_db_id, price, ref_price, premium_pct, snapshot_time) VALUES
			(2, 50000, 50000, 0, CURRENT_TIMESTAMP - INTERVAL '3 days'),
			(3, 61000, 60000, -1.67, CURRENT_TIMESTAMP),
			(4, 61200, 60000, 2, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	offers, err := newLiveOfferRepository(testDB).Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]float64{3: 60000, 4: 60000}
	if len(offers) != len(want) {
		t.Fatalf("offers = %d, want %d", len(offers), len(want))
	}
	for _, o := range offers {
		if o.ReferencePrice != want[o.ID] {
			t.Errorf("offer %d reference = %v, want %v", o.ID, o.ReferencePrice, want[o.ID])
		}
	}
}
