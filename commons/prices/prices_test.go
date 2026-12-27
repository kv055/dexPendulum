package prices

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParsers(t *testing.T) {
	cases := []struct {
		name   string
		parse  func([]byte) (float64, bool)
		msg    string
		want   float64
		wantOK bool
	}{
		{
			// Real miniTicker payload. "E" (event time, a number) used to be
			// decoded case-insensitively into the string "e" field, which
			// failed every message and left the Binance feed silent.
			name:   "binance miniTicker",
			parse:  parseBinance,
			msg:    `{"e":"24hrMiniTicker","E":1797339937705,"s":"BTCEUR","c":"42753.93000000","o":"43477.98000000","h":"43987.10000000","l":"40687.21000000","v":"123.60399000","q":"5226634.04504100"}`,
			want:   42753.93,
			wantOK: true,
		},
		{
			name:  "binance other event",
			parse: parseBinance,
			msg:   `{"result":null,"id":1}`,
		},
		{
			name:   "kraken ticker",
			parse:  parseKraken,
			msg:    `{"channel":"ticker","type":"update","data":[{"symbol":"BTC/EUR","bid":42790.4,"bid_qty":0.1,"ask":42790.5,"ask_qty":0.2,"last":42790.5,"volume":812.3,"vwap":42900.1,"low":40700.0,"high":43990.0,"change":-700.0,"change_pct":-1.6}]}`,
			want:   42790.5,
			wantOK: true,
		},
		{
			name:  "kraken heartbeat",
			parse: parseKraken,
			msg:   `{"channel":"heartbeat"}`,
		},
		{
			name:   "bitstamp trade",
			parse:  parseBitstamp,
			msg:    `{"data":{"id":412345678,"timestamp":"1797339937","amount":0.0123,"amount_str":"0.01230000","price":42796.24,"price_str":"42796.24","type":0,"microtimestamp":"1797339937123456","buy_order_id":1,"sell_order_id":2},"channel":"live_trades_btceur","event":"trade"}`,
			want:   42796.24,
			wantOK: true,
		},
		{
			name:  "bitstamp subscription ack",
			parse: parseBitstamp,
			msg:   `{"event":"bts:subscription_succeeded","channel":"live_trades_btceur","data":{}}`,
		},
		{
			name:   "coinbase ticker",
			parse:  parseCoinbase,
			msg:    `{"channel":"ticker","client_id":"","timestamp":"2026-12-15T13:05:33.1Z","sequence_num":7,"events":[{"type":"update","tickers":[{"type":"ticker","product_id":"BTC-EUR","price":"42805.76","volume_24_h":"512.1"}]}]}`,
			want:   42805.76,
			wantOK: true,
		},
		{
			name:  "coinbase subscriptions",
			parse: parseCoinbase,
			msg:   `{"channel":"subscriptions","events":[{"subscriptions":{"ticker":["BTC-EUR"]}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.parse([]byte(tc.msg))
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("got (%v, %v), want (%v, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// wsServer starts a websocket server that hands each connection to handle and
// returns its ws:// URL.
func wsServer(t *testing.T, handle func(context.Context, *websocket.Conn)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		handle(r.Context(), c)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func testManager(readTimeout, pingInterval time.Duration) *Manager {
	m := NewManager([]string{"binance"})
	m.readTimeout = readTimeout
	m.pingInterval = pingInterval
	return m
}

func TestConsumeDropsSilentConnection(t *testing.T) {
	// The server never reads, so it never answers pings, and never writes:
	// the same symptom as a socket that died without a FIN/RST.
	stop := make(chan struct{})
	url := wsServer(t, func(context.Context, *websocket.Conn) { <-stop })
	t.Cleanup(func() { close(stop) })

	m := testManager(200*time.Millisecond, 50*time.Millisecond)
	start := time.Now()
	err := m.consume(context.Background(), "binance", feedSpec{url: url, parse: parseBinance})
	if err == nil || !strings.Contains(err.Error(), "no frames") {
		t.Fatalf("consume error = %v, want read-timeout error", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("silent connection detected after %s, want about 200ms", elapsed)
	}
}

func TestConsumeKeepsQuietConnectionThatAnswersPings(t *testing.T) {
	// The server sends no data but keeps reading, so coder/websocket answers
	// our pings, like Bitstamp's trade channel overnight.
	url := wsServer(t, func(ctx context.Context, c *websocket.Conn) {
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	m := testManager(300*time.Millisecond, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- m.consume(ctx, "binance", feedSpec{url: url, parse: parseBinance}) }()

	select {
	case err := <-result:
		t.Fatalf("consume returned %v on a quiet connection that answers pings", err)
	case <-time.After(time.Second):
	}

	// Cancelling must unblock the pending read and return cleanly.
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("consume after cancel = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consume did not return after ctx cancel")
	}
}

func TestConsumeSubscribesAndSetsPrice(t *testing.T) {
	subscribed := make(chan string, 1)
	url := wsServer(t, func(ctx context.Context, c *websocket.Conn) {
		_, sub, err := c.Read(ctx)
		if err != nil {
			return
		}
		subscribed <- string(sub)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"result":null,"id":1}`))
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"e":"24hrMiniTicker","E":1797339937705,"s":"BTCEUR","c":"42753.93000000"}`))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	m := testManager(time.Second, 100*time.Millisecond)
	updated := make(chan string, 1)
	m.SetUpdateCallback(func(cex string) { updated <- cex })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = m.consume(ctx, "binance", feedSpec{url: url, subscribe: `{"sub":1}`, parse: parseBinance})
	}()

	select {
	case sub := <-subscribed:
		if sub != `{"sub":1}` {
			t.Fatalf("server got subscribe %q", sub)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscribe message not sent")
	}
	select {
	case cex := <-updated:
		if cex != "binance" {
			t.Fatalf("update callback for %q, want binance", cex)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no price update")
	}
	if got := m.Get("binance"); got != 42753.93 {
		t.Fatalf("Get(binance) = %v, want 42753.93", got)
	}
}

func TestManagerExpiresStalePrices(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	m := NewManager([]string{"binance"})
	m.now = func() time.Time { return now }
	m.SetMaxAge(5 * time.Minute)

	m.Set("binance", 85000.5)
	if got := m.Get("binance"); got != 85000.5 {
		t.Fatalf("fresh Get = %v, want 85000.5", got)
	}
	if ts, ok := m.UpdatedAt("binance"); !ok || !ts.Equal(now) {
		t.Fatalf("UpdatedAt = (%v, %v), want (%v, true)", ts, ok, now)
	}

	now = now.Add(5*time.Minute + time.Second)
	if got := m.Get("binance"); got != 0 {
		t.Fatalf("stale Get = %v, want 0", got)
	}

	// Fresh update restores availability.
	m.Set("binance", 85100.0)
	if got := m.Get("binance"); got != 85100.0 {
		t.Fatalf("refreshed Get = %v, want 85100.0", got)
	}
}
