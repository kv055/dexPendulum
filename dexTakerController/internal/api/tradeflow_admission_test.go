package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

func TestUnquotedLossNeverReachesExecution(t *testing.T) {
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{TransactionID: 1}}
	s := (&Server{}).WithTradeFlow(runner)
	route := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub")
	route.ResolvedAt = "2020-01-01T00:00:00Z"
	route.NetPremiumPercent = -10
	route.BTCAmount = .0005
	route.HedgeNotional = .0005
	route.FiatAmount = 22.5
	route.RequiredCapital = 30
	body, _ := json.Marshal(tradeflowRequest{ResolvedRoute: route, IdempotencyKey: "review", Dex: "hodlhodl", OfferID: "offer-1", PaymentMethod: "SEPA"})
	rec := httptest.NewRecorder()
	s.handleCexTradeflow(rec, httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest || runner.gotOrder.OfferID != "" {
		t.Fatalf("expected rejection before execution, got HTTP %d and offer %q", rec.Code, runner.gotOrder.OfferID)
	}
}

func TestGeneralExecutionQuoteAdmission(t *testing.T) {
	for name, change := range map[string]func(*db.ExecutionQuote){
		"expired": func(q *db.ExecutionQuote) { q.ExpiresAt = time.Now().Add(-time.Second) },
		"stale route": func(q *db.ExecutionQuote) {
			q.Route.ResolvedAt = time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano)
		},
		"loss":             func(q *db.ExecutionQuote) { q.Route.NetPremiumPercent = -1 },
		"zero margin":      func(q *db.ExecutionQuote) { q.Route.NetPremiumPercent = 0 },
		"principal":        func(q *db.ExecutionQuote) { q.BTCAmount *= 2 },
		"proceeds":         func(q *db.ExecutionQuote) { q.FiatAmount += 1 },
		"method":           func(q *db.ExecutionQuote) { q.PaymentMethod = "Cash" },
		"other offer":      func(q *db.ExecutionQuote) { q.OfferID = "other" },
		"already admitted": func(q *db.ExecutionQuote) { q.TransactionID = 42; q.ExpiresAt = time.Now().Add(-time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			runner := &fakeTradeFlowRunner{}
			route := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub")
			s := withTestQuote((&Server{}).WithTradeFlow(runner), route)
			load := s.loadExecutionQuote
			s.loadExecutionQuote = func(ctx context.Context, id string) (*db.ExecutionQuote, error) {
				q, err := load(ctx, id)
				change(q)
				return q, err
			}
			body, _ := json.Marshal(tradeflowRequest{QuoteID: "q", IdempotencyKey: "key", Dex: "hodlhodl", OfferID: "offer-1", PaymentMethod: "SEPA"})
			rec := httptest.NewRecorder()
			s.handleCexTradeflow(rec, httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(body)))
			if runner.gotOrder.Provider != "" {
				t.Fatal("request reached trading")
			}
			if name == "already admitted" {
				if rec.Code != http.StatusAccepted || !bytes.Contains(rec.Body.Bytes(), []byte("/api/transactions/42")) {
					t.Fatalf("retry: %d %s", rec.Code, rec.Body)
				}
			} else if rec.Code < 400 || rec.Code >= 500 {
				t.Fatalf("unsafe quote: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestMostroNodeBoundToQuote(t *testing.T) {
	route := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_swap")
	q := &db.ExecutionQuote{ID: "q", Exchange: "mostro", OfferID: "o", PaymentMethod: "SEPA", BTCAmount: route.BTCAmount, FiatAmount: route.FiatAmount, Route: route, ExpiresAt: time.Now().Add(time.Minute), NativeTerms: json.RawMessage(`{"venue_node_pubkey":"node","source_event_id":"event","protocol_version":2}`)}
	req := tradeflowRequest{SelectedOffer: json.RawMessage(`{"venue_node_pubkey":"other"}`)}
	if applyStoredQuote(&req, q, time.Now()) == nil {
		t.Fatal("unquoted Mostro node accepted")
	}
	req = tradeflowRequest{}
	if err := applyStoredQuote(&req, q, time.Now()); err != nil || !bytes.Contains(req.SelectedOffer, []byte(`"venue_node_pubkey":"node"`)) {
		t.Fatalf("stored identity: %s %v", req.SelectedOffer, err)
	}
}
