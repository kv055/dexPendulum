package coinbase

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"context"

	"dexTakerController/internal/exchangeconnectors/cex"
)

func TestNewFuturesClientUsesSuppliedCredentials(t *testing.T) {
	client := NewFuturesClient(" db-key ", " db-secret ", " db-passphrase ")
	if client.apiKey != "db-key" || client.apiSecret != "db-secret" || client.passphrase != "db-passphrase" {
		t.Fatalf("credentials = %q/%q/%q, want supplied database credentials", client.apiKey, client.apiSecret, client.passphrase)
	}
}

func TestDecodeCoinbasePortfoliosAcceptsBareArrayAndWrapped(t *testing.T) {
	bare, err := decodeCoinbasePortfolios([]byte(`[{"portfolio_uuid":"uuid-1"},{"id":"uuid-2"}]`))
	if err != nil {
		t.Fatalf("bare array: %v", err)
	}
	if len(bare) != 2 || bare[0] != "uuid-1" || bare[1] != "uuid-2" {
		t.Fatalf("bare = %#v", bare)
	}

	wrapped, err := decodeCoinbasePortfolios([]byte(`{"portfolios":[{"portfolio_uuid":"uuid-3"}]}`))
	if err != nil {
		t.Fatalf("wrapped: %v", err)
	}
	if len(wrapped) != 1 || wrapped[0] != "uuid-3" {
		t.Fatalf("wrapped = %#v", wrapped)
	}
}

func TestFuturesClientCheckAccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/portfolios" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("CB-ACCESS-KEY") == "" || r.Header.Get("CB-ACCESS-PASSPHRASE") == "" {
			t.Fatalf("missing INTX auth headers")
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"portfolio_uuid": "uuid-ok"}})
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "key", base64.StdEncoding.EncodeToString([]byte("secret")), "pass")
	if err := client.CheckAccess(context.Background()); err != nil {
		t.Fatalf("CheckAccess: %v", err)
	}
}

func TestCoinbaseFuturesPlaceOrderShort(t *testing.T) {
	var gotOrderBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/portfolios":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"portfolios": []map[string]any{
					{"portfolio_uuid": "uuid-abc"},
				},
			})
		case "/api/v1/orders":
			b := make([]byte, 4096)
			n, _ := r.Body.Read(b)
			gotOrderBody = string(b[:n])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order": map[string]any{
					"order_id": "CB-ORDER-789",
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

	res, err := client.PlaceOrder(context.Background(), "BTC-PERP", "short", 0.25, "tf-1-h1")
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if res.OrderID != "CB-ORDER-789" {
		t.Fatalf("order_id = %q, want CB-ORDER-789", res.OrderID)
	}
	if res.Side != "short" {
		t.Fatalf("side = %q, want short", res.Side)
	}
	if res.ClientOrderID != "tf-1-h1" {
		t.Fatalf("client_order_id = %q, want tf-1-h1", res.ClientOrderID)
	}
	// Body must contain portfolio UUID, SELL side, instrument, IOC TIF and the
	// client order id.
	for _, want := range []string{"uuid-abc", `"SELL"`, "BTC-PERP", "IOC", "tf-1-h1"} {
		if !strings.Contains(gotOrderBody, want) {
			t.Fatalf("order body %q missing %q", gotOrderBody, want)
		}
	}
}

func TestCoinbaseFuturesPlaceOrderLongUsesBuy(t *testing.T) {
	var gotSide string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/portfolios":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"portfolios": []map[string]any{{"portfolio_uuid": "uuid-xyz"}},
			})
		case "/api/v1/orders":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotSide, _ = body["side"].(string)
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
	if _, err := client.PlaceOrder(context.Background(), "BTC-PERP", "long", 0.1, "tf-2-h1"); err != nil {
		t.Fatalf("PlaceOrder long: %v", err)
	}
	if gotSide != "BUY" {
		t.Fatalf("side = %q, want BUY", gotSide)
	}
}

