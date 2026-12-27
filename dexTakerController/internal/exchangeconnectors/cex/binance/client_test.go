package binance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"commons/cexclient"
)

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func TestAccountInfoSignsRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/account" {
			t.Fatalf("path = %s, want /api/v3/account", r.URL.Path)
		}
		if r.Header.Get("X-MBX-APIKEY") != "api-key" {
			t.Fatalf("missing API key header")
		}
		if r.URL.Query().Get("timestamp") == "" || r.URL.Query().Get("signature") == "" {
			t.Fatalf("missing signed query params: %s", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, map[string]any{"canTrade": true, "canWithdraw": true, "canDeposit": true})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", "secret")
	info, err := client.AccountInfo(context.Background())
	if err != nil {
		t.Fatalf("AccountInfo: %v", err)
	}
	if !info.CanTrade {
		t.Fatal("CanTrade = false, want true")
	}
}

func TestAccountInfoDoesNotRetryTimestampError(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/account" {
			t.Fatalf("path = %s, want /api/v3/account", r.URL.Path)
		}
		attempts++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":-1021,"msg":"Timestamp for this request was 1000ms ahead of the server's time."}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", "secret")
	_, err := client.AccountInfo(context.Background())
	if err == nil {
		t.Fatal("expected timestamp error")
	}
	got, ok := cexclient.AsError(err)
	if !ok {
		t.Fatalf("AsError failed: %v", err)
	}
	if got.Code != "-1021" || got.HTTPStatus != 400 {
		t.Fatalf("got %#v", got)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (no auto-retry)", attempts)
	}
}

func TestMarketBuyPostsOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/order" {
			t.Fatalf("path = %s, want /api/v3/order", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		if r.Header.Get("X-MBX-APIKEY") != "api-key" {
			t.Fatalf("missing API key header")
		}
		q := r.URL.Query()
		if q.Get("symbol") != "BTCEUR" || q.Get("side") != "BUY" || q.Get("type") != "MARKET" {
			t.Fatalf("unexpected order params: %s", r.URL.RawQuery)
		}
		qty, err := strconv.ParseFloat(q.Get("quantity"), 64)
		if err != nil || qty < 0.0099 || qty > 0.0101 {
			t.Fatalf("quantity = %q", q.Get("quantity"))
		}
		if q.Get("signature") == "" || q.Get("timestamp") == "" {
			t.Fatalf("missing signature/timestamp: %s", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"symbol": "BTCEUR", "orderId": 12345, "clientOrderId": "generated", "side": "BUY", "origQty": "0.01", "fills": []map[string]any{{"price": "60000", "qty": "0.01", "commission": "0", "commissionAsset": "EUR", "tradeId": 22}}, "status": "FILLED",
			"executedQty": "0.01000000", "cummulativeQuoteQty": "600.00",
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", "secret")
	order, err := client.MarketBuy(context.Background(), "BTCEUR", 0.01)
	if err != nil {
		t.Fatalf("MarketBuy: %v", err)
	}
	if order.OrderID != 12345 || order.Status != "FILLED" {
		t.Fatalf("order = %+v, want id 12345 FILLED", order)
	}
}

func TestKeyRestrictionsSignsRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sapi/v1/account/apiRestrictions" {
			t.Fatalf("path = %s, want /sapi/v1/account/apiRestrictions", r.URL.Path)
		}
		if r.Header.Get("X-MBX-APIKEY") != "api-key" {
			t.Fatalf("missing API key header")
		}
		if r.URL.Query().Get("timestamp") == "" || r.URL.Query().Get("signature") == "" {
			t.Fatalf("missing signed query params: %s", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ipRestrict":                 false,
			"enableReading":              true,
			"enableSpotAndMarginTrading": true,
			"enableWithdrawals":          false,
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", "secret")
	restrictions, err := client.KeyRestrictions(context.Background())
	if err != nil {
		t.Fatalf("KeyRestrictions: %v", err)
	}
	if !restrictions.EnableReading || !restrictions.EnableSpotAndMarginTrading || restrictions.EnableWithdrawals {
		t.Fatalf("restrictions = %+v, want read+trade granted and withdraw denied", restrictions)
	}
}

func TestKeyRestrictionsParsesFutures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"enableReading":              true,
			"enableSpotAndMarginTrading": true,
			"enableWithdrawals":          false,
			"enableFutures":              true,
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "api-key", "secret")
	restrictions, err := client.KeyRestrictions(context.Background())
	if err != nil {
		t.Fatalf("KeyRestrictions: %v", err)
	}
	if !restrictions.EnableFutures {
		t.Fatalf("EnableFutures = false, want true (restrictions = %+v)", restrictions)
	}
}

