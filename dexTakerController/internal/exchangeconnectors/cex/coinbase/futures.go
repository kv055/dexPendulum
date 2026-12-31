package coinbase

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dexTakerController/internal/exchangeconnectors/cex"
)

const defaultINTXBaseURL = "https://api.international.coinbase.com"

// FuturesClient places orders on Coinbase International (INTX) perpetual futures.
type FuturesClient struct {
	baseURL    string
	apiKey     string
	apiSecret  string
	passphrase string
	http       *http.Client
}

// NewFuturesClient creates a FuturesClient from database-loaded credentials.
func NewFuturesClient(apiKey, apiSecret, passphrase string) *FuturesClient {
	return NewFuturesClientWithBaseURL(defaultINTXBaseURL, apiKey, apiSecret, passphrase)
}

// NewFuturesClientWithBaseURL creates a FuturesClient pointed at baseURL (tests / overrides).
func NewFuturesClientWithBaseURL(baseURL, apiKey, apiSecret, passphrase string) *FuturesClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultINTXBaseURL
	}
	return &FuturesClient{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:     strings.TrimSpace(apiKey),
		apiSecret:  strings.TrimSpace(apiSecret),
		passphrase: strings.TrimSpace(passphrase),
		http:       &http.Client{Timeout: 15 * time.Second},
	}
}

// CheckAccess verifies the INTX API key can list portfolios (hedge permission probe).
func (c *FuturesClient) CheckAccess(ctx context.Context) error {
	_, err := c.ListPortfolios(ctx)
	return err
}

// ListPortfolios returns INTX portfolio UUIDs for the authenticated key.
func (c *FuturesClient) ListPortfolios(ctx context.Context) ([]string, error) {
	raw, err := c.signedGet(ctx, "/api/v1/portfolios")
	if err != nil {
		return nil, err
	}
	ids, err := decodeCoinbasePortfolios(raw)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no portfolios found")
	}
	return ids, nil
}

// PlaceOrder places a market IOC order on Coinbase INTX for the given instrument.
// instrument is e.g. "BTC-PERP". side must be "short" or "long".
// clientOrderID is this trade's idempotency key (INTX allows at most 18
// printable ASCII characters); a timed-out placement is reconciled by querying
// it back instead of blindly re-placing.
func (c *FuturesClient) PlaceOrder(ctx context.Context, instrument, side string, btcSize float64, clientOrderID string) (*cex.FuturesOrderResult, error) {
	return c.placeOrder(ctx, instrument, side, btcSize, clientOrderID, false)
}

// CloseOrder places a reduce-only market IOC order that can only shrink the
// position, never grow or flip it. side is the close direction (the opposite
// of the open: a short is closed with "long"/BUY).
func (c *FuturesClient) CloseOrder(ctx context.Context, instrument, side string, btcSize float64, clientOrderID string) (*cex.FuturesOrderResult, error) {
	return c.placeOrder(ctx, instrument, side, btcSize, clientOrderID, true)
}

func (c *FuturesClient) placeOrder(ctx context.Context, instrument, side string, btcSize float64, clientOrderID string, reduceOnly bool) (*cex.FuturesOrderResult, error) {
	portfolioID, err := c.fetchPortfolioID(ctx)
	if err != nil {
		return nil, cex.NotSent(fmt.Errorf("coinbase intx portfolio: %w", err))
	}

	intxSide := "SELL"
	if side == "long" {
		intxSide = "BUY"
	}

	orderBody := map[string]any{
		"portfolio":     portfolioID,
		"instrument_id": instrument,
		"side":          intxSide,
		"type":          "MARKET",
		"size":          strconv.FormatFloat(btcSize, 'f', 8, 64),
		"tif":           "IOC",
	}
	if reduceOnly {
		orderBody["reduce_only"] = true
	}
	if id := strings.TrimSpace(clientOrderID); id != "" {
		orderBody["client_order_id"] = id
	}
	bodyBytes, err := json.Marshal(orderBody)
	if err != nil {
		return nil, err
	}

	path := "/api/v1/orders"
	rawResp, err := c.signedPost(ctx, path, bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("coinbase intx orders: %w", err)
	}

	var resp coinbaseINTXOrderResponse
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		return nil, fmt.Errorf("coinbase intx orders decode: %w", err)
	}
	if resp.Order.OrderID == "" {
		return nil, fmt.Errorf("coinbase intx orders: empty order_id in response")
	}

	return &cex.FuturesOrderResult{
		Venue:         "coinbase_futures",
		Instrument:    instrument,
		Side:          side,
		OrderID:       resp.Order.OrderID,
		ClientOrderID: strings.TrimSpace(clientOrderID),
		Status:        strings.ToLower(resp.Order.Status),
		Raw:           rawResp,
	}, nil
}

