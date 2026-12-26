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

func TestPrivateRequestsUseIncreasingNonces(t *testing.T) {
	nonces := make([]string, 0, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, part := range strings.Split(string(body), "&") {
			if strings.HasPrefix(part, "nonce=") {
				nonces = append(nonces, strings.TrimPrefix(part, "nonce="))
			}
		}
		switch r.URL.Path {
		case "/0/private/DepositMethods":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  []string{},
				"result": []map[string]any{{"method": "Bitcoin", "limit": false, "gen-address": true}},
			})
		case "/0/private/DepositAddresses":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": []string{},
				"result": []map[string]string{{
					"address": "bc1qexample",
				}},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	if _, err := client.GetDepositMethods(context.Background(), "XBT"); err != nil {
		t.Fatalf("GetDepositMethods: %v", err)
	}
	if _, err := client.GetDepositAddresses(context.Background(), "XBT", "Bitcoin", false); err != nil {
		t.Fatalf("GetDepositAddresses: %v", err)
	}
	if len(nonces) != 2 {
		t.Fatalf("nonces = %v, want 2 entries", nonces)
	}
	if nonces[0] >= nonces[1] {
		t.Fatalf("nonces not increasing: %v", nonces)
	}
}

func TestPrivateRequestRetriesInvalidNonce(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  []string{"EAPI:Invalid nonce"},
				"result": map[string]string{},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  []string{},
			"result": map[string]string{"XXBT": "0.1"},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key-retry", base64.StdEncoding.EncodeToString([]byte("secret")))
	balance, err := client.Balance(context.Background())
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if balance["XXBT"] != "0.1" {
		t.Fatalf("XXBT balance = %q, want 0.1", balance["XXBT"])
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestMarketBuySubmitsOrder(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/0/private/AddOrder" {
			t.Fatalf("path = %s, want /0/private/AddOrder", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": []string{},
			"result": map[string]any{
				"descr": map[string]string{"order": "buy 0.01000000 XBTEUR @ market"},
				"txid":  []string{"OABCDE-12345-FGHIJK"},
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	res, err := client.MarketBuy(context.Background(), "XBTEUR", 0.01)
	if err != nil {
		t.Fatalf("MarketBuy: %v", err)
	}
	if len(res.TxID) != 1 || res.TxID[0] != "OABCDE-12345-FGHIJK" {
		t.Fatalf("txid = %v, want one entry", res.TxID)
	}
	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(gotBody), &bodyMap); err != nil {
		t.Fatalf("decode SDK JSON body %q: %v", gotBody, err)
	}
	for k, want := range map[string]any{"pair": "XBTEUR", "type": "buy", "ordertype": "market", "volume": "0.01", "oflags": "fciq"} {
		if bodyMap[k] != want {
			t.Fatalf("body[%q] = %#v, want %#v (body=%s)", k, bodyMap[k], want, gotBody)
		}
	}
}

func TestMarketBuyReturnsAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  []string{"EOrder:Insufficient funds"},
			"result": map[string]any{},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	if _, err := client.MarketBuy(context.Background(), "XBTEUR", 0.01); err == nil {
		t.Fatalf("expected error for insufficient funds")
	}
}

func TestGetWithdrawMethodsParsesObjectFee(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/0/private/WithdrawMethods" {
			t.Fatalf("path = %s, want /0/private/WithdrawMethods", r.URL.Path)
		}
		// Kraken returns `fee` as a nested object for some assets/methods.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": []string{},
			"result": []map[string]any{{
				"method": "Bitcoin",
				"limit":  false,
				"fee":    map[string]any{"fee": "0.00001", "currency": "XBT"},
			}},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	methods, err := client.GetWithdrawMethods(context.Background(), "XBT")
	if err != nil {
		t.Fatalf("GetWithdrawMethods: %v", err)
	}
	if len(methods) != 1 || methods[0].Method != "Bitcoin" {
		t.Fatalf("methods = %#v, want one Bitcoin method", methods)
	}
}

func TestValidateOrderPermissionSendsValidateFlag(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/0/private/AddOrder" {
			t.Fatalf("path = %s, want /0/private/AddOrder", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  []string{},
			"result": map[string]any{"descr": map[string]string{"order": "buy 0.0001 XBTEUR @ market"}},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	if err := client.ValidateOrderPermission(context.Background(), "XBTEUR"); err != nil {
		t.Fatalf("ValidateOrderPermission: %v", err)
	}
	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(gotBody), &bodyMap); err != nil {
		t.Fatalf("decode SDK JSON body %q: %v", gotBody, err)
	}
	for k, want := range map[string]any{"validate": true, "type": "buy", "ordertype": "market", "pair": "XBTEUR"} {
		if bodyMap[k] != want {
			t.Fatalf("body[%q] = %#v, want %#v (body=%s)", k, bodyMap[k], want, gotBody)
		}
	}
}

func TestValidateOrderPermissionReturnsPermissionError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":  []string{"EGeneral:Permission denied"},
			"result": map[string]any{},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	err := client.ValidateOrderPermission(context.Background(), "XBTEUR")
	if err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("err = %v, want Permission denied", err)
	}
}

func TestBalanceSignsRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/0/private/Balance" {
			t.Fatalf("path = %s, want /0/private/Balance", r.URL.Path)
		}
		if r.Header.Get("API-Key") != "api-key" || r.Header.Get("API-Sign") == "" {
			t.Fatalf("missing Kraken auth headers")
		}
		body, _ := io.ReadAll(r.Body)
		var bodyMap map[string]any
		if err := json.Unmarshal(body, &bodyMap); err != nil || bodyMap["nonce"] == nil {
			t.Fatalf("missing nonce in SDK JSON body: %s", string(body))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": []string{}, "result": map[string]string{"XXBT": "0.1"}})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", base64.StdEncoding.EncodeToString([]byte("secret")))
	balance, err := client.Balance(context.Background())
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if balance["XXBT"] != "0.1" {
		t.Fatalf("XXBT balance = %q, want 0.1", balance["XXBT"])
	}
}

func TestKrakenSpotPairRulesIOCBuyAndClientIDQuery(t *testing.T) {
	var gotAddOrder string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/0/public/AssetPairs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": []string{},
				"result": map[string]any{
					"XXBTZEUR": map[string]any{
						"status": "online", "lot_decimals": 8, "pair_decimals": 1,
						"ordermin": "0.0001", "costmin": "0.5",
					},
				},
			})
		case "/0/public/Ticker":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": []string{},
				"result": map[string]any{
					"XXBTZEUR": map[string]any{"a": []string{"65010.5", "1", "1.000"}},
				},
			})
		case "/0/private/AddOrder":
			body, _ := io.ReadAll(r.Body)
			gotAddOrder = string(body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  []string{},
				"result": map[string]any{"txid": []string{"OKRAKEN-IOC-1"}},
			})
		case "/0/private/OpenOrders":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  []string{},
				"result": map[string]any{"open": map[string]any{}},
			})
		case "/0/private/ClosedOrders":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "missing-id") {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": []string{}, "result": map[string]any{"closed": map[string]any{}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": []string{},
				"result": map[string]any{
					"closed": map[string]any{
						"OKRAKEN-IOC-1": map[string]any{
							"status": "closed", "vol": "0.001", "vol_exec": "0.001",
							"cost": "65.01", "fee": "0.16", "price": "65010.0",
							"cl_ord_id": "tf-9-s1", "oflags": "fciq",
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "k", base64.StdEncoding.EncodeToString([]byte("secret")))
	f, err := client.GetAssetPair(context.Background(), "XBTEUR")
	if err != nil || f.PairDecimals != 1 || f.OrderMin != 0.0001 {
		t.Fatalf("GetAssetPair = %+v, err=%v", f, err)
	}
	ask, err := client.TickerAsk(context.Background(), "XBTEUR")
	if err != nil || ask != 65010.5 {
		t.Fatalf("TickerAsk = %v, err=%v", ask, err)
	}
	limitPrice, err := NormalizeLimitPrice(65985.67, f)
	if err != nil || limitPrice != 65985.6 {
		t.Fatalf("NormalizeLimitPrice = %v, err=%v; want 65985.6", limitPrice, err)
	}
	if _, err := client.BuyWithOptions(context.Background(), "XBTEUR", 0.001, limitPrice, f.PairDecimals, "tf-9-s1"); err != nil {
		t.Fatalf("BuyWithOptions: %v", err)
	}
	var orderMap map[string]any
	if err := json.Unmarshal([]byte(gotAddOrder), &orderMap); err != nil {
		t.Fatalf("decode SDK AddOrder JSON %q: %v", gotAddOrder, err)
	}
	for k, want := range map[string]any{"ordertype": "limit", "timeinforce": "IOC", "price": "65985.6", "oflags": "fciq", "cl_ord_id": "tf-9-s1"} {
		if orderMap[k] != want {
			t.Fatalf("AddOrder[%q] = %#v, want %#v (body=%s)", k, orderMap[k], want, gotAddOrder)
		}
	}
	txID, info, err := client.QueryOrderByClientID(context.Background(), "tf-9-s1")
	if err != nil || txID != "OKRAKEN-IOC-1" || info.VolExec != "0.001" {
		t.Fatalf("QueryOrderByClientID = %q %+v err=%v", txID, info, err)
	}
	if _, _, err := client.QueryOrderByClientID(context.Background(), "missing-id"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected ErrSpotOrderNotFound for missing-id, got %v", err)
	}
}
