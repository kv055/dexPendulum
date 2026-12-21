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
