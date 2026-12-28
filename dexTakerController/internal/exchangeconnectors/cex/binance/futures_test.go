package binance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/cex"
)

func TestNewFuturesClientUsesSuppliedCredentials(t *testing.T) {
	client := NewFuturesClient(" db-key ", " db-secret ")
	if client.apiKey != "db-key" || client.secretKey != "db-secret" {
		t.Fatalf("credentials = %q/%q, want supplied database credentials", client.apiKey, client.secretKey)
	}
}

func TestBinanceFuturesPlaceOrderShort(t *testing.T) {
	leverageCalled := false
	var gotOrderBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/leverage":
			leverageCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbol":           "BTCUSDT",
				"leverage":         3,
				"maxNotionalValue": "1000000",
			})
		case "/fapi/v1/order":
			gotOrderBody = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderId": int64(99887766),
				"status":  "NEW",
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", "secret")

	res, err := client.PlaceOrder(context.Background(), "BTCUSDT", "short", 0.5, 3, "tf-1-h1")
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if !leverageCalled {
		t.Fatal("leverage endpoint was not called")
	}
	if res.OrderID != "99887766" {
		t.Fatalf("order_id = %q, want 99887766", res.OrderID)
	}
	if res.Side != "short" {
		t.Fatalf("side = %q, want short", res.Side)
	}
	if res.ClientOrderID != "tf-1-h1" {
		t.Fatalf("client_order_id = %q, want tf-1-h1", res.ClientOrderID)
	}
	for _, want := range []string{"symbol=BTCUSDT", "side=SELL", "type=MARKET", "quantity=0.5", "newClientOrderId=tf-1-h1"} {
		if !strings.Contains(gotOrderBody, want) {
			t.Fatalf("order body %q missing %q", gotOrderBody, want)
		}
	}
}

func TestBinanceFuturesPlaceOrderLongUsesBuy(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/leverage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbol": "BTCUSDT", "leverage": 1, "maxNotionalValue": "1000000",
			})
		case "/fapi/v1/order":
			gotBody = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderId": int64(12345), "status": "NEW",
			})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
	if _, err := client.PlaceOrder(context.Background(), "BTCUSDT", "long", 0.1, 1, "tf-2-h1"); err != nil {
		t.Fatalf("PlaceOrder long: %v", err)
	}
	if !strings.Contains(gotBody, "side=BUY") {
		t.Fatalf("expected side=BUY, got body: %s", gotBody)
	}
}

func TestBinanceFuturesLeverageFailureDoesNotAbortOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/leverage":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":-4046,"msg":"No need to change leverage."}`))
		case "/fapi/v1/order":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderId": int64(55555), "status": "NEW",
			})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
	res, err := client.PlaceOrder(context.Background(), "BTCUSDT", "short", 0.2, 5, "")
	if err != nil {
		t.Fatalf("expected order to succeed despite leverage failure, got: %v", err)
	}
	if res.OrderID != "55555" {
		t.Fatalf("order_id = %q, want 55555", res.OrderID)
	}
}

func TestBinanceFuturesQueryOrderByClientID(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/fapi/v1/order" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"orderId": 99887766, "clientOrderId": "tf-1-h1", "symbol": "BTCUSDT",
			"side": "SELL", "status": "FILLED", "executedQty": "0.01000000",
		})
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
	status, err := client.QueryOrder(context.Background(), "BTCUSDT", "", "tf-1-h1")
	if err != nil {
		t.Fatalf("QueryOrder: %v", err)
	}
	if !strings.Contains(gotQuery, "origClientOrderId=tf-1-h1") {
		t.Fatalf("query %q missing origClientOrderId", gotQuery)
	}
	if status.OrderID != "99887766" || status.Status != "filled" || status.FilledBTC != 0.01 || status.Side != "short" {
		t.Fatalf("status = %+v", status)
	}
}

func TestBinanceFuturesQueryOrderNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
	_, err := client.QueryOrder(context.Background(), "BTCUSDT", "", "tf-9-h9")
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if !errors.Is(err, cex.ErrFuturesOrderNotFound) {
		t.Fatalf("expected ErrFuturesOrderNotFound, got %v", err)
	}
}

func TestBinanceQueryRejectsMismatchedOrderAndMisleadingErrors(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{
		{200, `{"orderId":123,"clientOrderId":"other","symbol":"BTCUSDT","side":"SELL","status":"FILLED","executedQty":"0.01"}`},
		{200, `{"orderId":123,"clientOrderId":"tf-42-r1","symbol":"BTCUSDC","side":"SELL","status":"FILLED","executedQty":"0.01"}`},
		{200, `{"orderId":123,"clientOrderId":"tf-42-r1","symbol":"BTCUSDT","status":"FILLED","executedQty":"0.01"}`},
		{400, `{"code":-20130,"msg":"unrelated -2013 text"}`},
		{500, `{"code":-2013,"msg":"unexpected server error"}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.code)
			_, _ = w.Write([]byte(tc.body))
		}))
		client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
		_, err := client.QueryOrder(context.Background(), "BTCUSDT", "", "tf-42-r1")
		srv.Close()
		if err == nil || errors.Is(err, cex.ErrFuturesOrderNotFound) {
			t.Fatalf("invalid response %s err=%v", tc.body, err)
		}
	}
}

