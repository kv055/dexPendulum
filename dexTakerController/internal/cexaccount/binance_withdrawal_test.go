package cexaccount

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/db"
	lnd "dexTakerController/internal/wallethub"
)

func binanceWithdrawalService(t *testing.T, enabled bool, network map[string]any) *Service {
	return binanceWithdrawalServiceWithQuestionnaire(t, enabled, network, "NIL")
}

func binanceWithdrawalServiceWithQuestionnaire(t *testing.T, enabled bool, network map[string]any, questionnaireCountryCode string) *Service {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/account":
			_ = json.NewEncoder(w).Encode(map[string]any{"uid": 42})
		case "/api/v3/exchangeInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"symbols": []any{map[string]any{
				"symbol": "BTCEUR", "status": "TRADING",
				"filters": []any{map[string]any{"filterType": "LOT_SIZE", "stepSize": "0.00001000"}},
			}}})
		case "/sapi/v1/capital/config/getall":
			if r.Header.Get("X-MBX-APIKEY") != "withdraw-key" || r.URL.Query().Get("signature") == "" {
				t.Error("did not use signed withdrawal credentials")
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"coin": "BTC", "withdrawAllEnable": enabled,
				"networkList": []any{
					map[string]any{"network": "BSC", "isDefault": true, "withdrawEnable": true},
					network,
				},
			}})
		case "/sapi/v1/localentity/questionnaire-requirements":
			if r.Header.Get("X-MBX-APIKEY") != "withdraw-key" || r.URL.Query().Get("signature") == "" {
				t.Error("did not use signed withdrawal credentials for questionnaire check")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"questionnaireCountryCode": questionnaireCountryCode})
		default:
			t.Errorf("unexpected exchange call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	spot, _ := json.Marshal(map[string]string{PermSpotTrading: PermGranted})
	withdraw, _ := json.Marshal(map[string]string{PermWithdraw: PermGranted})
	return NewService(credentialRepo{keysByProvider: map[string][]db.APIKey{
		"Binance": {
			{APIKey: "spot-key", APISecret: "secret", Permissions: spot},
			{APIKey: "withdraw-key", APISecret: "secret", Permissions: withdraw},
		},
	}}, Config{BinanceBaseURL: srv.URL}).WithLND(&lnd.Client{})
}

func btcNetwork() map[string]any {
	return map[string]any{
		"network": "BTC", "withdrawEnable": true, "busy": false,
		"withdrawMin": "0.001", "withdrawMax": "9999999999", "withdrawIntegerMultiple": "0.00000001", "withdrawFee": "0.00001",
	}
}

func TestBinanceWithdrawalRulesBeforeCommitment(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"coin disabled", "", nil},
		{"missing native network", "network", "LIGHTNING"},
		{"network suspended", "withdrawEnable", false},
		{"network busy", "busy", true},
		{"below minimum", "withdrawMin", "0.00100001"},
		{"above maximum", "withdrawMax", "0.00099999"},
		{"off increment", "withdrawIntegerMultiple", "0.00000003"},
		{"fee consumes withdrawal", "withdrawFee", "0.001"},
		{"missing limit", "withdrawMin", nil},
		{"sub-satoshi increment", "withdrawIntegerMultiple", "0.000000001"},
		{"zero increment", "withdrawIntegerMultiple", "0"},
		{"malformed fee", "withdrawFee", "NaN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			network := btcNetwork()
			network[tc.field] = tc.value
			svc := binanceWithdrawalService(t, tc.field != "", network)
			if err := svc.CheckBinanceWithdrawal(context.Background(), 0.001, 0, 0.00001); err == nil || !strings.Contains(err.Error(), "withdrawal") {
				t.Fatalf("withdrawal check failed to block planning: %v", err)
			}
		})
	}
}

