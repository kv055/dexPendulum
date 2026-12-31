package binance

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/cex"
)

// Only a documented refusal may allow a second order. Everything else stays unknown.
func TestBinanceRefusals(t *testing.T) {
	for _, tc := range []struct {
		status  int
		code    int
		msg     string
		refused bool
	}{
		{400, -2010, "Account has insufficient balance for requested action.", true},
		{400, -2019, "Margin is insufficient.", true},
		{401, -2015, "Invalid API-key, IP, or permissions for action.", true},
		{429, -1003, "Too many requests.", true},
		{400, -2010, "Duplicate order sent.", false},
		{400, -4116, "ClientOrderId is duplicated.", false},
		{400, -1000, "An unexpected error occurred while processing the request.", false},
		{408, -1007, "Timeout waiting for response from backend server.", false},
		{503, -1001, "Internal error; unable to process your request.", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, tc.status, map[string]any{"code": tc.code, "msg": tc.msg})
		}))
		spot, futures := NewClient(srv.URL, "k", "s"), NewFuturesClientWithBaseURL(srv.URL, "k", "s")
		_, buy := spot.LimitIOCBuyWithClientID(t.Context(), "BTCEUR", .001, 50000, "tf-1-s1")
		_, transfer := spot.ApplyWithdraw(t.Context(), WithdrawRequest{Coin: "BTC", Address: "bc1qtest", Amount: "0.001", Network: "BTC", WithdrawOrderID: "tradeflow-1"})
		// Leverage zero skips the leverage call, so the reply belongs to the order.
		_, hedge := futures.PlaceOrder(t.Context(), "BTCUSDT", "short", .01, 0, "tf-1-h1")
		_, leverage := futures.PlaceOrder(t.Context(), "BTCUSDT", "short", .01, 3, "tf-1-h1")
		srv.Close()
		for step, err := range map[string]error{"buy": buy, "transfer": transfer, "hedge": hedge} {
			if err == nil || errors.Is(err, cex.ErrRefused) != tc.refused || errors.Is(err, cex.ErrNotSent) {
				t.Errorf("%s, HTTP %d %d %q: want refused=%t, got %v", step, tc.status, tc.code, tc.msg, tc.refused, err)
			}
		}
		if !errors.Is(leverage, cex.ErrNotSent) {
			t.Errorf("a failed leverage change sends no order, got %v", leverage)
		}
	}
}

func TestBinanceHedgeWithoutAmountIsNotEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"orderId": 7, "clientOrderId": "tf-1-h1", "symbol": "BTCUSDT", "side": "SELL", "status": "CANCELED"})
	}))
	defer srv.Close()
	if got, err := NewFuturesClientWithBaseURL(srv.URL, "k", "s").QueryOrder(t.Context(), "BTCUSDT", "", "tf-1-h1"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("a missing amount was read as %+v (%v)", got, err)
	}
}
