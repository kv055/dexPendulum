package cexaccount

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/db"
)

func TestPreTradeMarginUsesPinnedUSDCInsteadOfCurrentUSDT(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/premiumIndex":
			if r.URL.Query().Get("symbol") != "BTCUSDC" {
				t.Errorf("looked up wrong contract %q", r.URL.Query().Get("symbol"))
			}
			w.Write([]byte(`{"symbol":"BTCUSDC","markPrice":"70000"}`))
		case "/fapi/v3/balance":
			w.Write([]byte(`[{"asset":"USDT","availableBalance":"10000"},{"asset":"USDC","availableBalance":"0"}]`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	svc := NewService(credentialRepo{keysByProvider: map[string][]db.APIKey{"Binance": {{APIKey: "test", APISecret: "test"}}}}, Config{BinanceFuturesBaseURL: srv.URL})
	checker := newTestChecker(func() (float64, error) { return 1000, nil }, func() ([]string, error) { return []string{"bc1qwalletaddr"}, nil }, okPerms, func() ([]string, error) { return []string{"bc1qwalletaddr"}, nil }, okPaymentSetup())
	checker.SetHedgeMargin(svc)
	report := checker.Run(context.Background(), PreTradeParams{Provider: "binance", FiatCurrency: "EUR", RequiredCapital: 500, PaymentMethod: "Revolut", HedgeInstrument: "BTCUSDC", HedgeVenue: "binance_futures", HedgeNotionalBTC: .001, HedgeLeverage: 5})
	if check := paymentCheckNamed(t, report, "hedge_margin"); check.Passed || !strings.Contains(check.Message, "insufficient Binance Futures USDC") {
		t.Fatalf("margin check = %+v", check)
	}
}
