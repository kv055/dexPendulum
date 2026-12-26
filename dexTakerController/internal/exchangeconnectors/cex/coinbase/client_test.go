package coinbase

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestKeyPermissionsUsesJWTBearer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/brokerage/key_permissions" {
			t.Fatalf("path = %s, want key_permissions", r.URL.Path)
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			t.Fatalf("missing bearer token")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"can_view":true,"can_trade":true,"can_transfer":false}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	permissions, err := client.KeyPermissions(context.Background())
	if err != nil {
		t.Fatalf("KeyPermissions: %v", err)
	}
	if !permissions.CanView || !permissions.CanTrade || permissions.CanTransfer {
		t.Fatalf("permissions = %+v, want view+trade granted and transfer denied", permissions)
	}
}

func TestListAccountsPaginates(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/api/v3/brokerage/accounts" {
			t.Fatalf("path = %s, want /api/v3/brokerage/accounts", r.URL.Path)
		}
		if requests == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": []map[string]any{{
					"uuid":     "btc-account",
					"currency": "BTC",
					"active":   true,
					"available_balance": map[string]string{
						"value":    "0.5",
						"currency": "BTC",
					},
					"hold": map[string]string{
						"value":    "0",
						"currency": "BTC",
					},
				}},
				"has_next": true,
				"cursor":   "next-page",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accounts": []map[string]any{{
				"uuid":     "eur-account",
				"currency": "EUR",
				"active":   true,
				"available_balance": map[string]string{
					"value":    "100",
					"currency": "EUR",
				},
				"hold": map[string]string{
					"value":    "0",
					"currency": "EUR",
				},
			}},
			"has_next": false,
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	accounts, err := client.ListAccounts(context.Background())
	if err != nil {
		t.Fatalf("ListAccounts: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts = %d, want 2", len(accounts))
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
}

func TestBTCDepositAddressesUsesExistingAddress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/brokerage/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": []map[string]any{{
					"uuid":     "btc-account",
					"currency": "BTC",
					"active":   true,
				}},
				"has_next": false,
			})
		case r.URL.Path == "/v2/accounts/btc-account/addresses" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{
					"id":      "addr-1",
					"address": "bc1qexample",
					"network": "bitcoin",
				}},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	addresses, err := client.BTCDepositAddresses(context.Background())
	if err != nil {
		t.Fatalf("BTCDepositAddresses: %v", err)
	}
	if len(addresses) != 1 || addresses[0].Address != "bc1qexample" {
		t.Fatalf("addresses = %#v, want bc1qexample", addresses)
	}
}

func TestBTCDepositAddressesUsesPrimaryCurrencyShortcut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/brokerage/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": []map[string]any{{
					"uuid":     "eur-account",
					"currency": "EUR",
					"active":   true,
				}},
				"has_next": false,
			})
		case r.URL.Path == "/v2/accounts" && r.URL.RawQuery == "limit=100":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "pagination": map[string]any{}})
		case r.URL.Path == "/v2/accounts/BTC":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"id": "btc-primary",
					"currency": map[string]string{
						"code": "BTC",
					},
				},
			})
		case r.URL.Path == "/v2/accounts/btc-primary/addresses" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{
					"id":      "addr-1",
					"address": "bc1qprimary",
					"network": "bitcoin",
				}},
			})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	addresses, err := client.BTCDepositAddresses(context.Background())
	if err != nil {
		t.Fatalf("BTCDepositAddresses: %v", err)
	}
	if len(addresses) != 1 || addresses[0].Address != "bc1qprimary" {
		t.Fatalf("addresses = %#v, want bc1qprimary", addresses)
	}
}

func TestMarketBuyPostsOrder(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/brokerage/orders" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"success_response": map[string]string{
				"order_id":   "order-123",
				"product_id": "BTC-EUR",
				"side":       "BUY",
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	res, err := client.MarketBuy(context.Background(), "BTC-EUR", 0.01)
	if err != nil {
		t.Fatalf("MarketBuy: %v", err)
	}
	if res.SuccessResponse.OrderID != "order-123" {
		t.Fatalf("order id = %q, want order-123", res.SuccessResponse.OrderID)
	}
	if gotBody["product_id"] != "BTC-EUR" || gotBody["side"] != "BUY" {
		t.Fatalf("body = %#v, want BTC-EUR BUY", gotBody)
	}
	cfg, _ := gotBody["order_configuration"].(map[string]any)
	ioc, _ := cfg["market_market_ioc"].(map[string]any)
	if ioc["base_size"] != "0.01" {
		t.Fatalf("base_size = %v, want 0.01", ioc["base_size"])
	}
}

func TestMarketBuyReturnsErrorWhenRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"error_response": map[string]string{
				"error":   "INSUFFICIENT_FUND",
				"message": "Insufficient balance",
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	if _, err := client.MarketBuy(context.Background(), "BTC-EUR", 0.01); err == nil {
		t.Fatalf("expected rejection error")
	}
}

