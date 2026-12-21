package coinbase

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCoinbaseFuturesCloseOrderSendsReduceOnly(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/portfolios":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"portfolios": []map[string]any{
					{"portfolio_uuid": "uuid-abc"},
				},
			})
		case "/api/v1/orders":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": map[string]any{
					"order_id": "CB-CLOSE-1",
					"status":   "OPEN",
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := &FuturesClient{
		baseURL:    srv.URL,
		apiKey:     "testkey",
		apiSecret:  base64.StdEncoding.EncodeToString([]byte("secret")),
		passphrase: "pass",
		http:       &http.Client{},
	}

	res, err := client.CloseOrder(context.Background(), "BTC-PERP", "long", 0.25, "tf-1-c1")
	if err != nil {
		t.Fatalf("CloseOrder: %v", err)
	}
	if res.OrderID != "CB-CLOSE-1" {
		t.Fatalf("order_id = %q, want CB-CLOSE-1", res.OrderID)
	}
	if res.Side != "long" || res.ClientOrderID != "tf-1-c1" {
		t.Fatalf("result = %+v, want echoed long/tf-1-c1", res)
	}
	if gotBody["side"] != "BUY" {
		t.Fatalf("side = %#v, want BUY (a short closes with buy)", gotBody["side"])
	}
	if gotBody["reduce_only"] != true {
		t.Fatalf("body = %#v, want reduce_only=true so the close cannot grow or flip the position", gotBody)
	}
}

func TestCoinbaseFuturesPlaceOrderOmitsReduceOnly(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/portfolios":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"portfolios": []map[string]any{{"portfolio_uuid": "uuid-xyz"}},
			})
		case "/api/v1/orders":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": map[string]any{"order_id": "X", "status": "OPEN"},
			})
		}
	}))
	defer srv.Close()

	client := &FuturesClient{
		baseURL:    srv.URL,
		apiKey:     "k",
		apiSecret:  base64.StdEncoding.EncodeToString([]byte("s")),
		passphrase: "p",
		http:       &http.Client{},
	}
	if _, err := client.PlaceOrder(context.Background(), "BTC-PERP", "short", 0.1, "tf-2-h1"); err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if _, ok := gotBody["reduce_only"]; ok {
		t.Fatalf("open order must not carry reduce_only: %#v", gotBody)
	}
}
