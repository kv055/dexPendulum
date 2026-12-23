package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"commons/apierror"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/tradeflow"
)

// A response-validation failure here looks like an execution failure even
// after the exchange has accepted the orders and withdrawn the funds.
func TestOpenAPITradeflowPreservesHedgeReceiptAndErrorDetail(t *testing.T) {
	route := authoritativeTestRoute(cexaccount.TradeModeHedgefullSingleCollateral, "onchain_hub")
	runner := &fakeTradeFlowRunner{result: &tradeflow.Result{
		TradeMode: route.TradeMode, TransactionID: 12,
		Hedge: &cexaccount.HedgeOpenResult{
			Venue: route.HedgeVenue, Side: "short", BTCNotional: route.HedgeNotional,
			Instrument: "BTC-PERP", OrderID: "order-12", ClientOrderID: "tf-12-h1", Status: "filled",
			SubmittedAt: time.Now().UTC().Format(time.RFC3339),
		},
	}}
	s := withTestQuote((&Server{}).WithTradeFlow(runner), route)
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	submit := func(want int, field string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/cex/tradeflow", strings.NewReader(`{"dex":"hodlhodl","offer_id":"offer-1","quote_id":"q","idempotency_key":"key"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want || !strings.Contains(rec.Body.String(), field) {
			t.Fatalf("expected HTTP %d containing %s, got %d: %s", want, field, rec.Code, rec.Body)
		}
	}
	submit(http.StatusOK, `"client_order_id":"tf-12-h1"`)
	runner.err = apierror.Wrap(context.DeadlineExceeded, tradeflow.CodeSpotBuyFailed, "Verify the order before retrying").WithStatus(http.StatusGatewayTimeout).WithLeg(tradeflow.LegSpot)
	submit(http.StatusGatewayTimeout, `"code":"spot_buy_failed"`)
	runner.err = apierror.Wrap(context.DeadlineExceeded, tradeflow.CodeBookkeepingFailed, "Verify the receipt").WithStatus(http.StatusInternalServerError)
	submit(http.StatusInternalServerError, `"code":"bookkeeping_failed"`)
	runner.err = nil
	route.Leverage = 0
	submit(http.StatusBadRequest, `"detail"`)
}