func TestBuildJWTIncludesThreeParts(t *testing.T) {
	client := NewClient("", "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	token, err := client.buildJWT(http.MethodGet, "/api/v3/brokerage/key_permissions")
	if err != nil {
		t.Fatalf("buildJWT: %v", err)
	}
	if parts := strings.Split(token, "."); len(parts) != 3 {
		t.Fatalf("jwt parts = %d, want 3", len(parts))
	}
}

func TestSendMoneyUsesStableUUIDAndSelfHostedTravelRule(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/brokerage/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": []any{map[string]any{"uuid": "btc-account", "currency": "BTC", "active": true}},
				"has_next": false,
			})
		case r.URL.Path == "/v2/accounts/btc-account/transactions" && r.Method == http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "tx-123", "status": "pending", "type": "send"}})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
		}
	}))
	defer srv.Close()

	idem := StableIdempotencyKey("tradeflow-42")
	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	tx, err := client.SendMoney(context.Background(), SendMoneyRequest{
		To: "bc1qmanaged", AmountBTC: "0.01000000", IdempotencyKey: idem,
		BeneficiaryName: "Operator", BeneficiaryCountry: "de",
	})
	if err != nil {
		t.Fatalf("SendMoney: %v", err)
	}
	if tx.ID != "tx-123" || tx.Idem != idem {
		t.Fatalf("transaction = %#v", tx)
	}
	if payload["network"] != "bitcoin" || payload["idem"] != idem || payload["to"] != "bc1qmanaged" {
		t.Fatalf("payload = %#v", payload)
	}
	travel, _ := payload["travel_rule_data"].(map[string]any)
	if travel["beneficiary_wallet_type"] != "WALLET_TYPE_SELF_HOSTED" || travel["is_self"] != "IS_SELF_TRUE" || travel["beneficiary_country"] != "DE" {
		t.Fatalf("travel_rule_data = %#v", travel)
	}
	if StableIdempotencyKey("tradeflow-42") != idem || StableIdempotencyKey("tradeflow-43") == idem {
		t.Fatal("StableIdempotencyKey is not deterministic and unique")
	}
}

func TestCoinbaseSpotProductRulesIOCBuyAndClientIDQuery(t *testing.T) {
	var gotOrderBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/brokerage/products/BTC-EUR":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"product_id":       "BTC-EUR",
				"status":           "online",
				"trading_disabled": false,
				"cancel_only":      false,
				"base_increment":   "0.00000001",
				"quote_increment":  "0.01",
				"base_min_size":    "0.00001",
				"base_max_size":    "100",
				"quote_min_size":   "1.00",
				"price":            "65000.00",
			})
		case "/api/v3/brokerage/best_bid_ask":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pricebooks": []map[string]any{{
					"product_id": "BTC-EUR",
					"asks":       []map[string]string{{"price": "65010.25", "size": "1.0"}},
				}},
			})
		case "/api/v3/brokerage/orders":
			_ = json.NewDecoder(r.Body).Decode(&gotOrderBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"success_response": map[string]string{
					"order_id":   "cb-ioc-1",
					"product_id": "BTC-EUR",
					"side":       "BUY",
				},
			})
		case "/api/v3/brokerage/orders/historical/batch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orders": []map[string]any{{
					"order_id":             "cb-ioc-1",
					"client_order_id":      "tf-12-s1",
					"status":               "FILLED",
					"filled_size":          "0.001",
					"average_filled_price": "65010.25",
					"total_fees":           "0.39",
				}},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "organizations/org/apiKeys/key", testECPrivateKeyPEM(t))
	f, err := client.GetProduct(context.Background(), "BTC-EUR")
	if err != nil || f.QuoteIncrement != 0.01 {
		t.Fatalf("GetProduct = %+v, err=%v", f, err)
	}
	ask, err := client.BestAsk(context.Background(), "BTC-EUR")
	if err != nil || ask != 65010.25 {
		t.Fatalf("BestAsk = %v, err=%v", ask, err)
	}
	limitPrice, err := NormalizeLimitPrice(65985.409, f)
	if err != nil || limitPrice != 65985.40 {
		t.Fatalf("NormalizeLimitPrice = %v, err=%v; want 65985.40", limitPrice, err)
	}
	if _, err := client.BuyWithOptions(context.Background(), "BTC-EUR", 0.001, limitPrice, "tf-12-s1"); err != nil {
		t.Fatalf("BuyWithOptions: %v", err)
	}
	if gotOrderBody["client_order_id"] != "tf-12-s1" {
		t.Fatalf("client_order_id = %v, want tf-12-s1", gotOrderBody["client_order_id"])
	}
	cfg, _ := gotOrderBody["order_configuration"].(map[string]any)
	ioc, _ := cfg["limit_limit_ioc"].(map[string]any)
	if ioc["limit_price"] != "65985.4" || ioc["base_size"] != "0.001" {
		t.Fatalf("limit_limit_ioc = %#v", ioc)
	}
	found, err := client.QueryOrderByClientID(context.Background(), "BTC-EUR", "tf-12-s1")
	if err != nil || found.OrderID != "cb-ioc-1" {
		t.Fatalf("QueryOrderByClientID = %+v err=%v", found, err)
	}
	if _, err := client.QueryOrderByClientID(context.Background(), "BTC-EUR", "missing-id"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected ErrSpotOrderNotFound, got %v", err)
	}
}

func testECPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw}))
}
