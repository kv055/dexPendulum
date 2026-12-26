package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/bisqexec"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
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

type fakeBisqPolicyStore struct {
	quotes map[string]*db.BisqExecutionQuote
}

func (f *fakeBisqPolicyStore) GetBisqPaymentAccountMapping(context.Context, string, string) (*db.BisqPaymentAccountMapping, error) {
	return nil, nil
}
func (f *fakeBisqPolicyStore) ActiveBisqFundingDestination(context.Context) (*db.BisqFundingDestination, error) {
	return nil, nil
}
func (f *fakeBisqPolicyStore) CreateBisqExecutionQuote(context.Context, *db.BisqExecutionQuote) error {
	return nil
}
func (f *fakeBisqPolicyStore) GetBisqExecutionQuote(_ context.Context, id string) (*db.BisqExecutionQuote, error) {
	q := f.quotes[id]
	if q == nil {
		return nil, db.ErrBisqQuoteNotFound
	}
	return q, nil
}
func (f *fakeBisqPolicyStore) GetBisqExecutionQuoteByIdempotency(context.Context, string) (*db.BisqExecutionQuote, error) {
	return nil, nil
}
func (f *fakeBisqPolicyStore) GetTransaction(uint) (*db.Transaction, error) { return nil, nil }

type fakeBisqPolicyDaemon struct{}

func (fakeBisqPolicyDaemon) RequireGuardVersion(context.Context) error { return nil }
func (fakeBisqPolicyDaemon) RequireNetworkReady(context.Context) error { return nil }
func (fakeBisqPolicyDaemon) QuoteTakeOffer(context.Context, string, bisq.QuoteTakeOfferParams) (*bisq.TakeOfferQuote, error) {
	return nil, nil
}
func (fakeBisqPolicyDaemon) GetPaymentAccounts(context.Context) ([]bisq.PaymentAccount, error) {
	return nil, nil
}
func (fakeBisqPolicyDaemon) RequireFundingAddress(context.Context, string) error { return nil }

func TestBisqAndResolvedRouteHedgeEnforceVenuePolicy(t *testing.T) {
	policy := VenuePolicy{
		Enforce:      true,
		AllowedDEX:   map[string]bool{string(db.DexBisq): true, string(db.DexRoboSats): true},
		AllowedSpot:  map[string]bool{"binance": true},
		AllowedHedge: map[string]bool{"binance_futures": true},
	}

	// 1. /api/cex/tradeflow must check ResolvedRoute.HedgeVenue even when top-level hedge_venue is omitted.
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{TransactionID: 1}}
	cbRoute := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_swap")
	cbRoute.HedgeVenue = "coinbase_futures"
	policyWithHodl := policy
	policyWithHodl.AllowedDEX = map[string]bool{string(db.DexBisq): true, string(db.DexRoboSats): true, string(db.DexHodlHodl): true}
	s := withTestQuote((&Server{}).WithTradeFlow(runner).WithVenuePolicy(policyWithHodl), cbRoute)
	body, _ := json.Marshal(tradeflowRequest{
		QuoteID: "q", IdempotencyKey: "idem-cb-hedge", Dex: "hodlhodl", OfferID: "offer-1", PaymentMethod: "SEPA",
	})
	rec := httptest.NewRecorder()
	s.handleCexTradeflow(rec, httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(body)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("resolved_route disabled hedge status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	// 2. /api/bisq/execution/quote must reject disabled spot/hedge venues.
	routeJSON, _ := json.Marshal(db.ResolvedRoute{
		Provider: "coinbase", TradeMode: cexaccount.TradeModeHedgefullSingleCollateral, HedgeVenue: "coinbase_futures",
	})
	store := &fakeBisqPolicyStore{quotes: map[string]*db.BisqExecutionQuote{
		"bq-1": {ID: "bq-1", TradeMode: cexaccount.TradeModeHedgefullSingleCollateral, ResolvedRoute: routeJSON, ExpiresAt: time.Now().Add(time.Minute)},
	}}
	bisqSvc := bisqexec.New(fakeBisqPolicyDaemon{}, store, nil, nil)
	s = (&Server{}).WithBisqExec(bisqSvc).WithVenuePolicy(policy)

	qBody, _ := json.Marshal(bisqQuoteRequest{
		OfferID: "offer-bisq", Provider: "coinbase", TradeMode: cexaccount.TradeModeHedgefullSingleCollateral,
		ResolvedRoute: &db.ResolvedRoute{Provider: "coinbase", TradeMode: cexaccount.TradeModeHedgefullSingleCollateral, HedgeVenue: "coinbase_futures"},
	})
	rec = httptest.NewRecorder()
	s.handleBisqExecutionQuote(rec, httptest.NewRequest(http.MethodPost, "/api/bisq/execution/quote", bytes.NewReader(qBody)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bisq quote disabled spot/hedge status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	// 3. /api/bisq/execution/accept must enforce VenuePolicy on the stored quote's spot/hedge venues.
	aBody := []byte(`{"quote_id":"bq-1","idempotency_key":"idem-bq-1"}`)
	rec = httptest.NewRecorder()
	s.handleBisqExecutionAccept(rec, httptest.NewRequest(http.MethodPost, "/api/bisq/execution/accept", bytes.NewReader(aBody)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bisq accept disabled spot/hedge status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}

type failedVenueLookup struct {
	*fakeBisqPolicyStore
	bisqexec.DurableStore
	reads int
}

func (s *failedVenueLookup) GetBisqExecutionQuote(ctx context.Context, id string) (*db.BisqExecutionQuote, error) {
	s.reads++
	if s.reads == 1 {
		return nil, context.DeadlineExceeded
	}
	return s.fakeBisqPolicyStore.GetBisqExecutionQuote(ctx, id)
}
func (s *failedVenueLookup) GetBisqExecutionQuoteByIdempotency(context.Context, string) (*db.BisqExecutionQuote, error) {
	panic("a failed venue lookup must not reach Accept")
}

func TestBisqFailedPolicyReadStopsBothAcceptanceEndpoints(t *testing.T) {
	for _, endpoint := range []string{"/api/bisq/execution/accept", "/api/cex/tradeflow"} {
		store := &failedVenueLookup{fakeBisqPolicyStore: &fakeBisqPolicyStore{}}
		s := (&Server{}).WithTradeFlow(&fakeTradeFlowRunner{}).WithBisqExec(bisqexec.New(fakeBisqPolicyDaemon{}, store, nil, nil)).WithVenuePolicy(VenuePolicy{Enforce: true, AllowedDEX: map[string]bool{"bisq": true}})
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"dex":"bisq","quote_id":"q","idempotency_key":"test-key"}`))
		rec := httptest.NewRecorder()
		if endpoint == "/api/cex/tradeflow" {
			s.handleCexTradeflow(rec, req)
		} else {
			s.handleBisqExecutionAccept(rec, req)
		}
		if rec.Code < 400 || store.reads != 1 {
			t.Fatalf("%s: status=%d reads=%d", endpoint, rec.Code, store.reads)
		}
	}
}