func TestBinanceFuturesLeverageErrorNon4046FailsClosed(t *testing.T) {
	orderCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/leverage":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":-4028,"msg":"Leverage 50 is not valid"}`))
		case "/fapi/v1/order":
			orderCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{"orderId": int64(1), "status": "NEW"})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
	if _, err := client.PlaceOrder(context.Background(), "BTCUSDT", "short", 0.01, 50, "tf-1-h1"); err == nil {
		t.Fatal("expected non-4046 leverage error to abort order placement")
	}
	if orderCalled {
		t.Fatal("order endpoint must not be called after fatal leverage failure")
	}
}

func TestBinanceFuturesCurrentPositionScansAllRowsAndSupportsBTCUSDC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/fapi/v3/positionRisk" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("symbol") != "BTCUSDC" {
			t.Fatalf("symbol = %q, want BTCUSDC", r.URL.Query().Get("symbol"))
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"symbol": "BTCUSDC", "positionAmt": "0.000", "entryPrice": "0.0", "unRealizedProfit": "0.0"},
			{"symbol": "BTCUSDC", "positionAmt": "-0.005", "entryPrice": "68000.0", "unRealizedProfit": "4.25"},
		})
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s").WithSymbol("BTCUSDC")
	pos, err := client.CurrentPosition(context.Background())
	if err != nil {
		t.Fatalf("CurrentPosition: %v", err)
	}
	if pos.Instrument != "BTCUSDC" || pos.Currency != "USDC" || pos.Side != "short" || pos.SizeBTC != 0.005 || pos.UnrealizedPnL != 4.25 {
		t.Fatalf("unexpected position: %+v", pos)
	}
}

func TestBinanceFuturesPositionModeMarginAndCheckInstrument(t *testing.T) {
	dualMode := true
	multiAssets := true
	marginCode := -4046
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/positionSide/dual":
			_ = json.NewEncoder(w).Encode(map[string]any{"dualSidePosition": dualMode})
		case "/fapi/v1/multiAssetsMargin":
			_ = json.NewEncoder(w).Encode(map[string]any{"multiAssetsMargin": multiAssets})
		case "/fapi/v1/marginType":
			if marginCode == -4046 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-4046,"msg":"No need to change margin type."}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":-4048,"msg":"Margin type cannot be changed if there exists position."}`))
		case "/fapi/v1/exchangeInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbols": []map[string]any{{
					"symbol": "BTCUSDC", "status": "TRADING",
					"filters": []map[string]any{
						{"filterType": "LOT_SIZE", "minQty": "0.001", "maxQty": "100", "stepSize": "0.001"},
						{"filterType": "MIN_NOTIONAL", "notional": "100"},
					},
				}},
			})
		case "/fapi/v1/premiumIndex":
			_ = json.NewEncoder(w).Encode(map[string]any{"symbol": "BTCUSDC", "markPrice": "70000.00"})
		case "/fapi/v3/balance":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"asset": "USDT", "availableBalance": "10.00"},
				{"asset": "USDC", "availableBalance": "450.50"},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s").WithSymbol("BTCUSDC")
	if err := client.CheckPositionMode(context.Background()); err == nil || !strings.Contains(err.Error(), "Hedge Mode") {
		t.Fatalf("expected Hedge Mode error, got %v", err)
	}
	if err := client.EnsureIsolatedMargin(context.Background(), "BTCUSDC"); err != nil {
		t.Fatalf("EnsureIsolatedMargin(-4046) should pass, got %v", err)
	}
	marginCode = -4048
	if err := client.EnsureIsolatedMargin(context.Background(), "BTCUSDC"); err == nil {
		t.Fatal("EnsureIsolatedMargin(-4048) should fail closed")
	}

	dualMode = false
	if err := client.CheckInstrument(context.Background(), "BTCUSDC", 0.002); err == nil || !strings.Contains(err.Error(), "Multi-Assets") {
		t.Fatalf("expected Multi-Assets Mode error before spot buy, got %v", err)
	}
	multiAssets = false
	if err := client.CheckInstrument(context.Background(), "BTCUSDC", 0.001); err == nil || !strings.Contains(err.Error(), "below minimum") {
		t.Fatalf("0.001 BTC * 70000 = 70 USDC should fail MIN_NOTIONAL 100, got %v", err)
	}
	if err := client.CheckInstrument(context.Background(), "BTCUSDC", 0.0025); err == nil || !strings.Contains(err.Error(), "whole") {
		t.Fatalf("0.0025 BTC should fail 0.001 stepSize, got %v", err)
	}
	if err := client.CheckInstrument(context.Background(), "BTCUSDC", 0.002); err != nil {
		t.Fatalf("0.002 BTC * 70000 = 140 USDC should pass CheckInstrument, got %v", err)
	}
	avail, err := client.AvailableMargin(context.Background(), "USDC")
	if err != nil || avail != 450.50 {
		t.Fatalf("AvailableMargin(USDC) = %v, err=%v; want 450.50", avail, err)
	}
}

