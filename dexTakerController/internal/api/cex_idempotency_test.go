package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/tradeflow"
)

func idempotentTradeflowPayload(t *testing.T, key string) []byte {
	t.Helper()
	payload, err := json.Marshal(tradeflowRequest{QuoteID: "q",
		Provider:         "binance",
		MarketSide:       "bid",
		BTCAmount:        0.01,
		FiatCurrency:     "EUR",
		RequiredCapital:  1000,
		HedgeVenue:       "binance_futures",
		HedgeSide:        "short",
		HedgeNotionalBTC: 0.01,
		Leverage:         10,
		OfferID:          "offer-1",
		Dex:              "hodlhodl",
		ResolvedRoute:    authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub"),
		IdempotencyKey:   key,
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return payload
}

func TestHandleCexTradeflowRequiresIdempotencyKey(t *testing.T) {
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{}}
	s := withTestQuote((&Server{}).WithTradeFlow(runner), authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub"))
	req := httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(idempotentTradeflowPayload(t, "")))
	rec := httptest.NewRecorder()

	s.handleCexTradeflow(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body["code"] != tradeflow.CodeIdempotencyRequired {
		t.Fatalf("code = %q, want %q", body["code"], tradeflow.CodeIdempotencyRequired)
	}
	if runner.gotOrder.Provider != "" {
		t.Fatal("tradeflow runner must not execute without an idempotency key")
	}
}

func TestHandleCexTradeflowAcceptsKeyFromHeader(t *testing.T) {
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{TransactionID: 3}}
	s := withTestQuote((&Server{}).WithTradeFlow(runner), authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub"))
	req := httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(idempotentTradeflowPayload(t, "")))
	req.Header.Set("Idempotency-Key", "header-key-1")
	rec := httptest.NewRecorder()

	s.handleCexTradeflow(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if runner.gotOrder.IdempotencyKey != "header-key-1" {
		t.Fatalf("idempotency key = %q, want header value", runner.gotOrder.IdempotencyKey)
	}
}

func TestHandleCexTradeflowMapsIdempotencyConflict(t *testing.T) {
	runner := &fakeTradeFlowRunner{err: &tradeflow.IdempotencyConflict{TransactionID: 7, Reason: "the owning trade is still starting"}}
	s := withTestQuote((&Server{}).WithTradeFlow(runner), authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub"))
	req := httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(idempotentTradeflowPayload(t, "key-1")))
	rec := httptest.NewRecorder()

	s.handleCexTradeflow(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
	}
	var body map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body["code"] != tradeflow.CodeIdempotencyConflict {
		t.Fatalf("code = %v, want %q", body["code"], tradeflow.CodeIdempotencyConflict)
	}
	if fmt.Sprint(body["transaction_id"]) != "7" || body["status_url"] != "/api/transactions/7" {
		t.Fatalf("body = %+v, want owning transaction link", body)
	}
}

func TestGeneralTradeflowRequiresOfferAndRejectsClientTransactionID(t *testing.T) {
	for _, field := range []string{"offer_id", "dex", "transaction_id"} {
		t.Run(field, func(t *testing.T) {
			var payload map[string]any
			if err := json.Unmarshal(idempotentTradeflowPayload(t, "key"), &payload); err != nil {
				t.Fatal(err)
			}
			if field == "transaction_id" {
				payload[field] = 1
			} else {
				delete(payload, field)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			runner := &fakeTradeFlowRunner{}
			s := withTestQuote((&Server{}).WithTradeFlow(runner), authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub"))
			rec := httptest.NewRecorder()
			s.handleCexTradeflow(rec, httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", bytes.NewReader(raw)))
			if rec.Code != http.StatusBadRequest || runner.gotOrder.Provider != "" {
				t.Fatalf("unsafe admission: %d %s", rec.Code, rec.Body)
			}
		})
	}
}