// QueryOrder returns the venue's record for one order, by exchange order id or by
// the client order id supplied at placement. At least one id is required; the
// exchange id wins when both are given. A venue 404 maps to
// cex.ErrFuturesOrderNotFound (definitive proof the placement never landed); any
// other error is ambiguous and must park, never retry.
func (c *FuturesClient) QueryOrder(ctx context.Context, orderID, clientOrderID string) (*cex.FuturesOrderStatus, error) {
	orderID = strings.TrimSpace(orderID)
	clientOrderID = strings.TrimSpace(clientOrderID)
	if orderID == "" && clientOrderID == "" {
		return nil, fmt.Errorf("coinbase intx query order: order id or client order id is required")
	}
	path := "/api/v1/orders/client-order-id/" + clientOrderID
	lookup := clientOrderID
	if orderID != "" {
		path = "/api/v1/orders/" + orderID
		lookup = orderID
	}
	raw, err := c.signedGet(ctx, path)
	if err != nil {
		if isCoinbaseOrderNotFound(err) {
			return nil, fmt.Errorf("coinbase intx query order %q: %w", lookup, cex.ErrFuturesOrderNotFound)
		}
		return nil, fmt.Errorf("coinbase intx query order: %w", err)
	}
	status, err := decodeCoinbaseOrderStatus(raw, lookup)
	if err != nil {
		return nil, err
	}
	if status.OrderID == "" {
		status.OrderID = orderID
	}
	if status.ClientOrderID == "" {
		status.ClientOrderID = clientOrderID
	}
	// A filled order without a parseable fill size is reconciled from its fills
	// so attribution stays exact instead of falling back to position size.
	if status.FilledBTC <= 0 && (status.Status == "filled" || status.Status == "partially_filled") && status.OrderID != "" {
		if fills, ferr := c.orderFillsBTC(ctx, status.OrderID); ferr != nil {
			return nil, fmt.Errorf("coinbase intx query order %q: fill size unknown: %w", lookup, ferr)
		} else if fills > 0 {
			status.FilledBTC = fills
		}
	}
	return status, nil
}

// isCoinbaseOrderNotFound matches a venue 404 for an unknown order id.
func isCoinbaseOrderNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 404") || strings.Contains(msg, "not found") || strings.Contains(msg, "unknown order")
}

// decodeCoinbaseOrderStatus translates a get-order payload into the common
// schema. It accepts the wrapped {"order": {...}} shape and a bare order
// object, and reads the fill size from whichever cumulative field is present.
func decodeCoinbaseOrderStatus(raw []byte, lookup string) (*cex.FuturesOrderStatus, error) {
	var wrapped struct {
		Order map[string]any `json:"order"`
	}
	obj := map[string]any{}
	if err := json.Unmarshal(raw, &wrapped); err == nil && len(wrapped.Order) > 0 {
		obj = wrapped.Order
	} else if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("coinbase intx query order %q decode: %w", lookup, err)
	}
	if len(obj) == 0 {
		return nil, fmt.Errorf("coinbase intx query order %q: empty order in response", lookup)
	}
	filled, known := floatFieldOK(obj, "filled_size", "filledSize", "filled_quantity", "filledQuantity", "executed_size", "executedSize", "cum_filled_size", "cumulative_filled_size")
	status := normalizeINTXOrderStatus(stringField(obj, "status"))
	// A filled order can still be sized from its fills. For any other status a
	// missing amount is not an empty fill.
	if !known && status != "filled" && status != "partially_filled" {
		return nil, fmt.Errorf("coinbase intx query order %q: missing filled size", lookup)
	}
	return &cex.FuturesOrderStatus{
		Venue:         "coinbase_futures",
		Instrument:    hedgeInstrument,
		OrderID:       strings.TrimSpace(stringField(obj, "order_id", "orderId", "id")),
		ClientOrderID: strings.TrimSpace(stringField(obj, "client_order_id", "clientOrderId")),
		Side:          normalizeINTXSide(stringField(obj, "side")),
		Status:        status,
		FilledBTC:     filled,
	}, nil
}

// orderFillsBTC sums the BTC sizes of an order's fills.
func (c *FuturesClient) orderFillsBTC(ctx context.Context, orderID string) (float64, error) {
	raw, err := c.signedGet(ctx, "/api/v1/orders/"+orderID+"/fills")
	if err != nil {
		return 0, err
	}
	var wrapped struct {
		Fills []map[string]any `json:"fills"`
	}
	fills := []map[string]any{}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Fills != nil {
		fills = wrapped.Fills
	} else if err := json.Unmarshal(raw, &fills); err != nil {
		return 0, fmt.Errorf("decode fills: %w", err)
	}
	var total float64
	for _, fill := range fills {
		total += floatField(fill, "size", "filled_size", "filledSize", "quantity", "amount")
	}
	return total, nil
}