func TestBinanceFuturesCurrentPositionRejectsMalformedAndOpposingRows(t *testing.T) {
	for name, payload := range map[string]string{
		"missing array":     `null`,
		"wrong instrument":  `[{"symbol":"ETHUSDT","positionAmt":"-1"}]`,
		"mixed instruments": `[{"symbol":"BTCUSDT","positionAmt":"0"},{"symbol":"ETHUSDT","positionAmt":"1"}]`,
		"unreadable":        `[{"symbol":"BTCUSDT","positionAmt":"bad"}]`,
		"empty":             `[{"symbol":"BTCUSDT","positionAmt":""}]`,
		"opposing":          `[{"symbol":"BTCUSDT","positionSide":"LONG","positionAmt":"0.001"},{"symbol":"BTCUSDT","positionSide":"SHORT","positionAmt":"-0.001"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(payload))
			}))
			defer srv.Close()
			snap, err := NewFuturesClientWithBaseURL(srv.URL, "k", "s").CurrentPosition(context.Background())
			if err == nil {
				t.Fatalf("expected error for %s, got snap=%+v", name, snap)
			}
		})
	}
}

func TestBinanceFuturesCurrentPositionAcceptsEmptyArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	pos, err := NewFuturesClientWithBaseURL(srv.URL, "k", "s").WithSymbol("BTCUSDT").CurrentPosition(t.Context())
	if err != nil || pos.Side != "flat" || pos.SizeBTC != 0 || pos.Instrument != "BTCUSDT" {
		t.Fatalf("empty positions = %+v, %v", pos, err)
	}
}
