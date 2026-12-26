package prices

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/coder/websocket"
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
	// defaultMaxPriceAge caps how long a cached ticker price remains usable
	// without a fresh update (for example if a WebSocket disconnects or goes
	// silent). Older prices return 0 from Get so callers fail closed instead of
	// pricing live offers against arbitrarily stale data.
	defaultMaxPriceAge = 5 * time.Minute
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
	updatedAt    map[string]time.Time
	feeds        []string
	onUpdate     func(string)
	metrics      *Metrics
	readTimeout  time.Duration
	pingInterval time.Duration
	maxAge       time.Duration
	now          func() time.Time
}

func NewManager(feeds []string) *Manager {
	if len(feeds) == 0 {
		feeds = []string{"kraken", "binance", "bitstamp", "coinbase"}
	}
	cp := make([]string, len(feeds))
	copy(cp, feeds)
	return &Manager{
		prices:       map[string]float64{},
		updatedAt:    map[string]time.Time{},
		feeds:        cp,
		readTimeout:  defaultReadTimeout,
		pingInterval: defaultPingInterval,
		maxAge:       defaultMaxPriceAge,
	}
}

func (m *Manager) nowTime() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return time.Now()
}

// SetMaxAge overrides how long a cached price stays valid before Get returns 0.
// Non-positive disables expiry.
func (m *Manager) SetMaxAge(d time.Duration) {
	m.mu.Lock()
	m.maxAge = d
	m.mu.Unlock()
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
	price, ok := m.prices[cex]
	if !ok || price <= 0 {
		return 0
	}
	if m.maxAge > 0 {
		ts, hasTS := m.updatedAt[cex]
		if !hasTS || m.nowTime().Sub(ts) > m.maxAge {
			return 0
		}
	}
	return price
}

// UpdatedAt returns the timestamp of the last price update for cex, if any.
func (m *Manager) UpdatedAt(cex string) (time.Time, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ts, ok := m.updatedAt[cex]
	return ts, ok
}

func (m *Manager) Set(cex string, price float64) {
	now := m.nowTime()
	m.mu.Lock()
	if m.prices == nil {
		m.prices = map[string]float64{}
	}
	if m.updatedAt == nil {
		m.updatedAt = map[string]time.Time{}
	}
	m.prices[cex] = price
	m.updatedAt[cex] = now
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
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = time.Second
	bo.Multiplier = 2
	bo.MaxInterval = 30 * time.Second
	bo.Reset()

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

		started := time.Now()
		err := m.consume(ctx, cex, spec)

		// consume only returns once the connection is gone.
		m.metrics.setFeedUp(cex, false)
		if time.Since(started) >= bo.MaxInterval {
			bo.Reset()
		}
		wait := bo.NextBackOff()
		if err != nil {
			slog.WarnContext(ctx, "price feed error, retrying", "cex", cex, "err", err, "backoff", wait.String())
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// consume runs one connection: dial, subscribe, then read until the
// connection fails, goes silent for longer than readTimeout, or ctx ends
// (returns nil).
func (m *Manager) consume(ctx context.Context, cex string, spec feedSpec) error {
	connCtx, cancelConn := context.WithCancelCause(ctx)
	defer cancelConn(nil)

	ws, _, err := websocket.Dial(connCtx, spec.url, nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)

	slog.InfoContext(ctx, "price feed connected", "cex", cex)
	m.metrics.setFeedUp(cex, true)

	if spec.subscribe != "" {
		writeCtx, cancelWrite := context.WithTimeout(connCtx, writeWait)
		err := ws.Write(writeCtx, websocket.MessageText, []byte(spec.subscribe))
		cancelWrite()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}

	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())

	done := make(chan struct{})
	defer close(done)
	go m.keepalive(connCtx, cancelConn, ws, &lastActivity, done)

	for {
		_, msg, err := ws.Read(connCtx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if cause := context.Cause(connCtx); cause != nil && cause != context.Canceled {
				return cause
			}
			return err
		}
		lastActivity.Store(time.Now().UnixNano())
		if price, ok := spec.parse(msg); ok {
			m.Set(cex, price)
		}
	}
}

// keepalive pings the server every pingInterval so a quiet-but-healthy
// connection still proves liveness within readTimeout. coder/websocket's Ping
// waits for the peer's Pong, so a silent dead socket times out and cancels
// connCtx with a descriptive cause.
func (m *Manager) keepalive(ctx context.Context, cancel context.CancelCauseFunc, ws *websocket.Conn, lastActivity *atomic.Int64, done <-chan struct{}) {
	t := time.NewTicker(m.pingInterval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			elapsed := time.Since(time.Unix(0, lastActivity.Load()))
			remaining := m.readTimeout - elapsed
			if remaining <= 0 {
				cancel(fmt.Errorf("no frames for %s, reconnecting", m.readTimeout))
				return
			}
			pingCtx, cancelPing := context.WithTimeout(ctx, remaining)
			err := ws.Ping(pingCtx)
			cancelPing()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				cancel(fmt.Errorf("no frames for %s, reconnecting: %w", m.readTimeout, err))
				return
			}
			lastActivity.Store(time.Now().UnixNano())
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
