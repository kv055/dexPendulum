package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

func TestVenuePolicyBlocksUnverifiedVenuesAndAllowsLiveSet(t *testing.T) {
	policy := VenuePolicy{
		Enforce: true,
		AllowedDEX: map[string]bool{
			string(db.DexBisq):     true,
			string(db.DexRoboSats): true,
		},
		AllowedSpot: map[string]bool{
			"binance": true,
			"kraken":  true,
		},
		AllowedHedge: map[string]bool{
			"binance_futures": true,
			"kraken_futures":  true,
		},
	}
	s := (&Server{}).WithVenuePolicy(policy)

	for _, allowed := range []struct{ dex, spot, hedge string }{
		{"bisq", "binance", ""},
		{"bisq", "binance", "binance_futures"},
		{"robosats", "binance", "binance_futures"},
		{"robosats", "kraken", "kraken_futures"},
	} {
		if err := s.checkVenueAllowed(allowed.dex, allowed.spot, allowed.hedge); err != nil {
			t.Fatalf("expected %+v allowed, got error: %v", allowed, err)
		}
	}

	for _, blocked := range []struct{ dex, spot, hedge string }{
		{"bisq2", "binance", "binance_futures"},
		{"hodlhodl", "binance", "binance_futures"},
		{"mostro", "binance", "binance_futures"},
		{"bisq", "coinbase", "binance_futures"},
		{"bisq", "binance", "coinbase_futures"},
	} {
		err := s.checkVenueAllowed(blocked.dex, blocked.spot, blocked.hedge)
		if err == nil {
			t.Fatalf("expected %+v blocked, got nil", blocked)
		}
		if !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("unexpected error for %+v: %v", blocked, err)
		}
	}
}

func TestHandleCexTradeflowRejectsBlockedVenueWith403(t *testing.T) {
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{TransactionID: 1}}
	route := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub")
	s := withTestQuote((&Server{}).WithTradeFlow(runner).WithVenuePolicy(VenuePolicy{
		Enforce:      true,
		AllowedDEX:   map[string]bool{string(db.DexBisq): true, string(db.DexRoboSats): true},
		AllowedSpot:  map[string]bool{"binance": true},
		AllowedHedge: map[string]bool{"binance_futures": true},
	}), route)

	body, _ := json.Marshal(tradeflowRequest{
		QuoteID:        "q",
		IdempotencyKey: "idem-1",
		Dex:            "hodlhodl",
		OfferID:        "offer-1",
		PaymentMethod:  "SEPA",
	})
	rec := httptest.NewRecorder()
	s.handleCexTradeflow(rec, httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(body)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if runner.gotOrder.OfferID != "" {
		t.Fatal("disabled venue reached tradeflow runner")
	}
}

func TestBisq2RequiresExecutionQuote(t *testing.T) {
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{TransactionID: 1}}
	s := (&Server{}).WithTradeFlow(runner)
	route := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub")
	body, _ := json.Marshal(tradeflowRequest{
		ResolvedRoute:  route,
		IdempotencyKey: "idem-bisq2",
		Dex:            "bisq2",
		OfferID:        "offer-bisq2",
		PaymentMethod:  "SEPA",
	})
	rec := httptest.NewRecorder()
	s.handleCexTradeflow(rec, httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for quote-less bisq2; body=%s", rec.Code, rec.Body.String())
	}
	if runner.gotOrder.OfferID != "" {
		t.Fatal("quote-less bisq2 reached tradeflow runner")
	}
}