// normalizeINTXSide maps BUY/SELL to long/short.
func normalizeINTXSide(side string) string {
	if strings.EqualFold(strings.TrimSpace(side), "BUY") {
		return "long"
	}
	return "short"
}

// normalizeINTXOrderStatus maps INTX order states to the shared spelling.
func normalizeINTXOrderStatus(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PARTIALLY_FILLED", "PARTIAL":
		return "partially_filled"
	case "FAILED":
		return "rejected"
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}

// stringField returns the first present non-empty string field.
func stringField(obj map[string]any, keys ...string) string {
	for _, key := range keys {
		switch v := obj[key].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return v
			}
		case json.Number:
			if strings.TrimSpace(v.String()) != "" {
				return v.String()
			}
		}
	}
	return ""
}

// floatField returns the first present numeric field, accepting JSON numbers and
// decimal strings.
func floatField(obj map[string]any, keys ...string) float64 {
	v, _ := floatFieldOK(obj, keys...)
	return v
}

// floatFieldOK also reports whether any of the fields was present.
func floatFieldOK(obj map[string]any, keys ...string) (float64, bool) {
	for _, key := range keys {
		switch v := obj[key].(type) {
		case float64:
			return v, true
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f, true
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

// CheckInstrument verifies the Coinbase INTX instrument is actively TRADING
// and that btcSize satisfies its base_increment / minimum lot rules before spot
// capital is spent. Retired or view-only INTX instruments fail closed here.
func (c *FuturesClient) CheckInstrument(ctx context.Context, instrument string, btcSize float64) error {
	inst := strings.ToUpper(strings.TrimSpace(instrument))
	if inst == "" {
		inst = hedgeInstrument
	}
	if !(btcSize > 0) || math.IsNaN(btcSize) || math.IsInf(btcSize, 0) {
		return fmt.Errorf("coinbase intx: hedge size must be positive")
	}
	raw, err := c.signedGet(ctx, "/api/v1/instruments/"+url.PathEscape(inst))
	if err != nil {
		return fmt.Errorf("coinbase intx instrument (%s): %w", inst, err)
	}
	var payload struct {
		Symbol        string `json:"symbol"`
		TradingState  string `json:"trading_state"`
		BaseIncrement string `json:"base_increment"`
		MinSize       string `json:"min_size"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("coinbase intx instrument (%s) decode: %w", inst, err)
	}
	if !strings.EqualFold(strings.TrimSpace(payload.TradingState), "TRADING") {
		return fmt.Errorf("coinbase intx: %s is not TRADING (trading_state=%q)", inst, payload.TradingState)
	}
	if rawInc := strings.TrimSpace(payload.BaseIncrement); rawInc != "" {
		inc, parseErr := strconv.ParseFloat(rawInc, 64)
		if parseErr != nil || !(inc > 0) {
			return fmt.Errorf("coinbase intx: invalid base_increment %q for %s", rawInc, inst)
		}
		if !cex.IsWholeSteps(btcSize, inc) {
			return fmt.Errorf("coinbase intx: %s requires whole %.8f BTC lots (got %.8f BTC)", inst, inc, btcSize)
		}
	}
	if rawMin := strings.TrimSpace(payload.MinSize); rawMin != "" {
		minSize, parseErr := strconv.ParseFloat(rawMin, 64)
		if parseErr == nil && minSize > 0 && btcSize < minSize {
			return fmt.Errorf("coinbase intx: hedge size %.8f BTC is below %s min_size %.8f", btcSize, inst, minSize)
		}
	}
	return nil
}

// MarkPrice fetches the live mark price for instrument from Coinbase INTX.
func (c *FuturesClient) MarkPrice(ctx context.Context, instrument string) (float64, error) {
	inst := strings.ToUpper(strings.TrimSpace(instrument))
	if inst == "" {
		inst = hedgeInstrument
	}
	raw, err := c.signedGet(ctx, "/api/v1/instruments/"+url.PathEscape(inst)+"/quote")
	if err != nil {
		return 0, fmt.Errorf("coinbase intx quote (%s): %w", inst, err)
	}
	var payload struct {
		MarkPrice string `json:"mark_price"`
		BestAsk   string `json:"best_ask_price"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, fmt.Errorf("coinbase intx quote (%s) decode: %w", inst, err)
	}
	priceStr := strings.TrimSpace(payload.MarkPrice)
	if priceStr == "" {
		priceStr = strings.TrimSpace(payload.BestAsk)
	}
	price, err := strconv.ParseFloat(priceStr, 64)
	if err != nil || !(price > 0) || math.IsNaN(price) || math.IsInf(price, 0) {
		return 0, fmt.Errorf("coinbase intx: invalid mark price %q for %s", priceStr, inst)
	}
	return price, nil
}

// AvailableMarginUSD fetches available USD/USDC margin from the portfolio summary.
func (c *FuturesClient) AvailableMarginUSD(ctx context.Context) (float64, error) {
	portfolioID, err := c.fetchPortfolioID(ctx)
	if err != nil {
		return 0, fmt.Errorf("coinbase intx portfolio: %w", err)
	}
	raw, err := c.signedGet(ctx, "/api/v1/portfolios/"+url.PathEscape(portfolioID)+"/summary")
	if err != nil {
		return 0, fmt.Errorf("coinbase intx portfolio summary: %w", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return 0, fmt.Errorf("coinbase intx portfolio summary decode: %w", err)
	}
	if summary, ok := obj["summary"].(map[string]any); ok {
		obj = summary
	}
	for _, key := range []string{"buying_power", "available_margin", "collateral"} {
		if rawVal, exists := obj[key]; exists {
			if val, ok := strictFloatAny(rawVal); ok && val >= 0 {
				return val, nil
			}
		}
	}
	return 0, fmt.Errorf("coinbase intx: portfolio summary missing available margin")
}

func strictFloatAny(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		return t, true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case string:
		raw := strings.TrimSpace(t)
		if raw == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(raw, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

// CurrentPosition fetches the live BTC-PERP position synchronously (a one-shot of
// the same signed REST call the position stream polls). Used as an idempotency
// guard after a hedge attempt errors: it answers "did my order actually open?"
// A flat/absent position yields Side:"flat".
func (c *FuturesClient) CurrentPosition(ctx context.Context) (cex.HedgePositionUpdate, error) {
	return c.fetchPosition(ctx)
}

type coinbaseINTXPortfolio struct {
	PortfolioUUID string `json:"portfolio_uuid"`
	PortfolioID   string `json:"portfolio_id"`
	ID            string `json:"id"`
}

func (p coinbaseINTXPortfolio) id() string {
	for _, candidate := range []string{p.PortfolioUUID, p.PortfolioID, p.ID} {
		if id := strings.TrimSpace(candidate); id != "" {
			return id
		}
	}
	return ""
}

func decodeCoinbasePortfolios(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("decode portfolios: empty response")
	}

	var rows []coinbaseINTXPortfolio
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return nil, fmt.Errorf("decode portfolios: %w", err)
		}
	case '{':
		var wrapped struct {
			Portfolios []coinbaseINTXPortfolio `json:"portfolios"`
		}
		if err := json.Unmarshal(trimmed, &wrapped); err != nil {
			return nil, fmt.Errorf("decode portfolios: %w", err)
		}
		rows = wrapped.Portfolios
	default:
		return nil, fmt.Errorf("decode portfolios: unexpected JSON")
	}

	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if id := row.id(); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (c *FuturesClient) fetchPortfolioID(ctx context.Context) (string, error) {
	ids, err := c.ListPortfolios(ctx)
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

type coinbaseINTXOrderResponse struct {
	Order struct {
		OrderID string `json:"order_id"`
		Status  string `json:"status"`
	} `json:"order"`
}

func (c *FuturesClient) signedGet(ctx context.Context, path string) ([]byte, error) {
	return c.doRequest(ctx, http.MethodGet, path, nil)
}

func (c *FuturesClient) signedPost(ctx context.Context, path string, body []byte) ([]byte, error) {
	return c.doRequest(ctx, http.MethodPost, path, body)
}

func (c *FuturesClient) doRequest(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	bodyStr := ""
	if len(body) > 0 {
		bodyStr = string(body)
	}

	secretBytes, err := base64.StdEncoding.DecodeString(c.apiSecret)
	if err != nil {
		return nil, fmt.Errorf("decode api secret: %w", err)
	}
	mac := hmac.New(sha256.New, secretBytes)
	mac.Write([]byte(timestamp + method + path + bodyStr))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("CB-ACCESS-KEY", c.apiKey)
	req.Header.Set("CB-ACCESS-PASSPHRASE", c.passphrase)
	req.Header.Set("CB-ACCESS-TIMESTAMP", timestamp)
	req.Header.Set("CB-ACCESS-SIGN", sig)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		if method == http.MethodPost && cex.RefusedStatus(resp.StatusCode) {
			err = cex.Refused(err)
		}
		return nil, err
	}
	return raw, nil
}
