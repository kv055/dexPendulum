package cexaccount

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/cex/kraken"
)

func testECKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw}))
}

func TestCheckHedgeMarginEnforcedForKrakenAndCoinbaseAndRejectsUnknown(t *testing.T) {
	krakenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":  "success",
				"tickers": []map[string]any{{"symbol": "PF_XBTUSD", "markPrice": 70000.0}},
			})
		case "/derivatives/api/v3/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"accounts": map[string]any{
					"flex": map[string]any{"type": "multiCollateralMarginAccount", "availableMargin": 150.0},
				},
			})
		default:
			t.Fatalf("unexpected kraken futures path: %s", r.URL.Path)
		}
	}))
	defer krakenSrv.Close()

	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/instruments/BTC-PERP":
			_ = json.NewEncoder(w).Encode(map[string]any{"symbol": "BTC-PERP", "trading_state": "HALTED"})
		case "/api/v1/instruments/BTC-PERP/quote":
			_ = json.NewEncoder(w).Encode(map[string]any{"mark_price": "70000.00"})
		case "/api/v1/portfolios":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"portfolio_uuid": "uuid-1"}})
		case "/api/v1/portfolios/uuid-1/summary":
			_ = json.NewEncoder(w).Encode(map[string]any{"buying_power": "150.00"})
		default:
			t.Fatalf("unexpected coinbase intx path: %s", r.URL.Path)
		}
	}))
	defer cbSrv.Close()

	secret := base64.StdEncoding.EncodeToString([]byte("secret"))
	svc := NewService(credentialRepo{keysByProvider: map[string][]db.APIKey{
		"Kraken":   {{APIKey: "kk", APISecret: secret}},
		"Coinbase": {{APIKey: "ck", APISecret: secret, Passphrase: "pass"}},
	}}, Config{KrakenFuturesBaseURL: krakenSrv.URL, CoinbaseINTXBaseURL: cbSrv.URL})

	// 0.01 BTC @ 70000 / 5x * 1.15 = 161 USD > 150 USD -> must FAIL (no false-green!)
	if err := svc.CheckHedgeMargin(context.Background(), "kraken_futures", 0.01, 5, 70000); err == nil || !strings.Contains(err.Error(), "insufficient Kraken Futures") {
		t.Fatalf("expected insufficient Kraken Futures margin error, got %v", err)
	}
	// 0.005 BTC @ 70000 / 5x * 1.15 = 80.5 USD <= 150 USD -> must PASS
	if err := svc.CheckHedgeMargin(context.Background(), "kraken_futures", 0.005, 5, 70000); err != nil {
		t.Fatalf("expected sufficient Kraken Futures margin to pass, got %v", err)
	}

	// Coinbase Futures margin check must also enforce real collateral (no false-green!)
	if err := svc.CheckHedgeMargin(context.Background(), "coinbase_futures", 0.01, 5, 70000); err == nil || !strings.Contains(err.Error(), "insufficient Coinbase Futures") {
		t.Fatalf("expected insufficient Coinbase Futures margin error, got %v", err)
	}
	// Coinbase Futures CheckHedgeInstrument must fail closed on retired/HALTED INTX!
	if err := svc.CheckHedgeInstrument(context.Background(), "coinbase_futures", 0.001); err == nil || !strings.Contains(err.Error(), "TRADING") {
		t.Fatalf("expected halted coinbase_futures instrument to fail closed, got %v", err)
	}

	// Unknown venue must fail closed!
	if err := svc.CheckHedgeMargin(context.Background(), "unknown_futures", 0.001, 2, 70000); err == nil {
		t.Fatal("expected unknown futures venue to fail closed")
	}
}