func TestCoinbaseFuturesNoPortfolioError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"portfolios": []any{}})
	}))
	defer srv.Close()

	client := &FuturesClient{
		baseURL:    srv.URL,
		apiKey:     "k",
		apiSecret:  base64.StdEncoding.EncodeToString([]byte("s")),
		passphrase: "p",
		http:       &http.Client{},
	}
	_, err := client.PlaceOrder(context.Background(), "BTC-PERP", "short", 0.1, "tf-3-h1")
	if err == nil || !strings.Contains(err.Error(), "no portfolios") {
		t.Fatalf("expected no portfolios error, got %v", err)
	}
}

func TestCoinbaseFuturesQueryOrderByClientID(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{
			"order": map[string]any{
				"order_id": "CB-ORDER-789", "client_order_id": "tf-1-h1",
				"side": "SELL", "status": "FILLED", "filled_size": "0.01",
			},
		})
	}))
	defer srv.Close()

	client := &FuturesClient{
		baseURL:    srv.URL,
		apiKey:     "k",
		apiSecret:  base64.StdEncoding.EncodeToString([]byte("s")),
		passphrase: "p",
		http:       &http.Client{},
	}
	status, err := client.QueryOrder(context.Background(), "", "tf-1-h1")
	if err != nil {
		t.Fatalf("QueryOrder: %v", err)
	}
	if gotPath != "/api/v1/orders/client-order-id/tf-1-h1" {
		t.Fatalf("path = %q", gotPath)
	}
	if status.OrderID != "CB-ORDER-789" || status.Status != "filled" || status.FilledBTC != 0.01 || status.Side != "short" {
		t.Fatalf("status = %+v", status)
	}
}

func TestCoinbaseFuturesQueryOrderNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"order not found"}`))
	}))
	defer srv.Close()

	client := &FuturesClient{
		baseURL:    srv.URL,
		apiKey:     "k",
		apiSecret:  base64.StdEncoding.EncodeToString([]byte("s")),
		passphrase: "p",
		http:       &http.Client{},
	}
	_, err := client.QueryOrder(context.Background(), "CB-NOPE", "")
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if !errors.Is(err, cex.ErrFuturesOrderNotFound) {
		t.Fatalf("expected ErrFuturesOrderNotFound, got %v", err)
	}
}

func TestCoinbaseFuturesInstrumentMarginAndMalformedPositionRejection(t *testing.T) {
	tradingState := "HALTED"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/instruments/BTC-PERP":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbol": "BTC-PERP", "trading_state": tradingState,
				"base_increment": "0.0001", "min_size": "0.0001",
			})
		case "/api/v1/instruments/BTC-PERP/quote":
			_ = json.NewEncoder(w).Encode(map[string]any{"mark_price": "70000.00"})
		case "/api/v1/portfolios":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"portfolio_uuid": "uuid-1"}})
		case "/api/v1/portfolios/uuid-1/summary":
			_ = json.NewEncoder(w).Encode(map[string]any{"buying_power": "250.00"})
		case "/api/v1/portfolios/uuid-1/positions":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"symbol": "BTC-PERP", "net_size": "bad"}})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "k", base64.StdEncoding.EncodeToString([]byte("secret")), "pass")
	if err := client.CheckInstrument(context.Background(), "BTC-PERP", 0.001); err == nil || !strings.Contains(err.Error(), "TRADING") {
		t.Fatalf("expected HALTED instrument to fail closed, got %v", err)
	}
	tradingState = "TRADING"
	if err := client.CheckInstrument(context.Background(), "BTC-PERP", 0.001); err != nil {
		t.Fatalf("TRADING instrument should pass, got %v", err)
	}
	mark, err := client.MarkPrice(context.Background(), "BTC-PERP")
	if err != nil || mark != 70000 {
		t.Fatalf("MarkPrice = %v, err=%v", mark, err)
	}
	avail, err := client.AvailableMarginUSD(context.Background())
	if err != nil || avail != 250 {
		t.Fatalf("AvailableMarginUSD = %v, err=%v", avail, err)
	}
	if _, err := client.CurrentPosition(context.Background()); err == nil {
		t.Fatal("expected malformed net_size to fail closed, not report flat")
	}
}