func TestMarketBuyWithClientIDAndQueryOrder(t *testing.T) {
	var gotClientID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/order":
			if r.Method == http.MethodPost {
				gotClientID = r.URL.Query().Get("newClientOrderId")
				writeJSON(w, http.StatusOK, map[string]any{
					"symbol": "BTCEUR", "orderId": 4242, "clientOrderId": gotClientID, "fills": []map[string]any{{"price": "60000", "qty": "0.001", "commission": "0", "commissionAsset": "EUR", "tradeId": 23}},
					"side": "BUY", "origQty": "0.001", "status": "FILLED", "executedQty": "0.00100000", "cummulativeQuoteQty": "60.00",
				})
				return
			}
			if r.URL.Query().Get("origClientOrderId") == "missing-id" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-2013,"msg":"Order does not exist."}`))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"symbol": "BTCEUR", "orderId": 4242, "clientOrderId": "tf-7-s1",
				"side": "BUY", "origQty": "0.001", "status": "FILLED", "executedQty": "0.00100000", "cummulativeQuoteQty": "60.00",
			})
		case "/api/v3/myTrades":
			writeJSON(w, http.StatusOK, []map[string]any{{
				"id": 99, "symbol": "BTCEUR", "isBuyer": true, "orderId": 4242, "price": "60000.00", "qty": "0.00100000",
				"commission": "0.00000100", "commissionAsset": "BTC",
			}})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "k", "s")
	placed, err := client.MarketBuyWithClientID(context.Background(), "BTCEUR", 0.001, "tf-7-s1")
	if err != nil {
		t.Fatalf("MarketBuyWithClientID: %v", err)
	}
	if gotClientID != "tf-7-s1" || placed.ClientOrderID != "tf-7-s1" {
		t.Fatalf("clientOrderId = %q / %q, want tf-7-s1", gotClientID, placed.ClientOrderID)
	}

	queried, err := client.QueryOrder(context.Background(), "BTCEUR", "", "tf-7-s1")
	if err != nil {
		t.Fatalf("QueryOrder: %v", err)
	}
	if len(queried.Fills) != 1 || queried.Fills[0].CommissionAsset != "BTC" || queried.Fills[0].Commission != "0.00000100" {
		t.Fatalf("expected enriched BTC fill commission, got %+v", queried.Fills)
	}

	if _, err := client.QueryOrder(context.Background(), "BTCEUR", "", "missing-id"); !errors.Is(err, ErrSpotOrderNotFound) {
		t.Fatalf("missing order err = %v, want ErrSpotOrderNotFound", err)
	}
}

func TestGetSymbolFilterNormalizeAndBookTickerAsk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/exchangeInfo":
			writeJSON(w, http.StatusOK, map[string]any{
				"symbols": []map[string]any{{
					"symbol": "BTCEUR", "status": "TRADING",
					"filters": []map[string]any{
						{"filterType": "LOT_SIZE", "minQty": "0.00001000", "maxQty": "100.00000000", "stepSize": "0.00001000"},
						{"filterType": "NOTIONAL", "minNotional": "5.00000000"},
					},
				}},
			})
		case "/api/v3/ticker/bookTicker":
			writeJSON(w, http.StatusOK, map[string]any{
				"symbol": "BTCEUR", "bidPrice": "64990.00", "askPrice": "65010.50",
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "k", "s")
	f, err := client.GetSymbolFilter(context.Background(), "BTCEUR")
	if err != nil {
		t.Fatalf("GetSymbolFilter: %v", err)
	}
	if f.StepSize != 0.00001 || f.MinNotional != 5 {
		t.Fatalf("unexpected filter: %+v", f)
	}
	qty, err := NormalizeOrderQty(0.00123456, f)
	if err != nil || qty != 0.00124 {
		t.Fatalf("NormalizeOrderQty = %.8f, err=%v; want 0.00124000", qty, err)
	}
	if _, err := NormalizeOrderQty(0.001, SymbolFilter{Symbol: "BTCEUR", Status: "BREAK"}); err == nil {
		t.Fatal("expected halted symbol to be rejected")
	}
	ask, err := client.BookTickerAsk(context.Background(), "BTCEUR")
	if err != nil || ask != 65010.50 {
		t.Fatalf("BookTickerAsk = %v, err=%v; want 65010.50", ask, err)
	}
}

func TestBinanceSpotLimitIOCAndQueryOrderFailsClosedOnMyTradesError(t *testing.T) {
	var gotType, gotTIF, gotPrice string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/exchangeInfo":
			writeJSON(w, http.StatusOK, map[string]any{
				"symbols": []map[string]any{{
					"symbol": "BTCEUR", "status": "TRADING",
					"filters": []map[string]any{
						{"filterType": "LOT_SIZE", "minQty": "0.00001000", "maxQty": "100.00000000", "stepSize": "0.00001000"},
						{"filterType": "PRICE_FILTER", "tickSize": "0.01"},
						{"filterType": "NOTIONAL", "minNotional": "5.00"},
					},
				}},
			})
		case "/api/v3/order":
			if r.Method == http.MethodPost {
				q := r.URL.Query()
				gotType, gotTIF, gotPrice = q.Get("type"), q.Get("timeInForce"), q.Get("price")
				writeJSON(w, http.StatusOK, map[string]any{
					"symbol": "BTCEUR", "orderId": 777, "clientOrderId": q.Get("newClientOrderId"), "fills": []map[string]any{{"price": "65000", "qty": "0.001", "commission": "0", "commissionAsset": "EUR", "tradeId": 24}},
					"side": "BUY", "origQty": "0.001", "status": "FILLED", "executedQty": "0.00100000", "cummulativeQuoteQty": "65.00",
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"symbol": "BTCEUR", "orderId": 777, "clientOrderId": "tf-1-s1",
				"side": "BUY", "origQty": "0.001", "status": "FILLED", "executedQty": "0.00100000", "cummulativeQuoteQty": "65.00",
			})
		case "/api/v3/myTrades":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":-1000,"msg":"internal error"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "k", "s")
	f, err := client.GetSymbolFilter(context.Background(), "BTCEUR")
	if err != nil || f.TickSize != 0.01 {
		t.Fatalf("GetSymbolFilter = %+v, err=%v; want TickSize=0.01", f, err)
	}
	limitPrice, err := NormalizeLimitPrice(65987.659, f)
	if err != nil || limitPrice != 65987.65 {
		t.Fatalf("NormalizeLimitPrice = %v, err=%v; want 65987.65", limitPrice, err)
	}
	if _, err := client.LimitIOCBuyWithClientID(context.Background(), "BTCEUR", 0.001, limitPrice, "tf-1-s1"); err != nil {
		t.Fatalf("LimitIOCBuyWithClientID: %v", err)
	}
	if gotType != "LIMIT" || gotTIF != "IOC" || gotPrice != "65987.65" {
		t.Fatalf("got type=%q tif=%q price=%q, want LIMIT/IOC/65987.65", gotType, gotTIF, gotPrice)
	}
	// QueryOrder must fail closed when MyTrades fails on a FILLED order so BTC
	// commissions are never silently dropped.
	if _, err := client.QueryOrder(context.Background(), "BTCEUR", "", "tf-1-s1"); err == nil {
		t.Fatal("expected QueryOrder to fail closed when MyTrades fails on a FILLED order")
	}
}

func TestSpotReceiptBoundToBuyAndEveryFill(t *testing.T) {
	for _, fault := range []string{"symbol", "side", "orderId", "clientOrderId", "origQty", "executedQty", "status", "fill order", "fill symbol", "seller", "duplicate", "fee", "missing fill", "short history"} {
		t.Run(fault, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fill := map[string]any{"id": 7, "tradeId": 7, "symbol": "BTCEUR", "orderId": 123, "isBuyer": true, "qty": "0.001", "price": "50000", "commission": "0.02", "commissionAsset": "EUR"}
				fills := []map[string]any{fill}
				buy := map[string]any{"symbol": "BTCEUR", "side": "BUY", "orderId": 123, "clientOrderId": "expected", "origQty": "0.001", "executedQty": "0.001", "status": "FILLED", "cummulativeQuoteQty": "50"}
				switch fault {
				case "status":
					buy[fault] = "CLOSED"
				case "symbol":
					buy[fault] = "BTCAUD"
				case "side":
					buy[fault] = "SELL"
				case "orderId":
					buy[fault] = 456
				case "clientOrderId":
					buy[fault] = "other"
				case "origQty", "executedQty":
					buy[fault] = "0.002"
				case "fill order":
					fill["orderId"] = 456
				case "fill symbol":
					fill["symbol"] = "BTCAUD"
				case "seller":
					fill["isBuyer"] = false
				case "duplicate":
					fill["qty"] = "0.0005"
					fills = append(fills, fill)
				case "fee":
					fill["commission"] = "NaN"
				case "missing fill":
					fills = nil
				case "short history":
					fill["qty"] = "0.0005"
				}
				if r.URL.Path == "/api/v3/myTrades" {
					writeJSON(w, http.StatusOK, fills)
					return
				}
				if r.Method == http.MethodPost {
					buy["fills"] = fills
				}
				writeJSON(w, http.StatusOK, buy)
			}))
			defer srv.Close()
			client := NewClient(srv.URL, "k", "s")
			if _, err := client.QueryOrder(t.Context(), "BTCEUR", "123", "expected"); err == nil {
				t.Fatal("accepted mismatched lookup")
			}
			switch fault {
			case "orderId", "fill order", "fill symbol", "seller": // Only available on lookup.
			default:
				if _, err := client.LimitIOCBuyWithClientID(t.Context(), "BTCEUR", .001, 50000, "expected"); err == nil {
					t.Fatal("accepted mismatched buy")
				}
			}
		})
	}
}