func TestKrakenAndCoinbaseSpotNormalizationSlippageGuardAndOrderQuery(t *testing.T) {
	t.Setenv("MAX_TRADE_BTC", "0.01")
	t.Setenv("MAX_MARKET_BUY_BTC", "0.01")

	krakenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/0/public/AssetPairs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": []string{},
				"result": map[string]any{
					"XXBTZEUR": map[string]any{"status": "online", "lot_decimals": 5, "pair_decimals": 1, "ordermin": "0.0001", "costmin": "1.0"},
				},
			})
		case "/0/public/Ticker":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  []string{},
				"result": map[string]any{"XXBTZEUR": map[string]any{"a": []string{"70000.0"}}},
			})
		case "/0/private/OpenOrders":
			_ = json.NewEncoder(w).Encode(map[string]any{"error": []string{}, "result": map[string]any{"open": map[string]any{}}})
		case "/0/private/ClosedOrders":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": []string{},
				"result": map[string]any{
					"closed": map[string]any{
						"OK-1": map[string]any{
							"status": "closed", "vol": "0.00124", "vol_exec": "0.00124",
							"cost": "86.80", "fee": "0.20", "price": "70000.0",
							"cl_ord_id": "tf-1-s1", "oflags": "fciq",
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected kraken path: %s", r.URL.Path)
		}
	}))
	defer krakenSrv.Close()

	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/brokerage/products/BTC-EUR":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"product_id": "BTC-EUR", "status": "online",
				"base_increment": "0.00001", "quote_increment": "0.01",
				"base_min_size": "0.0001", "quote_min_size": "1.0", "price": "70000.00",
			})
		case "/api/v3/brokerage/best_bid_ask":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pricebooks": []map[string]any{{"product_id": "BTC-EUR", "asks": []map[string]string{{"price": "70000.00"}}}},
			})
		case "/api/v3/brokerage/orders/historical/batch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orders": []map[string]any{{
					"order_id": "cb-1", "client_order_id": "tf-2-s1",
					"status": "FILLED", "filled_size": "0.00124",
					"average_filled_price": "70000.00", "total_fees": "0.40",
				}},
			})
		default:
			t.Fatalf("unexpected coinbase path: %s", r.URL.Path)
		}
	}))
	defer cbSrv.Close()

	secret := base64.StdEncoding.EncodeToString([]byte("secret"))
	svc := NewService(credentialRepo{keysByProvider: map[string][]db.APIKey{
		"Kraken":   {{APIKey: "kk", APISecret: secret, Permissions: []byte(`{"spot_trading":"granted","withdraw":"granted"}`)}},
		"Coinbase": {{APIKey: "cb-test-key", APISecret: testECKeyPEM(t), Permissions: []byte(`{"spot_trading":"granted","withdraw":"granted"}`)}},
	}}, Config{KrakenBaseURL: krakenSrv.URL, CoinbaseBaseURL: cbSrv.URL})

	// NormalizeSpotSize works for Kraken and Coinbase
	kQty, err := svc.NormalizeSpotSize(context.Background(), "kraken", "EUR", 0.001234)
	if err != nil || kQty != 0.00124 {
		t.Fatalf("kraken NormalizeSpotSize = %.8f err=%v, want 0.00124", kQty, err)
	}
	cbQty, err := svc.NormalizeSpotSize(context.Background(), "coinbase", "EUR", 0.001234)
	if err != nil || cbQty != 0.00124 {
		t.Fatalf("coinbase NormalizeSpotSize = %.8f err=%v, want 0.00124", cbQty, err)
	}

	krakenBinding, err := svc.BindSpot(t.Context(), "kraken", .00001)
	if err != nil {
		t.Fatal(err)
	}
	coinbaseBinding, err := svc.BindSpot(t.Context(), "coinbase", .00001)
	if err != nil {
		t.Fatal(err)
	}
	// Slippage guard blocks buying at 70000 when quoted reference price is 65000 (>1.5% above)
	if _, err := svc.MarketBuyBTC(WithSpotBinding(t.Context(), krakenBinding), 0.001, PreTradeParams{
		Provider: "kraken", SpotClientOrderID: "test-spot", FiatCurrency: "EUR", RequiredCapital: 100, QuotedReferencePrice: 65000,
	}); err == nil || !strings.Contains(err.Error(), "exceeds quoted reference price") {
		t.Fatalf("expected kraken slippage guard error, got %v", err)
	}
	if _, err := svc.MarketBuyBTC(WithSpotBinding(t.Context(), coinbaseBinding), 0.001, PreTradeParams{
		Provider: "coinbase", SpotClientOrderID: "test-spot", FiatCurrency: "EUR", RequiredCapital: 100, QuotedReferencePrice: 65000,
	}); err == nil || !strings.Contains(err.Error(), "exceeds quoted reference price") {
		t.Fatalf("expected coinbase slippage guard error, got %v", err)
	}

	// QuerySpotOrder works by clientOrderID on both Kraken and Coinbase
	kOrd, err := svc.QuerySpotOrder(context.Background(), "kraken", "EUR", "", "tf-1-s1")
	if err != nil || kOrd.OrderID != "OK-1" || kOrd.Execution == nil || kOrd.Execution.FilledBTC != 0.00124 {
		t.Fatalf("kraken QuerySpotOrder = %+v err=%v", kOrd, err)
	}
	cbOrd, err := svc.QuerySpotOrder(context.Background(), "coinbase", "EUR", "", "tf-2-s1")
	if err != nil || cbOrd.OrderID != "cb-1" || cbOrd.Execution == nil || cbOrd.Execution.FilledBTC != 0.00124 {
		t.Fatalf("coinbase QuerySpotOrder = %+v err=%v", cbOrd, err)
	}

	// executionFromKraken respects fcib (base-currency BTC fee)
	exec, err := executionFromKraken(kraken.OrderInfo{
		Status: "closed", VolExec: "0.001", Cost: "70.00", Price: "70000.0", Fee: "0.000002", OFlags: "fcib",
	}, "EUR")
	if err != nil || len(exec.Fees) != 1 || exec.Fees[0].Asset != "BTC" {
		t.Fatalf("expected BTC fee asset for fcib, got %+v err=%v", exec, err)
	}
}
