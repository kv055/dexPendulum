package prices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	gorillaws "github.com/gorilla/websocket"
)

const defaultPair = "BTC/EUR"

const (
	// defaultReadTimeout is how long a feed connection may go without any
	// frame from the server (data, pong or server ping) before it is treated
	// as dead and redialled. Without it, a socket that dies silently (no
	// FIN/RST) blocks ReadMessage forever while dex_price_feed_up stays 1.
	defaultReadTimeout = 90 * time.Second
	// defaultPingInterval keeps quiet-but-healthy connections producing
	// frames: Bitstamp's trade channel can go 5+ minutes without a message
	// overnight, but answers pings. All four venues answer protocol pings.
	defaultPingInterval = 30 * time.Second
	writeWait           = 10 * time.Second
)

// feedSpec describes one venue's websocket ticker: where to connect, what to
// send after connecting, and how to pull a price out of a message.
type feedSpec struct {
	url       string
	subscribe string
	// parse returns the price carried by msg, or ok=false for messages that
	// carry none (heartbeats, subscription acks, other events).
	parse func(msg []byte) (price float64, ok bool)
}

var feedSpecs = map[string]feedSpec{
	"kraken": {
		url:       "wss://ws.kraken.com/v2",
		subscribe: fmt.Sprintf(`{"method":"subscribe","params":{"channel":"ticker","symbol":["%s"]}}`, defaultPair),
		parse:     parseKraken,
	},
	"binance": {
		url:   "wss://stream.binance.com:9443/ws/btceur@miniTicker",
		parse: parseBinance,
	},
	"bitstamp": {
		url:       "wss://ws.bitstamp.net",
		subscribe: `{"event":"bts:subscribe","data":{"channel":"live_trades_btceur"}}`,
		parse:     parseBitstamp,
	},
	"coinbase": {
		url:       "wss://advanced-trade-ws.coinbase.com",
		subscribe: `{"type":"subscribe","product_ids":["BTC-EUR"],"channel":"ticker"}`,
		parse:     parseCoinbase,
	},
}

type Manager struct {
	mu           sync.RWMutex
	prices       map[string]float64
	feeds        []string
	onUpdate     func(string)
	metrics      *Metrics
	readTimeout  time.Duration
	pingInterval time.Duration
}

func NewManager(feeds []string) *Manager {
	if len(feeds) == 0 {
		feeds = []string{"kraken", "binance", "bitstamp", "coinbase"}
	}
	cp := make([]string, len(feeds))
	copy(cp, feeds)
	return &Manager{
		prices:       map[string]float64{},
		feeds:        cp,
		readTimeout:  defaultReadTimeout,
		pingInterval: defaultPingInterval,
	}
}

func (m *Manager) SetUpdateCallback(fn func(string)) {
	m.onUpdate = fn
}

// SetMetrics wires Prometheus instrumentation into the manager. Safe to call
// with nil (the metric methods are no-ops when unset).
func (m *Manager) SetMetrics(metrics *Metrics) {
	m.metrics = metrics
}

func (m *Manager) Get(cex string) float64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.prices[cex]
}

func (m *Manager) Set(cex string, price float64) {
	m.mu.Lock()
	m.prices[cex] = price
	m.mu.Unlock()
	m.metrics.observePrice(cex, price)
	if m.onUpdate != nil {
		m.onUpdate(cex)
	}
}

func (m *Manager) Start(ctx context.Context) {
	for _, cex := range m.feeds {
		spec, ok := feedSpecs[cex]
		if !ok {
			slog.WarnContext(ctx, "no price feed for cex, skipping", "cex", cex)
			continue
		}
		go m.runFeed(ctx, cex, spec)
	}
}

func (m *Manager) runFeed(ctx context.Context, cex string, spec feedSpec) {
	backoff := time.Second
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Every iteration past the first is a reconnect after the previous
		// connection dropped or failed to establish.
		if !first {
			m.metrics.incReconnect(cex)
		}
		first = false

		err := m.consume(ctx, cex, spec)

		// consume only returns once the connection is gone.
		m.metrics.setFeedUp(cex, false)
		if err != nil {
			slog.WarnContext(ctx, "price feed error, retrying", "cex", cex, "err", err, "backoff", backoff.String())
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		if backoff < 30*time.Second {
			backoff *= 2
		} else {
			backoff = time.Second
		}
	}
}

