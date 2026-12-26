package binance

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	sharedbinance "commons/cexclient/binance"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/metrics"
	"github.com/cenkalti/backoff/v5"
)

const (
	hedgeSymbol          = "BTCUSDT"
	listenKeyKeepAlive   = 30 * time.Minute
	streamHealthInterval = time.Second
)

// StreamPositions creates a Binance USDⓈ-M Futures user-data stream (for live
// position/PnL via ACCOUNT_UPDATE) combined with the public btcusdt@markPrice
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

	// Keep the listenKey alive for the lifetime of this session.
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	streams, err := sharedbinance.NewFuturesCombinedStreams(c.options)
	if err != nil {
		return err
	}
	markStream := strings.ToLower(sym) + "@markPrice@1s"
	streamNames := []string{listenKey, markStream}
	if err := streams.Connect("binance-futures-connector", streamNames); err != nil {
		return err
	}
	defer streams.CloseWebSocketStreamConnection()
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if _, err := c.client.RestApi.UserDataStreamsAPI.CloseUserDataStream(closeCtx).Execute(); err != nil {
			log.Printf("binance futures: close listen key failed: %v", err)
		}
	}()

	var snap snapshot
	var snapMu sync.Mutex
	streamErr := make(chan error, 1)
	keepAliveErr := make(chan error, 1)
	go func() { keepAliveErr <- c.keepListenKeyAlive(sessionCtx) }()
	if err := streams.On(listenKey, func(frame map[string]interface{}) {
		data, _ := frame["data"].(map[string]interface{})
		if data == nil {
			data = frame
		}
		if err := binanceUserStreamError(data); err != nil {
			signalStreamError(streamErr, err)
			return
		}
		snapMu.Lock()
		changed := applyAccountUpdateForSymbol(sym, data, &snap)
		update := updateFromSnapshotForSymbol(sym, snap)
		snapMu.Unlock()
		if changed {
			select {
			case out <- update:
			case <-sessionCtx.Done():
			}
		}
	}); err != nil {
		return err
	}
	if err := streams.On(markStream, func(frame map[string]interface{}) {
		data, _ := frame["data"].(map[string]interface{})
		if data == nil {
			data = frame
		}
		snapMu.Lock()
		applyMarkPriceForSymbol(sym, data, &snap)
		update := updateFromSnapshotForSymbol(sym, snap)
		snapMu.Unlock()
		select {
		case out <- update:
		case <-sessionCtx.Done():
		}
	}); err != nil {
		return err
	}
	connection := streams.WsCommon.Connections[0]
	healthTicker := time.NewTicker(streamHealthInterval)
	defer healthTicker.Stop()
	for {
		select {
		case <-sessionCtx.Done():
			return sessionCtx.Err()
		case err := <-connection.ErrorChan:
			return err
		case err := <-streamErr:
			return err
		case err := <-keepAliveErr:
			if err != nil {
				return err
			}
		case <-healthTicker.C:
			if !connection.IsHealthy() {
				return fmt.Errorf("binance futures websocket closed")
			}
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
	seenPos     bool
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

func (c *FuturesClient) keepListenKeyAlive(ctx context.Context) error {
	ticker := time.NewTicker(listenKeyKeepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := c.client.RestApi.UserDataStreamsAPI.KeepaliveUserDataStream(ctx).Execute(); err != nil {
				return fmt.Errorf("binance futures listen-key keepalive: %w", err)
			}
		}
	}
}

func binanceUserStreamError(data map[string]any) error {
	event, _ := data["e"].(string)
	if event != "listenKeyExpired" {
		return nil
	}
	return fmt.Errorf("binance futures listen key expired")
}

func signalStreamError(ch chan<- error, err error) {
	if err == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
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
	snap.seenPos = true
	return true
}

// applyMarkPrice merges a markPriceUpdate event for the default symbol into snap.
func applyMarkPrice(data map[string]any, snap *snapshot) {
	applyMarkPriceForSymbol(hedgeSymbol, data, snap)
}

func applyMarkPriceForSymbol(symbol string, data map[string]any, snap *snapshot) {
	if sym, _ := data["s"].(string); !strings.EqualFold(sym, symbol) {
		return
	}
	snap.markPrice = parseStringFloat(data["p"])
	snap.fundingRate = parseStringFloat(data["r"])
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
	if err != nil {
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
