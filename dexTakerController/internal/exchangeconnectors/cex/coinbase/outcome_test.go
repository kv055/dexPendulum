package coinbase

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/cex"
)

// Only a documented refusal may allow a second order. Everything else stays unknown.
func TestCoinbaseRefusals(t *testing.T) {
	const accounts = `{"accounts":[{"uuid":"btc-account","currency":"BTC","active":true}],"portfolios":[{"portfolio_uuid":"p1"}]}`
	key := testECPrivateKeyPEM(t)
	for status, refused := range map[int]bool{400: true, 401: true, 429: true, 408: false, 409: false, 500: false, 503: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(accounts))
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"no"}`))
		}))
		spot := NewClient(srv.URL, "organizations/org/apiKeys/key", key)
		_, buy := spot.BuyWithOptions(t.Context(), "BTC-EUR", .001, 50000, "tf-1-s1")
		_, transfer := spot.SendMoney(t.Context(), SendMoneyRequest{To: "bc1qtest", AmountBTC: "0.001", IdempotencyKey: StableIdempotencyKey("tradeflow-1"), BeneficiaryName: "Operator", BeneficiaryCountry: "de"})
		_, hedge := NewFuturesClientWithBaseURL(srv.URL, "k", base64.StdEncoding.EncodeToString([]byte("secret")), "p").PlaceOrder(t.Context(), "BTC-PERP", "short", .01, "tf-1-h1")
		srv.Close()
		for step, err := range map[string]error{"buy": buy, "transfer": transfer, "hedge": hedge} {
			if err == nil || errors.Is(err, cex.ErrRefused) != refused || errors.Is(err, cex.ErrNotSent) {
				t.Errorf("%s, HTTP %d: want refused=%t, got %v", step, status, refused, err)
			}
		}
	}
}

func TestCoinbaseFailedChecksSendNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("sent %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, transfer := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t)).
		SendMoney(t.Context(), SendMoneyRequest{To: "bc1qtest", AmountBTC: "0.001", IdempotencyKey: StableIdempotencyKey("tradeflow-1")})
	_, hedge := NewFuturesClientWithBaseURL(srv.URL, "k", base64.StdEncoding.EncodeToString([]byte("secret")), "p").PlaceOrder(t.Context(), "BTC-PERP", "short", .01, "tf-1-h1")
	if !errors.Is(transfer, cex.ErrNotSent) || !errors.Is(hedge, cex.ErrNotSent) {
		t.Fatalf("transfer: %v, hedge: %v", transfer, hedge)
	}
}

func TestCoinbaseHedgeWithoutAmountIsNotEmpty(t *testing.T) {
	if got, err := decodeCoinbaseOrderStatus([]byte(`{"order":{"order_id":"o1","side":"SELL","status":"CANCELLED"}}`), "o1"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("a missing amount was read as %+v (%v)", got, err)
	}
}