func TestBinanceWithdrawalChecksNormalizedBuyAndNetFill(t *testing.T) {
	svc := binanceWithdrawalService(t, true, btcNetwork())
	qty, err := svc.NormalizeSpotSize(context.Background(), "binance", "EUR", 0.00099999)
	if err != nil || qty != 0.001 {
		t.Fatalf("minimum withdrawal after rounding: qty=%v err=%v", qty, err)
	}
	if err := svc.CheckBinanceWithdrawal(context.Background(), qty, 0, 0.00001); err != nil {
		t.Fatal(err)
	}
	if err := svc.CheckBinanceWithdrawal(context.Background(), qty, 1e-8, 0.00001); err == nil {
		t.Fatal("commission could push withdrawal below minimum")
	}
	if err := svc.CheckBinanceWithdrawal(context.Background(), qty+1e-8, 1e-8, 0.00001); err != nil {
		t.Fatalf("net amount at minimum rejected: %v", err)
	}
	if err := svc.CheckBinanceWithdrawal(context.Background(), qty, 0, 0.00000999); err == nil {
		t.Fatal("live withdrawal fee exceeded quoted reserve")
	}
	// Recheck the actual net fill even when the plan previously passed.
	_, err = svc.WithdrawSpotToLND(WithSpotBinding(context.Background(), &SpotBinding{Provider: "Binance", WithdrawalKey: db.APIKeyFingerprint("withdraw-key"), MaxNetworkFeeSat: 1000}), "binance", qty-1e-8, "bc1qtest", "trade-1")
	if err == nil || !strings.Contains(err.Error(), "network limits") {
		t.Fatalf("invalid post-commission amount reached withdrawal: %v", err)
	}
}

func TestBinanceSuspensionBlocksSpotAndRefillOrders(t *testing.T) {
	t.Setenv("MAX_TRADE_BTC", "0.01")
	t.Setenv("MAX_MARKET_BUY_BTC", "0.01")
	network := btcNetwork()
	network["withdrawEnable"] = false
	svc := binanceWithdrawalService(t, true, network)
	binding, err := svc.BindSpot(t.Context(), "binance", .00001)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithSpotBinding(t.Context(), binding)
	p := PreTradeParams{Provider: "binance", FiatCurrency: "EUR", RequiredCapital: 100, SpotClientOrderID: "trade-1"}
	for _, buy := range []func(context.Context, float64, PreTradeParams) (*SpotOrderResult, error){svc.MarketBuyBTC, svc.MarketBuyBTCForRefill} {
		if _, err := buy(ctx, 0.001, p); err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("expected suspension to stop order before submission, got %v", err)
		}
	}
}

func TestBinanceTravelRuleQuestionnaireBlocksBeforeBuying(t *testing.T) {
	t.Setenv("MAX_TRADE_BTC", "0.01")
	t.Setenv("MAX_MARKET_BUY_BTC", "0.01")
	svc := binanceWithdrawalServiceWithQuestionnaire(t, true, btcNetwork(), "FR")
	if err := svc.CheckBinanceWithdrawal(t.Context(), 0.001, 0, 0.00001); err == nil || !strings.Contains(err.Error(), "questionnaire") || !strings.Contains(err.Error(), "FR") {
		t.Fatalf("expected Travel Rule questionnaire block, got %v", err)
	}
	binding, err := svc.BindSpot(t.Context(), "binance", .00001)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithSpotBinding(t.Context(), binding)
	p := PreTradeParams{Provider: "binance", FiatCurrency: "EUR", RequiredCapital: 100, SpotClientOrderID: "trade-tr-1"}
	p.SpotBudget.MaxNetworkFeeBTC = 0.00001
	for _, buy := range []func(context.Context, float64, PreTradeParams) (*SpotOrderResult, error){svc.MarketBuyBTC, svc.MarketBuyBTCForRefill} {
		if _, err := buy(ctx, 0.001, p); err == nil || !strings.Contains(err.Error(), "questionnaire") {
			t.Fatalf("expected questionnaire requirement to stop order before submission, got %v", err)
		}
	}
}