// consume runs one connection: dial, subscribe, then read until the
// connection fails, goes silent for longer than readTimeout, or ctx ends
// (returns nil).
func (m *Manager) consume(ctx context.Context, cex string, spec feedSpec) error {
	ws, _, err := gorillaws.DefaultDialer.DialContext(ctx, spec.url, nil)
	if err != nil {
		return err
	}
	defer ws.Close()

	// Any frame from the server proves the connection is alive, so data,
	// pongs and server pings all push the read deadline out.
	extend := func() error { return ws.SetReadDeadline(time.Now().Add(m.readTimeout)) }
	if err := extend(); err != nil {
		return err
	}
	ws.SetPongHandler(func(string) error { return extend() })
	ws.SetPingHandler(func(data string) error {
		if err := extend(); err != nil {
			return err
		}
		// Same reply as gorilla's default ping handler, which this replaces.
		err := ws.WriteControl(gorillaws.PongMessage, []byte(data), time.Now().Add(writeWait))
		var netErr net.Error
		if errors.Is(err, gorillaws.ErrCloseSent) || errors.As(err, &netErr) {
			return nil
		}
		return err
	})

	slog.InfoContext(ctx, "price feed connected", "cex", cex)
	m.metrics.setFeedUp(cex, true)

	if spec.subscribe != "" {
		if err := ws.WriteMessage(gorillaws.TextMessage, []byte(spec.subscribe)); err != nil {
			return err
		}
	}

	done := make(chan struct{})
	defer close(done)
	go m.keepalive(ctx, ws, done)

	for {
		_, msg, err := ws.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return fmt.Errorf("no frames for %s, reconnecting: %w", m.readTimeout, err)
			}
			return err
		}
		if err := extend(); err != nil {
			return err
		}
		if price, ok := spec.parse(msg); ok {
			m.Set(cex, price)
		}
	}
}

// keepalive pings the server every pingInterval so a quiet-but-healthy
// connection still produces pongs within readTimeout, and closes the socket
// when ctx ends so the blocked ReadMessage in consume returns. WriteControl
// and Close may be called concurrently with the reader.
func (m *Manager) keepalive(ctx context.Context, ws *gorillaws.Conn, done <-chan struct{}) {
	t := time.NewTicker(m.pingInterval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			_ = ws.Close()
			return
		case <-t.C:
			if err := ws.WriteControl(gorillaws.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				// The connection is broken; closing makes the reader fail now
				// instead of waiting out the read deadline.
				_ = ws.Close()
				return
			}
		}
	}
}

func parseKraken(b []byte) (float64, bool) {
	var envelope struct {
		Channel string `json:"channel"`
		Data    []struct {
			Last float64 `json:"last"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &envelope) != nil || envelope.Channel != "ticker" ||
		len(envelope.Data) == 0 || envelope.Data[0].Last <= 0 {
		return 0, false
	}
	return envelope.Data[0].Last, true
}

func parseBinance(b []byte) (float64, bool) {
	// encoding/json matches keys case-insensitively when there is no exact
	// match, so without EventTime the numeric "E" (event time) would be
	// decoded into the string EventType field ("e"). Unmarshal then returns
	// a type error for every miniTicker message. Naming "E" gives it an
	// exact match.
	var msg struct {
		EventType string `json:"e"`
		EventTime int64  `json:"E"`
		Close     string `json:"c"`
	}
	if json.Unmarshal(b, &msg) != nil || msg.EventType != "24hrMiniTicker" {
		return 0, false
	}
	p, err := strconv.ParseFloat(msg.Close, 64)
	if err != nil || p <= 0 {
		return 0, false
	}
	return p, true
}

func parseBitstamp(b []byte) (float64, bool) {
	var msg struct {
		Event string `json:"event"`
		Data  struct {
			Price float64 `json:"price"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &msg) != nil || msg.Event != "trade" || msg.Data.Price <= 0 {
		return 0, false
	}
	return msg.Data.Price, true
}

// parseCoinbase returns the last valid ticker price in the message.
func parseCoinbase(b []byte) (float64, bool) {
	var msg struct {
		Channel string `json:"channel"`
		Events  []struct {
			Tickers []struct {
				Price string `json:"price"`
			} `json:"tickers"`
		} `json:"events"`
	}
	if json.Unmarshal(b, &msg) != nil || msg.Channel != "ticker" {
		return 0, false
	}
	var last float64
	for _, ev := range msg.Events {
		for _, t := range ev.Tickers {
			if p, err := strconv.ParseFloat(t.Price, 64); err == nil && p > 0 {
				last = p
			}
		}
	}
	return last, last > 0
}
