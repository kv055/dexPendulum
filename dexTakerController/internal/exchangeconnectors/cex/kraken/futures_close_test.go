package kraken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func krakenCloseTestServer(t *testing.T, gotBody *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{
					{"tag": "perpetual", "markPrice": 60000.0},
				},
			})
		case "/derivatives/api/v3/sendorder":
			b, _ := io.ReadAll(r.Body)
			*gotBody = string(b)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"sendStatus": map[string]any{
					"order_id": "CLOSE-123",
					"status":   "placed",
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
}

func TestKrakenFuturesCloseOrderSendsReduceOnly(t *testing.T) {
	var gotOrderBody string
	srv := krakenCloseTestServer(t, &gotOrderBody)
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))

	res, err := client.CloseOrder(context.Background(), "PI_XBTUSD", "long", 0.5, "tf-1-c1")
	if err != nil {
		t.Fatalf("CloseOrder: %v", err)
	}
	if res.OrderID != "CLOSE-123" {
		t.Fatalf("order_id = %q, want CLOSE-123", res.OrderID)
	}
	if res.Side != "long" || res.ClientOrderID != "tf-1-c1" {
		t.Fatalf("result = %+v, want echoed long/tf-1-c1", res)
	}
	// A short is closed with buy; reduceOnly keeps the close from growing or
	// flipping the position when the size overshoots it.
	for _, want := range []string{"side=buy", "size=30000", "orderType=mkt", "symbol=PI_XBTUSD", "cliOrdId=tf-1-c1", "reduceOnly=true"} {
		if !strings.Contains(gotOrderBody, want) {
			t.Fatalf("order body %q missing %q", gotOrderBody, want)
		}
	}
}

func TestKrakenFuturesPlaceOrderOmitsReduceOnly(t *testing.T) {
	var gotOrderBody string
	srv := krakenCloseTestServer(t, &gotOrderBody)
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	if _, err := client.PlaceOrder(context.Background(), "PI_XBTUSD", "short", 0.5, "tf-2-h1"); err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if strings.Contains(gotOrderBody, "reduceOnly") {
		t.Fatalf("open order must not be reduce-only: %s", gotOrderBody)
	}
}
