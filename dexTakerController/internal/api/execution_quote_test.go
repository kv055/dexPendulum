package api

import (
	"dexTakerController/internal/db"
	"encoding/json"
	"testing"
	"time"
)

func TestStoredQuoteRejectsChangedExecutionIdentityAndCaps(t *testing.T) {
	q := &db.ExecutionQuote{ID: "quote", Exchange: "robosats", CoordinatorID: "coordinator", OfferID: "42", PaymentMethod: "SEPA", MaxBondSat: 30000, MaxEscrowSat: 1000000, BondFeeSat: 5, EscrowFeeSat: 5, ExpiresAt: time.Now().Add(time.Minute), BTCAmount: .01, FiatAmount: 500, Route: authoritativeTestRoute("hedgefull_single_collateral", "onchain_swap")}
	cases := []struct {
		name string
		req  tradeflowRequest
	}{
		{"exchange", tradeflowRequest{Dex: "bisq"}},
		{"offer", tradeflowRequest{OfferID: "99"}},
		{"transaction", tradeflowRequest{TransactionID: 123}},
		{"method", tradeflowRequest{PaymentMethod: "cash"}},
		{"coordinator", tradeflowRequest{SelectedOffer: json.RawMessage(`{"venue_coordinator_id":"other"}`)}},
		{"escrow", tradeflowRequest{SelectedOffer: json.RawMessage(`{"max_escrow_sat":2000000}`)}},
		{"bond", tradeflowRequest{SelectedOffer: json.RawMessage(`{"max_bond_sat":50000}`)}},
		{"quote", tradeflowRequest{SelectedOffer: json.RawMessage(`{"quote_id":"other"}`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := applyStoredQuote(&tc.req, q, time.Now()); err == nil {
				t.Fatal("changed terms accepted")
			}
		})
	}
	req := tradeflowRequest{SelectedOffer: json.RawMessage(`{"max_escrow_sat":1000000}`)}
	if err := applyStoredQuote(&req, q, time.Now()); err != nil {
		t.Fatalf("matching numeric JSON rejected: %v", err)
	}
	if req.Dex != "robosats" || req.OfferID != "42" || req.QuoteID != "quote" {
		t.Fatalf("not bound to stored identity: %+v", req)
	}
}

func TestStoredQuoteExpiryOnlyAppliesToAdmission(t *testing.T) {
	q := &db.ExecutionQuote{ID: "q", Exchange: "robosats", OfferID: "42", PaymentMethod: "SEPA", BTCAmount: .01, FiatAmount: 500, Route: authoritativeTestRoute("hedgefull_single_collateral", "onchain_swap"), ExpiresAt: time.Now().Add(-time.Minute)}
	if err := applyStoredQuote(&tradeflowRequest{}, q, time.Now()); err == nil {
		t.Fatal("expired unbound quote accepted")
	}
	q.TransactionID = 7
	req := tradeflowRequest{}
	if err := applyStoredQuote(&req, q, time.Now()); err != nil || req.TransactionID != 7 {
		t.Fatalf("bound retry not recovered: %v", err)
	}
}

func TestStoredQuoteBindsNamespacedRoboSatsListing(t *testing.T) {
	q := &db.ExecutionQuote{ID: "q", Exchange: "robosats", CoordinatorID: "lake", OfferID: "42", PaymentMethod: "SEPA", BTCAmount: .01, FiatAmount: 500, Route: authoritativeTestRoute("hedgefull_single_collateral", "onchain_swap"), ExpiresAt: time.Now().Add(time.Minute)}
	for _, tc := range []struct {
		top, nested string
		ok          bool
	}{
		{"lake:42", "lake:42", true}, {"42", "lake:42", true}, {"lake:42", "42", true},
		{"temple:42", "lake:42", false}, {"lake:42", "temple:42", false}, {"lake:42", "lake:43", false},
	} {
		selected, _ := json.Marshal(map[string]string{"offer_id": tc.nested, "venue_coordinator_id": "lake"})
		req := tradeflowRequest{OfferID: tc.top, SelectedOffer: selected}
		err := applyStoredQuote(&req, q, time.Now())
		if (err == nil) != tc.ok {
			t.Fatalf("inputs %+v: %v", tc, err)
		}
		if tc.ok {
			var got struct {
				ID          string `json:"offer_id"`
				Coordinator string `json:"venue_coordinator_id"`
			}
			if json.Unmarshal(req.SelectedOffer, &got) != nil || req.OfferID != "42" || got.ID != "42" || got.Coordinator != "lake" {
				t.Fatalf("bad admission: %s %s", req.OfferID, req.SelectedOffer)
			}
		}
	}
}
