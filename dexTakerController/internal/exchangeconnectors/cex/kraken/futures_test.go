package kraken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/cex"
)

func TestKrakenFuturesCheckAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/v1/api-keys/v3/check" {
			t.Fatalf("path = %s, want /api/auth/v1/api-keys/v3/check", r.URL.Path)
		}
		if r.Header.Get("APIKey") == "" || r.Header.Get("Authent") == "" {
			t.Fatal("expected futures auth headers")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiKey":     "futures-key",
			"accountUid": "uid-1",
			"permissions": map[string]string{
				"general":  "FULL_ACCESS",
				"transfer": "READ_ONLY",
			},
		})
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "futures-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	info, err := client.CheckAPIKey(context.Background())
	if err != nil {
		t.Fatalf("CheckAPIKey: %v", err)
	}
	if info.Permissions.General != FuturesAccessFull || info.Permissions.Transfer != FuturesAccessReadOnly {
		t.Fatalf("permissions = %+v", info.Permissions)
	}
}

func TestNewFuturesClientUsesSuppliedCredentials(t *testing.T) {
	client := NewFuturesClient(" db-key ", " db-secret ")
	if client.apiKey != "db-key" || client.apiSecret != "db-secret" {
		t.Fatalf("credentials = %q/%q, want supplied database credentials", client.apiKey, client.apiSecret)
	}
}

func TestKrakenFuturesPlaceOrderShort(t *testing.T) {
	var gotOrderBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{
					{"tag": "perpetual", "markPrice": 60000.0},
				},
			})
		case "/derivatives/api/v3/sendorder":
			b, _ := io.ReadAll(r.Body)
			gotOrderBody = string(b)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"sendStatus": map[string]any{
					"order_id": "ORDER-123",
					"status":   "placed",
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))

	res, err := client.PlaceOrder(context.Background(), "PI_XBTUSD", "short", 0.5, "tf-1-h1")
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if res.OrderID != "ORDER-123" {
		t.Fatalf("order_id = %q, want ORDER-123", res.OrderID)
	}
	if res.Side != "short" {
		t.Fatalf("side = %q, want short", res.Side)
	}
	if res.ClientOrderID != "tf-1-h1" {
		t.Fatalf("client_order_id = %q, want tf-1-h1", res.ClientOrderID)
	}
	// 0.5 BTC * 60000 USD = 30000 contracts
	for _, want := range []string{"side=sell", "size=30000", "orderType=mkt", "symbol=PI_XBTUSD", "cliOrdId=tf-1-h1"} {
		if !strings.Contains(gotOrderBody, want) {
			t.Fatalf("order body %q missing %q", gotOrderBody, want)
		}
	}
}

func TestKrakenFuturesPlaceOrderLong(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{{"markPrice": 50000.0}},
			})
		case "/derivatives/api/v3/sendorder":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), "side=buy") {
				t.Fatalf("expected side=buy for long, got body: %s", b)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":     "success",
				"sendStatus": map[string]any{"order_id": "ORDER-456", "status": "placed"},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	if _, err := client.PlaceOrder(context.Background(), "PI_XBTUSD", "long", 0.1, "tf-2-h1"); err != nil {
		t.Fatalf("PlaceOrder long: %v", err)
	}
}

func TestKrakenFuturesPlaceOrderAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{{"markPrice": 60000.0}},
			})
		case "/derivatives/api/v3/sendorder":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "error",
				"error":  "Insufficient funds",
				"sendStatus": map[string]any{
					"order_id": "",
					"status":   "rejected",
				},
			})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	_, err := client.PlaceOrder(context.Background(), "PI_XBTUSD", "short", 0.5, "tf-3-h1")
	if err == nil || !strings.Contains(err.Error(), "Insufficient funds") {
		t.Fatalf("expected Insufficient funds error, got %v", err)
	}
}

func TestKrakenFuturesPlaceOrderRejectsFailedSendStatus(t *testing.T) {
	// Kraken keeps result="success" while sendStatus carries the rejection reason
	// (e.g. insufficientAvailableFunds) with an empty order id. That must fail,
	// never return a phantom fill that unlocks withdrawal on an unhedged position.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{{"markPrice": 60000.0}},
			})
		case "/derivatives/api/v3/sendorder":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"sendStatus": map[string]any{
					"order_id": "",
					"status":   "insufficientAvailableFunds",
				},
			})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	_, err := client.PlaceOrder(context.Background(), "PI_XBTUSD", "short", 0.5, "tf-4-h1")
	if err == nil || !strings.Contains(err.Error(), "insufficientAvailableFunds") {
		t.Fatalf("expected insufficientAvailableFunds rejection, got %v", err)
	}
}

func TestKrakenFuturesPlaceOrderRejectsEmptyOrderID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{{"markPrice": 60000.0}},
			})
		case "/derivatives/api/v3/sendorder":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":     "success",
				"sendStatus": map[string]any{"order_id": "", "status": "placed"},
			})
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	_, err := client.PlaceOrder(context.Background(), "PI_XBTUSD", "short", 0.5, "tf-5-h1")
	if err == nil || !strings.Contains(err.Error(), "empty order_id") {
		t.Fatalf("expected empty order_id error, got %v", err)
	}
}

func TestKrakenFuturesQueryOrderByClientID(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/derivatives/api/v3/tickers/PI_XBTUSD":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tickers": []map[string]any{{"markPrice": 50000.0}},
			})
		case "/derivatives/api/v3/orders/status":
			gotQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"orders": []map[string]any{
					{
						"order": map[string]any{
							"orderId": "ORDER-789", "cliOrdId": "tf-1-h1",
							"symbol": "PI_XBTUSD", "side": "sell",
							"quantity": 500.0, "filled": 500.0,
						},
						"status": "FILLED",
					},
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	status, err := client.QueryOrder(context.Background(), "PI_XBTUSD", "", "tf-1-h1")
	if err != nil {
		t.Fatalf("QueryOrder: %v", err)
	}
	if !strings.Contains(gotQuery, "cliOrdIds=tf-1-h1") {
		t.Fatalf("query %q missing cliOrdIds", gotQuery)
	}
	// 500 contracts at 50000 USD = 0.01 BTC.
	if status.OrderID != "ORDER-789" || status.Status != "filled" || status.FilledBTC != 0.01 || status.Side != "short" {
		t.Fatalf("status = %+v", status)
	}
}

func TestKrakenFuturesQueryOrderAbsenceIsAmbiguous(t *testing.T) {
	// Kraken only reports open and seconds-old orders, so an absence must never
	// read as proof of non-placement: the caller has to park.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "orders": []any{}})
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "testkey", base64.StdEncoding.EncodeToString([]byte("secret")))
	_, err := client.QueryOrder(context.Background(), "PI_XBTUSD", "", "tf-9-h9")
	if err == nil {
		t.Fatal("expected ambiguity error for an unreported order")
	}
	if errors.Is(err, cex.ErrFuturesOrderNotFound) {
		t.Fatalf("absence must not map to ErrFuturesOrderNotFound, got %v", err)
	}
}
