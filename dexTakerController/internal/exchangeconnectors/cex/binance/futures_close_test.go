package binance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBinanceFuturesCloseOrderSendsReduceOnly(t *testing.T) {
	leverageCalled := false
	var gotOrderQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/leverage":
			leverageCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbol": "BTCUSDT", "leverage": 1, "maxNotionalValue": "1000000",
			})
		case "/fapi/v1/order":
			gotOrderQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderId": int64(11223344),
				"status":  "NEW",
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", "secret")

	res, err := client.CloseOrder(context.Background(), "BTCUSDT", "long", 0.25, "tf-1-c1")
	if err != nil {
		t.Fatalf("CloseOrder: %v", err)
	}
	if res.OrderID != "11223344" {
		t.Fatalf("order_id = %q, want 11223344", res.OrderID)
	}
	if res.Side != "long" || res.ClientOrderID != "tf-1-c1" {
		t.Fatalf("result = %+v, want echoed long/tf-1-c1", res)
	}
	// A short is closed with BUY, and the order must be reduce-only so it can
	// only shrink the position, never grow or flip it.
	for _, want := range []string{"symbol=BTCUSDT", "side=BUY", "type=MARKET", "quantity=0.25", "newClientOrderId=tf-1-c1", "reduceOnly=true"} {
		if !strings.Contains(gotOrderQuery, want) {
			t.Fatalf("order query %q missing %q", gotOrderQuery, want)
		}
	}
	if leverageCalled {
		t.Fatal("close must not touch leverage")
	}
}

func TestBinanceFuturesPlaceOrderOmitsReduceOnly(t *testing.T) {
	var gotOrderQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fapi/v1/leverage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbol": "BTCUSDT", "leverage": 1, "maxNotionalValue": "1000000",
			})
		case "/fapi/v1/order":
			gotOrderQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderId": int64(1), "status": "NEW",
			})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", "s")
	if _, err := client.PlaceOrder(context.Background(), "BTCUSDT", "short", 0.1, 1, "tf-2-h1"); err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if strings.Contains(gotOrderQuery, "reduceOnly") {
		t.Fatalf("open order must not be reduce-only: %s", gotOrderQuery)
	}
}
