package binance

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	sharedbinance "commons/cexclient/binance"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/metrics"
	"github.com/cenkalti/backoff/v5"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	hedgeSymbol        = "BTCUSDT"
	listenKeyKeepAlive = 30 * time.Minute
	markPriceTimeout   = 15 * time.Second
)

// StreamPositions creates a Binance USDⓈ-M Futures user-data stream (for live
// position/PnL via ACCOUNT_UPDATE) alongside the selected symbol’s mark-price
// stream (for live mark price + funding rate), and emits a normalized
// cex.HedgePositionUpdate on every update. It owns its own reconnect/backoff and
// listenKey keep-alive, running until ctx is cancelled; the returned channel is
// then closed.
func (c *FuturesClient) StreamPositions(ctx context.Context) (<-chan cex.HedgePositionUpdate, error) {
	if strings.TrimSpace(c.apiKey) == "" {
		return nil, fmt.Errorf("binance futures: active database API key is missing")
	}
	out := make(chan cex.HedgePositionUpdate, 8)
	sym := c.activeSymbol()
	go func() {
		defer close(out)
		bo := backoff.NewExponentialBackOff()
		bo.InitialInterval = time.Second
		bo.Multiplier = 2
		bo.MaxInterval = 30 * time.Second
		bo.Reset()
		for {
			started := time.Now()
			err := c.streamSession(ctx, out)
			if ctx.Err() != nil {
				return
			}
			if time.Since(started) >= bo.MaxInterval {
				bo.Reset()
			}
			wait := bo.NextBackOff()
			emitDisconnectedForSymbol(ctx, out, sym, err)
			metrics.WSReconnects.WithLabelValues("binance_futures_positions").Inc()
			log.Printf("binance futures position stream disconnected: %v; reconnecting in %s", err, wait)
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return out, nil
}

func (c *FuturesClient) streamSession(ctx context.Context, out chan<- cex.HedgePositionUpdate) error {
	sym := c.activeSymbol()
	listenKey, err := c.createListenKey(ctx)
	if err != nil {
		return fmt.Errorf("binance futures: create listenKey: %w", err)
	}

	// POST returns the existing account-wide key when one is active. DELETE
	// would also disconnect another listener (e.g. during an instrument
	// switch). Stop refreshing it when done and let Binance expire it.
	marketURL, privateURL := sharedbinance.FuturesStreamURLs(c.options, sym, listenKey)
	private, err := dialFuturesFeed(ctx, "private", privateURL)
	if err != nil {
		return err
	}
	defer private.CloseNow()
	market, err := dialFuturesFeed(ctx, "market", marketURL)
	if err != nil {
		return err
	}
	defer market.CloseNow()

	// Subscribe before fetching the snapshot so changes during the REST
	// request are queued on the private connection. Never publish a mark
	// price with an assumed flat position.
	initial, err := c.CurrentPosition(ctx)
	if err != nil {
		return fmt.Errorf("binance futures: initial position: %w", err)
	}
	snap := snapshot{
		sizeBTC: initial.SizeBTC, side: initial.Side, entryPrice: initial.EntryPrice,
		markPrice: initial.MarkPrice, unrealized: initial.UnrealizedPnL, margin: initial.Margin,
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	var readers sync.WaitGroup
	defer func() {
		cancel()
		readers.Wait()
	}()
	positions, prices := make(chan map[string]any), make(chan map[string]any)
	failures := make(chan error, 2)
	readers.Go(func() { readFuturesFeed(sessionCtx, private, "private", positions, failures) })
	readers.Go(func() { readFuturesFeed(sessionCtx, market, "market", prices, failures) })

	keepAlive := time.NewTicker(listenKeyKeepAlive)
	defer keepAlive.Stop()
	markDeadline := time.NewTimer(markPriceTimeout)
	defer markDeadline.Stop()
	select {
	case out <- initial:
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failures:
			return err
		case <-markDeadline.C:
			return fmt.Errorf("binance futures: mark price feed stalled")
		case <-keepAlive.C:
			if _, err := c.client.RestApi.UserDataStreamsAPI.KeepaliveUserDataStream(ctx).Execute(); err != nil {
				return fmt.Errorf("binance futures listen-key keepalive: %w", err)
			}
			continue
		case data := <-positions:
			if err := binanceUserStreamError(data); err != nil {
				return err
			}
			if data["e"] != "ACCOUNT_UPDATE" || !applyAccountUpdateForSymbol(sym, data, &snap) {
				continue
			}
		case data := <-prices:
			if data["e"] != "markPriceUpdate" || !applyMarkPriceForSymbol(sym, data, &snap) {
				continue
			}
			markDeadline.Reset(markPriceTimeout)
		}
		select {
		case out <- updateFromSnapshotForSymbol(sym, snap):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func dialFuturesFeed(ctx context.Context, feed, endpoint string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	if err != nil {
		// Dial errors can contain the private URL, including its listen key.
		if resp != nil {
			return nil, fmt.Errorf("binance futures: %s websocket handshake failed (HTTP %d)", feed, resp.StatusCode)
		}
		return nil, fmt.Errorf("binance futures: %s websocket connection failed", feed)
	}
	conn.SetReadLimit(1 << 20)
	return conn, nil
}

func readFuturesFeed(ctx context.Context, conn *websocket.Conn, feed string, frames chan<- map[string]any, failures chan<- error) {
	for {
		var data map[string]any
		if err := wsjson.Read(ctx, conn, &data); err != nil {
			failures <- fmt.Errorf("binance futures: %s websocket read failed", feed)
			return
		}
		if _, failed := data["code"]; failed {
			failures <- fmt.Errorf("binance futures: %s websocket request rejected", feed)
			return
		}
		select {
		case frames <- data:
		case <-ctx.Done():
			return
		}
	}
}

// snapshot accumulates the latest values from the two interleaved streams so a
// coherent update can be emitted whenever either stream ticks.
type snapshot struct {
	sizeBTC     float64
	side        string
	entryPrice  float64
	markPrice   float64
	unrealized  float64
	margin      float64
	fundingRate float64
}

func (c *FuturesClient) createListenKey(ctx context.Context) (string, error) {
	resp, err := c.client.RestApi.UserDataStreamsAPI.StartUserDataStream(ctx).Execute()
	if err != nil {
		return "", err
	}
	listenKey := resp.Data.GetListenKey()
	if listenKey == "" {
		return "", fmt.Errorf("empty listenKey in response")
	}
	return listenKey, nil
}

func binanceUserStreamError(data map[string]any) error {
	event, _ := data["e"].(string)
	if event != "listenKeyExpired" {
		return nil
	}
	return fmt.Errorf("binance futures listen key expired")
}

// applyAccountUpdate merges an ACCOUNT_UPDATE event's default BTCUSDT position into snap.
func applyAccountUpdate(data map[string]any, snap *snapshot) bool {
	return applyAccountUpdateForSymbol(hedgeSymbol, data, snap)
}

// applyAccountUpdateForSymbol merges all matching symbol positions in an
// ACCOUNT_UPDATE event into snap. Malformed or opposing (Hedge-Mode) rows
// reject the frame rather than falsely reporting flat.
func applyAccountUpdateForSymbol(symbol string, data map[string]any, snap *snapshot) bool {
	account, ok := data["a"].(map[string]any)
	if !ok {
		return false
	}
	positions, ok := account["P"].([]any)
	if !ok {
		return false
	}
	matched := false
	nonZero := 0
	hasLong := false
	hasShort := false
	var netAmount, entryPrice, unrealized, margin float64
	for _, p := range positions {
		pos, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if sym, _ := pos["s"].(string); !strings.EqualFold(sym, symbol) {
			continue
		}
		amount, validAmt := parseStringFloatStrict(pos["pa"])
		if !validAmt {
			return false
		}
		matched = true
		if amount == 0 {
			continue
		}
		if amount > 0 {
			hasLong = true
		} else {
			hasShort = true
		}
		nonZero++
		netAmount += amount
		if nonZero == 1 {
			entryPrice = parseStringFloat(pos["ep"])
		}
		unrealized += parseStringFloat(pos["up"])
		margin += parseStringFloat(pos["iw"])
	}
	if !matched || (hasLong && hasShort) {
		return false
	}
	snap.sizeBTC = absFloat(netAmount)
	snap.side = sideFromSignedSize(netAmount)
	snap.entryPrice = entryPrice
	snap.unrealized = unrealized
	snap.margin = margin
	return true
}

// applyMarkPrice merges a markPriceUpdate event for the default symbol into snap.
func applyMarkPrice(data map[string]any, snap *snapshot) {
	applyMarkPriceForSymbol(hedgeSymbol, data, snap)
}

func applyMarkPriceForSymbol(symbol string, data map[string]any, snap *snapshot) bool {
	if sym, _ := data["s"].(string); !strings.EqualFold(sym, symbol) {
		return false
	}
	mark := parseStringFloat(data["p"])
	if mark <= 0 {
		return false
	}
	snap.markPrice = mark
	snap.fundingRate = parseStringFloat(data["r"])
	// ACCOUNT_UPDATE fires on position changes, not price changes. These
	// USDⓈ-M contracts are linear, with size expressed in BTC.
	if snap.entryPrice > 0 {
		snap.unrealized = (mark - snap.entryPrice) * snap.sizeBTC
		if snap.side == "short" {
			snap.unrealized = -snap.unrealized
		}
	}
	return true
}

func updateFromSnapshot(snap snapshot) cex.HedgePositionUpdate {
	return updateFromSnapshotForSymbol(hedgeSymbol, snap)
}

func updateFromSnapshotForSymbol(symbol string, snap snapshot) cex.HedgePositionUpdate {
	side := snap.side
	if side == "" {
		side = "flat"
	}
	return cex.HedgePositionUpdate{
		Venue:         "binance_futures",
		Instrument:    symbol,
		Side:          side,
		SizeBTC:       snap.sizeBTC,
		EntryPrice:    snap.entryPrice,
		MarkPrice:     snap.markPrice,
		UnrealizedPnL: snap.unrealized,
		Margin:        snap.margin,
		FundingRate:   snap.fundingRate,
		Currency:      quoteAssetForSymbol(symbol),
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
		Connected:     true,
	}
}

func parseStringFloatStrict(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func parseStringFloat(v any) float64 {
	f, _ := parseStringFloatStrict(v)
	return f
}

func sideFromSignedSize(size float64) string {
	switch {
	case size > 0:
		return "long"
	case size < 0:
		return "short"
	default:
		return "flat"
	}
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func emitDisconnected(ctx context.Context, out chan<- cex.HedgePositionUpdate, cause error) {
	emitDisconnectedForSymbol(ctx, out, hedgeSymbol, cause)
}

func emitDisconnectedForSymbol(ctx context.Context, out chan<- cex.HedgePositionUpdate, symbol string, cause error) {
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	update := cex.HedgePositionUpdate{
		Venue:      "binance_futures",
		Instrument: symbol,
		Side:       "flat",
		Currency:   quoteAssetForSymbol(symbol),
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		Connected:  false,
		Error:      msg,
	}
	select {
	case out <- update:
	case <-ctx.Done():
	}
}
