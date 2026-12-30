package binance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/exchangeconnectors/cex"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestApplyAccountUpdateLong(t *testing.T) {
	data := map[string]any{
		"e": "ACCOUNT_UPDATE",
		"a": map[string]any{
			"P": []any{
				map[string]any{"s": "BTCUSDT", "pa": "0.500", "ep": "50000.0", "up": "12.5", "iw": "100.0"},
				map[string]any{"s": "ETHUSDT", "pa": "2.0"},
			},
		},
	}
	var snap snapshot
	if !applyAccountUpdate(data, &snap) {
		t.Fatal("expected BTCUSDT position to be applied")
	}
	if snap.side != "long" || snap.sizeBTC != 0.5 {
		t.Errorf("side/size: got %q/%v", snap.side, snap.sizeBTC)
	}
	if snap.entryPrice != 50000 || snap.unrealized != 12.5 || snap.margin != 100 {
		t.Errorf("entry/pnl/margin: got %v/%v/%v", snap.entryPrice, snap.unrealized, snap.margin)
	}
}

func TestApplyAccountUpdateShort(t *testing.T) {
	data := map[string]any{
		"a": map[string]any{
			"P": []any{map[string]any{"s": "BTCUSDT", "pa": "-0.25"}},
		},
	}
	var snap snapshot
	applyAccountUpdate(data, &snap)
	if snap.side != "short" || snap.sizeBTC != 0.25 {
		t.Errorf("expected short/0.25, got %q/%v", snap.side, snap.sizeBTC)
	}
}

func TestApplyAccountUpdateNoMatch(t *testing.T) {
	data := map[string]any{"a": map[string]any{"P": []any{map[string]any{"s": "ETHUSDT", "pa": "1.0"}}}}
	var snap snapshot
	if applyAccountUpdate(data, &snap) {
		t.Error("expected no BTCUSDT position")
	}
}

func TestApplyMarkPriceAndSnapshot(t *testing.T) {
	var snap snapshot
	applyAccountUpdate(map[string]any{"a": map[string]any{"P": []any{
		map[string]any{"s": "BTCUSDT", "pa": "0.5", "ep": "50000", "up": "5", "iw": "80"},
	}}}, &snap)
	applyMarkPrice(map[string]any{"s": "BTCUSDT", "p": "51000.0", "r": "0.0001"}, &snap)

	update := updateFromSnapshot(snap)
	if update.Venue != "binance_futures" || update.Instrument != "BTCUSDT" {
		t.Errorf("venue/instrument: got %s/%s", update.Venue, update.Instrument)
	}
	if update.MarkPrice != 51000 || update.FundingRate != 0.0001 {
		t.Errorf("mark/funding: got %v/%v", update.MarkPrice, update.FundingRate)
	}
	if update.Side != "long" || update.SizeBTC != 0.5 || update.EntryPrice != 50000 {
		t.Errorf("side/size/entry: got %q/%v/%v", update.Side, update.SizeBTC, update.EntryPrice)
	}
	if update.Currency != "USDT" || !update.Connected {
		t.Errorf("currency/connected: got %q/%v", update.Currency, update.Connected)
	}
}

func TestUpdateFromSnapshotDefaultsFlat(t *testing.T) {
	update := updateFromSnapshot(snapshot{})
	if update.Side != "flat" {
		t.Errorf("expected flat, got %q", update.Side)
	}
}

func TestBinanceUserStreamError(t *testing.T) {
	if err := binanceUserStreamError(map[string]any{"e": "ACCOUNT_UPDATE"}); err != nil {
		t.Fatalf("ordinary account update returned error: %v", err)
	}
	if err := binanceUserStreamError(map[string]any{"e": "listenKeyExpired"}); err == nil {
		t.Fatal("expected listen-key expiration error")
	}
}

func TestApplyAccountUpdateMultiRowMalformedAndOpposing(t *testing.T) {
	// Zero LONG row + non-zero SHORT row must report short, not flat.
	var snap snapshot
	if !applyAccountUpdate(map[string]any{"a": map[string]any{"P": []any{
		map[string]any{"s": "BTCUSDT", "pa": "0"},
		map[string]any{"s": "BTCUSDT", "pa": "-0.002", "ep": "65000"},
	}}}, &snap) {
		t.Fatal("expected multi-row update to apply")
	}
	if snap.side != "short" || snap.sizeBTC != 0.002 {
		t.Fatalf("got %s/%v, want short/0.002", snap.side, snap.sizeBTC)
	}

	// Malformed positionAmt must be rejected, never silently flattened.
	if applyAccountUpdate(map[string]any{"a": map[string]any{"P": []any{
		map[string]any{"s": "BTCUSDT", "pa": "not-a-number"},
	}}}, &snap) {
		t.Fatal("malformed positionAmt should be rejected")
	}

	// Opposing Hedge-Mode rows must be rejected, never netted to flat.
	if applyAccountUpdate(map[string]any{"a": map[string]any{"P": []any{
		map[string]any{"s": "BTCUSDT", "pa": "0.001"},
		map[string]any{"s": "BTCUSDT", "pa": "-0.001"},
	}}}, &snap) {
		t.Fatal("opposing Hedge-Mode rows should be rejected")
	}
}

func TestStreamSessionSplitsPrivateAndMarketFeeds(t *testing.T) {
	const secretKey = "lk-secret-token"
	sendPrivate := make(chan map[string]any, 4)
	sendMarket := make(chan map[string]any, 4)
	privateHit := make(chan struct{}, 1)
	marketHit := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fapi/v1/listenKey":
			if r.Method != http.MethodPost {
				t.Errorf("unexpected listenKey method %s", r.Method)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"listenKey": secretKey})
		case "/fapi/v3/positionRisk":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"symbol":           "BTCUSDT",
				"positionAmt":      "-0.2",
				"entryPrice":       "60000",
				"markPrice":        "60000",
				"unRealizedProfit": "0",
				"isolatedWallet":   "1200",
			}})
		case "/private/ws":
			if r.URL.Query().Get("listenKey") != secretKey || r.URL.Query().Get("events") != "ACCOUNT_UPDATE" {
				t.Errorf("unexpected private query: %s", r.URL.RawQuery)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			select {
			case privateHit <- struct{}{}:
			default:
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-sendPrivate:
					if err := wsjson.Write(r.Context(), conn, msg); err != nil {
						return
					}
				}
			}
		case "/market/ws/btcusdt@markPrice@1s":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			select {
			case marketHit <- struct{}{}:
			default:
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-sendMarket:
					if err := wsjson.Write(r.Context(), conn, msg); err != nil {
						return
					}
				}
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewFuturesClientWithBaseURL(srv.URL, "api-key", "api-secret")
	client.options.WebsocketStreamsURL = "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out := make(chan cex.HedgePositionUpdate, 8)
	done := make(chan error, 1)
	go func() { done <- client.streamSession(ctx, out) }()

	// 1. Initial REST position snapshot emitted after both WS endpoints connect.
	initUpdate := <-out
	if initUpdate.Side != "short" || initUpdate.SizeBTC != 0.2 || initUpdate.EntryPrice != 60000 || initUpdate.Margin != 1200 {
		t.Fatalf("initial update = %+v", initUpdate)
	}
	<-privateHit
	<-marketHit

	// 2. Mark price update on /market/ws recalculates unrealized PnL for the short.
	sendMarket <- map[string]any{"e": "markPriceUpdate", "s": "BTCUSDT", "p": "59000", "r": "0.0002"}
	priceUpdate := <-out
	if priceUpdate.MarkPrice != 59000 || priceUpdate.FundingRate != 0.0002 || priceUpdate.UnrealizedPnL != 200 {
		t.Fatalf("mark update = %+v", priceUpdate)
	}

	// 3. Position update on /private/ws updates size/margin.
	sendPrivate <- map[string]any{
		"e": "ACCOUNT_UPDATE",
		"a": map[string]any{"P": []any{
			map[string]any{"s": "BTCUSDT", "pa": "-0.3", "ep": "59500", "up": "150", "iw": "1800"},
		}},
	}
	posUpdate := <-out
	if posUpdate.Side != "short" || posUpdate.SizeBTC != 0.3 || posUpdate.EntryPrice != 59500 || posUpdate.Margin != 1800 {
		t.Fatalf("position update = %+v", posUpdate)
	}

	// 4. listenKeyExpired ends the session without leaking the listenKey.
	sendPrivate <- map[string]any{"e": "listenKeyExpired"}
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "expired") || strings.Contains(err.Error(), secretKey) {
		t.Fatalf("session error = %v", err)
	}
}
